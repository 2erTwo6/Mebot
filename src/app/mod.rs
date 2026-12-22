//! 应用组装与 OneBot 事件主循环、命令、Webhook 和发送助手。

mod files;
mod forward;
mod group_mute;
mod poke;
mod repeat;
mod webhook;

use crate::agent::{self, Manager};
use crate::config::Config;
use crate::media::Pipeline;
use crate::model::{self, ImageAsset, Message, Part, Session};
use crate::onebot::{self, Event, Int64, OneBotApi, Parsed, Segment};
use crate::reply;
use crate::schedule;
use crate::store::Store;
use crate::util::{parse_duration_ms, short_id};
use axum::extract::State;
use axum::Json;
use serde_json::{json, Value};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};
use tokio::sync::mpsc;
use tokio_util::sync::CancellationToken;
use tracing::{debug, error, info, warn};

pub struct App {
    pub(crate) cfg: Arc<Config>,
    pub(crate) store: Arc<Store>,
    pub(crate) onebot: Arc<onebot::Server>,
    pub(crate) media: Arc<Pipeline>,
    pub(crate) reply: Arc<reply::Engine>,
    pub(crate) agent: Arc<Manager>,
    events: Mutex<Option<mpsc::Receiver<Event>>>,
    repeat: repeat::RepeatTracker,
    started: Instant,
}

impl App {
    pub fn new(
        cfg: Arc<Config>,
        store: Arc<Store>,
        onebot: Arc<onebot::Server>,
        media: Arc<Pipeline>,
        reply: Arc<reply::Engine>,
        agent: Arc<Manager>,
        events: mpsc::Receiver<Event>,
    ) -> Arc<Self> {
        Arc::new(Self {
            cfg,
            store,
            onebot,
            media,
            reply,
            agent,
            events: Mutex::new(Some(events)),
            repeat: repeat::RepeatTracker::new(),
            started: Instant::now(),
        })
    }

    /// 顺序处理事件，直到事件通道关闭或 `token` 取消。
    pub async fn run(self: Arc<Self>, token: CancellationToken) {
        info!(owner = self.cfg.owner_qq, bot = %self.cfg.bot_name, "mebot started");
        let mut rx = match self.events.lock().unwrap().take() {
            Some(rx) => rx,
            None => return,
        };
        loop {
            tokio::select! {
                _ = token.cancelled() => return,
                ev = rx.recv() => {
                    let Some(ev) = ev else { return; };
                    self.handle_event(ev).await;
                }
            }
        }
    }

    async fn handle_event(self: &Arc<Self>, ev: Event) {
        match ev.post_type.as_str() {
            "meta_event" => {
                if ev.meta_event_type == "lifecycle" {
                    info!(sub_type = %ev.sub_type, self_id = ev.self_id.0, "onebot lifecycle");
                }
                return;
            }
            "message" => {}
            "message_sent" => return,
            "notice" => {
                self.handle_notice(ev).await;
                return;
            }
            "request" => return,
            _ => return,
        }
        let mut p = match onebot::parse(&ev) {
            Ok(p) => p,
            Err(e) => {
                debug!(error = %e, "skip unsupported message");
                return;
            }
        };
        self.expand_forwards(&mut p).await;
        match p.kind.as_str() {
            model::CHAT_GROUP => self.handle_group(p).await,
            model::CHAT_PRIVATE => self.handle_private(p).await,
            _ => {}
        }
    }

    async fn handle_notice(self: &Arc<Self>, ev: Event) {
        match ev.notice_type.as_str() {
            "group_recall" => self.handle_group_recall(&ev).await,
            "friend_recall" => self.handle_friend_recall(&ev).await,
            "group_ban" => self.handle_group_ban(&ev).await,
            "notify" if ev.sub_type == "poke" => self.handle_poke(&ev).await,
            "notify" => {}
            _ => {}
        }
    }

    async fn handle_group_recall(self: &Arc<Self>, ev: &Event) {
        let group_id = ev.group_id.0;
        let message_id = ev.message_id.0;
        if group_id == 0 || message_id == 0 || !self.cfg.group_allowed(group_id) {
            return;
        }
        let session_id = format!("qq:group:{}", group_id);
        let operator_id = ev.operator_id.0;
        let author_id = ev.user_id.0;
        match self
            .store
            .mark_message_recalled(&session_id, message_id, operator_id)
        {
            Ok(marked) => {
                if marked {
                    info!(
                        group_id,
                        message_id,
                        user_id = author_id,
                        operator_id,
                        "group message recalled"
                    );
                    if operator_id != 0 && operator_id != author_id {
                        self.resolve_recall_operator(session_id, message_id, group_id, operator_id);
                    }
                }
            }
            Err(e) => error!(group_id, message_id, error = %e, "mark recalled message"),
        }
    }

    async fn handle_friend_recall(self: &Arc<Self>, ev: &Event) {
        let user_id = ev.user_id.0;
        let message_id = ev.message_id.0;
        if user_id == 0 || message_id == 0 || user_id != self.cfg.owner_qq {
            return;
        }
        let session_id = format!("qq:private:{}", user_id);
        match self.store.mark_message_recalled(&session_id, message_id, 0) {
            Ok(true) => info!(user_id, message_id, "private message recalled"),
            Ok(false) => {}
            Err(e) => error!(user_id, message_id, error = %e, "mark recalled private message"),
        }
    }

    fn resolve_recall_operator(
        self: &Arc<Self>,
        session_id: String,
        message_id: i64,
        group_id: i64,
        operator_id: i64,
    ) {
        let app = self.clone();
        tokio::spawn(async move {
            let info = match tokio::time::timeout(
                Duration::from_secs(15),
                app.onebot.get_group_member_info(group_id, operator_id),
            )
            .await
            {
                Ok(Ok(info)) => info,
                Ok(Err(e)) => {
                    warn!(group_id, operator_id, error = %e, "resolve recall operator");
                    return;
                }
                Err(_) => {
                    warn!(group_id, operator_id, "resolve recall operator timed out");
                    return;
                }
            };
            let name = if !info.card.trim().is_empty() {
                info.card.trim().to_string()
            } else {
                info.nickname.trim().to_string()
            };
            if let Err(e) = app.store.set_message_recall_operator(
                &session_id,
                message_id,
                operator_id,
                &name,
                &model::normalize_group_role(&info.role),
            ) {
                warn!(group_id, operator_id, error = %e, "store recall operator");
            }
        });
    }

    async fn handle_group(self: &Arc<Self>, mut p: Parsed) {
        if !self.cfg.group_allowed(p.peer_id) {
            debug!(group_id = p.peer_id, group_name = %p.group_name, "group not allowed");
            return;
        }
        if p.event.self_id.0 == 0 {
            p.event.self_id = Int64(self.onebot.self_id_sync());
        }
        let self_id = p.event.self_id.0;
        if self_id != 0 && p.sender_id == self_id {
            debug!(group_id = p.peer_id, "ignore self group message");
            return;
        }
        let session = match self
            .store
            .ensure_session(model::CHAT_GROUP, p.peer_id, &p.group_name)
        {
            Ok(s) => s,
            Err(e) => {
                error!(error = %e, "ensure group session");
                return;
            }
        };
        if let Some((name, args)) = parse_command(&p.text) {
            if can_handle_group_command(&self.cfg, &p, &name) {
                self.reply.interrupt_flood_run(p.peer_id);
                self.handle_group_command(&p, &session, &name, &args).await;
                return;
            } else if is_quiet_command(&name) {
                self.reply.interrupt_flood_run(p.peer_id);
                debug!(group_id = p.peer_id, sender_id = p.sender_id, role = %p.sender_role, "ignore quiet command from unauthorized sender");
                return;
            }
        }
        self.observe_group_repeat(&p, &session).await;
        let wake = reply::strip_wake_prefix(&mut p, &self.cfg.groups.triggers.wake_prefixes);
        if self.reply.amnesia_active(&session.id)
            && self
                .reply
                .append_amnesia_message(&session.id, amnesia_user_message(&p, &session))
        {
            self.submit_group_trigger(&p, &session, wake).await;
            return;
        }
        let (_, inserted) = match self.ingest_message(&p, &session) {
            Ok(v) => v,
            Err(e) => {
                error!(error = %e, "ingest group message");
                return;
            }
        };
        if !inserted {
            return;
        }
        self.submit_group_trigger(&p, &session, wake).await;
    }

    async fn submit_group_trigger(&self, p: &Parsed, session: &Session, wake: bool) {
        if self.reply.observe_flood(p) {
            return;
        }
        let (mut reason, hint) =
            reply::group_trigger_reason(&self.store, &self.cfg, &session.id, p, wake);
        if reason.is_empty()
            && self.cfg.groups.triggers.reply_to_bot
            && self.reply.amnesia_active(&session.id)
            && self
                .reply
                .amnesia_has_assistant_message(&session.id, p.quote_id())
        {
            reason = model::TRIGGER_REPLY_TO_BOT.to_string();
        }
        if reason.is_empty() {
            let proactive = self.reply.proactive_reason(p.peer_id);
            if !proactive.is_empty() {
                debug!(group_id = p.peer_id, reason = %proactive, "proactive group trigger");
                reason = proactive;
            }
        }
        if reason.is_empty() {
            return;
        }
        let trigger = model::Trigger {
            session_id: session.id.clone(),
            reason,
            hint,
            trigger_message_id: p.message_id,
            sender_id: p.sender_id,
            sender_name: p.sender_name.clone(),
            group_name: p.group_name.clone(),
            self_id: p.event.self_id.0,
            at_ms: p.time_ms,
        };
        self.reply.submit(trigger, p.peer_id, &p.group_name);
    }

    async fn handle_private(self: &Arc<Self>, mut p: Parsed) {
        if p.peer_id != self.cfg.owner_qq || p.sender_id != self.cfg.owner_qq {
            debug!(
                peer = p.peer_id,
                sender = p.sender_id,
                "ignore non-owner private message"
            );
            return;
        }
        if p.event.sub_type == "group" {
            debug!("ignore private temp message");
            return;
        }
        let session =
            match self
                .store
                .ensure_session(model::CHAT_PRIVATE, p.peer_id, &p.sender_name)
            {
                Ok(s) => s,
                Err(e) => {
                    error!(error = %e, "ensure private session");
                    return;
                }
            };
        if let Some((name, args)) = parse_command(&p.text) {
            self.handle_private_command(&p, &session, &name, &args)
                .await;
            return;
        }
        if !self.agent.try_begin_user(&session.id) {
            self.send_private(session.peer_id, busy_reply()).await;
            return;
        }
        self.download_incoming_files(&mut p).await;
        let (msg, inserted) = match self.ingest_message(&p, &session) {
            Ok(v) => v,
            Err(e) => {
                self.agent.release_user(&session.id);
                error!(error = %e, "ingest private message");
                return;
            }
        };
        if !inserted {
            self.agent.release_user(&session.id);
            return;
        }
        if !has_reply_text(&p) {
            self.agent.release_user(&session.id);
            let ack = media_ack(&p.parts);
            if !ack.is_empty() {
                self.send_fixed_reply(&session, &ack).await;
            }
            return;
        }
        if !self.agent.submit_user(&session, &msg) {
            self.agent.release_user(&session.id);
            self.send_private(session.peer_id, busy_reply()).await;
        }
    }

    fn group_image_caption_enabled(&self) -> bool {
        self.cfg.image.caption.enabled
            && !self.cfg.llm.vlm.base_url.is_empty()
            && !self.cfg.llm.vlm.model.is_empty()
    }

    fn ingest_message(
        &self,
        p: &Parsed,
        session: &Session,
    ) -> std::result::Result<(Message, bool), String> {
        let mut assets: Vec<ImageAsset> = Vec::new();
        for r in &p.images {
            if r.part_index >= p.parts.len() {
                continue;
            }
            let part = &p.parts[r.part_index];
            if part.part_type != model::PART_IMAGE || part.image_id.is_empty() {
                continue;
            }
            assets.push(ImageAsset {
                id: part.image_id.clone(),
                source_url: r.url.clone(),
                is_sticker: r.is_sticker,
                ..Default::default()
            });
        }
        let mut msg = Message {
            session_id: session.id.clone(),
            role: model::ROLE_USER.to_string(),
            sender_id: Some(p.sender_id),
            sender_name: p.sender_name.clone(),
            sender_nickname: p.sender_nickname.clone(),
            sender_role: p.sender_role.clone(),
            parts: p.parts.clone(),
            platform_message_id: (p.message_id != 0).then_some(p.message_id),
            event_time: p.time_ms,
            created_at: crate::util::now_ms(),
            raw: String::from_utf8_lossy(&p.event.raw).to_string(),
            ..Default::default()
        };
        let (id, inserted) = self
            .store
            .insert_message_with_images(&mut msg, &assets)
            .map_err(|e| e.to_string())?;
        msg.id = id;
        if inserted {
            let enqueue = session.kind != model::CHAT_GROUP || self.group_image_caption_enabled();
            if enqueue {
                for asset in &assets {
                    self.media.enqueue_download(&asset.id);
                }
            }
        }
        Ok((msg, inserted))
    }

    // ------------------------------------------------------------------
    // Commands
    // ------------------------------------------------------------------

    async fn handle_group_command(
        self: &Arc<Self>,
        p: &Parsed,
        session: &Session,
        name: &str,
        args: &str,
    ) {
        match name {
            "help" => self.send_group(p.peer_id, GROUP_HELP).await,
            "sid" => {
                self.send_group(
                    p.peer_id,
                    &format!("群号：{}\n会话：{}", p.peer_id, session.id),
                )
                .await
            }
            "status" => self.send_group(p.peer_id, &self.status_text()).await,
            "clear" => {
                if self.reply.amnesia_active(&session.id) {
                    self.reply.clear_amnesia_messages(&session.id);
                    self.send_group(p.peer_id, "已清空临时失忆上下文。").await;
                    return;
                }
                let boundary = self.store.max_message_id(&session.id).unwrap_or(0);
                let app = self.clone();
                let group_id = p.peer_id;
                let session_id = session.id.clone();
                self.reply.submit_control(
                    &session.id,
                    group_id,
                    &p.group_name,
                    Box::new(move || -> reply::ControlFuture {
                        Box::pin(async move {
                            let n = app
                                .store
                                .clear_session_up_to(&session_id, boundary)
                                .map_err(|e| e.to_string())?;
                            app.send_group(
                                group_id,
                                &format!("已清空本群历史（删除 {} 条消息）。", n),
                            )
                            .await;
                            Ok(())
                        })
                    }),
                );
            }
            "lssy" => {
                if self.reply.toggle_amnesia(&session.id) {
                    self.send_group(
                        p.peer_id,
                        "已进入临时失忆状态。当前上下文全新，发送 /lssy 恢复原来的上下文。",
                    )
                    .await;
                } else {
                    self.send_group(p.peer_id, "已退出临时失忆状态，恢复之前的群聊上下文。")
                        .await;
                }
            }
            "bz" => match parse_mute_duration(args) {
                Ok(ms) => {
                    self.reply
                        .mute_group(p.peer_id, Duration::from_millis(ms as u64));
                    self.send_group(
                        p.peer_id,
                        &format!(
                            "好，接下来 {}内不主动说话；有人 @ 我仍会回复。",
                            format_mute_duration(ms)
                        ),
                    )
                    .await;
                }
                Err(_) => {
                    self.send_group(
                        p.peer_id,
                        "用法：/bz 30m（也可以写 1800 表示秒）；/debz 解除。",
                    )
                    .await;
                }
            },
            "debz" => {
                if self.reply.unmute_group(p.peer_id) {
                    self.send_group(p.peer_id, "已解除闭嘴状态，恢复主动回复。")
                        .await;
                } else {
                    self.send_group(p.peer_id, "当前没有处于闭嘴状态。").await;
                }
            }
            other => {
                self.send_group(p.peer_id, &format!("指令不存在：/{}", other))
                    .await;
            }
        }
    }

    async fn handle_private_command(
        self: &Arc<Self>,
        p: &Parsed,
        session: &Session,
        name: &str,
        _args: &str,
    ) {
        match name {
            "help" => self.send_private(session.peer_id, PRIVATE_HELP).await,
            "clear" => {
                let boundary = self.store.max_message_id(&session.id).unwrap_or(0);
                let app = self.clone();
                let session_id = session.id.clone();
                let peer_id = session.peer_id;
                self.agent.submit_control(
                    &session.id,
                    Box::new(move || -> agent::AgentControlFuture {
                        Box::pin(async move {
                            match app.store.clear_session_up_to(&session_id, boundary) {
                                Ok(n) => {
                                    app.send_private(
                                        peer_id,
                                        &format!("已清空私聊历史（删除 {} 条消息）。", n),
                                    )
                                    .await;
                                    Ok(())
                                }
                                Err(e) => {
                                    app.send_private(peer_id, &format!("清空失败：{}", e)).await;
                                    Err(e.to_string())
                                }
                            }
                        })
                    }),
                );
            }
            "tasks" => self.list_tasks(session).await,
            "schedules" => self.list_schedules(session).await,
            "status" => {
                self.send_private(session.peer_id, &self.status_text())
                    .await
            }
            other => {
                self.send_private(session.peer_id, &format!("指令不存在：/{}", other))
                    .await;
            }
        }
        let _ = p;
    }

    async fn list_tasks(&self, session: &Session) {
        let tasks = match self.store.list_tasks(&session.id, 20) {
            Ok(t) => t,
            Err(e) => {
                self.send_private(session.peer_id, &format!("读取任务失败：{}", e))
                    .await;
                return;
            }
        };
        if tasks.is_empty() {
            self.send_private(session.peer_id, "没有任务。").await;
            return;
        }
        let mut b = String::new();
        for t in tasks {
            b.push_str(&format!(
                "#{} [{}] {}\n",
                short_id(&t.id),
                agent::status_word(&t.status),
                t.title
            ));
        }
        self.send_private(session.peer_id, b.trim()).await;
    }

    async fn list_schedules(&self, session: &Session) {
        let schedules = match self.store.list_scheduled_tasks(&session.id, 50) {
            Ok(s) => s,
            Err(e) => {
                self.send_private(session.peer_id, &format!("读取定时任务失败：{}", e))
                    .await;
                return;
            }
        };
        if schedules.is_empty() {
            self.send_private(session.peer_id, "没有定时任务。").await;
            return;
        }
        let loc = self.cfg.location();
        let mut b = String::new();
        for s in &schedules {
            b.push_str(&format!(
                "#{} {} — {}\n",
                short_id(&s.id),
                schedule::describe_task(s, loc),
                s.title
            ));
        }
        self.send_private(session.peer_id, b.trim()).await;
    }

    fn status_text(&self) -> String {
        let seconds = self.started.elapsed().as_secs_f64().round() as u64;
        let up = go_duration(seconds);
        let conn = if self.onebot.connected() {
            "已连接"
        } else {
            "未连接"
        };
        format!(
            "Mebot 运行中 {}\nOneBot：{}\n模型：{}",
            up, conn, self.cfg.llm.group.model
        )
    }

    // ------------------------------------------------------------------
    // Sending helpers
    // ------------------------------------------------------------------

    pub(crate) async fn send_group(&self, group_id: i64, text: &str) {
        if onebot::should_forward_text(text) {
            match self
                .onebot
                .send_group_forward(group_id, &self.cfg.bot_name, vec![Segment::text(text)])
                .await
            {
                Ok(_) => self.reply.mark_bot_spoke(group_id),
                Err(e) => error!(group_id, error = %e, "send group forward"),
            }
            return;
        }
        match self
            .onebot
            .send_group(group_id, vec![Segment::text(text)])
            .await
        {
            Ok(_) => self.reply.mark_bot_spoke(group_id),
            Err(e) => error!(group_id, error = %e, "send group text"),
        }
    }

    pub(crate) async fn send_private(&self, user_id: i64, text: &str) {
        if onebot::should_forward_text(text) {
            if let Err(e) = self
                .onebot
                .send_private_forward(user_id, &self.cfg.bot_name, vec![Segment::text(text)], None)
                .await
            {
                error!(user_id, error = %e, "send private forward");
            }
            return;
        }
        if let Err(e) = self
            .onebot
            .send_private(user_id, vec![Segment::text(text)], None)
            .await
        {
            error!(user_id, error = %e, "send private text");
        }
    }

    /// 发送固定确认回复并入库，让下一轮模型能看到这句确认。
    async fn send_fixed_reply(&self, session: &Session, text: &str) {
        if onebot::should_forward_text(text) {
            if let Err(e) = self
                .onebot
                .send_private_forward(
                    session.peer_id,
                    &self.cfg.bot_name,
                    vec![Segment::text(text)],
                    None,
                )
                .await
            {
                error!(user_id = session.peer_id, error = %e, "send private ack forward");
                return;
            }
        } else if let Err(e) = self
            .onebot
            .send_private(session.peer_id, vec![Segment::text(text)], None)
            .await
        {
            error!(user_id = session.peer_id, error = %e, "send private ack");
            return;
        }
        let now = crate::util::now_ms();
        let mut msg = Message {
            session_id: session.id.clone(),
            role: model::ROLE_ASSISTANT.to_string(),
            sender_name: self.cfg.bot_name.clone(),
            parts: vec![Part::text(text)],
            event_time: now,
            created_at: now,
            ..Default::default()
        };
        if let Err(e) = self.store.insert_message_with_images(&mut msg, &[]) {
            error!(error = %e, "store private ack");
        }
    }

    pub fn health_json(&self) -> Value {
        json!({
            "ok": true,
            "uptime_seconds": self.started.elapsed().as_secs(),
            "onebot_connected": self.onebot.connected(),
            "self_id": self.onebot.self_id_sync(),
        })
    }

    pub async fn health_route(State(app): State<Arc<App>>) -> Json<Value> {
        Json(app.health_json())
    }

    pub async fn close(&self) {
        self.reply.close().await;
        self.agent.close().await;
        self.media.close().await;
    }

    fn notice_self_id(&self, ev: &Event) -> i64 {
        if ev.self_id.0 != 0 {
            ev.self_id.0
        } else {
            self.onebot.self_id_sync()
        }
    }
}

fn amnesia_user_message(p: &Parsed, session: &Session) -> Message {
    Message {
        session_id: session.id.clone(),
        role: model::ROLE_USER.to_string(),
        sender_id: Some(p.sender_id),
        sender_name: p.sender_name.clone(),
        sender_nickname: p.sender_nickname.clone(),
        sender_role: p.sender_role.clone(),
        parts: p.parts.clone(),
        platform_message_id: (p.message_id != 0).then_some(p.message_id),
        event_time: p.time_ms,
        created_at: crate::util::now_ms(),
        raw: String::from_utf8_lossy(&p.event.raw).into_owned(),
        ..Default::default()
    }
}

fn busy_reply() -> &'static str {
    "正在处理之前的任务，请等待，请在我处理完成后再次发送。"
}

fn parse_command(text: &str) -> Option<(String, String)> {
    let text = text.trim();
    if !text.starts_with('/') {
        return None;
    }
    let body = &text[1..];
    let mut name_part = body;
    let mut args = String::new();
    if let Some(i) = body.find([' ', '\t', '\n']) {
        args = body[i + 1..].trim().to_string();
        name_part = &body[..i];
    }
    if let Some(i) = name_part.find('@') {
        name_part = &name_part[..i];
    }
    let name = name_part.trim().to_lowercase();
    if name.is_empty() {
        return None;
    }
    Some((name, args))
}

fn can_handle_group_command(cfg: &Config, p: &Parsed, name: &str) -> bool {
    if p.sender_id == cfg.owner_qq {
        return true;
    }
    if is_quiet_command(name) {
        return is_group_moderator(&p.sender_role);
    }
    false
}

fn is_quiet_command(name: &str) -> bool {
    name == "bz" || name == "debz"
}

fn is_group_moderator(role: &str) -> bool {
    role == model::GROUP_ROLE_OWNER || role == model::GROUP_ROLE_ADMIN
}

/// 解析 /bz 的时长参数：空参数默认 30 分钟，支持纯秒数或带单位时长（如 1h30m）。
fn parse_mute_duration(raw: &str) -> std::result::Result<i64, String> {
    let raw = raw.trim().to_lowercase();
    if raw.is_empty() {
        return Ok(30 * 60 * 1000);
    }
    if let Ok(secs) = raw.parse::<i64>() {
        if secs <= 0 {
            return Err("duration must be positive".to_string());
        }
        return Ok(secs * 1000);
    }
    match parse_duration_ms(&raw) {
        Ok(d) if d > 0 => Ok(d),
        _ => Err("invalid duration".to_string()),
    }
}

fn format_mute_duration(ms: i64) -> String {
    // 四舍五入到秒。
    let rounded_ms = if ms >= 0 { (ms + 500) / 1000 * 1000 } else { 0 };
    if rounded_ms <= 0 {
        return "0秒".to_string();
    }
    let mut d = rounded_ms;
    let mut b = String::new();
    let days = d / 86_400_000;
    if days > 0 {
        b.push_str(&format!("{}天", days));
        d -= days * 86_400_000;
    }
    let hours = d / 3_600_000;
    if hours > 0 {
        b.push_str(&format!("{}小时", hours));
        d -= hours * 3_600_000;
    }
    let minutes = d / 60_000;
    if minutes > 0 {
        b.push_str(&format!("{}分钟", minutes));
        d -= minutes * 60_000;
    }
    let seconds = d / 1000;
    if seconds > 0 {
        b.push_str(&format!("{}秒", seconds));
    }
    if b.is_empty() {
        "0秒".to_string()
    } else {
        b
    }
}

fn has_reply_text(p: &Parsed) -> bool {
    if p.forward_expanded {
        return true;
    }
    p.parts
        .iter()
        .any(|part| part.part_type == model::PART_TEXT && !part.text.trim().is_empty())
}

fn media_ack(parts: &[Part]) -> String {
    let mut image = false;
    let mut file = false;
    for p in parts {
        if p.part_type == model::PART_IMAGE {
            image = true;
        } else if p.part_type == model::PART_FILE {
            file = true;
        }
    }
    let kind = match (image, file) {
        (true, true) => "图片/文件",
        (true, false) => "图片",
        (false, true) => "文件",
        _ => return String::new(),
    };
    format!("我已收到你发送过来的{}，请问需要我做什么？", kind)
}

fn go_duration(total_secs: u64) -> String {
    let hours = total_secs / 3600;
    let minutes = (total_secs % 3600) / 60;
    let secs = total_secs % 60;
    if hours > 0 {
        format!("{}h{}m{}s", hours, minutes, secs)
    } else if minutes > 0 {
        format!("{}m{}s", minutes, secs)
    } else {
        format!("{}s", secs)
    }
}

const GROUP_HELP: &str = "群聊命令（/bz、/debz 群主/管理员可用，其余仅主人）：
/clear   清空本群对话
/lssy    切换临时失忆状态
/bz 30m  关闭主动回复（到时自动恢复；有人 @ 仍会回复）
/debz    解除关闭主动回复
/sid     查看群号与会话 id
/status  查看运行状态
/help    显示本帮助";

const PRIVATE_HELP: &str = "私聊命令：
/clear            清空私聊历史
/tasks            查看任务
/schedules        查看定时任务
/status           查看运行状态
/help             帮助";

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn command_parsing() {
        assert_eq!(parse_command("/help"), Some(("help".into(), "".into())));
        assert_eq!(parse_command("/bz 30m"), Some(("bz".into(), "30m".into())));
        assert_eq!(
            parse_command("  /BZ   1h  "),
            Some(("bz".into(), "1h".into()))
        );
        assert_eq!(
            parse_command("/clear@bot arg"),
            Some(("clear".into(), "arg".into()))
        );
        assert_eq!(
            parse_command("/clear@bot"),
            Some(("clear".into(), "".into()))
        );
        assert_eq!(parse_command("hello"), None);
        assert_eq!(parse_command("/"), None);
        assert_eq!(parse_command("/   "), None);
    }

    #[test]
    fn mute_duration_parse_and_format() {
        assert_eq!(parse_mute_duration("").unwrap(), 30 * 60 * 1000);
        assert_eq!(parse_mute_duration("1800").unwrap(), 1_800_000);
        assert_eq!(parse_mute_duration("30m").unwrap(), 1_800_000);
        assert_eq!(parse_mute_duration("1h30m").unwrap(), 5_400_000);
        assert!(parse_mute_duration("0").is_err());
        assert!(parse_mute_duration("-1").is_err());
        assert!(parse_mute_duration("bad").is_err());
        assert_eq!(format_mute_duration(1_800_000), "30分钟");
        assert_eq!(format_mute_duration(3_600_000), "1小时");
        assert_eq!(
            format_mute_duration(86_400_000 + 3_600_000 + 60_000 + 1000),
            "1天1小时1分钟1秒"
        );
        assert_eq!(format_mute_duration(500), "1秒");
        assert_eq!(format_mute_duration(499), "0秒");
        assert_eq!(format_mute_duration(0), "0秒");
    }

    #[test]
    fn media_ack_and_helpers() {
        let parts = vec![Part::image("x")];
        assert_eq!(
            media_ack(&parts),
            "我已收到你发送过来的图片，请问需要我做什么？"
        );
        let parts = vec![Part {
            part_type: model::PART_FILE.to_string(),
            ..Default::default()
        }];
        assert_eq!(
            media_ack(&parts),
            "我已收到你发送过来的文件，请问需要我做什么？"
        );
        let parts = vec![
            Part::image("x"),
            Part {
                part_type: model::PART_FILE.to_string(),
                ..Default::default()
            },
        ];
        assert_eq!(
            media_ack(&parts),
            "我已收到你发送过来的图片/文件，请问需要我做什么？"
        );
        assert_eq!(
            media_ack(&[Part {
                part_type: model::PART_FACE.to_string(),
                text: "[表情包]".to_string(),
                ..Default::default()
            }]),
            ""
        );
        assert_eq!(go_duration(0), "0s");
        assert_eq!(go_duration(65), "1m5s");
        assert_eq!(go_duration(3600), "1h0m0s");
        assert_eq!(go_duration(3661), "1h1m1s");
        assert_eq!(go_duration(86400), "24h0m0s");
    }
}
