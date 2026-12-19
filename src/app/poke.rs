//! 戳一戳通知：记录为聊天上下文，戳到 bot 时触发回复。

use super::*;

const POKE_MEMBER_LOOKUP_TIMEOUT: Duration = Duration::from_secs(3);

#[derive(Clone, Debug, Default)]
struct PokeNotice {
    group_id: i64,
    self_id: i64,
    sender_id: i64,
    target_id: i64,
    sender_name: String,
    target_name: String,
    sender_role: String,
    action: String,
    suffix: String,
    event_at: i64,
}

impl PokeNotice {
    fn phrase(&self) -> String {
        let action = if self.action.trim().is_empty() {
            "戳了戳".to_string()
        } else {
            self.action.trim().to_string()
        };
        let target = if self.target_id != 0 && self.target_id != self.self_id {
            let name = self.target_name.trim();
            if name.is_empty() {
                format!("QQ:{}", self.target_id)
            } else {
                name.to_string()
            }
        } else {
            "你".to_string()
        };
        let mut suffix = self.suffix.trim().to_string();
        if suffix.starts_with("我的") {
            suffix = format!("的{}", &suffix["我的".len()..]);
        }
        format!("{}{}{}", action, target, suffix)
    }

    fn text(&self) -> String {
        format!("[戳一戳] {}", self.phrase())
    }
}

impl App {
    pub(super) async fn handle_poke(self: &Arc<Self>, ev: &Event) {
        if ev.post_type != "notice" || ev.notice_type != "notify" || ev.sub_type != "poke" {
            return;
        }
        let self_id = self.notice_self_id(ev);
        let target_id = ev.target_id.0;
        if self_id == 0 || target_id == 0 {
            debug!(self_id, target_id, "ignore incomplete poke notice");
            return;
        }
        if ev.group_id.0 != 0 {
            self.handle_group_poke(ev, self_id, target_id).await;
            return;
        }
        self.handle_private_poke(ev, self_id, target_id).await;
    }

    async fn handle_group_poke(self: &Arc<Self>, ev: &Event, self_id: i64, target_id: i64) {
        let group_id = ev.group_id.0;
        let sender_id = ev.user_id.0;
        if sender_id == 0 || sender_id == self_id {
            return;
        }
        if !self.cfg.group_allowed(group_id) {
            return;
        }
        let session = match self
            .store
            .ensure_session(model::CHAT_GROUP, group_id, &ev.group_name)
        {
            Ok(s) => s,
            Err(e) => {
                error!(group_id, error = %e, "ensure group session for poke");
                return;
            }
        };
        let mut notice = PokeNotice {
            group_id,
            self_id,
            sender_id,
            target_id,
            action: ev.action.clone(),
            suffix: ev.suffix.clone(),
            event_at: poke_event_time(ev),
            ..Default::default()
        };
        let lookups = async {
            let sender = self.lookup_group_member(group_id, sender_id).await;
            let mut target = (String::new(), String::new());
            if target_id != self_id && target_id != sender_id {
                target = self.lookup_group_member(group_id, target_id).await;
            }
            (sender, target)
        };
        if let Ok((sender, target)) =
            tokio::time::timeout(POKE_MEMBER_LOOKUP_TIMEOUT, lookups).await
        {
            notice.sender_name = sender.0;
            notice.sender_role = sender.1;
            notice.target_name = target.0;
        }
        let mut msg = Message {
            session_id: session.id.clone(),
            role: model::ROLE_USER.to_string(),
            sender_id: Some(sender_id),
            sender_name: notice.sender_name.clone(),
            sender_role: notice.sender_role.clone(),
            parts: vec![Part::text(notice.text())],
            event_time: notice.event_at,
            created_at: crate::util::now_ms(),
            raw: String::from_utf8_lossy(&ev.raw).to_string(),
            ..Default::default()
        };
        let mut stored = false;
        if self.reply.amnesia_active(&session.id) {
            stored = self.reply.append_amnesia_message(&session.id, msg.clone());
        }
        if !stored {
            match self.store.insert_message_with_images(&mut msg, &[]) {
                Ok((id, _)) => msg.id = id,
                Err(e) => {
                    error!(group_id, error = %e, "store group poke");
                    return;
                }
            }
        }
        info!(group_id, sender_id, target_id, action = %notice.action, suffix = %notice.suffix, "group poke notice");
        if target_id != self_id {
            return;
        }
        self.submit_poke_trigger(&notice, &session);
    }

    fn submit_poke_trigger(&self, notice: &PokeNotice, session: &Session) {
        let group_name = session.display_name.clone();
        let trigger = model::Trigger {
            session_id: session.id.clone(),
            reason: model::TRIGGER_POKE.to_string(),
            hint: notice.phrase(),
            sender_id: notice.sender_id,
            sender_name: notice.sender_name.clone(),
            group_name: group_name.clone(),
            self_id: notice.self_id,
            at_ms: notice.event_at,
            ..Default::default()
        };
        self.reply.submit(trigger, notice.group_id, &group_name);
    }

    async fn handle_private_poke(self: &Arc<Self>, ev: &Event, self_id: i64, target_id: i64) {
        let mut sender_id = ev.sender_id.0;
        if sender_id == 0 {
            sender_id = ev.user_id.0;
        }
        if sender_id == 0
            || sender_id == self_id
            || sender_id != self.cfg.owner_qq
            || target_id != self_id
        {
            return;
        }
        let session = match self
            .store
            .ensure_session(model::CHAT_PRIVATE, sender_id, "主人")
        {
            Ok(s) => s,
            Err(e) => {
                error!(user_id = sender_id, error = %e, "ensure private session for poke");
                return;
            }
        };
        let notice = PokeNotice {
            self_id,
            sender_id,
            target_id,
            sender_name: "主人".to_string(),
            action: ev.action.clone(),
            suffix: ev.suffix.clone(),
            event_at: poke_event_time(ev),
            ..Default::default()
        };
        let reserved = self.agent.try_begin_user(&session.id);
        let mut msg = Message {
            session_id: session.id.clone(),
            role: model::ROLE_USER.to_string(),
            sender_id: Some(sender_id),
            sender_name: notice.sender_name.clone(),
            parts: vec![Part::text(notice.text())],
            event_time: notice.event_at,
            created_at: crate::util::now_ms(),
            raw: String::from_utf8_lossy(&ev.raw).to_string(),
            ..Default::default()
        };
        match self.store.insert_message_with_images(&mut msg, &[]) {
            Ok((id, _)) => msg.id = id,
            Err(e) => {
                if reserved {
                    self.agent.release_user(&session.id);
                }
                error!(user_id = sender_id, error = %e, "store private poke");
                return;
            }
        }
        info!(user_id = sender_id, action = %notice.action, suffix = %notice.suffix, "private poke notice");
        if !reserved {
            return;
        }
        if !self.agent.submit_user(&session, &msg) {
            self.agent.release_user(&session.id);
        }
    }
}

fn poke_event_time(ev: &Event) -> i64 {
    if ev.time > 0 {
        ev.time * 1000
    } else {
        crate::util::now_ms()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn poke_phrase_and_text() {
        let bot = PokeNotice {
            self_id: 999,
            target_id: 999,
            action: "拍了拍".to_string(),
            suffix: "我的小肚子".to_string(),
            ..Default::default()
        };
        assert_eq!(bot.phrase(), "拍了拍你的小肚子");
        assert_eq!(bot.text(), "[戳一戳] 拍了拍你的小肚子");
        let member = PokeNotice {
            self_id: 999,
            target_id: 77,
            target_name: "李四".to_string(),
            action: "拍了拍".to_string(),
            suffix: "我的小肚子".to_string(),
            ..Default::default()
        };
        assert_eq!(member.phrase(), "拍了拍李四的小肚子");
        let fallback = PokeNotice {
            self_id: 999,
            target_id: 999,
            ..Default::default()
        };
        assert_eq!(fallback.phrase(), "戳了戳你");
        let fallback_member = PokeNotice {
            self_id: 999,
            target_id: 42,
            ..Default::default()
        };
        assert_eq!(fallback_member.phrase(), "戳了戳QQ:42");
    }
}
