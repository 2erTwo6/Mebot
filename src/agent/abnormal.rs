//! 异常退出任务的幂等补救：补写 transcript 中断消息并通知前台。

use super::*;
use crate::llm::{self, Content, Message as LlmMessage};
use crate::model::Task;
use crate::util::{now_ms, short_id};
use anyhow::Result;
use tracing::{error, warn};

/// 异常任务 transcript 末尾追加的用户消息；强调状态未知。
pub(crate) const ABNORMAL_INTERRUPTION_MESSAGE: &str = "任务被异常原因打断，当前状态不明";

impl Manager {
    /// 启动时与调度循环中调用；幂等地补写中断消息并通知前台。
    pub async fn reconcile_abnormal_tasks(self: &Arc<Self>) {
        let tasks = match self.store.list_abnormal_tasks() {
            Ok(t) => t,
            Err(e) => {
                error!(error = %e, "list abnormal tasks");
                return;
            }
        };
        for task in tasks {
            self.handle_abnormal_task(&task).await;
        }
    }

    pub(crate) async fn handle_abnormal_task(self: &Arc<Self>, task: &Task) {
        let _guard = self.abnormal_mu.lock().await;
        let fresh = match self.store.get_task(&task.id) {
            Ok(Some(t)) => t,
            Ok(None) => return,
            Err(e) => {
                error!(task = %task.id, error = %e, "load abnormal task");
                return;
            }
        };
        if fresh.status != model::TASK_ABNORMAL {
            return;
        }
        if fresh.interruption_notice_at == 0 {
            if let Err(e) = self.append_interruption_message(&fresh) {
                error!(task = %fresh.id, error = %e, "append abnormal task interruption");
            }
        }
        if fresh.abnormal_notified_at != 0 {
            return;
        }
        if !self.is_ready() {
            return;
        }
        if self.notify(&fresh.session_id, &abnormal_task_notice(&fresh)) {
            if let Err(e) = self.store.mark_task_abnormal_notified(&fresh.id, now_ms()) {
                error!(task = %fresh.id, error = %e, "mark abnormal task notified");
            }
        }
    }

    fn append_interruption_message(&self, task: &Task) -> Result<()> {
        let (mut run_id, transcript) = self.store.latest_agent_run(&task.id)?;
        let mut messages: Vec<LlmMessage> = if transcript.trim().is_empty() {
            Vec::new()
        } else {
            match serde_json::from_str::<Vec<LlmMessage>>(&transcript) {
                Ok(m) => m,
                Err(e) => {
                    warn!(task = %task.id, run = %run_id, error = %e, "decode abnormal task transcript");
                    Vec::new()
                }
            }
        };
        if messages.is_empty() {
            messages = self.worker_messages(
                &self.cfg.agent.workspace.join(&task.id),
                &task.title,
                &task.instructions,
            );
        }
        if run_id.is_empty() {
            run_id = Uuid::new_v4().to_string();
            self.store.create_agent_run(
                &run_id,
                &task.session_id,
                &task.id,
                "worker",
                self.worker.model(),
                now_ms(),
            )?;
        }
        if !last_message_is_interruption(&messages) {
            messages.push(llm::user_text(ABNORMAL_INTERRUPTION_MESSAGE));
        }
        let body = serde_json::to_string(&messages)?;
        self.store.save_agent_run_transcript(&run_id, &body, 0, 0)?;
        self.store.mark_task_interruption_notice(&task.id, now_ms())
    }
}

fn last_message_is_interruption(messages: &[LlmMessage]) -> bool {
    let Some(last) = messages.last() else {
        return false;
    };
    if last.role != "user" {
        return false;
    }
    let text = match &last.content {
        Content::Text(t) => t.clone(),
        Content::Parts(parts) => parts
            .iter()
            .filter_map(|p| p.text.as_deref())
            .collect::<Vec<_>>()
            .join(""),
    };
    text.trim() == ABNORMAL_INTERRUPTION_MESSAGE
}

/// 给前台的异常任务提醒文案。
pub(crate) fn abnormal_task_notice(task: &Task) -> String {
    let reason = if task.error.trim().is_empty() {
        "未知原因"
    } else {
        task.error.trim()
    };
    format!(
        "[异常任务] #{}《{}》\n任务异常退出，当前状态不明。\n原因：{}\n该任务可能已经产生了部分副作用。请提醒用户检查任务结果，不要把任务当成已完成或未执行。",
        short_id(&task.id),
        task.title,
        reason
    )
}
