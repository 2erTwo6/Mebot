//! 群聊自动跟复读。

use super::*;
use crate::onebot::OneBotApi;
use std::collections::HashMap;

const GROUP_REPEAT_DELAY: Duration = Duration::from_secs(1);

#[derive(Default)]
struct RepeatState {
    last_text: String,
    last_sender_id: i64,
    echoed: bool,
}

/// 记录每群最近一条纯文本消息，连续同文不同人时只复读一次。
pub(super) struct RepeatTracker {
    groups: Mutex<HashMap<i64, RepeatState>>,
}

impl RepeatTracker {
    pub(super) fn new() -> Self {
        Self {
            groups: Mutex::new(HashMap::new()),
        }
    }

    fn observe(&self, group_id: i64, sender_id: i64, text: &str) -> Option<String> {
        let mut groups = self.groups.lock().unwrap();
        if group_id == 0 || sender_id == 0 || text.is_empty() {
            if group_id != 0 {
                groups.remove(&group_id);
            }
            return None;
        }
        let st = groups.entry(group_id).or_default();
        if st.last_text != text {
            st.last_text = text.to_string();
            st.last_sender_id = sender_id;
            st.echoed = false;
            return None;
        }
        let different_user = st.last_sender_id != sender_id;
        st.last_sender_id = sender_id;
        if different_user && !st.echoed {
            st.echoed = true;
            return Some(text.to_string());
        }
        None
    }
}

impl App {
    /// 检查当前群消息并在一秒后安排一次跟复读。
    pub(super) async fn observe_group_repeat(self: &Arc<Self>, p: &Parsed, session: &Session) {
        let text = match pure_text(p) {
            Some(t) => t,
            None => {
                self.repeat.observe(p.peer_id, p.sender_id, "");
                return;
            }
        };
        let Some(echo) = self.repeat.observe(p.peer_id, p.sender_id, &text) else {
            return;
        };
        let app = self.clone();
        let group_id = p.peer_id;
        let session = session.clone();
        tokio::spawn(async move {
            tokio::time::sleep(GROUP_REPEAT_DELAY).await;
            if app.reply.flood_permit(group_id).is_none() {
                return;
            }
            let message_id = match tokio::time::timeout(
                Duration::from_secs(10),
                app.onebot
                    .send_group(group_id, vec![Segment::text(echo.clone())]),
            )
            .await
            {
                Ok(Ok(id)) => id,
                Ok(Err(e)) => {
                    error!(group_id, error = %e, "send group repeat");
                    return;
                }
                Err(_) => {
                    error!(group_id, "send group repeat timed out");
                    return;
                }
            };
            app.persist_group_repeat(&session, &echo, message_id).await;
            app.reply.mark_bot_spoke(group_id);
        });
    }

    async fn persist_group_repeat(&self, session: &Session, text: &str, platform_message_id: i64) {
        let mid = (platform_message_id != 0).then_some(platform_message_id);
        if self.reply.amnesia_active(&session.id) {
            self.reply
                .append_amnesia_assistant(&session.id, text, mid, "");
            return;
        }
        let now = crate::util::now_ms();
        let mut msg = Message {
            session_id: session.id.clone(),
            role: model::ROLE_ASSISTANT.to_string(),
            sender_name: self.cfg.bot_name.clone(),
            parts: vec![Part::text(text)],
            platform_message_id: mid,
            event_time: now,
            created_at: now,
            ..Default::default()
        };
        if let Err(e) = self.store.insert_message_with_images(&mut msg, &[]) {
            error!(group_id = session.peer_id, error = %e, "store group repeat");
            return;
        }
        let _ = self.store.touch_session_bot_reply(&session.id, now);
    }
}

/// 仅当所有段都是文本时返回规范化文本。
fn pure_text(p: &Parsed) -> Option<String> {
    if p.forward_expanded || p.parts.is_empty() {
        return None;
    }
    let mut b = String::new();
    for part in &p.parts {
        if part.part_type != model::PART_TEXT {
            return None;
        }
        b.push_str(&part.text);
    }
    let text = b.trim().to_string();
    if text.is_empty() {
        None
    } else {
        Some(text)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn repeat_tracker_requires_two_different_users() {
        let tracker = RepeatTracker::new();
        assert_eq!(tracker.observe(1, 10, "hi"), None);
        assert_eq!(tracker.observe(1, 10, "hi"), None);
        assert_eq!(tracker.observe(1, 11, "hi"), Some("hi".to_string()));
        assert_eq!(tracker.observe(1, 12, "hi"), None);
        assert_eq!(tracker.observe(1, 12, "other"), None);
        assert_eq!(tracker.observe(1, 13, "other"), Some("other".to_string()));
        // 非文本消息（空文本）中断连续复读。
        assert_eq!(tracker.observe(1, 10, ""), None);
        assert_eq!(tracker.observe(1, 13, "other"), None);
        assert_eq!(tracker.observe(1, 14, "other"), Some("other".to_string()));
        // 群号或发送者为 0 的消息不会启动复读。
        assert_eq!(tracker.observe(0, 10, "x"), None);
        assert_eq!(tracker.observe(2, 0, "x"), None);
        assert_eq!(tracker.observe(2, 1, "x"), None);
        assert_eq!(tracker.observe(2, 2, "x"), Some("x".to_string()));
    }

    #[test]
    fn pure_text_only_for_text_segments() {
        let p = Parsed {
            parts: vec![Part::text(" hi "), Part::text("there")],
            text: "hi there".to_string(),
            ..Default::default()
        };
        assert_eq!(pure_text(&p), Some("hi there".to_string()));
        let mut p = p.clone();
        p.parts.push(Part::image("img"));
        assert_eq!(pure_text(&p), None);
        let p = Parsed::default();
        assert_eq!(pure_text(&p), None);
        let mut p = Parsed {
            parts: vec![Part::text("hi")],
            forward_expanded: true,
            ..Default::default()
        };
        assert_eq!(pure_text(&p), None);
        p.forward_expanded = false;
        p.parts[0].text = "   ".to_string();
        assert_eq!(pure_text(&p), None);
    }
}
