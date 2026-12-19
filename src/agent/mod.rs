//! 私聊 frontdesk / worker 架构、任务槽位与定时调度。

mod abnormal;
mod delivery;
mod execscope;
mod frontdesk;
mod schedule_tool;
mod scheduler;
mod worker;

use crate::config::Config;
use crate::llm::{Client as LlmClient, Message as LlmMessage, Usage};
use crate::model::{self, Message, Session, Task};
use crate::onebot::OneBotApi;
use crate::store::Store;
use crate::util::{now_ms, short_id};
use crate::websearch;
use anyhow::Result;
use futures_util::future::BoxFuture;
use std::collections::{HashMap, VecDeque};
use std::fs;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;
use tokio::sync::{mpsc, oneshot, watch, Notify};
use tokio::task::JoinHandle;
use tokio_util::sync::CancellationToken;
use tracing::{error, info, warn};
use uuid::Uuid;

pub type AgentControlFuture = BoxFuture<'static, Result<(), String>>;
pub type AgentControlFn = Box<dyn FnOnce() -> AgentControlFuture + Send>;

pub(crate) struct PendingAsk {
    pub session_id: String,
    pub sender: Mutex<Option<oneshot::Sender<String>>>,
}

impl PendingAsk {
    pub fn with_sender(session_id: &str, tx: oneshot::Sender<String>) -> Self {
        Self {
            session_id: session_id.to_string(),
            sender: Mutex::new(Some(tx)),
        }
    }

    pub fn deliver(&self, answer: String) {
        if let Some(tx) = self.sender.lock().unwrap().take() {
            let _ = tx.send(answer);
        }
    }
}

enum Turn {
    User { message_id: i64 },
    Notice { text: String },
    Control(AgentControlFn),
}

struct SessionWorker {
    session_id: String,
    tx: mpsc::Sender<Turn>,
    busy: Mutex<bool>,
}

#[derive(Clone, Debug, Default)]
pub(crate) struct DispatchOptions {
    pub schedule_id: String,
    pub scheduled_for: i64,
    pub report_at: i64,
}

struct InterjectState {
    queue: VecDeque<String>,
    accepting: bool,
}

enum InterjectError {
    Inactive,
    Full,
}

/// 一个内存中的任务执行句柄。
pub(crate) struct TaskRun {
    pub task: Mutex<Task>,
    pub session_id: String,
    pub workspace: PathBuf,
    pub run_id: Mutex<String>,
    pub ctx: Mutex<Option<CancellationToken>>,
    interject: Mutex<InterjectState>,
    interject_notify: Notify,
    done_tx: watch::Sender<bool>,
}

impl TaskRun {
    fn new(task: &Task, workspace: PathBuf) -> Self {
        let (done_tx, _) = watch::channel(false);
        Self {
            task: Mutex::new(task.clone()),
            session_id: task.session_id.clone(),
            workspace,
            run_id: Mutex::new(String::new()),
            ctx: Mutex::new(None),
            interject: Mutex::new(InterjectState {
                queue: VecDeque::new(),
                accepting: true,
            }),
            interject_notify: Notify::new(),
            done_tx,
        }
    }

    pub fn task_snapshot(&self) -> Task {
        self.task.lock().unwrap().clone()
    }

    pub fn task_id(&self) -> String {
        self.task.lock().unwrap().id.clone()
    }

    pub fn set_ctx(&self, token: CancellationToken) {
        *self.ctx.lock().unwrap() = Some(token);
    }

    pub fn ctx_token(&self) -> Option<CancellationToken> {
        self.ctx.lock().unwrap().clone()
    }

    fn push_interject(&self, message: String) -> std::result::Result<(), InterjectError> {
        let mut state = self.interject.lock().unwrap();
        if !state.accepting {
            return Err(InterjectError::Inactive);
        }
        if state.queue.len() >= 16 {
            return Err(InterjectError::Full);
        }
        state.queue.push_back(message);
        drop(state);
        self.interject_notify.notify_one();
        Ok(())
    }

    pub fn drain_interject(&self) -> Vec<String> {
        let mut state = self.interject.lock().unwrap();
        state.queue.drain(..).collect()
    }

    /// 若没有待处理插话则原子关闭接收闸门；否则取出全部插话。
    fn finish_interject_loop_either_drains(&self) -> (Vec<String>, bool) {
        let mut state = self.interject.lock().unwrap();
        if !state.queue.is_empty() {
            return (state.queue.drain(..).collect(), false);
        }
        state.accepting = false;
        (Vec::new(), true)
    }

    fn stop_interject(&self) {
        self.interject.lock().unwrap().accepting = false;
    }

    fn mark_done(&self) {
        let _ = self.done_tx.send(true);
    }

    fn done_subscribe(&self) -> watch::Receiver<bool> {
        self.done_tx.subscribe()
    }
}

struct ScheduleFailure {
    first: i64,
    attempts: i32,
    #[allow(dead_code)]
    last: String,
}

pub struct Manager {
    pub store: Arc<Store>,
    pub cfg: Arc<Config>,
    pub frontdesk: Arc<LlmClient>,
    pub worker: Arc<LlmClient>,
    pub search: Mutex<Option<Arc<websearch::Client>>>,
    pub skills_dir: Mutex<String>,
    pub api: Arc<dyn OneBotApi>,
    sessions: Mutex<HashMap<String, Arc<SessionWorker>>>,
    runs: Mutex<HashMap<String, Arc<TaskRun>>>,
    asks: Mutex<HashMap<String, Arc<PendingAsk>>>,
    closed: AtomicBool,
    pub token: CancellationToken,
    handles: Mutex<Vec<JoinHandle<()>>>,
    ready: Mutex<Option<Arc<dyn Fn() -> bool + Send + Sync>>>,
    pub(crate) bash_scope: execscope::BashScope,
    pub(crate) bash_mem_max: i64,
    pub(crate) abnormal_mu: tokio::sync::Mutex<()>,
    pub(crate) sched_mu: tokio::sync::Mutex<()>,
    sched_fail: Mutex<HashMap<String, ScheduleFailure>>,
    started: AtomicBool,
}

impl Manager {
    pub fn new(
        store: Arc<Store>,
        cfg: Arc<Config>,
        frontdesk: Arc<LlmClient>,
        worker: Arc<LlmClient>,
        api: Arc<dyn OneBotApi>,
    ) -> Arc<Self> {
        let bash_mem_max = execscope::resolve_bash_memory_max(cfg.agent.bash_memory_max);
        let bash_scope = execscope::BashScope::probe(bash_mem_max);
        Arc::new(Self {
            store,
            cfg,
            frontdesk,
            worker,
            search: Mutex::new(None),
            skills_dir: Mutex::new(String::new()),
            api,
            sessions: Mutex::new(HashMap::new()),
            runs: Mutex::new(HashMap::new()),
            asks: Mutex::new(HashMap::new()),
            closed: AtomicBool::new(false),
            token: CancellationToken::new(),
            handles: Mutex::new(Vec::new()),
            ready: Mutex::new(None),
            bash_scope,
            bash_mem_max,
            abnormal_mu: tokio::sync::Mutex::new(()),
            sched_mu: tokio::sync::Mutex::new(()),
            sched_fail: Mutex::new(HashMap::new()),
            started: AtomicBool::new(false),
        })
    }

    pub fn set_web_search(&self, client: Arc<websearch::Client>) {
        *self.search.lock().unwrap() = Some(client);
    }

    pub fn set_skills_dir(&self, dir: &str) {
        *self.skills_dir.lock().unwrap() = dir.to_string();
    }

    /// 让前台系统提示词中的状态说明使用同步函数（例如 OneBot 连接状态）。
    pub fn set_ready_check(&self, check: Arc<dyn Fn() -> bool + Send + Sync>) {
        *self.ready.lock().unwrap() = Some(check);
    }

    fn is_ready(&self) -> bool {
        match self.ready.lock().unwrap().clone() {
            Some(f) => f(),
            None => true,
        }
    }

    /// 启动调度循环并创建工作目录。
    pub fn start(self: &Arc<Self>) {
        if self.started.swap(true, Ordering::SeqCst) {
            return;
        }
        let _ = fs::create_dir_all(&self.cfg.agent.workspace);
        let _ = fs::create_dir_all(&self.cfg.agent.outbox);
        let me = self.clone();
        let handle = tokio::spawn(async move {
            me.schedule_loop().await;
        });
        self.handles.lock().unwrap().push(handle);
    }

    /// 取消正在运行的任务并等待后台 goroutine 结束。
    pub async fn close(&self) {
        if self.closed.swap(true, Ordering::SeqCst) {
            return;
        }
        self.token.cancel();
        let handles: Vec<JoinHandle<()>> = {
            let mut h = self.handles.lock().unwrap();
            h.drain(..).collect()
        };
        for h in handles {
            let _ = h.await;
        }
    }

    // ------------------------------------------------------------------
    // Per-session serial worker
    // ------------------------------------------------------------------

    fn ensure_worker(self: &Arc<Self>, session_id: &str) -> Option<Arc<SessionWorker>> {
        if self.closed.load(Ordering::SeqCst) {
            return None;
        }
        let mut sessions = self.sessions.lock().unwrap();
        if let Some(w) = sessions.get(session_id) {
            return Some(w.clone());
        }
        let (tx, rx) = mpsc::channel(32);
        let worker = Arc::new(SessionWorker {
            session_id: session_id.to_string(),
            tx,
            busy: Mutex::new(false),
        });
        sessions.insert(session_id.to_string(), worker.clone());
        drop(sessions);
        let manager = self.clone();
        let loop_worker = worker.clone();
        let handle = tokio::spawn(async move {
            run_session_worker(manager, loop_worker, rx).await;
        });
        self.handles.lock().unwrap().push(handle);
        Some(worker)
    }

    fn enqueue(&self, w: &SessionWorker, turn: Turn) -> bool {
        match w.tx.try_send(turn) {
            Ok(()) => true,
            Err(mpsc::error::TrySendError::Full(_)) => {
                warn!(session = %w.session_id, "private session queue full; dropping turn");
                false
            }
            Err(mpsc::error::TrySendError::Closed(_)) => false,
        }
    }

    /// 为一个私聊用户轮次预留前台。正在生成时返回 false。
    pub fn try_begin_user(self: &Arc<Self>, session_id: &str) -> bool {
        let Some(w) = self.ensure_worker(session_id) else {
            return false;
        };
        let mut busy = w.busy.lock().unwrap();
        if *busy {
            return false;
        }
        *busy = true;
        true
    }

    /// 释放预留（入库失败、仅媒体确认或没有生成时调用）。
    pub fn release_user(&self, session_id: &str) {
        let w = self.sessions.lock().unwrap().get(session_id).cloned();
        if let Some(w) = w {
            *w.busy.lock().unwrap() = false;
        }
    }

    fn notify(self: &Arc<Self>, session_id: &str, text: &str) -> bool {
        if text.trim().is_empty() {
            return false;
        }
        let Some(w) = self.ensure_worker(session_id) else {
            return false;
        };
        if !self.enqueue(
            &w,
            Turn::Notice {
                text: text.to_string(),
            },
        ) {
            warn!(session = session_id, "task notice dropped");
            return false;
        }
        true
    }

    pub fn submit_user(self: &Arc<Self>, session: &Session, msg: &Message) -> bool {
        if msg.id == 0 {
            return false;
        }
        let Some(w) = self.ensure_worker(&session.id) else {
            return false;
        };
        self.enqueue(&w, Turn::User { message_id: msg.id })
    }

    pub fn submit_control(self: &Arc<Self>, session_id: &str, control: AgentControlFn) {
        if let Some(w) = self.ensure_worker(session_id) {
            self.enqueue(&w, Turn::Control(control));
        }
    }

    // ------------------------------------------------------------------
    // Tasks
    // ------------------------------------------------------------------

    pub fn dispatch(
        self: &Arc<Self>,
        session: &Session,
        title: &str,
        instructions: &str,
    ) -> std::result::Result<Task, String> {
        self.dispatch_with_options(session, title, instructions, DispatchOptions::default())
    }

    pub(crate) fn dispatch_with_options(
        self: &Arc<Self>,
        session: &Session,
        title: &str,
        instructions: &str,
        opts: DispatchOptions,
    ) -> std::result::Result<Task, String> {
        let mut title = title.trim().to_string();
        if title.is_empty() {
            title = "未命名任务".to_string();
        }
        let instructions = instructions.trim().to_string();
        if instructions.is_empty() {
            return Err("任务提示词不能为空".to_string());
        }
        if self.closed.load(Ordering::SeqCst) {
            return Err("mebot 正在关闭".to_string());
        }
        let now = now_ms();
        let task = Task {
            id: Uuid::new_v4().to_string(),
            session_id: session.id.clone(),
            title,
            instructions,
            status: model::TASK_RUNNING.to_string(),
            schedule_id: opts.schedule_id,
            scheduled_for: opts.scheduled_for,
            report_at: opts.report_at,
            created_at: now,
            started_at: now,
            ..Default::default()
        };
        let workspace = self.cfg.agent.workspace.join(&task.id);
        let tr = Arc::new(TaskRun::new(&task, workspace));
        {
            let mut runs = self.runs.lock().unwrap();
            if runs.len() >= self.cfg.agent.max_parallel_tasks as usize {
                let n = runs.len();
                return Err(format!("后台任务已满（{} 个在跑），等一个结束再派", n));
            }
            runs.insert(task.id.clone(), tr.clone());
        }
        let mut created = task.clone();
        if let Err(e) = self.store.create_task(&mut created) {
            self.runs.lock().unwrap().remove(&task.id);
            tr.stop_interject();
            tr.mark_done();
            return Err(e.to_string());
        }
        self.spawn_execute(tr, None);
        Ok(task)
    }

    fn spawn_execute(self: &Arc<Self>, tr: Arc<TaskRun>, bootstrap: Option<Vec<LlmMessage>>) {
        let manager = self.clone();
        let handle = tokio::spawn(async move {
            manager.execute_inner(tr.clone(), bootstrap).await;
            manager.finish_run(&tr);
        });
        let mut handles = self.handles.lock().unwrap();
        handles.retain(|h| !h.is_finished());
        handles.push(handle);
    }

    fn finish_run(&self, tr: &TaskRun) {
        let task_id = tr.task_id();
        tr.stop_interject();
        self.runs.lock().unwrap().remove(&task_id);
        tr.mark_done();
    }

    pub(crate) fn cleanup_failed_run(&self, tr: &Arc<TaskRun>) {
        self.runs.lock().unwrap().remove(&tr.task_id());
        tr.stop_interject();
        tr.mark_done();
    }

    async fn execute_inner(self: &Arc<Self>, tr: Arc<TaskRun>, bootstrap: Option<Vec<LlmMessage>>) {
        let task = tr.task_snapshot();
        if let Err(e) = fs::create_dir_all(&tr.workspace) {
            error!(task = %task.id, error = %e, "create task workspace");
            self.close_task(
                &tr,
                model::TASK_ABNORMAL,
                "",
                &format!("创建工作目录失败: {}", e),
            )
            .await;
            return;
        }
        let run_token = self.token.child_token();
        let timeout_ms = self.cfg.agent.task_timeout.0;
        let timeout_handle = if timeout_ms > 0 {
            let t = run_token.clone();
            let d = Duration::from_millis(timeout_ms as u64);
            Some(tokio::spawn(async move {
                tokio::select! {
                    _ = t.cancelled() => {}
                    _ = tokio::time::sleep(d) => t.cancel(),
                }
            }))
        } else {
            None
        };
        tr.set_ctx(run_token);
        let run_id = Uuid::new_v4().to_string();
        if let Err(e) = self.store.create_agent_run(
            &run_id,
            &tr.session_id,
            &task.id,
            "worker",
            self.worker.model(),
            now_ms(),
        ) {
            error!(task = %task.id, error = %e, "create worker run");
            self.close_task(
                &tr,
                model::TASK_ABNORMAL,
                "",
                &format!("创建任务执行记录失败: {}", e),
            )
            .await;
            return;
        }
        *tr.run_id.lock().unwrap() = run_id.clone();
        let messages = match bootstrap {
            Some(m) => m,
            None => self.worker_messages(&tr.workspace, &task.title, &task.instructions),
        };
        self.persist_run_progress(&tr, &messages, &Usage::default());
        let (text, messages, usage, run_err) = self
            .run_worker(&tr, messages, self.cfg.agent.max_steps)
            .await;
        if let Some(h) = timeout_handle {
            h.abort();
        }
        let (status, err_text) = match run_err {
            None => (model::TASK_FINISHED, String::new()),
            Some(e) => (model::TASK_ABNORMAL, e),
        };
        self.close_task_with_run(
            &tr,
            &run_id,
            status,
            &text,
            &err_text,
            &usage,
            Some(messages),
        )
        .await;
    }

    async fn close_task(
        self: &Arc<Self>,
        tr: &Arc<TaskRun>,
        status: &str,
        text: &str,
        err_text: &str,
    ) {
        self.close_task_with_run(tr, "", status, text, err_text, &Usage::default(), None)
            .await;
    }

    #[allow(clippy::too_many_arguments)]
    async fn close_task_with_run(
        self: &Arc<Self>,
        tr: &Arc<TaskRun>,
        run_id: &str,
        status: &str,
        text: &str,
        err_text: &str,
        usage: &Usage,
        transcript: Option<Vec<LlmMessage>>,
    ) {
        let task_id = tr.task_id();
        let result_text =
            if text.trim().is_empty() && status == model::TASK_FINISHED && err_text.is_empty() {
                "任务结束，但没有返回报告。".to_string()
            } else {
                text.to_string()
            };
        if !run_id.is_empty() {
            let body = transcript
                .as_ref()
                .and_then(|m| serde_json::to_string(m).ok())
                .unwrap_or_else(|| "null".to_string());
            if let Err(e) = self.store.finish_agent_run(
                run_id,
                status,
                &body,
                err_text,
                usage.prompt_tokens,
                usage.completion_tokens,
            ) {
                error!(task = %task_id, error = %e, "finish worker run");
            }
        }
        if let Err(e) = self
            .store
            .finish_task(&task_id, status, &result_text, err_text, &[])
        {
            error!(task = %task_id, error = %e, "finish task");
        }
        {
            let mut t = tr.task.lock().unwrap();
            t.status = status.to_string();
            t.result = result_text.clone();
            t.error = err_text.to_string();
            t.finished_at = now_ms();
        }
        if status == model::TASK_ABNORMAL {
            let t = tr.task_snapshot();
            self.handle_abnormal_task(&t).await;
            return;
        }
        let t = tr.task_snapshot();
        let notice = task_notice(&t, status, &result_text, err_text);
        self.deliver_task_notice(tr, &notice).await;
    }

    /// 任务结束/异常通知交给前台；带汇报偏移的定时任务会延后。
    async fn deliver_task_notice(self: &Arc<Self>, tr: &Arc<TaskRun>, text: &str) {
        let _guard = self.sched_mu.lock().await;
        let now = now_ms();
        {
            let mut task = tr.task.lock().unwrap();
            task.finished_at = now;
            if task.report_at > now {
                info!(task = %task.id, schedule = %task.schedule_id, report_at = task.report_at, "scheduled task report delayed");
                return;
            }
        }
        let task = tr.task_snapshot();
        if !task.schedule_id.is_empty() && task.reported_at == 0 {
            if let Ok(Some(fresh)) = self.store.get_task(&task.id) {
                if fresh.reported_at != 0 {
                    return;
                }
            }
        }
        if !self.notify(&tr.session_id, text) {
            warn!(task = %task.id, session = %tr.session_id, "task notice not enqueued");
            return;
        }
        if !task.schedule_id.is_empty() {
            match self.store.mark_task_reported(&task.id, now) {
                Ok(()) => {
                    tr.task.lock().unwrap().reported_at = now;
                }
                Err(e) => error!(task = %task.id, error = %e, "mark task reported"),
            }
        }
    }

    pub fn answer_task(
        &self,
        session_id: &str,
        task_id: &str,
        answer: &str,
    ) -> std::result::Result<(), String> {
        let answer = answer.trim();
        if answer.is_empty() {
            return Err("答案不能为空".to_string());
        }
        let pa = self.asks.lock().unwrap().get(task_id).cloned();
        let Some(pa) = pa else {
            return Err("没有等待回答的询问".to_string());
        };
        if pa.session_id != session_id {
            return Err("没有等待回答的询问".to_string());
        }
        pa.deliver(answer.to_string());
        Ok(())
    }

    /// 给后台任务传话。运行中立即入队；已结束则带原 transcript 和工作区续跑。
    pub async fn interject(
        self: &Arc<Self>,
        session_id: &str,
        task_id: &str,
        message: &str,
    ) -> std::result::Result<(), String> {
        let message = message.trim().to_string();
        if message.is_empty() {
            return Err("插话不能为空".to_string());
        }
        let Some(t) = self.store.get_task(task_id).map_err(|e| e.to_string())? else {
            return Err("任务不存在".to_string());
        };
        if t.session_id != session_id {
            return Err("任务不存在".to_string());
        }
        loop {
            let tr = self.runs.lock().unwrap().get(task_id).cloned();
            let Some(tr) = tr else {
                break;
            };
            match tr.push_interject(message.clone()) {
                Ok(()) => return Ok(()),
                Err(InterjectError::Full) => return Err("插话队列已满，稍后再试".to_string()),
                Err(InterjectError::Inactive) => {
                    let mut done = tr.done_subscribe();
                    if *done.borrow() {
                        continue;
                    }
                    tokio::select! {
                        _ = self.token.cancelled() => return Err("mebot 正在关闭".to_string()),
                        r = done.changed() => {
                            if r.is_err() {
                                continue;
                            }
                        }
                    }
                }
            }
        }
        let Some(fresh) = self.store.get_task(task_id).map_err(|e| e.to_string())? else {
            return Err("任务不存在".to_string());
        };
        if fresh.session_id != session_id {
            return Err("任务不存在".to_string());
        }
        match fresh.status.as_str() {
            model::TASK_FINISHED | model::TASK_ABNORMAL => self.resume_task(fresh, &message).await,
            model::TASK_RUNNING => Err("任务正在收尾，请稍后再试".to_string()),
            _ => Err(format!("任务状态为 {}，无法插话", fresh.status)),
        }
    }

    async fn resume_task(
        self: &Arc<Self>,
        task: Task,
        message: &str,
    ) -> std::result::Result<(), String> {
        let mut task = task;
        let _abnormal_guard = if task.status == model::TASK_ABNORMAL {
            let guard = self.abnormal_mu.lock().await;
            let Some(fresh) = self.store.get_task(&task.id).map_err(|e| e.to_string())? else {
                return Err("任务不存在".to_string());
            };
            if fresh.session_id != task.session_id {
                return Err("任务不存在".to_string());
            }
            if fresh.status != model::TASK_ABNORMAL && fresh.status != model::TASK_FINISHED {
                return Err("任务状态已变化，无法插话".to_string());
            }
            task = fresh;
            Some(guard)
        } else {
            None
        };

        if self.closed.load(Ordering::SeqCst) {
            return Err("mebot 正在关闭".to_string());
        }
        {
            let runs = self.runs.lock().unwrap();
            if let Some(existing) = runs.get(&task.id).cloned() {
                drop(runs);
                return match existing.push_interject(message.to_string()) {
                    Ok(()) => Ok(()),
                    Err(_) => Err("任务正在收尾，请稍后再试".to_string()),
                };
            }
            if runs.len() >= self.cfg.agent.max_parallel_tasks as usize {
                let n = runs.len();
                return Err(format!("后台任务已满（{} 个在跑），等一个结束再插话", n));
            }
        }
        let workspace = self.cfg.agent.workspace.join(&task.id);
        let tr = Arc::new(TaskRun::new(&task, workspace));
        self.runs
            .lock()
            .unwrap()
            .insert(task.id.clone(), tr.clone());

        let mut task_messages = match self.resume_messages(&task) {
            Ok(m) => m,
            Err(e) => {
                self.cleanup_failed_run(&tr);
                return Err(e.to_string());
            }
        };
        task_messages.push(crate::llm::user_text(format!("[前台插话]\n{}", message)));
        if let Err(e) = self.store.resume_task(&task.id) {
            self.cleanup_failed_run(&tr);
            return Err(e.to_string());
        }
        task.status = model::TASK_RUNNING.to_string();
        task.result.clear();
        task.error.clear();
        task.artifacts.clear();
        task.finished_at = 0;
        task.reported_at = 0;
        task.interruption_notice_at = 0;
        task.abnormal_notified_at = 0;
        *tr.task.lock().unwrap() = task.clone();
        self.spawn_execute(tr, Some(task_messages));
        Ok(())
    }

    fn resume_messages(&self, task: &Task) -> Result<Vec<LlmMessage>> {
        let (_, transcript) = self.store.latest_agent_run(&task.id)?;
        if !transcript.trim().is_empty() {
            if let Ok(messages) = serde_json::from_str::<Vec<LlmMessage>>(&transcript) {
                if !messages.is_empty() {
                    return Ok(messages);
                }
            }
            warn!(task = %task.id, "decode resumed worker transcript; starting from original task context");
        }
        Ok(self.worker_messages(
            &self.cfg.agent.workspace.join(&task.id),
            &task.title,
            &task.instructions,
        ))
    }

    pub fn find_task(
        &self,
        session_id: &str,
        reference: &str,
    ) -> std::result::Result<Task, String> {
        let r = reference.trim().trim_start_matches('#').trim();
        if r.is_empty() {
            return Err("任务 id 为空".to_string());
        }
        if let Ok(Some(t)) = self.store.get_task(r) {
            if t.session_id == session_id {
                return Ok(t);
            }
        }
        let tasks = self
            .store
            .list_tasks(session_id, 100)
            .map_err(|e| e.to_string())?;
        for t in tasks {
            if t.id.starts_with(r) {
                return Ok(t);
            }
        }
        Err("任务不存在".to_string())
    }
}

async fn run_session_worker(
    manager: Arc<Manager>,
    worker: Arc<SessionWorker>,
    mut rx: mpsc::Receiver<Turn>,
) {
    loop {
        let turn = tokio::select! {
            _ = manager.token.cancelled() => break,
            t = rx.recv() => match t {
                Some(t) => t,
                None => break,
            },
        };
        match turn {
            Turn::User { message_id } => manager.handle_user_turn(&worker, message_id).await,
            Turn::Notice { text } => manager.handle_notice_turn(&worker, &text).await,
            Turn::Control(control) => {
                if let Err(e) = control().await {
                    error!(session = %worker.session_id, error = %e, "private control failed");
                }
            }
        }
    }
}

/// 构造任务完成通知文本。
pub(crate) fn task_notice(t: &Task, status: &str, text: &str, err_text: &str) -> String {
    let mut b = String::new();
    if !t.schedule_id.is_empty() {
        b.push_str(&format!("[定时任务] #{}《{}》\n", short_id(&t.id), t.title));
        if t.scheduled_for > 0 {
            b.push_str(&format!(
                "计划执行：{}\n",
                crate::util::format_ms(t.scheduled_for)
            ));
        }
        if t.finished_at > 0 {
            b.push_str(&format!(
                "完成时间：{}\n",
                crate::util::format_ms(t.finished_at)
            ));
        }
        b.push_str("最终报告：\n");
    } else {
        b.push_str(&format!(
            "[任务{}] #{}《{}》\n",
            status_word(status),
            short_id(&t.id),
            t.title
        ));
        b.push_str("最终报告：\n");
    }
    if !text.trim().is_empty() {
        b.push_str(text);
        b.push('\n');
    }
    if !err_text.is_empty() {
        b.push_str(&format!("错误：{}\n", err_text));
    }
    b.push_str("你可以直接回复用户，或用 send_file 交付产物。");
    b
}

pub(crate) fn status_word(status: &str) -> &'static str {
    match status {
        model::TASK_RUNNING => "进行中",
        model::TASK_ABNORMAL => "异常退出",
        _ => "已结束",
    }
}
