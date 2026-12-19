//! OneBot v11 反向 WebSocket 服务端、事件解析与 action RPC。

use crate::config::OneBotConfig;
use crate::model::{
    self, normalize_group_role, ImageRef, Part, CHAT_GROUP, CHAT_PRIVATE, PART_AT, PART_CARD,
    PART_FACE, PART_FILE, PART_FORWARD, PART_RECORD, PART_REPLY, PART_TEXT, PART_UNKNOWN,
    PART_VIDEO,
};
use crate::util::now_ms;
use anyhow::Result as AnyResult;
use async_trait::async_trait;
use axum::extract::ws::{Message as WsMessage, WebSocket, WebSocketUpgrade};
use axum::extract::{ConnectInfo, Query, State};
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use futures_util::{SinkExt, StreamExt};
use serde::de::{self, Visitor};
use serde::{Deserialize, Deserializer, Serialize};
use serde_json::{json, Map, Value};
use std::collections::HashMap;
use std::fmt;
use std::net::SocketAddr;
use std::sync::atomic::{AtomicBool, AtomicI64, Ordering};
use std::sync::Arc;
use std::time::Duration;
use subtle::ConstantTimeEq;
use tokio::sync::{mpsc, oneshot, Mutex};
use tokio_util::sync::CancellationToken;
use tracing::{debug, info, warn};
use uuid::Uuid;

/// 同时接受 JSON 数字与数字字符串的整数 ID。
#[derive(Clone, Copy, Debug, Default, Serialize, PartialEq, Eq)]
pub struct Int64(pub i64);

impl<'de> Deserialize<'de> for Int64 {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        struct V;
        impl<'de> Visitor<'de> for V {
            type Value = Int64;
            fn expecting(&self, f: &mut fmt::Formatter) -> fmt::Result {
                f.write_str("an integer or numeric string")
            }
            fn visit_i64<E: de::Error>(self, v: i64) -> Result<Self::Value, E> {
                Ok(Int64(v))
            }
            fn visit_u64<E: de::Error>(self, v: u64) -> Result<Self::Value, E> {
                Ok(Int64(v as i64))
            }
            fn visit_f64<E: de::Error>(self, v: f64) -> Result<Self::Value, E> {
                Ok(Int64(v as i64))
            }
            fn visit_str<E: de::Error>(self, v: &str) -> Result<Self::Value, E> {
                let t = v.trim();
                if t.is_empty() {
                    return Ok(Int64(0));
                }
                t.parse::<i64>()
                    .map(Int64)
                    .map_err(|e| E::custom(format!("parse numeric string {:?}: {}", t, e)))
            }
            fn visit_none<E: de::Error>(self) -> Result<Self::Value, E> {
                Ok(Int64(0))
            }
            fn visit_unit<E: de::Error>(self) -> Result<Self::Value, E> {
                Ok(Int64(0))
            }
        }
        deserializer.deserialize_any(V)
    }
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct Segment {
    #[serde(rename = "type")]
    pub seg_type: String,
    #[serde(
        default,
        skip_serializing_if = "Map::is_empty",
        deserialize_with = "null_to_default"
    )]
    pub data: Map<String, Value>,
}

fn null_to_default<'de, D, T>(deserializer: D) -> Result<T, D::Error>
where
    D: Deserializer<'de>,
    T: Deserialize<'de> + Default,
{
    Ok(Option::<T>::deserialize(deserializer)?.unwrap_or_default())
}

impl Segment {
    pub fn text(text: impl Into<String>) -> Self {
        let mut data = Map::new();
        data.insert("text".to_string(), Value::String(text.into()));
        Self {
            seg_type: "text".to_string(),
            data,
        }
    }

    pub fn at(qq: i64) -> Self {
        let mut data = Map::new();
        data.insert("qq".to_string(), Value::String(qq.to_string()));
        Self {
            seg_type: "at".to_string(),
            data,
        }
    }

    pub fn reply(message_id: i64) -> Self {
        let mut data = Map::new();
        data.insert("id".to_string(), Value::String(message_id.to_string()));
        Self {
            seg_type: "reply".to_string(),
            data,
        }
    }
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct Sender {
    #[serde(default)]
    pub user_id: Int64,
    #[serde(default)]
    pub nickname: String,
    #[serde(default)]
    pub card: String,
    #[serde(default)]
    pub role: String,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct GroupMemberInfo {
    #[serde(default)]
    pub user_id: Int64,
    #[serde(default)]
    pub nickname: String,
    #[serde(default)]
    pub card: String,
    #[serde(default)]
    pub role: String,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct Event {
    #[serde(default)]
    pub time: i64,
    #[serde(default)]
    pub self_id: Int64,
    #[serde(default)]
    pub post_type: String,
    #[serde(default)]
    pub message_type: String,
    #[serde(default)]
    pub notice_type: String,
    #[serde(default)]
    pub sub_type: String,
    #[serde(default)]
    pub group_id: Int64,
    #[serde(default)]
    pub group_name: String,
    #[serde(default)]
    pub user_id: Int64,
    #[serde(default)]
    pub sender_id: Int64,
    #[serde(default)]
    pub target_id: Int64,
    #[serde(default)]
    pub operator_id: Int64,
    #[serde(default)]
    pub message_id: Int64,
    #[serde(default)]
    pub message: Vec<Segment>,
    #[serde(default)]
    pub raw_message: String,
    #[serde(default)]
    pub sender: Sender,
    #[serde(default)]
    pub meta_event_type: String,
    #[serde(default)]
    pub status: Value,
    #[serde(default)]
    pub action: String,
    #[serde(default)]
    pub suffix: String,
    #[serde(default)]
    pub action_img_url: String,
    #[serde(default)]
    pub duration: Int64,
    #[serde(skip)]
    pub raw: Vec<u8>,
}

#[derive(Clone, Debug, Default, Deserialize)]
pub struct ActionResponse {
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub retcode: i64,
    #[serde(default)]
    pub data: Value,
    #[serde(default)]
    pub echo: String,
    #[serde(default)]
    pub message: String,
    #[serde(default)]
    pub wording: String,
}

pub fn data_string(m: &Map<String, Value>, key: &str) -> String {
    match m.get(key) {
        None | Some(Value::Null) => String::new(),
        Some(Value::String(s)) => s.clone(),
        Some(Value::Number(n)) => {
            if let Some(i) = n.as_i64() {
                i.to_string()
            } else {
                n.to_string()
            }
        }
        Some(Value::Bool(b)) => b.to_string(),
        Some(other) => other.to_string(),
    }
}

pub fn data_int64(m: &Map<String, Value>, key: &str) -> i64 {
    let s = data_string(m, key);
    let s = s.trim();
    if s.is_empty() || s == "all" {
        return 0;
    }
    s.parse::<i64>().unwrap_or(0)
}

pub fn value_to_i64(v: &Value) -> AnyResult<i64, String> {
    match v {
        Value::Null => Ok(0),
        Value::Number(n) => n
            .as_i64()
            .or_else(|| n.as_f64().map(|f| f as i64))
            .ok_or_else(|| "invalid number".to_string()),
        Value::String(s) => {
            let t = s.trim();
            if t.is_empty() {
                Ok(0)
            } else {
                t.parse::<i64>()
                    .map_err(|e| format!("parse number {:?}: {}", t, e))
            }
        }
        other => Err(format!("unsupported id value {}", other)),
    }
}

#[derive(Clone, Debug, Default)]
pub struct ForwardRef {
    pub part_index: usize,
    pub id: String,
}

#[derive(Clone, Debug, Default)]
pub struct FileRef {
    pub part_index: usize,
    pub name: String,
    pub url: String,
    pub size: i64,
}

#[derive(Clone, Debug, Default)]
pub struct Parsed {
    pub event: Event,
    pub kind: String,
    pub peer_id: i64,
    pub sender_id: i64,
    pub sender_name: String,
    pub sender_nickname: String,
    pub sender_role: String,
    pub group_name: String,
    pub message_id: i64,
    pub time_ms: i64,
    pub parts: Vec<Part>,
    pub images: Vec<ImageRef>,
    pub files: Vec<FileRef>,
    pub forwards: Vec<ForwardRef>,
    pub text: String,
    pub is_self_echo: bool,
    pub forward_expanded: bool,
}

impl Parsed {
    pub fn has_at_self(&self) -> bool {
        let self_id = self.event.self_id.0;
        self.parts
            .iter()
            .any(|p| p.part_type == PART_AT && p.qq == self_id && self_id != 0)
    }

    pub fn quote_id(&self) -> i64 {
        self.parts
            .iter()
            .find(|p| p.part_type == PART_REPLY && p.message_id != 0)
            .map(|p| p.message_id)
            .unwrap_or(0)
    }
}

/// 把消息事件规范化成可入库的结构。
pub fn parse(ev: &Event) -> Result<Parsed, String> {
    if ev.post_type != "message" && ev.post_type != "message_sent" {
        return Err(format!("unsupported post_type {:?}", ev.post_type));
    }
    let mut p = Parsed {
        event: ev.clone(),
        message_id: ev.message_id.0,
        time_ms: ev.time * 1000,
        is_self_echo: ev.post_type == "message_sent",
        ..Default::default()
    };
    if p.time_ms == 0 {
        p.time_ms = now_ms();
    }
    match ev.message_type.as_str() {
        "group" => {
            p.kind = CHAT_GROUP.to_string();
            p.peer_id = ev.group_id.0;
            p.sender_id = ev.user_id.0;
            p.group_name = ev.group_name.clone();
            p.sender_role = normalize_group_role(&ev.sender.role);
            p.sender_nickname = ev.sender.nickname.trim().to_string();
            p.sender_name = ev.sender.card.trim().to_string();
            if p.sender_name.is_empty() {
                p.sender_name = p.sender_nickname.clone();
            }
            if p.sender_id == 0 {
                p.sender_id = ev.sender.user_id.0;
            }
        }
        "private" => {
            p.kind = CHAT_PRIVATE.to_string();
            p.peer_id = ev.user_id.0;
            p.sender_id = ev.user_id.0;
            p.sender_nickname = ev.sender.nickname.trim().to_string();
            p.sender_name = p.sender_nickname.clone();
            if p.sender_name.is_empty() {
                p.sender_name = ev.sender.card.trim().to_string();
            }
            if p.peer_id == 0 {
                p.peer_id = ev.sender.user_id.0;
            }
        }
        other => return Err(format!("unsupported message_type {:?}", other)),
    }
    if p.peer_id == 0 {
        return Err("message has no peer id".to_string());
    }
    for seg in &ev.message {
        match seg.seg_type.as_str() {
            "text" => {
                let text = data_string(&seg.data, "text");
                if !text.is_empty() {
                    p.parts.push(Part::text(text));
                }
            }
            "image" => {
                let sticker = data_int64(&seg.data, "sub_type") == 1
                    || data_string(&seg.data, "summary").contains("动画表情")
                    || !data_string(&seg.data, "emoji_id").trim().is_empty();
                if sticker && p.kind != CHAT_GROUP {
                    p.parts.push(Part {
                        part_type: PART_FACE.to_string(),
                        text: "[表情包]".to_string(),
                        ..Default::default()
                    });
                    continue;
                }
                let id = Uuid::new_v4().to_string();
                let idx = p.parts.len();
                p.parts.push(Part::image(id.clone()));
                p.images.push(ImageRef {
                    part_index: idx,
                    url: data_string(&seg.data, "url").trim().to_string(),
                    file: data_string(&seg.data, "file").trim().to_string(),
                    summary: data_string(&seg.data, "summary").trim().to_string(),
                    is_sticker: sticker,
                });
            }
            "at" => {
                let mut qq = data_int64(&seg.data, "qq");
                let mut name = data_string(&seg.data, "name").trim().to_string();
                let raw_qq = data_string(&seg.data, "qq").to_lowercase();
                let raw_qq = raw_qq.trim();
                if qq == 0 && (raw_qq == "all" || raw_qq == "0") {
                    name = "全体成员".to_string();
                } else if raw_qq == "all" {
                    qq = 0;
                }
                p.parts.push(Part::at(qq, name));
            }
            "reply" => {
                let id = data_int64(&seg.data, "id");
                if id != 0 {
                    p.parts.push(Part::reply(id));
                }
            }
            "face" | "mface" | "marketface" => {
                p.parts.push(Part {
                    part_type: PART_FACE.to_string(),
                    text: "[表情]".to_string(),
                    ..Default::default()
                });
            }
            "record" => p.parts.push(Part {
                part_type: PART_RECORD.to_string(),
                text: "[语音]".to_string(),
                ..Default::default()
            }),
            "video" => p.parts.push(Part {
                part_type: PART_VIDEO.to_string(),
                text: "[视频]".to_string(),
                ..Default::default()
            }),
            "file" => {
                let mut name = data_string(&seg.data, "name").trim().to_string();
                if name.is_empty() {
                    name = data_string(&seg.data, "file").trim().to_string();
                }
                if name.is_empty() {
                    name = "file".to_string();
                }
                let mut size = data_int64(&seg.data, "file_size");
                if size == 0 {
                    size = data_int64(&seg.data, "size");
                }
                let idx = p.parts.len();
                p.parts.push(Part {
                    part_type: PART_FILE.to_string(),
                    text: format!("[文件: {}]", name),
                    file_name: name.clone(),
                    file_size: size,
                    ..Default::default()
                });
                p.files.push(FileRef {
                    part_index: idx,
                    name,
                    url: data_string(&seg.data, "url").trim().to_string(),
                    size,
                });
            }
            "forward" => {
                let mut id = data_string(&seg.data, "id").trim().to_string();
                if id.is_empty() {
                    id = data_string(&seg.data, "res_id").trim().to_string();
                }
                if id.is_empty() {
                    id = data_string(&seg.data, "forward_id").trim().to_string();
                }
                let idx = p.parts.len();
                p.parts.push(Part {
                    part_type: PART_FORWARD.to_string(),
                    text: "[合并转发]".to_string(),
                    ..Default::default()
                });
                if !id.is_empty() {
                    p.forwards.push(ForwardRef {
                        part_index: idx,
                        id,
                    });
                }
            }
            "json" => p.parts.push(Part {
                part_type: PART_CARD.to_string(),
                text: card_summary(&seg.data),
                ..Default::default()
            }),
            "xml" => p.parts.push(Part {
                part_type: PART_CARD.to_string(),
                text: "[卡片消息]".to_string(),
                ..Default::default()
            }),
            "markdown" => {
                let text = data_string(&seg.data, "content").trim().to_string();
                if !text.is_empty() {
                    p.parts.push(Part::text(text));
                }
            }
            other => p.parts.push(Part {
                part_type: PART_UNKNOWN.to_string(),
                text: format!("[消息类型: {}]", other),
                ..Default::default()
            }),
        }
    }
    let text: String = p
        .parts
        .iter()
        .filter(|part| part.part_type == PART_TEXT)
        .map(|part| part.text.as_str())
        .collect();
    p.text = text.trim().to_string();
    Ok(p)
}

fn card_summary(data: &Map<String, Value>) -> String {
    let raw = data_string(data, "data");
    if raw.is_empty() {
        return "[卡片消息]".to_string();
    }
    let Ok(root) = serde_json::from_str::<Value>(&raw) else {
        return "[卡片消息]".to_string();
    };
    let title = find_card_string(&root, "title", 0);
    let desc = find_card_string(&root, "desc", 0);
    match (title.is_empty(), desc.is_empty()) {
        (false, false) => format!("[卡片: {} - {}]", title, desc),
        (false, true) => format!("[卡片: {}]", title),
        _ => "[卡片消息]".to_string(),
    }
}

fn find_card_string(v: &Value, key: &str, depth: usize) -> String {
    if depth > 4 {
        return String::new();
    }
    match v {
        Value::Object(m) => {
            if let Some(Value::String(s)) = m.get(key) {
                return s.trim().to_string();
            }
            for child in m.values() {
                let s = find_card_string(child, key, depth + 1);
                if !s.is_empty() {
                    return s;
                }
            }
            String::new()
        }
        Value::Array(items) => {
            for child in items {
                let s = find_card_string(child, key, depth + 1);
                if !s.is_empty() {
                    return s;
                }
            }
            String::new()
        }
        _ => String::new(),
    }
}

// ---------------------------------------------------------------------------
// Reverse WebSocket server
// ---------------------------------------------------------------------------

struct Connection {
    tx: mpsc::UnboundedSender<WsMessage>,
    self_id: AtomicI64,
    cancel: CancellationToken,
}

struct ServerState {
    conn: Option<Arc<Connection>>,
    closed: bool,
}

/// OneBot 反向 WebSocket 服务端。
pub struct Server {
    cfg: OneBotConfig,
    events_tx: mpsc::Sender<Event>,
    state: Mutex<ServerState>,
    pending: Mutex<HashMap<String, oneshot::Sender<ActionResponse>>>,
    closed: AtomicBool,
    connected_flag: AtomicBool,
    self_id_current: AtomicI64,
}

impl Server {
    /// 创建服务端并返回事件接收端。
    pub fn new(cfg: OneBotConfig) -> (Arc<Self>, mpsc::Receiver<Event>) {
        let (tx, rx) = mpsc::channel::<Event>(256);
        let srv = Arc::new(Self {
            cfg,
            events_tx: tx,
            state: Mutex::new(ServerState {
                conn: None,
                closed: false,
            }),
            pending: Mutex::new(HashMap::new()),
            closed: AtomicBool::new(false),
            connected_flag: AtomicBool::new(false),
            self_id_current: AtomicI64::new(0),
        });
        (srv, rx)
    }

    fn authorized(
        &self,
        headers: &HeaderMap,
        query: &HashMap<String, String>,
        addr: &SocketAddr,
    ) -> bool {
        let token = &self.cfg.access_token;
        if token.is_empty() {
            return addr.ip().is_loopback();
        }
        if let Some(auth) = headers.get("authorization").and_then(|v| v.to_str().ok()) {
            if auth
                .as_bytes()
                .ct_eq(format!("Bearer {}", token).as_bytes())
                .into()
            {
                return true;
            }
        }
        if let Some(got) = query.get("access_token") {
            if got.as_bytes().ct_eq(token.as_bytes()).into() {
                return true;
            }
        }
        false
    }

    /// Axum WebSocket 路由处理器。
    pub async fn ws_route(
        State(server): State<Arc<Server>>,
        ConnectInfo(addr): ConnectInfo<SocketAddr>,
        Query(query): Query<HashMap<String, String>>,
        headers: HeaderMap,
        ws: WebSocketUpgrade,
    ) -> Response {
        if !server.authorized(&headers, &query, &addr) {
            return (StatusCode::UNAUTHORIZED, "unauthorized\n").into_response();
        }
        if server.closed.load(Ordering::SeqCst) {
            return (StatusCode::SERVICE_UNAVAILABLE, "server closing\n").into_response();
        }
        let self_id = headers
            .get("x-self-id")
            .and_then(|v| v.to_str().ok())
            .and_then(|s| s.trim().parse::<i64>().ok())
            .unwrap_or(0);
        let max_msg = server.cfg.read_limit.max(1) as usize;
        ws.max_message_size(max_msg)
            .max_frame_size(max_msg)
            .on_upgrade(move |socket| handle_socket(server, socket, self_id))
    }

    async fn attach(&self, conn: Arc<Connection>, addr: String) {
        let mut state = self.state.lock().await;
        if state.closed {
            conn.cancel.cancel();
            return;
        }
        let old = state.conn.replace(conn.clone());
        // 在持有状态锁时清空 pending，避免替换瞬间新请求被误失败。
        let drained: Vec<(String, oneshot::Sender<ActionResponse>)> = if old.is_some() {
            self.pending.lock().await.drain().collect()
        } else {
            Vec::new()
        };
        self.connected_flag.store(true, Ordering::SeqCst);
        self.self_id_current
            .store(conn.self_id.load(Ordering::SeqCst), Ordering::SeqCst);
        drop(state);
        if let Some(old) = old {
            old.cancel.cancel();
        }
        for (echo, tx) in drained {
            let _ = tx.send(ActionResponse {
                status: "failed".to_string(),
                retcode: -1,
                message: "connection replaced".to_string(),
                echo,
                ..Default::default()
            });
        }
        info!(self_id = conn.self_id.load(Ordering::SeqCst), remote = %addr, "onebot connected");
    }

    async fn detach(&self, conn: &Arc<Connection>) {
        let active = {
            let mut state = self.state.lock().await;
            if state
                .conn
                .as_ref()
                .map(|c| Arc::ptr_eq(c, conn))
                .unwrap_or(false)
            {
                state.conn = None;
                true
            } else {
                false
            }
        };
        if active {
            self.connected_flag.store(false, Ordering::SeqCst);
            self.self_id_current.store(0, Ordering::SeqCst);
            self.fail_pending("connection closed").await;
        }
        info!(
            self_id = conn.self_id.load(Ordering::SeqCst),
            active, "onebot disconnected"
        );
    }

    async fn fail_pending(&self, reason: &str) {
        let mut pending = self.pending.lock().await;
        let drained: Vec<(String, oneshot::Sender<ActionResponse>)> = pending.drain().collect();
        drop(pending);
        for (echo, tx) in drained {
            let _ = tx.send(ActionResponse {
                status: "failed".to_string(),
                retcode: -1,
                message: reason.to_string(),
                echo,
                ..Default::default()
            });
        }
    }

    async fn handle_response(&self, echo: &str, data: &Value) {
        let resp: ActionResponse = match serde_json::from_value(data.clone()) {
            Ok(r) => r,
            Err(e) => {
                warn!(error = %e, "malformed action response");
                return;
            }
        };
        let tx = self.pending.lock().await.remove(echo);
        if let Some(tx) = tx {
            let _ = tx.send(resp);
        }
    }

    async fn call(&self, action: &str, params: Value, timeout: Duration) -> Result<Value, String> {
        if self.closed.load(Ordering::SeqCst) {
            return Err("onebot is not connected".to_string());
        }
        let echo = Uuid::new_v4().to_string();
        let (tx, rx) = oneshot::channel();
        let conn = {
            let state = self.state.lock().await;
            if state.closed || state.conn.is_none() {
                return Err("onebot is not connected".to_string());
            }
            self.pending.lock().await.insert(echo.clone(), tx);
            state.conn.clone().unwrap()
        };
        let payload = json!({"action": action, "params": params, "echo": echo});
        let body = serde_json::to_string(&payload).map_err(|e| e.to_string())?;
        if conn.tx.send(WsMessage::Text(body.into())).is_err() {
            self.pending.lock().await.remove(&echo);
            return Err("write onebot action: connection closed".to_string());
        }
        match tokio::time::timeout(timeout, rx).await {
            Ok(Ok(resp)) => {
                if resp.retcode != 0 || resp.status == "failed" {
                    let mut msg = resp.message;
                    if msg.is_empty() {
                        msg = resp.wording;
                    }
                    if msg.is_empty() {
                        msg = "unknown action error".to_string();
                    }
                    return Err(format!(
                        "onebot {} failed (retcode={}): {}",
                        action, resp.retcode, msg
                    ));
                }
                Ok(resp.data)
            }
            Ok(Err(_)) => Err("onebot is not connected".to_string()),
            Err(_) => {
                self.pending.lock().await.remove(&echo);
                Err(format!("onebot {} timed out", action))
            }
        }
    }

    pub fn connected(&self) -> bool {
        self.connected_flag.load(Ordering::SeqCst) && !self.closed.load(Ordering::SeqCst)
    }

    /// 是否有协议端已连接（同步原子读取）。
    pub async fn is_connected(&self) -> bool {
        let state = self.state.lock().await;
        state.conn.is_some() && !state.closed
    }

    pub fn self_id_sync(&self) -> i64 {
        self.self_id_current.load(Ordering::SeqCst)
    }

    pub async fn self_id(&self) -> i64 {
        self.self_id_current.load(Ordering::SeqCst)
    }

    pub async fn close(&self) {
        self.closed.store(true, Ordering::SeqCst);
        let conn = {
            let mut state = self.state.lock().await;
            state.closed = true;
            state.conn.take()
        };
        if let Some(c) = conn {
            c.cancel.cancel();
        }
        self.connected_flag.store(false, Ordering::SeqCst);
        self.self_id_current.store(0, Ordering::SeqCst);
        self.fail_pending("server closing").await;
    }
}

async fn handle_socket(server: Arc<Server>, socket: WebSocket, self_id: i64) {
    let (mut sink, mut stream) = socket.split();
    let (tx, mut rx) = mpsc::unbounded_channel::<WsMessage>();
    let cancel = CancellationToken::new();
    let conn = Arc::new(Connection {
        tx,
        self_id: AtomicI64::new(self_id),
        cancel: cancel.clone(),
    });
    let remote = "unknown".to_string();
    server.attach(conn.clone(), remote).await;
    let writer_cancel = cancel.clone();
    let writer = tokio::spawn(async move {
        loop {
            tokio::select! {
                _ = writer_cancel.cancelled() => break,
                msg = rx.recv() => {
                    let Some(msg) = msg else { break; };
                    if sink.send(msg).await.is_err() {
                        break;
                    }
                }
            }
        }
        let _ = sink.close().await;
    });
    loop {
        let next = tokio::select! {
            _ = cancel.cancelled() => break,
            next = tokio::time::timeout(Duration::from_secs(120), stream.next()) => next,
        };
        let msg = match next {
            Err(_) => {
                debug!("onebot read timed out");
                break;
            }
            Ok(None) => break,
            Ok(Some(Err(e))) => {
                debug!(error = %e, "onebot read ended");
                break;
            }
            Ok(Some(Ok(m))) => m,
        };
        match msg {
            WsMessage::Text(text) => {
                let data: Value = match serde_json::from_slice(text.as_bytes()) {
                    Ok(v) => v,
                    Err(e) => {
                        warn!(error = %e, "drop malformed onebot frame");
                        continue;
                    }
                };
                let echo = data
                    .get("echo")
                    .and_then(|v| v.as_str())
                    .unwrap_or("")
                    .to_string();
                let post_type = data
                    .get("post_type")
                    .and_then(|v| v.as_str())
                    .unwrap_or("")
                    .to_string();
                if !echo.is_empty() && post_type.is_empty() {
                    server.handle_response(&echo, &data).await;
                    continue;
                }
                let mut ev: Event = match serde_json::from_value(data) {
                    Ok(ev) => ev,
                    Err(e) => {
                        warn!(error = %e, "drop malformed onebot event");
                        continue;
                    }
                };
                ev.raw = text.as_bytes().to_vec();
                if ev.self_id.0 == 0 {
                    ev.self_id = Int64(conn.self_id.load(Ordering::SeqCst));
                }
                if ev.self_id.0 != 0 {
                    conn.self_id.store(ev.self_id.0, Ordering::SeqCst);
                    server.self_id_current.store(ev.self_id.0, Ordering::SeqCst);
                }
                if let Err(e) = server.events_tx.try_send(ev) {
                    match e {
                        mpsc::error::TrySendError::Full(ev) => {
                            warn!(post_type = %ev.post_type, message_id = ev.message_id.0, "onebot event queue full; dropping event")
                        }
                        mpsc::error::TrySendError::Closed(_) => break,
                    }
                }
            }
            WsMessage::Ping(data) => {
                let _ = conn.tx.send(WsMessage::Pong(data));
            }
            WsMessage::Close(_) => break,
            _ => {}
        }
    }
    cancel.cancel();
    let _ = writer.await;
    server.detach(&conn).await;
}

/// 发送消息用的 OneBot 能力抽象，便于测试时替换。
#[async_trait]
pub trait OneBotApi: Send + Sync {
    async fn send_group(&self, group_id: i64, message: Vec<Segment>) -> Result<i64, String>;
    async fn send_group_forward(
        &self,
        group_id: i64,
        sender_name: &str,
        content: Vec<Segment>,
    ) -> Result<i64, String>;
    async fn send_private(
        &self,
        user_id: i64,
        message: Vec<Segment>,
        timeout: Option<Duration>,
    ) -> Result<i64, String>;
    async fn send_private_forward(
        &self,
        user_id: i64,
        sender_name: &str,
        content: Vec<Segment>,
        timeout: Option<Duration>,
    ) -> Result<i64, String>;
    async fn upload_private_file(
        &self,
        user_id: i64,
        path: &str,
        name: &str,
        timeout: Option<Duration>,
    ) -> Result<(), String>;
    async fn get_message(&self, message_id: i64) -> Result<Value, String>;
    async fn get_group_member_info(
        &self,
        group_id: i64,
        user_id: i64,
    ) -> Result<GroupMemberInfo, String>;
    async fn get_forward_messages(&self, id: &str) -> Result<Vec<ForwardMessage>, String>;
}

fn parse_message_id(data: &Value) -> Result<i64, String> {
    match data.get("message_id") {
        Some(v) => value_to_i64(v),
        None => Ok(0),
    }
}

#[async_trait]
impl OneBotApi for Server {
    async fn send_group(&self, group_id: i64, message: Vec<Segment>) -> Result<i64, String> {
        let data = self
            .call(
                "send_group_msg",
                json!({"group_id": group_id, "message": message, "auto_escape": false}),
                Duration::from_secs(30),
            )
            .await?;
        parse_message_id(&data)
    }

    async fn send_group_forward(
        &self,
        group_id: i64,
        sender_name: &str,
        content: Vec<Segment>,
    ) -> Result<i64, String> {
        let node = forward_node(sender_name, self.self_id().await, content);
        let data = self
            .call(
                "send_group_forward_msg",
                json!({"group_id": group_id, "messages": [node]}),
                Duration::from_secs(30),
            )
            .await?;
        parse_message_id(&data)
    }

    async fn send_private(
        &self,
        user_id: i64,
        message: Vec<Segment>,
        timeout: Option<Duration>,
    ) -> Result<i64, String> {
        let data = self
            .call(
                "send_private_msg",
                json!({"user_id": user_id, "message": message, "auto_escape": false}),
                timeout.unwrap_or(Duration::from_secs(30)),
            )
            .await?;
        parse_message_id(&data)
    }

    async fn send_private_forward(
        &self,
        user_id: i64,
        sender_name: &str,
        content: Vec<Segment>,
        timeout: Option<Duration>,
    ) -> Result<i64, String> {
        let node = forward_node(sender_name, self.self_id().await, content);
        let data = self
            .call(
                "send_private_forward_msg",
                json!({"user_id": user_id, "messages": [node]}),
                timeout.unwrap_or(Duration::from_secs(30)),
            )
            .await?;
        parse_message_id(&data)
    }

    async fn upload_private_file(
        &self,
        user_id: i64,
        path: &str,
        name: &str,
        timeout: Option<Duration>,
    ) -> Result<(), String> {
        self.call(
            "upload_private_file",
            json!({"user_id": user_id, "file": format!("file://{}", path), "name": name, "upload_file": true}),
            timeout.unwrap_or(Duration::from_secs(120)),
        )
        .await?;
        Ok(())
    }

    async fn get_message(&self, message_id: i64) -> Result<Value, String> {
        self.call(
            "get_msg",
            json!({"message_id": message_id}),
            Duration::from_secs(15),
        )
        .await
    }

    async fn get_group_member_info(
        &self,
        group_id: i64,
        user_id: i64,
    ) -> Result<GroupMemberInfo, String> {
        let data = self
            .call(
                "get_group_member_info",
                json!({"group_id": group_id, "user_id": user_id}),
                Duration::from_secs(15),
            )
            .await?;
        serde_json::from_value(data).map_err(|e| format!("decode group member info: {}", e))
    }

    async fn get_forward_messages(&self, id: &str) -> Result<Vec<ForwardMessage>, String> {
        if id.trim().is_empty() {
            return Err("forward id is empty".to_string());
        }
        let data = self
            .call(
                "get_forward_msg",
                json!({"id": id.trim()}),
                Duration::from_secs(30),
            )
            .await?;
        #[derive(Deserialize)]
        struct ForwardResult {
            #[serde(default)]
            messages: Vec<ForwardMessage>,
        }
        let parsed: ForwardResult =
            serde_json::from_value(data).map_err(|e| format!("decode forward messages: {}", e))?;
        Ok(parsed.messages)
    }
}

/// 合并转发里的一条消息节点。
#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct ForwardMessage {
    #[serde(default)]
    pub message_id: Int64,
    #[serde(default)]
    pub user_id: Int64,
    #[serde(default)]
    pub time: i64,
    #[serde(default)]
    pub sender: Sender,
    #[serde(default, deserialize_with = "null_to_default")]
    pub message: Vec<Segment>,
}

/// 超过该字符数的文本改用合并转发。
pub const FORWARD_TEXT_THRESHOLD: usize = 1500;

pub fn should_forward_text(text: &str) -> bool {
    text.chars().count() > FORWARD_TEXT_THRESHOLD
}

pub fn forward_node(sender_name: &str, sender_id: i64, content: Vec<Segment>) -> Segment {
    let mut data = Map::new();
    data.insert("user_id".to_string(), Value::String(sender_id.to_string()));
    data.insert(
        "nickname".to_string(),
        Value::String(sender_name.to_string()),
    );
    data.insert(
        "content".to_string(),
        serde_json::to_value(content).unwrap_or(Value::Null),
    );
    Segment {
        seg_type: "node".to_string(),
        data,
    }
}

/// 供消息下载器使用的原始 get_msg 响应里的图片 URL 解析。
pub fn parse_message_image_urls(value: &Value) -> Vec<String> {
    let mut out = Vec::new();
    if let Some(arr) = value.get("message").and_then(|v| v.as_array()) {
        for seg in arr {
            if seg.get("type").and_then(|v| v.as_str()) != Some("image") {
                continue;
            }
            if let Some(url) = seg
                .get("data")
                .and_then(|d| d.get("url"))
                .and_then(|v| v.as_str())
            {
                let url = url.trim();
                if url.starts_with("http://") || url.starts_with("https://") {
                    out.push(url.to_string());
                }
            }
        }
    }
    out
}

#[allow(dead_code)]
fn _keep_model_link(_: model::Message) {}
