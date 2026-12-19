//! 群禁言/解禁通知写入历史与状态维护。

use super::*;
use crate::onebot::OneBotApi;

const PERMANENT_MUTE_SECONDS: i64 = (1i64 << 31) - 1;

#[derive(Clone, Debug, Default)]
struct MuteNotice {
    lift: bool,
    self_id: i64,
    target_id: i64,
    operator_id: i64,
    target_name: String,
    operator_name: String,
    operator_role: String,
    duration_ms: i64,
    permanent: bool,
    expires_at: i64,
    event_at: i64,
    had_ban: bool,
}

impl MuteNotice {
    fn text(&self) -> String {
        let mut b = String::new();
        if self.lift {
            b.push_str("[群解禁] ");
        } else {
            b.push_str("[群禁言] ");
        }
        b.push_str(&notice_operator_label(
            self.operator_id,
            &self.operator_name,
            &self.operator_role,
            self.self_id,
        ));
        b.push(' ');
        let target = notice_target_label(self.target_id, &self.target_name, self.self_id);
        if self.lift {
            let early = self.had_ban && self.expires_at > self.event_at;
            if early {
                b.push_str("提前解除了 ");
            } else {
                b.push_str("解除了 ");
            }
            b.push_str(&target);
            b.push_str(" 的禁言");
            if early {
                b.push_str(&format!(
                    "（原定 {} 解禁）",
                    crate::util::format_ms(self.expires_at)
                ));
            }
            return b;
        }
        b.push_str("禁言了 ");
        b.push_str(&target);
        if self.permanent {
            b.push_str("，时长 永久（不会自动解禁）");
            return b;
        }
        b.push_str(&format!(
            "，时长 {}，预计 {} 解禁（北京时间）",
            format_mute_duration(self.duration_ms),
            crate::util::format_ms(self.expires_at)
        ));
        b
    }
}

impl App {
    /// 记录一次 group_ban 通知。禁言是平台事实，只入库为上下文，不触发模型。
    pub(super) async fn handle_group_ban(self: &Arc<Self>, ev: &Event) {
        let group_id = ev.group_id.0;
        let target_id = ev.user_id.0;
        let operator_id = ev.operator_id.0;
        if group_id == 0 || target_id == 0 || !self.cfg.group_allowed(group_id) {
            return;
        }
        let session = match self
            .store
            .ensure_session(model::CHAT_GROUP, group_id, &ev.group_name)
        {
            Ok(s) => s,
            Err(e) => {
                error!(group_id, error = %e, "ensure group session for mute notice");
                return;
            }
        };
        let mut event_at = ev.time * 1000;
        if event_at <= 0 {
            event_at = crate::util::now_ms();
        }
        let mut notice = MuteNotice {
            lift: ev.sub_type == "lift_ban" || ev.duration.0 == 0,
            self_id: self.notice_self_id(ev),
            target_id,
            operator_id,
            event_at,
            ..Default::default()
        };
        if notice.lift {
            match self.store.take_group_mute(&session.id, target_id) {
                Ok((expires, known)) => {
                    notice.expires_at = expires;
                    notice.had_ban = known;
                }
                Err(e) => error!(group_id, target_id, error = %e, "take group mute"),
            }
        } else {
            notice.duration_ms = ev.duration.0.saturating_mul(1000);
            notice.permanent = ev.duration.0 >= PERMANENT_MUTE_SECONDS;
            if !notice.permanent {
                notice.expires_at = event_at + ev.duration.0.saturating_mul(1000);
            }
            if let Err(e) =
                self.store
                    .put_group_mute(&session.id, target_id, ev.duration.0, notice.expires_at)
            {
                error!(group_id, target_id, error = %e, "store group mute");
            }
        }
        let raw = String::from_utf8_lossy(&ev.raw).to_string();
        let message_id = self.store_mute_notice(&session, event_at, &notice.text(), &raw);
        self.enrich_mute_notice(message_id, group_id, notice.clone());
        info!(
            group_id,
            target_id,
            operator_id,
            lift = notice.lift,
            duration_seconds = ev.duration.0,
            "group mute notice"
        );
    }

    fn store_mute_notice(&self, session: &Session, event_at: i64, text: &str, raw: &str) -> i64 {
        let now = crate::util::now_ms();
        let mut msg = Message {
            session_id: session.id.clone(),
            role: model::ROLE_USER.to_string(),
            sender_name: "群管理".to_string(),
            parts: vec![Part::notice(text)],
            event_time: event_at,
            created_at: now,
            raw: raw.to_string(),
            ..Default::default()
        };
        match self.store.insert_message_with_images(&mut msg, &[]) {
            Ok((id, _)) => {
                if self.reply.amnesia_active(&session.id) {
                    self.reply.append_amnesia_message(&session.id, msg);
                }
                id
            }
            Err(e) => {
                error!(session = %session.id, error = %e, "store group mute notice");
                0
            }
        }
    }

    fn enrich_mute_notice(self: &Arc<Self>, message_id: i64, group_id: i64, notice: MuteNotice) {
        if message_id == 0 {
            return;
        }
        let app = self.clone();
        tokio::spawn(async move {
            let mut notice = notice;
            let target = app.lookup_group_member(group_id, notice.target_id).await;
            notice.target_name = target.0;
            if notice.operator_id != 0 && notice.operator_id != notice.target_id {
                let op = app.lookup_group_member(group_id, notice.operator_id).await;
                notice.operator_name = op.0;
                notice.operator_role = op.1;
            }
            if let Err(e) = app
                .store
                .set_message_parts(message_id, &[Part::notice(notice.text())])
            {
                warn!(group_id, message_id, error = %e, "store enriched group mute notice");
            }
        });
    }

    /// 通过 get_group_member_info 解析群成员显示名与规范化身份。
    pub(super) async fn lookup_group_member(
        &self,
        group_id: i64,
        user_id: i64,
    ) -> (String, String) {
        let info = match tokio::time::timeout(
            Duration::from_secs(15),
            self.onebot.get_group_member_info(group_id, user_id),
        )
        .await
        {
            Ok(Ok(i)) => i,
            Ok(Err(e)) => {
                warn!(group_id, user_id, error = %e, "resolve group member");
                return (String::new(), String::new());
            }
            Err(_) => {
                warn!(group_id, user_id, "resolve group member timed out");
                return (String::new(), String::new());
            }
        };
        let name = if !info.card.trim().is_empty() {
            info.card.trim().to_string()
        } else {
            info.nickname.trim().to_string()
        };
        (name, model::normalize_group_role(&info.role))
    }
}

fn notice_operator_label(id: i64, name: &str, role: &str, self_id: i64) -> String {
    if id == 0 {
        return "未知操作者".to_string();
    }
    if self_id != 0 && id == self_id {
        return format!("你(QQ:{})", id);
    }
    let name = name.trim();
    let role_label = notice_role_label(role);
    match (name.is_empty(), role_label.is_empty()) {
        (false, false) => format!("{} {}(QQ:{})", role_label, name, id),
        (false, true) => format!("{}(QQ:{})", name, id),
        (true, false) => format!("{}(QQ:{})", role_label, id),
        (true, true) => format!("QQ:{}", id),
    }
}

fn notice_target_label(id: i64, name: &str, self_id: i64) -> String {
    if self_id != 0 && id == self_id {
        return format!("你(QQ:{})", id);
    }
    let name = name.trim();
    if !name.is_empty() {
        format!("{}(QQ:{})", name, id)
    } else {
        format!("QQ:{}", id)
    }
}

fn notice_role_label(role: &str) -> String {
    match model::normalize_group_role(role).as_str() {
        model::GROUP_ROLE_OWNER => "群主".to_string(),
        model::GROUP_ROLE_ADMIN => "管理员".to_string(),
        _ => String::new(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn base_notice() -> MuteNotice {
        MuteNotice {
            lift: false,
            self_id: 999,
            target_id: 42,
            operator_id: 77,
            target_name: "小明".to_string(),
            operator_name: "甲".to_string(),
            operator_role: "admin".to_string(),
            duration_ms: 30 * 60 * 1000,
            expires_at: 1_700_000_000_000 + 30 * 60 * 1000,
            event_at: 1_700_000_000_000,
            ..Default::default()
        }
    }

    #[test]
    fn mute_notice_text_variants() {
        let text = base_notice().text();
        assert!(text.starts_with("[群禁言] 管理员 甲(QQ:77) 禁言了 小明(QQ:42)"));
        assert!(text.contains("，时长 30分钟，预计 "));
        assert!(text.ends_with(" 解禁（北京时间）"));
        assert!(!text.contains("[QQ:0|"));

        let mut n = base_notice();
        n.lift = true;
        n.had_ban = true;
        n.expires_at = 1_700_000_100_000;
        let text = n.text();
        assert_eq!(
            text,
            format!(
                "[群解禁] 管理员 甲(QQ:77) 提前解除了 小明(QQ:42) 的禁言（原定 {} 解禁）",
                crate::util::format_ms(1_700_000_100_000)
            )
        );

        let mut n = base_notice();
        n.lift = true;
        n.had_ban = false;
        n.operator_id = 0;
        n.operator_name.clear();
        n.operator_role.clear();
        let text = n.text();
        assert_eq!(text, "[群解禁] 未知操作者 解除了 小明(QQ:42) 的禁言");

        let mut n = base_notice();
        n.permanent = true;
        n.duration_ms = 0;
        n.target_id = 999;
        n.target_name.clear();
        n.operator_id = 0;
        n.operator_name.clear();
        n.operator_role.clear();
        let text = n.text();
        assert_eq!(
            text,
            "[群禁言] 未知操作者 禁言了 你(QQ:999)，时长 永久（不会自动解禁）"
        );
    }
}
