//! 每群连续同文检测。静默前的触发共用一个取消令牌，恢复后换新。
use crate::model::{self, Message, Part};
use crate::onebot::{data_string, Event, Parsed, Segment};
use std::time::{Duration, Instant};
use tokio_util::sync::CancellationToken;

const LIMIT: usize = 5;
const MENTION_LIMIT: usize = 2;
const QUIET: Duration = Duration::from_secs(10);
type Key = (i64, Vec<Part>);

fn mentions_bot(parts: &[Part], self_id: i64) -> bool {
    self_id != 0
        && parts
            .iter()
            .any(|p| p.part_type == model::PART_AT && p.qq == self_id)
}

// 图片入库时分配随机 ID，表情只存占位符，比较时从原事件取稳定标识。
fn key(sender: i64, parts: &[Part], segments: &[Segment]) -> Option<Key> {
    if sender == 0 || parts.is_empty() {
        return None;
    }
    let mut parts = parts.to_vec();
    let mut media = segments.iter().filter(|s| {
        matches!(
            s.seg_type.as_str(),
            "image" | "face" | "mface" | "marketface"
        )
    });
    for part in &mut parts {
        match part.part_type.as_str() {
            model::PART_TEXT | model::PART_REPLY | model::PART_AT => {}
            model::PART_IMAGE | model::PART_FACE => {
                let seg = media.next()?;
                let id = ["emoji_id", "md5", "file", "id", "url"]
                    .iter()
                    .map(|field| data_string(&seg.data, field))
                    .find(|s| !s.is_empty())?;
                part.image_id = format!("{}:{id}", seg.seg_type);
            }
            _ => return None,
        }
    }
    Some((sender, parts))
}

fn stored_key(m: &Message) -> Option<Key> {
    if m.role != model::ROLE_USER || m.recalled_at != 0 {
        return None;
    }
    if m.parts
        .iter()
        .any(|p| matches!(p.part_type.as_str(), model::PART_IMAGE | model::PART_FACE))
    {
        let event: Event = serde_json::from_str(&m.raw).ok()?;
        key(m.sender_id?, &m.parts, &event.message)
    } else {
        key(m.sender_id?, &m.parts, &[])
    }
}

#[derive(Default)]
pub(super) struct State {
    last: Option<Key>,
    count: usize,
    last_is_mention: bool,
    active: Vec<(Key, Instant)>,
    token: CancellationToken,
}

impl State {
    fn expire(&mut self, now: Instant) {
        self.active.retain(|(_, until)| *until > now);
        if self.active.is_empty() && self.token.is_cancelled() {
            self.token = CancellationToken::new();
            if !self.last_is_mention {
                self.interrupt();
            }
        }
    }

    pub(super) fn interrupt(&mut self) {
        self.last_is_mention = false;
        self.last = None;
        self.count = 0;
    }

    pub(super) fn observe(&mut self, p: &Parsed) -> bool {
        self.record(
            key(p.sender_id, &p.parts, &p.event.message),
            p.event.self_id.0,
            Instant::now(),
        )
    }

    // 返回是否应忽略本次重复 @。普通静默到期不能打断连续 @。
    fn record(&mut self, next: Option<Key>, self_id: i64, now: Instant) -> bool {
        self.expire(now);
        self.count = if next == self.last {
            self.count.saturating_add(1)
        } else {
            1
        };
        self.last = next;
        self.last_is_mention = self
            .last
            .as_ref()
            .is_some_and(|(_, parts)| mentions_bot(parts, self_id));
        if self.last_is_mention {
            return self.count >= MENTION_LIMIT;
        }
        let Some(current) = &self.last else {
            return false;
        };
        if let Some((_, until)) = self.active.iter_mut().find(|(k, _)| k == current) {
            *until = now + QUIET;
        } else if self.count >= LIMIT {
            self.active.push((current.clone(), now + QUIET));
            self.token.cancel();
        }
        false
    }

    pub(super) fn permit(&mut self, now: Instant) -> Option<CancellationToken> {
        self.expire(now);
        self.active.is_empty().then(|| self.token.clone())
    }
}

// 只改送给模型的副本，保留最后一条的消息 ID，便于引用。
pub(super) fn collapse(messages: Vec<Message>, self_id: i64) -> Vec<Message> {
    let mut out = Vec::with_capacity(messages.len());
    let mut last = None;
    let mut count = 0;
    for mut m in messages {
        let current = stored_key(&m);
        count = if current.is_some() && current == last {
            count + 1
        } else {
            1
        };
        last = current;
        let limit = if mentions_bot(&m.parts, self_id) {
            MENTION_LIMIT
        } else {
            LIMIT
        };
        if count >= limit {
            let remove = if count == limit { limit - 1 } else { 1 };
            out.truncate(out.len() - remove);
            m.parts.push(Part::text(format!("（重复 {count} 次）")));
        }
        out.push(m);
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn silence_cancels_old_requests_and_survives_interruption() {
        let mut state = State::default();
        let now = Instant::now();
        let old = state.permit(now).unwrap();
        let spam = Some((1, vec![Part::text("哈")]));
        let other = Some((2, vec![Part::text("哈")]));
        for _ in 0..4 {
            state.record(spam.clone(), 999, now);
        }
        state.record(other.clone(), 999, now);
        for _ in 0..4 {
            state.record(spam.clone(), 999, now);
        }
        assert!(state.permit(now).is_some());
        state.record(spam.clone(), 999, now);
        assert!(old.is_cancelled());
        state.record(other, 999, now);
        assert!(state.permit(now).is_none());
        state.record(spam.clone(), 999, now + Duration::from_secs(8));
        assert!(state.permit(now + QUIET).is_none());
        let resumed = now + Duration::from_secs(18);
        state.record(spam, 999, resumed);
        assert!(!state.permit(resumed).unwrap().is_cancelled());
        assert!(old.is_cancelled());
    }

    #[test]
    fn mentions_only_suppress_consecutive_duplicates() {
        let mut state = State::default();
        let now = Instant::now();
        let mention =
            |sender, text: &str| Some((sender, vec![Part::at(999, ""), Part::text(text)]));
        assert!(!state.record(mention(1, "你好"), 999, now));
        for _ in 0..6 {
            assert!(state.record(mention(1, "你好"), 999, now));
        }
        assert!(state.permit(now).is_some());
        assert!(!state.record(mention(2, "你好"), 999, now));
        assert!(!state.record(mention(2, "在吗"), 999, now));
        for _ in 0..5 {
            state.record(Some((1, vec![Part::text("哈")])), 999, now);
        }
        assert!(state.permit(now).is_none());
        assert!(!state.record(mention(2, "在吗"), 999, now));
        assert!(state.record(mention(2, "在吗"), 999, now + QUIET));
        assert!(state.permit(now + QUIET).is_some());
    }

    #[test]
    fn collapse_pairs_only_for_bot_mentions() {
        let message = |qq| Message {
            role: model::ROLE_USER.into(),
            sender_id: Some(1),
            parts: vec![Part::at(qq, "")],
            ..Default::default()
        };
        let result = collapse(
            vec![message(42), message(42), message(999), message(999)],
            999,
        );
        assert_eq!(result.len(), 3);
        assert_eq!(result[2].parts[1].text, "（重复 2 次）");
    }

    #[test]
    fn collapse_preserves_short_runs_and_latest_id() {
        let messages: Vec<_> = (1..=10)
            .map(|id| Message {
                role: model::ROLE_USER.into(),
                sender_id: Some(if id <= 4 { 1 } else { 2 }),
                parts: vec![Part::text("哈")],
                id,
                ..Default::default()
            })
            .collect();
        let result = collapse(messages, 999);
        assert_eq!(result.len(), 5);
        assert_eq!(result[4].id, 10);
        assert_eq!(result[4].parts[1].text, "（重复 6 次）");
    }

    #[test]
    fn media_uses_stable_identifiers() {
        let image = |id: &str| Message {
            role: model::ROLE_USER.into(),
            sender_id: Some(1),
            parts: vec![Part::image(id)],
            raw: r#"{"message":[{"type":"image","data":{"file":"same.png"}}]}"#.into(),
            ..Default::default()
        };
        assert_eq!(
            collapse((0..5).map(|i| image(&i.to_string())).collect(), 999).len(),
            1
        );
        let face = |id| {
            let seg: Segment =
                serde_json::from_value(serde_json::json!({"type":"face","data":{"id":id}}))
                    .unwrap();
            key(
                1,
                &[Part {
                    part_type: model::PART_FACE.into(),
                    ..Default::default()
                }],
                &[seg],
            )
        };
        assert_ne!(face(1), face(2));
    }
}
