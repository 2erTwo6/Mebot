//! 群聊触发判断与每群串行的回复 worker。

mod flood;

use crate::config::{Config, DEFAULT_SCENARIO_JUDGE_MESSAGES};
use crate::format;
use crate::llm::{
    self, Client as LlmClient, Content, Message as LlmMessage, Request as LlmRequest, Tool,
};
use crate::model;
use crate::onebot::{self, OneBotApi, Parsed, Segment};
use crate::prompt;
use crate::store::Store;
use crate::util::{now_ms, truncate};
use crate::websearch;
use anyhow::Result;
use rand::Rng;
use regex::Regex;
use std::collections::{HashMap, HashSet, VecDeque};
use std::future::Future;
use std::pin::Pin;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};
use tokio::sync::Notify;
use tokio::task::JoinHandle;
use tokio_util::sync::CancellationToken;
use tracing::{debug, error, info, warn};

pub type ControlFuture = Pin<Box<dyn Future<Output = Result<(), String>> + Send>>;
pub type ControlFn = Box<dyn FnOnce() -> ControlFuture + Send>;

enum Request {
    Trigger(model::Trigger, CancellationToken),
    Control(ControlFn),
}

#[derive(Clone, Default)]
struct AmnesiaState {
    active: bool,
    summary: String,
    messages: Vec<model::Message>,
}

struct GroupWorker {
    engine: Arc<Engine>,
    session_id: String,
    group_id: i64,
    group_name: Mutex<String>,
    queue: Mutex<VecDeque<Request>>,
    notify: Notify,
    last_reply: Mutex<Option<Instant>>,
}

/// 群聊回复引擎，每群一个串行 worker。
pub struct Engine {
    store: Arc<Store>,
    cfg: Arc<Config>,
    llm: Arc<LlmClient>,
    judge: Mutex<Option<Arc<LlmClient>>>,
    search: Mutex<Option<Arc<websearch::Client>>>,
    api: Arc<dyn OneBotApi>,
    presence: Mutex<HashMap<i64, Instant>>,
    floods: Mutex<HashMap<i64, flood::State>>,
    mute: Mutex<HashMap<i64, Instant>>,
    workers: Mutex<HashMap<String, Arc<GroupWorker>>>,
    amnesia: Mutex<HashMap<String, AmnesiaState>>,
    closed: AtomicBool,
    token: CancellationToken,
    handles: Mutex<Vec<JoinHandle<()>>>,
}

const GROUP_IMAGE_WAIT_TIMEOUT: Duration = Duration::from_secs(60);
const GROUP_IMAGE_POLL_INTERVAL: Duration = Duration::from_millis(100);
const SEGMENT_MIN_PAUSE_MS: u64 = 1500;
const SEGMENT_MAX_PAUSE_MS: u64 = 3500;
const MAX_GROUP_TOOL_STEPS: usize = 4;
const GROUP_TOOL_TIMEOUT: Duration = Duration::from_secs(180);
const JUDGE_TIMEOUT: Duration = Duration::from_secs(30);

fn paragraph_break_re() -> &'static Regex {
    static RE: OnceLock<Regex> = OnceLock::new();
    RE.get_or_init(|| Regex::new(r"\n[ \t]*\n+").unwrap())
}

fn quote_prefix_re() -> &'static Regex {
    static RE: OnceLock<Regex> = OnceLock::new();
    RE.get_or_init(|| Regex::new(r"^\s*\[引用(?:消息)?\s*[:：]\s*(-?[0-9]+)\]\s*").unwrap())
}

fn metadata_prefix_re() -> &'static Regex {
    static RE: OnceLock<Regex> = OnceLock::new();
    RE.get_or_init(|| Regex::new(r"^\s*\[消息ID\s*[:：]\s*(-?[0-9]+)\]\s*").unwrap())
}

fn mention_re() -> &'static Regex {
    static RE: OnceLock<Regex> = OnceLock::new();
    RE.get_or_init(|| Regex::new(r"@([1-9][0-9]{4,11})").unwrap())
}

fn judge_rating_re() -> &'static Regex {
    static RE: OnceLock<Regex> = OnceLock::new();
    RE.get_or_init(|| Regex::new(r"(^|[^0-9])([0-3])([^0-9]|$)").unwrap())
}

impl Engine {
    pub fn new(
        store: Arc<Store>,
        cfg: Arc<Config>,
        llm: Arc<LlmClient>,
        api: Arc<dyn OneBotApi>,
    ) -> Arc<Self> {
        Arc::new(Self {
            store,
            cfg,
            llm,
            judge: Mutex::new(None),
            search: Mutex::new(None),
            api,
            presence: Mutex::new(HashMap::new()),
            floods: Mutex::default(),
            mute: Mutex::new(HashMap::new()),
            workers: Mutex::new(HashMap::new()),
            amnesia: Mutex::new(HashMap::new()),
            closed: AtomicBool::new(false),
            token: CancellationToken::new(),
            handles: Mutex::new(Vec::new()),
        })
    }

    pub fn set_web_search(&self, client: Arc<websearch::Client>) {
        *self.search.lock().unwrap() = Some(client);
    }

    pub fn set_proactive_judge(&self, client: Arc<LlmClient>) {
        *self.judge.lock().unwrap() = Some(client);
    }

    pub async fn close(&self) {
        self.closed.store(true, Ordering::SeqCst);
        self.token.cancel();
        let handles: Vec<JoinHandle<()>> = {
            let mut h = self.handles.lock().unwrap();
            h.drain(..).collect()
        };
        for h in handles {
            let _ = h.await;
        }
    }

    fn worker(
        self: &Arc<Self>,
        session_id: &str,
        group_id: i64,
        group_name: &str,
    ) -> Option<Arc<GroupWorker>> {
        if self.closed.load(Ordering::SeqCst) {
            return None;
        }
        let mut workers = self.workers.lock().unwrap();
        if let Some(w) = workers.get(session_id) {
            if !group_name.is_empty() {
                *w.group_name.lock().unwrap() = group_name.to_string();
            }
            return Some(w.clone());
        }
        let w = Arc::new(GroupWorker {
            engine: self.clone(),
            session_id: session_id.to_string(),
            group_id,
            group_name: Mutex::new(group_name.to_string()),
            queue: Mutex::new(VecDeque::new()),
            notify: Notify::new(),
            last_reply: Mutex::new(None),
        });
        workers.insert(session_id.to_string(), w.clone());
        let worker = w.clone();
        let handle = tokio::spawn(async move {
            worker.run().await;
        });
        drop(workers);
        self.handles.lock().unwrap().push(handle);
        Some(w)
    }

    pub(crate) fn interrupt_flood_run(&self, group_id: i64) {
        if let Some(state) = self.floods.lock().unwrap().get_mut(&group_id) {
            state.interrupt();
        }
    }

    pub(crate) fn observe_flood(&self, p: &Parsed) -> bool {
        self.floods
            .lock()
            .unwrap()
            .entry(p.peer_id)
            .or_default()
            .observe(p)
    }

    pub(crate) fn flood_permit(&self, group_id: i64) -> Option<CancellationToken> {
        self.floods
            .lock()
            .unwrap()
            .entry(group_id)
            .or_default()
            .permit(Instant::now())
    }

    /// 入队一个群触发。队列无上限、不阻塞调用者。
    pub fn submit(self: &Arc<Self>, trigger: model::Trigger, group_id: i64, group_name: &str) {
        let token = if trigger.reason == model::TRIGGER_MENTION {
            self.token.clone()
        } else if let Some(token) = self.flood_permit(group_id) {
            token
        } else {
            return;
        };
        if let Some(w) = self.worker(&trigger.session_id, group_id, group_name) {
            w.enqueue(Request::Trigger(trigger, token));
        }
    }

    /// 入队一个需要和生成串行的控制操作（如 /clear）。
    pub fn submit_control(
        self: &Arc<Self>,
        session_id: &str,
        group_id: i64,
        group_name: &str,
        control: ControlFn,
    ) {
        if let Some(w) = self.worker(session_id, group_id, group_name) {
            w.enqueue(Request::Control(control));
        }
    }

    // ------------------------------------------------------------------
    // 临时失忆 /lssy
    // ------------------------------------------------------------------

    pub fn toggle_amnesia(&self, session_id: &str) -> bool {
        if session_id.is_empty() {
            return false;
        }
        let mut amnesia = self.amnesia.lock().unwrap();
        if let Some(st) = amnesia.get_mut(session_id) {
            if st.active {
                st.active = false;
                st.summary.clear();
                st.messages.clear();
                return false;
            }
        }
        amnesia.insert(
            session_id.to_string(),
            AmnesiaState {
                active: true,
                ..Default::default()
            },
        );
        true
    }

    pub fn amnesia_active(&self, session_id: &str) -> bool {
        self.amnesia
            .lock()
            .unwrap()
            .get(session_id)
            .map(|s| s.active)
            .unwrap_or(false)
    }

    pub fn append_amnesia_message(&self, session_id: &str, msg: model::Message) -> bool {
        let mut amnesia = self.amnesia.lock().unwrap();
        if let Some(st) = amnesia.get_mut(session_id) {
            if st.active {
                st.messages.push(msg);
                return true;
            }
        }
        false
    }

    pub fn append_amnesia_assistant(
        &self,
        session_id: &str,
        text: &str,
        platform_message_id: Option<i64>,
        context_trace: &str,
    ) {
        if text.trim().is_empty() {
            return;
        }
        let mut amnesia = self.amnesia.lock().unwrap();
        if let Some(st) = amnesia.get_mut(session_id) {
            if st.active {
                let now = now_ms();
                st.messages.push(model::Message {
                    session_id: session_id.to_string(),
                    role: model::ROLE_ASSISTANT.to_string(),
                    sender_name: self.cfg.bot_name.clone(),
                    parts: vec![model::Part::text(text)],
                    platform_message_id,
                    event_time: now,
                    created_at: now,
                    context_trace: context_trace.to_string(),
                    ..Default::default()
                });
            }
        }
    }

    pub fn amnesia_has_assistant_message(
        &self,
        session_id: &str,
        platform_message_id: i64,
    ) -> bool {
        if platform_message_id == 0 {
            return false;
        }
        let amnesia = self.amnesia.lock().unwrap();
        amnesia
            .get(session_id)
            .filter(|s| s.active)
            .map(|s| {
                s.messages.iter().any(|m| {
                    m.role == "assistant" && m.platform_message_id == Some(platform_message_id)
                })
            })
            .unwrap_or(false)
    }

    pub fn amnesia_snapshot(&self, session_id: &str) -> Option<(Vec<model::Message>, String)> {
        let amnesia = self.amnesia.lock().unwrap();
        let st = amnesia.get(session_id)?;
        if !st.active {
            return None;
        }
        Some((st.messages.clone(), st.summary.clone()))
    }

    pub fn clear_amnesia_messages(&self, session_id: &str) {
        let mut amnesia = self.amnesia.lock().unwrap();
        if let Some(st) = amnesia.get_mut(session_id) {
            if st.active {
                st.summary.clear();
                st.messages.clear();
            }
        }
    }

    pub fn apply_amnesia_compression(&self, session_id: &str, summary: &str, consumed: usize) {
        if consumed == 0 {
            return;
        }
        let mut amnesia = self.amnesia.lock().unwrap();
        if let Some(st) = amnesia.get_mut(session_id) {
            if !st.active {
                return;
            }
            let n = consumed.min(st.messages.len());
            st.messages.drain(..n);
            st.summary = summary.to_string();
        }
    }

    // ------------------------------------------------------------------
    // 主动回复 / 闭嘴
    // ------------------------------------------------------------------

    fn group_muted(&self, group_id: i64) -> bool {
        if group_id == 0 {
            return false;
        }
        let now = Instant::now();
        let mut mute = self.mute.lock().unwrap();
        if let Some(until) = mute.get(&group_id) {
            if now >= *until {
                mute.remove(&group_id);
                return false;
            }
            return true;
        }
        false
    }

    pub fn mute_group(&self, group_id: i64, duration: Duration) {
        if group_id == 0 || duration.is_zero() {
            return;
        }
        self.mute
            .lock()
            .unwrap()
            .insert(group_id, Instant::now() + duration);
    }

    pub fn unmute_group(&self, group_id: i64) -> bool {
        let active = self.group_muted(group_id);
        self.mute.lock().unwrap().remove(&group_id);
        active
    }

    pub fn group_muted_public(&self, group_id: i64) -> bool {
        self.group_muted(group_id)
    }

    pub fn mark_bot_spoke(&self, group_id: i64) {
        if group_id == 0 {
            return;
        }
        self.presence
            .lock()
            .unwrap()
            .insert(group_id, Instant::now());
    }

    fn presence_within(&self, group_id: i64, window: Duration) -> bool {
        if group_id == 0 || window.is_zero() {
            return false;
        }
        let presence = self.presence.lock().unwrap();
        presence
            .get(&group_id)
            .map(|at| *at + window >= Instant::now())
            .unwrap_or(false)
    }

    /// 判断一条未命中显式触发的群消息是否进入主动路径。
    pub fn proactive_reason(&self, group_id: i64) -> String {
        if group_id == 0 || self.group_muted(group_id) {
            return String::new();
        }
        let proactive = &self.cfg.groups.proactive;
        if proactive.scenario.enabled {
            let window = Duration::from_millis(proactive.scenario.window.0.max(0) as u64);
            if !window.is_zero() && self.presence_within(group_id, window) {
                return model::TRIGGER_SCENARIO.to_string();
            }
        }
        if proactive.probability.enabled
            && proactive.probability.threshold > 0.0
            && rand::thread_rng().gen::<f64>() * 100.0 < proactive.probability.threshold
        {
            return model::TRIGGER_PROBABILITY.to_string();
        }
        String::new()
    }
}

impl GroupWorker {
    fn enqueue(&self, req: Request) {
        self.queue.lock().unwrap().push_back(req);
        self.notify.notify_one();
    }

    fn take_all(&self) -> Vec<Request> {
        let mut queue = self.queue.lock().unwrap();
        queue.drain(..).collect()
    }

    async fn run(self: Arc<Self>) {
        loop {
            tokio::select! {
                _ = self.engine.token.cancelled() => return,
                _ = self.notify.notified() => {}
            }
            loop {
                let reqs = self.take_all();
                if reqs.is_empty() {
                    break;
                }
                self.process(reqs).await;
                if self.engine.token.is_cancelled() {
                    return;
                }
            }
        }
    }

    /// 按到达顺序处理请求；相邻的显式触发合并，主动触发不合并。
    async fn process(self: &Arc<Self>, reqs: Vec<Request>) {
        let mut iter = reqs.into_iter().peekable();
        while let Some(current) = iter.next() {
            if self.engine.token.is_cancelled() {
                return;
            }
            match current {
                Request::Control(control) => {
                    if let Err(e) = control().await {
                        error!(session = %self.session_id, error = %e, "group control failed");
                    }
                }
                Request::Trigger(mut trigger, mut token) => {
                    if token.is_cancelled() {
                        continue;
                    }
                    // 向后合并相邻的可合并触发。
                    loop {
                        let can_merge = matches!(
                            iter.peek(),
                            Some(Request::Trigger(t, next))
                                if !token.is_cancelled()
                                    && !next.is_cancelled()
                                    && mergeable_triggers(&trigger, t)
                        );
                        if !can_merge {
                            break;
                        }
                        if let Some(Request::Trigger(t, next)) = iter.next() {
                            // 合并后的 @ 回复仍应独立于普通静默。
                            if t.reason == model::TRIGGER_MENTION {
                                token = next;
                            }
                            trigger = merge_triggers(&trigger, &t);
                        }
                    }
                    tokio::select! {
                        biased;
                        _ = token.cancelled() => {}
                        _ = self.reply(trigger) => {}
                    }
                }
            }
        }
    }

    async fn reply(self: &Arc<Self>, trigger: model::Trigger) {
        let e = &self.engine;
        if model::is_proactive_reason(&trigger.reason) && e.group_muted(self.group_id) {
            return;
        }
        if trigger.reason == model::TRIGGER_SCENARIO && !self.scenario_judge_allows(&trigger).await
        {
            return;
        }
        if !model::is_proactive_reason(&trigger.reason) {
            let cd_ms = e.cfg.groups.reply.cooldown.0;
            if cd_ms > 0 {
                let wait = {
                    let last = self.last_reply.lock().unwrap();
                    match *last {
                        Some(last) => {
                            let cd = Duration::from_millis(cd_ms as u64);
                            cd.checked_sub(last.elapsed()).unwrap_or_default()
                        }
                        None => Duration::ZERO,
                    }
                };
                if !wait.is_zero() {
                    tokio::select! {
                        _ = e.token.cancelled() => return,
                        _ = tokio::time::sleep(wait) => {}
                    }
                }
            }
        }
        let pending_vision = e.cfg.llm.group.supports_vision && self.group_caption_enabled();
        if !pending_vision && !e.amnesia_active(&self.session_id) {
            self.wait_for_trigger_images(&trigger).await;
        }
        let group_name = self.group_name.lock().unwrap().clone();
        let (messages, summary, amnesia) = match self.load_group_context() {
            Ok(v) => v,
            Err(err) => {
                error!(group_id = self.group_id, error = %err, "load group context");
                return;
            }
        };
        if messages.is_empty() {
            return;
        }
        let messages = flood::collapse(messages, trigger.self_id);
        let deadline = Instant::now() + Duration::from_secs(8);
        let (images, quotes) = loop {
            let snapshot = match self.snapshot_assets(&messages) {
                Ok(v) => v,
                Err(err) => {
                    error!(error = %err, "load snapshot assets");
                    return;
                }
            };
            // 先发图再发文字时，上一条图片可能还在下载。所有图片共用一个期限。
            if !pending_vision
                || Instant::now() >= deadline
                || !snapshot.0.values().any(|a| {
                    matches!(
                        a.status.as_str(),
                        model::IMAGE_PENDING_DOWNLOAD | model::IMAGE_DOWNLOADING
                    )
                })
            {
                break snapshot;
            }
            tokio::select! {
                _ = e.token.cancelled() => return,
                _ = tokio::time::sleep(GROUP_IMAGE_POLL_INTERVAL) => {}
            }
        };
        let web_search_enabled = e.search.lock().unwrap().is_some();
        let prompt_messages = prompt::build_group(
            &messages,
            prompt::GroupOptions {
                metacognition: e.cfg.groups.metacognition.clone(),
                bot_name: e.cfg.bot_name.clone(),
                persona: e.cfg.group_persona().to_owned(),
                group_name,
                group_id: self.group_id,
                self_id: trigger.self_id,
                summary,
                trigger: trigger.clone(),
                images,
                quotes,
                pending_vision,
                web_search: web_search_enabled,
                segment: e.cfg.groups.reply.segment,
            },
        );
        let tools: Vec<Tool> = if web_search_enabled {
            websearch::tools()
        } else {
            Vec::new()
        };
        let result = if tools.is_empty() {
            self.complete_with_cancel(prompt_messages, Vec::new()).await
        } else {
            match tokio::time::timeout(
                GROUP_TOOL_TIMEOUT,
                self.complete_group(prompt_messages, tools),
            )
            .await
            {
                Ok(r) => r,
                Err(_) => Err("group tool turn timed out".to_string()),
            }
        };
        let (mut text, prompt_tokens, tool_trace) = match result {
            Ok(v) => v,
            Err(err) => {
                error!(group_id = self.group_id, reason = %trigger.reason, error = %err, "group llm failed");
                if matches!(
                    trigger.reason.as_str(),
                    model::TRIGGER_MENTION
                        | model::TRIGGER_REPLY_TO_BOT
                        | model::TRIGGER_WAKE_PREFIX
                ) && e
                    .api
                    .send_group(
                        self.group_id,
                        vec![Segment::text("模型调用失败，稍后再试。")],
                    )
                    .await
                    .is_ok()
                {
                    e.mark_bot_spoke(self.group_id);
                }
                return;
            }
        };
        text = text.trim().to_string();
        if text.is_empty() || model::is_none_reply(&text) {
            return;
        }
        if model::is_proactive_reason(&trigger.reason) && e.group_muted(self.group_id) {
            return;
        }
        let trace = marshal_group_trace(&tool_trace);
        if self.send(&text, &trigger, amnesia, &trace).await
            && !model::is_proactive_reason(&trigger.reason)
        {
            *self.last_reply.lock().unwrap() = Some(Instant::now());
        }
        self.maybe_compress_context(prompt_tokens, trigger.self_id).await;
    }

    async fn complete_with_cancel(
        &self,
        messages: Vec<LlmMessage>,
        tools: Vec<Tool>,
    ) -> Result<(String, i32, Vec<LlmMessage>), String> {
        let req = LlmRequest { messages, tools };
        tokio::select! {
            _ = self.engine.token.cancelled() => Err("canceled".to_string()),
            r = self.engine.llm.complete(req) => match r {
                Ok(resp) => Ok((resp.content, resp.usage.prompt_tokens, Vec::new())),
                Err(e) => Err(e.to_string()),
            }
        }
    }

    /// 带联网工具的群聊补全；工具轮数达到上限后强制直接回答。
    async fn complete_group(
        &self,
        mut messages: Vec<LlmMessage>,
        tools: Vec<Tool>,
    ) -> Result<(String, i32, Vec<LlmMessage>), String> {
        let search = self.engine.search.lock().unwrap().clone();
        let Some(search) = search else {
            return self.complete_with_cancel(messages, Vec::new()).await;
        };
        let mut last_text = String::new();
        let mut max_prompt_tokens = 0;
        let mut trace: Vec<LlmMessage> = Vec::new();
        for _ in 0..MAX_GROUP_TOOL_STEPS {
            let req = LlmRequest {
                messages: messages.clone(),
                tools: tools.clone(),
            };
            let resp = tokio::select! {
                _ = self.engine.token.cancelled() => return Err("canceled".to_string()),
                r = self.engine.llm.complete(req) => r.map_err(|e| e.to_string())?,
            };
            max_prompt_tokens = max_prompt_tokens.max(resp.usage.prompt_tokens);
            if !resp.content.trim().is_empty() {
                last_text = resp.content.clone();
            }
            if resp.tool_calls.is_empty() {
                return Ok((resp.content, max_prompt_tokens, trace));
            }
            let assistant = LlmMessage {
                role: "assistant".to_string(),
                content: Content::Text(resp.content.clone()),
                tool_calls: resp.tool_calls.clone(),
                reasoning_content: if resp.reasoning_content.is_empty() {
                    None
                } else {
                    Some(resp.reasoning_content.clone())
                },
                ..Default::default()
            };
            messages.push(assistant.clone());
            trace.push(assistant);
            for call in &resp.tool_calls {
                info!(group_id = self.group_id, tool = %call.function.name, args = %truncate(&call.function.arguments, 300), "group tool call");
                let result = tokio::select! {
                    _ = self.engine.token.cancelled() => return Err("canceled".to_string()),
                    r = search.execute(&call.function.name, &call.function.arguments) => match r {
                        Ok(v) => v,
                        Err(e) => format!("工具执行失败: {}", e),
                    }
                };
                let tool_result = llm::tool_result(call.id.clone(), result);
                messages.push(tool_result.clone());
                trace.push(tool_result);
            }
        }
        messages.push(llm::user_text(
            "请基于以上工具结果直接回答群友，不要再调用工具。",
        ));
        let req = LlmRequest {
            messages,
            tools: Vec::new(),
        };
        let resp = tokio::select! {
            _ = self.engine.token.cancelled() => return Err("canceled".to_string()),
            r = self.engine.llm.complete(req) => r.map_err(|e| e.to_string())?,
        };
        max_prompt_tokens = max_prompt_tokens.max(resp.usage.prompt_tokens);
        if resp.content.trim().is_empty() && !last_text.trim().is_empty() {
            return Ok((last_text, max_prompt_tokens, trace));
        }
        Ok((resp.content, max_prompt_tokens, trace))
    }

    fn load_group_context(&self) -> Result<(Vec<model::Message>, String, bool)> {
        if let Some((messages, summary)) = self.engine.amnesia_snapshot(&self.session_id) {
            return Ok((messages, summary, true));
        }
        let max_id = self.engine.store.max_message_id(&self.session_id)?;
        if max_id == 0 {
            return Ok((Vec::new(), String::new(), false));
        }
        let (summary, covered) = self
            .engine
            .store
            .get_group_context_summary(&self.session_id)?;
        let messages =
            self.engine
                .store
                .list_messages_after_up_to(&self.session_id, covered, max_id, 0)?;
        Ok((messages, summary, false))
    }

    async fn maybe_compress_context(&self, prompt_tokens: i32, self_id: i64) {
        let budget = self.engine.cfg.llm.group.context_budget();
        if budget <= 0 || prompt_tokens as i64 <= budget {
            return;
        }
        let Ok((messages, summary, amnesia)) = self.load_group_context() else {
            return;
        };
        if messages.is_empty() {
            return;
        }
        let count = (messages.len() / 4).max(1);
        let chunk = flood::collapse(messages[..count].to_vec(), self_id);
        let images = match self.snapshot_assets(&messages) {
            Ok((images, _)) => images,
            Err(_) => HashMap::new(),
        };
        let new_summary = match self.summarize_context(&summary, &chunk, &images).await {
            Ok(s) => s,
            Err(e) => {
                error!(group_id = self.group_id, error = %e, "compress group context");
                return;
            }
        };
        if amnesia {
            self.engine
                .apply_amnesia_compression(&self.session_id, &new_summary, count);
            return;
        }
        let last_id = chunk.last().map(|m| m.id).unwrap_or(0);
        if let Err(e) =
            self.engine
                .store
                .set_group_context_summary(&self.session_id, &new_summary, last_id)
        {
            error!(group_id = self.group_id, error = %e, "store group context summary");
        }
    }

    async fn summarize_context(
        &self,
        existing: &str,
        messages: &[model::Message],
        images: &HashMap<String, model::ImageAsset>,
    ) -> Result<String, String> {
        let mut history = String::new();
        for m in messages {
            let who = if m.has_notice() {
                "群管理".to_string()
            } else if m.role == "assistant" {
                "Mebot".to_string()
            } else if m.sender_name.is_empty() {
                "群友".to_string()
            } else {
                m.sender_name.clone()
            };
            let mut text = summary_message_text(m, images).trim().to_string();
            if text.is_empty() {
                text = model::UNAVAILABLE_PLACEHOLDER.to_string();
            }
            history.push_str(&format!("{}：{}\n", who, text));
        }
        let mut p = String::from("请把下面的群聊记录压缩成简洁、客观的中文概要。保留参与者、关键事实、决定、偏好、未完成事项和后续需要知道的上下文；不要编造，不要输出分析过程。\n");
        if !existing.trim().is_empty() {
            p.push_str("\n已有概要：\n");
            p.push_str(existing);
        }
        p.push_str("\n\n新增聊天记录：\n");
        p.push_str(&history);
        p.push_str("\n请输出合并后的新概要。");
        let req = LlmRequest {
            messages: vec![
                llm::system_text("你是一个群聊上下文压缩器，只输出概要正文。"),
                llm::user_text(p),
            ],
            tools: Vec::new(),
        };
        let resp = tokio::select! {
            _ = self.engine.token.cancelled() => return Err("canceled".to_string()),
            r = tokio::time::timeout(GROUP_TOOL_TIMEOUT, self.engine.llm.complete(req)) => match r {
                Ok(r) => r.map_err(|e| e.to_string())?,
                Err(_) => return Err("summarizer timed out".to_string()),
            }
        };
        let summary = resp.content.trim().to_string();
        if summary.is_empty() {
            return Err("summarizer returned empty content".to_string());
        }
        Ok(summary)
    }

    fn group_caption_enabled(&self) -> bool {
        let cfg = &self.engine.cfg;
        cfg.image.caption.enabled
            && !cfg.llm.vlm.base_url.is_empty()
            && !cfg.llm.vlm.model.is_empty()
    }

    async fn wait_for_trigger_images(&self, trigger: &model::Trigger) {
        if trigger.trigger_message_id == 0 || !self.group_caption_enabled() {
            return;
        }
        let msg = match self
            .engine
            .store
            .get_message_by_platform_id(&self.session_id, trigger.trigger_message_id)
        {
            Ok(Some(m)) => m,
            Ok(None) => return,
            Err(e) => {
                warn!(group_id = self.group_id, error = %e, "load trigger message for image wait");
                return;
            }
        };
        let mut ids = Vec::new();
        let mut seen = HashSet::new();
        for p in &msg.parts {
            if p.part_type == model::PART_IMAGE
                && !p.image_id.is_empty()
                && seen.insert(p.image_id.clone())
            {
                ids.push(p.image_id.clone());
            }
        }
        if ids.is_empty() {
            return;
        }
        let deadline = Instant::now() + GROUP_IMAGE_WAIT_TIMEOUT;
        loop {
            let mut ready = true;
            for id in &ids {
                if !self.group_image_ready(id) {
                    ready = false;
                    break;
                }
            }
            if ready {
                return;
            }
            if Instant::now() > deadline {
                warn!(
                    group_id = self.group_id,
                    images = ids.len(),
                    "group image wait timed out"
                );
                return;
            }
            tokio::select! {
                _ = self.engine.token.cancelled() => return,
                _ = tokio::time::sleep(GROUP_IMAGE_POLL_INTERVAL) => {}
            }
        }
    }

    fn group_image_ready(&self, id: &str) -> bool {
        let store = &self.engine.store;
        let mut a = match store.get_image(id) {
            Ok(Some(a)) => a,
            Ok(None) => return true,
            Err(_) => return false,
        };
        if !a.canonical_id.is_empty() {
            match store.get_image(&a.canonical_id) {
                Ok(Some(canonical)) => a = canonical,
                Ok(None) => return true,
                Err(_) => return false,
            }
        }
        a.status == model::IMAGE_DONE || a.status == model::IMAGE_FAILED
    }

    fn group_message_exists(&self, platform_message_id: i64) -> bool {
        if platform_message_id == 0 {
            return false;
        }
        match self
            .engine
            .store
            .get_message_by_platform_id(&self.session_id, platform_message_id)
        {
            Ok(m) => m.is_some(),
            Err(_) => false,
        }
    }

    async fn send(&self, text: &str, trigger: &model::Trigger, amnesia: bool, trace: &str) -> bool {
        if model::is_none_reply(text) {
            return true;
        }
        let display = format::strip_markdown(text);
        let (display, explicit_quote_id) = parse_quote_prefix(&display);
        let (display, metadata_id) = parse_metadata_prefix(&display);
        let mut explicit_quote_id = explicit_quote_id;
        if metadata_id != 0 && explicit_quote_id == 0 && self.group_message_exists(metadata_id) {
            explicit_quote_id = metadata_id;
        }
        let display = display.trim().to_string();
        if display.is_empty() {
            return true;
        }
        let mut segments = vec![display.clone()];
        if self.engine.cfg.groups.reply.segment {
            let parts = split_paragraphs(&display);
            if parts.len() > 1 {
                segments = parts;
            }
        }
        let (first_platform_id, ok) = self
            .send_segments(&segments, trigger, explicit_quote_id)
            .await;
        if !ok {
            return false;
        }
        self.persist_group_assistant(text, trigger, amnesia, trace, first_platform_id);
        true
    }

    async fn send_segments(
        &self,
        segments: &[String],
        trigger: &model::Trigger,
        explicit_quote_id: i64,
    ) -> (Option<i64>, bool) {
        let mut first_platform_id: Option<i64> = None;
        for (i, display) in segments.iter().enumerate() {
            if i > 0 {
                let pause = segment_pause();
                tokio::select! {
                    _ = self.engine.token.cancelled() => return (first_platform_id, false),
                    _ = tokio::time::sleep(pause) => {}
                }
            }
            match self
                .send_segment(display, trigger, explicit_quote_id, i == 0)
                .await
            {
                Ok(msg_id) => {
                    if i == 0 && msg_id != 0 {
                        first_platform_id = Some(msg_id);
                    }
                    self.engine.mark_bot_spoke(self.group_id);
                }
                Err(e) => {
                    error!(group_id = self.group_id, segment = i + 1, error = %e, "send group reply failed");
                    return (first_platform_id, false);
                }
            }
        }
        (first_platform_id, true)
    }

    async fn send_segment(
        &self,
        display: &str,
        trigger: &model::Trigger,
        explicit_quote_id: i64,
        first: bool,
    ) -> Result<i64, String> {
        if onebot::should_forward_text(display) {
            let mut content = parse_mention_segments(display);
            if content.is_empty() {
                content = vec![Segment::text(display)];
            }
            return self
                .engine
                .api
                .send_group_forward(self.group_id, &self.engine.cfg.bot_name, content)
                .await;
        }
        let mut segments: Vec<Segment> = Vec::new();
        if first {
            let quote_id = if explicit_quote_id != 0 {
                explicit_quote_id
            } else if self.engine.cfg.groups.reply.quote {
                trigger.trigger_message_id
            } else {
                0
            };
            if quote_id != 0 {
                segments.push(Segment::reply(quote_id));
            }
            if self.engine.cfg.groups.reply.at_sender && trigger.sender_id != 0 {
                segments.push(Segment::at(trigger.sender_id));
                segments.push(Segment::text(" "));
            }
        }
        segments.extend(parse_mention_segments(display));
        self.engine.api.send_group(self.group_id, segments).await
    }

    fn persist_group_assistant(
        &self,
        text: &str,
        trigger: &model::Trigger,
        amnesia: bool,
        trace: &str,
        platform_message_id: Option<i64>,
    ) {
        if amnesia {
            self.engine.append_amnesia_assistant(
                &self.session_id,
                text,
                platform_message_id,
                trace,
            );
            return;
        }
        let now = now_ms();
        let msg = &mut model::Message {
            session_id: self.session_id.clone(),
            role: model::ROLE_ASSISTANT.to_string(),
            sender_name: self.engine.cfg.bot_name.clone(),
            parts: vec![model::Part::text(text)],
            platform_message_id: platform_message_id.filter(|v| *v != 0),
            event_time: now,
            created_at: now,
            context_trace: trace.to_string(),
            ..Default::default()
        };
        if let Err(e) = self.engine.store.insert_message_with_images(msg, &[]) {
            error!(error = %e, "store group reply");
        }
        let _ = self
            .engine
            .store
            .touch_session_bot_reply(&self.session_id, now_ms());
        let _ = &trigger;
    }

    fn snapshot_assets(
        &self,
        messages: &[model::Message],
    ) -> Result<(
        HashMap<String, model::ImageAsset>,
        HashMap<i64, model::Message>,
    )> {
        let mut image_ids = Vec::new();
        let mut quote_ids = Vec::new();
        for m in messages {
            for p in &m.parts {
                if p.part_type == model::PART_IMAGE && !p.image_id.is_empty() {
                    image_ids.push(p.image_id.clone());
                }
                if p.part_type == model::PART_REPLY && p.message_id != 0 {
                    quote_ids.push(p.message_id);
                }
            }
        }
        let mut images = self.engine.store.list_images_by_ids(&image_ids)?;
        let extra: Vec<String> = images
            .values()
            .filter(|a| !a.canonical_id.is_empty())
            .map(|a| a.canonical_id.clone())
            .collect();
        if !extra.is_empty() {
            if let Ok(canon) = self.engine.store.list_images_by_ids(&extra) {
                images.extend(canon);
            }
        }
        let quotes = self
            .engine
            .store
            .list_messages_by_platform_ids(&self.session_id, &quote_ids)?;
        Ok((images, quotes))
    }

    // ------------------------------------------------------------------
    // 情景判断模型
    // ------------------------------------------------------------------

    async fn scenario_judge_allows(&self, trigger: &model::Trigger) -> bool {
        let e = &self.engine;
        let Some(judge) = e.judge.lock().unwrap().clone() else {
            return true;
        };
        let cfg = &e.cfg.groups.proactive.scenario.judge;
        let limit = if cfg.max_messages <= 0 {
            DEFAULT_SCENARIO_JUDGE_MESSAGES as i64
        } else {
            cfg.max_messages as i64
        };
        let messages = match self.load_judge_transcript(limit) {
            Ok(m) => m,
            Err(err) => {
                error!(group_id = self.group_id, error = %err, "load scenario judge transcript");
                return true;
            }
        };
        if messages.is_empty() {
            return true;
        }
        let messages = flood::collapse(messages, trigger.self_id);
        let quotes = match self.load_judge_quotes(&messages) {
            Ok(q) => q,
            Err(err) => {
                warn!(group_id = self.group_id, error = %err, "load scenario judge quotes");
                HashMap::new()
            }
        };
        let group_name = self.group_name.lock().unwrap().clone();
        let req_messages = prompt::build_proactive_judge(
            &messages,
            prompt::JudgeOptions {
                bot_name: e.cfg.bot_name.clone(),
                bot_qq: trigger.self_id,
                persona: e.cfg.group_persona().to_owned(),
                criteria: cfg.criteria.clone(),
                group_name,
                group_id: self.group_id,
                quotes,
            },
        );
        if req_messages.is_empty() {
            return true;
        }
        let req = LlmRequest {
            messages: req_messages,
            tools: Vec::new(),
        };
        let resp = tokio::select! {
            _ = e.token.cancelled() => return false,
            r = tokio::time::timeout(JUDGE_TIMEOUT, judge.complete(req)) => match r {
                Ok(Ok(resp)) => resp,
                Ok(Err(err)) => {
                    warn!(group_id = self.group_id, error = %err, "scenario judge failed");
                    return false;
                }
                Err(_) => {
                    warn!(group_id = self.group_id, "scenario judge timed out");
                    return false;
                }
            }
        };
        let rating = match parse_judge_rating(&resp.content) {
            Ok(r) => r,
            Err(err) => {
                warn!(group_id = self.group_id, content = %truncate_log(&resp.content, 120), error = %err, "scenario judge returned no rating");
                return false;
            }
        };
        debug!(
            group_id = self.group_id,
            rating,
            threshold = cfg.threshold,
            messages = messages.len(),
            "scenario judge rated"
        );
        rating >= cfg.threshold
    }

    fn load_judge_transcript(&self, limit: i64) -> Result<Vec<model::Message>> {
        if let Some((mut messages, _)) = self.engine.amnesia_snapshot(&self.session_id) {
            let limit = limit.max(0) as usize;
            if messages.len() > limit {
                messages = messages[messages.len() - limit..].to_vec();
            }
            return Ok(messages);
        }
        let max_id = self.engine.store.max_message_id(&self.session_id)?;
        if max_id == 0 {
            return Ok(Vec::new());
        }
        self.engine
            .store
            .list_messages_up_to(&self.session_id, max_id, limit)
    }

    fn load_judge_quotes(
        &self,
        messages: &[model::Message],
    ) -> Result<HashMap<i64, model::Message>> {
        let mut ids = Vec::new();
        let mut seen = HashSet::new();
        for m in messages {
            for p in &m.parts {
                if p.part_type == model::PART_REPLY
                    && p.message_id != 0
                    && seen.insert(p.message_id)
                {
                    ids.push(p.message_id);
                }
            }
        }
        if ids.is_empty() {
            return Ok(HashMap::new());
        }
        self.engine
            .store
            .list_messages_by_platform_ids(&self.session_id, &ids)
    }
}

fn truncate_log(s: &str, n: usize) -> String {
    truncate(s.trim(), n)
}

fn mergeable_triggers(a: &model::Trigger, b: &model::Trigger) -> bool {
    !model::is_proactive_reason(&a.reason) && !model::is_proactive_reason(&b.reason)
}

fn trigger_rank(reason: &str) -> i32 {
    match reason {
        model::TRIGGER_MENTION => 4,
        model::TRIGGER_REPLY_TO_BOT => 3,
        model::TRIGGER_WAKE_PREFIX => 2,
        model::TRIGGER_KEYWORD => 1,
        _ => 0,
    }
}

fn merge_triggers(a: &model::Trigger, b: &model::Trigger) -> model::Trigger {
    let mut merged = b.clone();
    if trigger_rank(&a.reason) > trigger_rank(&b.reason) {
        merged.reason = a.reason.clone();
        merged.hint = a.hint.clone();
    }
    if a.trigger_message_id > merged.trigger_message_id {
        merged.trigger_message_id = a.trigger_message_id;
    }
    merged
}

fn segment_pause() -> Duration {
    let spread = SEGMENT_MAX_PAUSE_MS - SEGMENT_MIN_PAUSE_MS;
    Duration::from_millis(SEGMENT_MIN_PAUSE_MS + rand::thread_rng().gen_range(0..=spread))
}

fn split_paragraphs(text: &str) -> Vec<String> {
    paragraph_break_re()
        .split(text)
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty())
        .collect()
}

fn parse_quote_prefix(text: &str) -> (String, i64) {
    let re = quote_prefix_re();
    let Some(caps) = re.captures(text) else {
        return (text.to_string(), 0);
    };
    let m = caps.get(0).unwrap();
    let Some(id_match) = caps.get(1) else {
        return (text.to_string(), 0);
    };
    match id_match.as_str().parse::<i64>() {
        Ok(id) if id != 0 => (text[m.end()..].trim().to_string(), id),
        _ => (text.to_string(), 0),
    }
}

fn parse_metadata_prefix(text: &str) -> (String, i64) {
    let re = metadata_prefix_re();
    let Some(caps) = re.captures(text) else {
        return (text.to_string(), 0);
    };
    let m = caps.get(0).unwrap();
    match caps.get(1).and_then(|g| g.as_str().parse::<i64>().ok()) {
        Some(id) => (text[m.end()..].trim().to_string(), id),
        None => (text.to_string(), 0),
    }
}

fn parse_mention_segments(text: &str) -> Vec<Segment> {
    if text.is_empty() {
        return Vec::new();
    }
    let mut segments: Vec<Segment> = Vec::new();
    let mut last = 0usize;
    for caps in mention_re().captures_iter(text) {
        let m = caps.get(0).unwrap();
        let start = m.start();
        let end = m.end();
        if start > 0 {
            let prev = text[..start].chars().last().unwrap_or('\0');
            if prev.is_ascii_alphanumeric() || prev == '_' || prev == '@' {
                continue;
            }
        }
        let qq = caps
            .get(1)
            .and_then(|g| g.as_str().parse::<i64>().ok())
            .unwrap_or(0);
        if qq <= 0 {
            continue;
        }
        if start > last {
            segments.push(Segment::text(&text[last..start]));
        }
        segments.push(Segment::at(qq));
        last = end;
    }
    if last == 0 {
        return vec![Segment::text(text)];
    }
    if last < text.len() {
        segments.push(Segment::text(&text[last..]));
    }
    segments
}

fn summary_message_text(m: &model::Message, images: &HashMap<String, model::ImageAsset>) -> String {
    let mut b = String::new();
    for p in &m.parts {
        match p.part_type.as_str() {
            model::PART_TEXT => b.push_str(&p.text),
            model::PART_AT => {
                if !p.name.is_empty() {
                    b.push('@');
                    b.push_str(&p.name);
                } else {
                    b.push_str(&format!("@{}", p.qq));
                }
            }
            model::PART_REPLY => b.push_str("[引用]"),
            model::PART_FILE => {
                if !p.file_path.is_empty() {
                    b.push_str(&format!("[文件: {} {}]", p.file_name, p.file_path));
                } else if !p.file_name.is_empty() {
                    b.push_str(&format!("[文件: {}]", p.file_name));
                } else {
                    b.push_str("[文件]");
                }
            }
            model::PART_IMAGE => b.push_str(&prompt::group_image_text(&p.image_id, images)),
            _ => b.push_str(&p.text),
        }
    }
    let trace = summary_trace_text(&m.context_trace);
    if !trace.is_empty() {
        b.push_str(&format!("\n[工具过程] {}", trace));
    }
    b
}

fn trace_content_text(content: &Content) -> String {
    match content {
        Content::Text(t) => t.clone(),
        Content::Parts(parts) => serde_json::to_string(parts).unwrap_or_default(),
    }
}

pub fn marshal_group_trace(trace: &[LlmMessage]) -> String {
    if trace.is_empty() {
        return String::new();
    }
    let items: Vec<model::ContextTraceMessage> = trace
        .iter()
        .map(|msg| model::ContextTraceMessage {
            role: msg.role.clone(),
            content: trace_content_text(&msg.content),
            reasoning_content: msg.reasoning_content.clone().unwrap_or_default(),
            tool_calls: msg
                .tool_calls
                .iter()
                .map(|call| model::ContextTraceToolCall {
                    id: call.id.clone(),
                    call_type: call.call_type.clone(),
                    name: call.function.name.clone(),
                    arguments: call.function.arguments.clone(),
                })
                .collect(),
            tool_call_id: msg.tool_call_id.clone().unwrap_or_default(),
        })
        .collect();
    serde_json::to_string(&items).unwrap_or_default()
}

fn summary_trace_text(raw: &str) -> String {
    if raw.trim().is_empty() {
        return String::new();
    }
    let Ok(items) = serde_json::from_str::<Vec<model::ContextTraceMessage>>(raw) else {
        return String::new();
    };
    let mut b = String::new();
    for item in items {
        if !item.tool_calls.is_empty() {
            for call in item.tool_calls {
                b.push_str(&format!("调用工具 {}({})；", call.name, call.arguments));
            }
        } else if item.role == "tool" {
            b.push_str(&format!("工具结果：{}；", item.content));
        } else if !item.content.trim().is_empty() {
            b.push_str(&format!("模型中间输出：{}；", item.content));
        }
    }
    b.trim().to_string()
}

/// 检查一条解析后的群消息命中的最强触发原因。
pub fn group_trigger_reason(
    st: &Store,
    cfg: &Config,
    session_id: &str,
    p: &Parsed,
    wake_matched: bool,
) -> (String, String) {
    if p.is_self_echo || (p.sender_id != 0 && p.sender_id == p.event.self_id.0) {
        return (String::new(), String::new());
    }
    if cfg.groups.triggers.mention && p.has_at_self() {
        return (model::TRIGGER_MENTION.to_string(), String::new());
    }
    if cfg.groups.triggers.reply_to_bot && p.quote_id() != 0 {
        if let Ok(Some(m)) = st.get_message_by_platform_id(session_id, p.quote_id()) {
            if m.role == model::ROLE_ASSISTANT {
                return (model::TRIGGER_REPLY_TO_BOT.to_string(), String::new());
            }
        }
    }
    if wake_matched {
        return (model::TRIGGER_WAKE_PREFIX.to_string(), String::new());
    }
    let text_lower = p.text.to_lowercase();
    for kw in &cfg.groups.triggers.keywords {
        if kw.is_empty() {
            continue;
        }
        if text_lower.contains(&kw.to_lowercase()) {
            return (
                model::TRIGGER_KEYWORD.to_string(),
                format!("消息命中了关键词「{}」", kw),
            );
        }
    }
    (String::new(), String::new())
}

/// 从首段文本里移除唤醒前缀，返回是否命中。
pub fn strip_wake_prefix(p: &mut Parsed, prefixes: &[String]) -> bool {
    for prefix in prefixes {
        if prefix.is_empty() || !p.text.starts_with(prefix.as_str()) {
            continue;
        }
        let mut remaining = prefix.len();
        for part in p.parts.iter_mut() {
            if part.part_type != model::PART_TEXT || remaining == 0 {
                continue;
            }
            let text_len = part.text.len();
            if remaining >= text_len {
                remaining -= text_len;
                part.text.clear();
                continue;
            }
            let mut cut = remaining;
            while cut < text_len && !part.text.is_char_boundary(cut) {
                cut += 1;
            }
            part.text = part.text[cut..].to_string();
            remaining = 0;
        }
        p.text = p
            .text
            .strip_prefix(prefix.as_str())
            .unwrap_or(&p.text)
            .trim()
            .to_string();
        return true;
    }
    false
}

/// 从判断模型输出中提取一个 0-3 评级。
pub fn parse_judge_rating(text: &str) -> Result<i32, String> {
    let trimmed = text.trim();
    if trimmed.is_empty() {
        return Err("empty judge response".to_string());
    }
    let caps = judge_rating_re()
        .captures(trimmed)
        .ok_or_else(|| "no 0-3 rating found".to_string())?;
    let digit = caps
        .get(2)
        .and_then(|m| m.as_str().chars().next())
        .ok_or_else(|| "no 0-3 rating found".to_string())?;
    Ok((digit as u8 - b'0') as i32)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::config;
    use crate::onebot::{Event, Int64, Parsed};
    use crate::store::Store;

    #[test]
    fn quote_and_metadata_prefixes() {
        assert_eq!(
            parse_quote_prefix("[引用:123] 你好"),
            ("你好".to_string(), 123)
        );
        assert_eq!(
            parse_quote_prefix(" [引用消息：456]\n正文"),
            ("正文".to_string(), 456)
        );
        assert_eq!(
            parse_quote_prefix("前缀 [引用:123]"),
            ("前缀 [引用:123]".to_string(), 0)
        );
        assert_eq!(
            parse_quote_prefix("[引用:0] x"),
            ("[引用:0] x".to_string(), 0)
        );
        assert_eq!(
            parse_metadata_prefix("[消息ID:88] 正文"),
            ("正文".to_string(), 88)
        );
        assert_eq!(
            parse_metadata_prefix("x [消息ID:88]"),
            ("x [消息ID:88]".to_string(), 0)
        );
    }

    #[test]
    fn mentions_are_converted_with_word_boundaries() {
        let segs = parse_mention_segments("hi @12345 x");
        assert_eq!(segs.len(), 3);
        assert_eq!(segs[0].seg_type, "text");
        assert_eq!(segs[0].data.get("text").unwrap(), "hi ");
        assert_eq!(segs[1].seg_type, "at");
        assert_eq!(segs[1].data.get("qq").unwrap(), "12345");
        assert_eq!(segs[2].data.get("text").unwrap(), " x");

        let segs = parse_mention_segments("name@12345");
        assert_eq!(segs.len(), 1);
        assert_eq!(segs[0].seg_type, "text");
        assert_eq!(segs[0].data.get("text").unwrap(), "name@12345");

        let segs = parse_mention_segments("中文@12345。");
        assert_eq!(segs[1].seg_type, "at");
        assert_eq!(segs[2].data.get("text").unwrap(), "。");

        let segs = parse_mention_segments("@123");
        assert_eq!(segs.len(), 1);
        assert_eq!(segs[0].data.get("text").unwrap(), "@123");
        assert!(parse_mention_segments("").is_empty());
    }

    #[test]
    fn judge_rating_parsing() {
        assert_eq!(parse_judge_rating("2").unwrap(), 2);
        assert_eq!(parse_judge_rating("评级：3级").unwrap(), 3);
        assert_eq!(parse_judge_rating("0").unwrap(), 0);
        assert_eq!(parse_judge_rating("答案 2 分").unwrap(), 2);
        assert!(parse_judge_rating("").is_err());
        assert!(parse_judge_rating("42").is_err());
        assert!(parse_judge_rating("10").is_err());
        assert!(parse_judge_rating("5").is_err());
    }

    #[test]
    fn paragraphs_and_trigger_merge() {
        assert_eq!(
            split_paragraphs("第一段\n\n 第二段 \n \n\n第三段"),
            vec!["第一段", "第二段", "第三段"]
        );
        let a = model::Trigger {
            reason: model::TRIGGER_KEYWORD.to_string(),
            hint: "hint".to_string(),
            trigger_message_id: 10,
            sender_id: 1,
            ..Default::default()
        };
        let b = model::Trigger {
            reason: model::TRIGGER_MENTION.to_string(),
            trigger_message_id: 20,
            sender_id: 2,
            ..Default::default()
        };
        assert!(mergeable_triggers(&a, &b));
        let merged = merge_triggers(&a, &b);
        assert_eq!(merged.reason, model::TRIGGER_MENTION);
        assert_eq!(merged.trigger_message_id, 20);
        assert_eq!(merged.sender_id, 2);
        let merged = merge_triggers(&b, &a);
        assert_eq!(merged.reason, model::TRIGGER_MENTION);
        assert_eq!(merged.trigger_message_id, 20);
        assert_eq!(merged.sender_id, 1);
        let pro = model::Trigger {
            reason: model::TRIGGER_PROBABILITY.to_string(),
            ..Default::default()
        };
        assert!(!mergeable_triggers(&pro, &a));
        assert!(!mergeable_triggers(&a, &pro));
    }

    #[test]
    fn strip_wake_prefix_removes_prefix_text_and_parts() {
        let mut p = Parsed {
            parts: vec![model::Part::text("mebot: 在吗")],
            text: "mebot: 在吗".to_string(),
            ..Default::default()
        };
        assert!(strip_wake_prefix(&mut p, &["mebot:".to_string()]));
        assert_eq!(p.text, "在吗");
        assert!(!strip_wake_prefix(&mut p, &["mebot:".to_string()]));
        assert!(!strip_wake_prefix(&mut p, &["".to_string()]));
    }

    #[test]
    fn group_trigger_reason_priorities() {
        let dir = tempfile::tempdir().unwrap();
        let st = Store::open(&dir.path().join("db.sqlite")).unwrap();
        let session = st.ensure_session(model::CHAT_GROUP, 1, "g").unwrap();
        let mut bot_msg = model::Message {
            session_id: session.id.clone(),
            role: model::ROLE_ASSISTANT.to_string(),
            platform_message_id: Some(777),
            parts: vec![model::Part::text("bot")],
            ..Default::default()
        };
        st.insert_message_with_images(&mut bot_msg, &[]).unwrap();
        let mut cfg = config::Config::default();
        cfg.groups.triggers.keywords = vec!["关键词".to_string()];
        let make = |parts: Vec<model::Part>, text: &str, sender: i64| Parsed {
            event: Event {
                self_id: Int64(999),
                message_id: Int64(1),
                ..Default::default()
            },
            sender_id: sender,
            text: text.to_string(),
            parts,
            kind: model::CHAT_GROUP.to_string(),
            peer_id: 1,
            message_id: 1,
            ..Default::default()
        };
        let p = make(vec![model::Part::at(999, "")], "", 42);
        assert_eq!(
            group_trigger_reason(&st, &cfg, &session.id, &p, false).0,
            model::TRIGGER_MENTION
        );
        let p = make(vec![model::Part::reply(777)], "", 42);
        assert_eq!(
            group_trigger_reason(&st, &cfg, &session.id, &p, false).0,
            model::TRIGGER_REPLY_TO_BOT
        );
        let p = make(vec![model::Part::text("这里有关键词")], "这里有关键词", 42);
        let (reason, hint) = group_trigger_reason(&st, &cfg, &session.id, &p, false);
        assert_eq!(reason, model::TRIGGER_KEYWORD);
        assert!(hint.contains("关键词"));
        let p = make(vec![model::Part::text("在吗")], "在吗", 42);
        assert_eq!(
            group_trigger_reason(&st, &cfg, &session.id, &p, true).0,
            model::TRIGGER_WAKE_PREFIX
        );
        let p = make(vec![model::Part::at(999, "")], "", 999);
        assert_eq!(
            group_trigger_reason(&st, &cfg, &session.id, &p, false).0,
            ""
        );
        let p = make(vec![model::Part::text("这里有关键词")], "这里有关键词", 42);
        assert_eq!(
            group_trigger_reason(&st, &cfg, &session.id, &p, true).0,
            model::TRIGGER_WAKE_PREFIX
        );
    }
}
