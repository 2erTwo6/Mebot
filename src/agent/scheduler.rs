//! 定时任务调度循环与延迟汇报。

use super::*;
use crate::model::ScheduledTask;
use crate::schedule;
use crate::util::{datetime_in, short_id};
use chrono::{DateTime, Duration as ChronoDuration, Utc};
use chrono_tz::Tz;
use tracing::{error, info, warn};

const SCHEDULE_TICK_INTERVAL: Duration = Duration::from_secs(15);
const SCHEDULE_RETRY_WINDOW_MS: i64 = 3600 * 1000;
const SCHEDULE_BATCH: i64 = 20;
const REPORT_BATCH: i64 = 50;

impl Manager {
    pub(super) async fn schedule_loop(self: Arc<Self>) {
        let mut interval = tokio::time::interval(SCHEDULE_TICK_INTERVAL);
        interval.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
        interval.tick().await;
        loop {
            tokio::select! {
                _ = self.token.cancelled() => return,
                _ = interval.tick() => {}
            }
            let now = Utc::now().with_timezone(&self.cfg.location());
            self.scheduler_tick(now).await;
        }
    }

    /// 触发到期规则并释放到期的延迟汇报。
    pub async fn scheduler_tick(self: &Arc<Self>, now: DateTime<Tz>) {
        let _guard = self.sched_mu.lock().await;
        if self.token.is_cancelled() {
            return;
        }
        self.run_due_schedules(now).await;
        self.deliver_due_reports(now).await;
        self.reconcile_abnormal_tasks().await;
    }

    async fn run_due_schedules(self: &Arc<Self>, now: DateTime<Tz>) {
        let due = match self
            .store
            .list_due_scheduled_tasks(now.timestamp_millis(), SCHEDULE_BATCH)
        {
            Ok(d) => d,
            Err(e) => {
                error!(error = %e, "list due scheduled tasks");
                return;
            }
        };
        for s in due {
            self.start_scheduled_task(now, &s).await;
        }
    }

    async fn start_scheduled_task(self: &Arc<Self>, now: DateTime<Tz>, s: &ScheduledTask) {
        let session = match self.store.get_session(&s.session_id) {
            Ok(Some(sess)) => sess,
            Ok(None) => {
                self.skip_scheduled_task(now, s, "会话不存在", 0).await;
                return;
            }
            Err(e) => {
                self.skip_scheduled_task(now, s, &format!("读取会话失败: {}", e), 0)
                    .await;
                return;
            }
        };
        let mut report_at = 0i64;
        if s.report_delay_seconds > 0 {
            report_at = s.next_run_at + s.report_delay_seconds * 1000;
        }
        let opts = DispatchOptions {
            schedule_id: s.id.clone(),
            scheduled_for: s.next_run_at,
            report_at,
        };
        match self.dispatch_with_options(&session, &s.title, &s.instructions, opts) {
            Ok(task) => {
                self.sched_fail.lock().unwrap().remove(&s.id);
                let (next, enabled) = self.next_schedule_run(s, now);
                if let Err(e) = self.store.advance_scheduled_task(
                    &s.id,
                    next,
                    now.timestamp_millis(),
                    &task.id,
                    enabled,
                ) {
                    error!(schedule = %s.id, task = %task.id, error = %e, "advance scheduled task");
                }
                info!(schedule = %s.id, task = %task.id, title = %s.title, next_run = next, "scheduled task dispatched");
            }
            Err(e) => {
                if e.contains("后台任务已满") {
                    self.fail_scheduled_task(now, s, &e).await;
                } else {
                    self.skip_scheduled_task(now, s, &e, 0).await;
                }
            }
        }
    }

    /// 槽位满时重试；最多一小时后跳过本次并通知前台。
    async fn fail_scheduled_task(
        self: &Arc<Self>,
        now: DateTime<Tz>,
        s: &ScheduledTask,
        reason: &str,
    ) {
        let now_ms_value = now.timestamp_millis();
        let (attempts, expired) = {
            let mut map = self.sched_fail.lock().unwrap();
            let f = map.entry(s.id.clone()).or_insert_with(|| ScheduleFailure {
                first: now_ms_value,
                attempts: 0,
                last: String::new(),
            });
            f.attempts += 1;
            f.last = reason.to_string();
            let attempts = f.attempts;
            let expired = now_ms_value - f.first >= SCHEDULE_RETRY_WINDOW_MS;
            if expired {
                map.remove(&s.id);
            }
            (attempts, expired)
        };
        if let Err(e) = self.store.set_scheduled_task_error(&s.id, reason) {
            error!(schedule = %s.id, error = %e, "record scheduled task error");
        }
        warn!(schedule = %s.id, title = %s.title, attempts, error = %reason, "scheduled task did not start");
        if !expired {
            return;
        }
        self.skip_scheduled_task(now, s, reason, attempts).await;
    }

    async fn skip_scheduled_task(
        self: &Arc<Self>,
        now: DateTime<Tz>,
        s: &ScheduledTask,
        reason: &str,
        attempts: i32,
    ) {
        let (next, enabled) = self.next_schedule_run(s, now);
        if let Err(e) = self
            .store
            .advance_scheduled_task(&s.id, next, 0, "", enabled)
        {
            error!(schedule = %s.id, error = %e, "advance failed scheduled task");
        }
        let _ = self
            .store
            .set_scheduled_task_error(&s.id, &format!("本次未启动：{}", reason));
        let text = if attempts > 0 {
            format!(
                "[定时任务] #{}《{}》没有启动：{}\n已重试 {} 次，本次跳过。",
                short_id(&s.id),
                s.title,
                reason,
                attempts
            )
        } else {
            format!(
                "[定时任务] #{}《{}》没有启动：{}\n本次跳过。",
                short_id(&s.id),
                s.title,
                reason
            )
        };
        self.notify(&s.session_id, &text);
    }

    fn next_schedule_run(&self, s: &ScheduledTask, after: DateTime<Tz>) -> (i64, bool) {
        if s.kind == schedule::KIND_ONCE {
            return (0, false);
        }
        let rule = match self.schedule_rule(s) {
            Ok(r) => r,
            Err(e) => {
                error!(schedule = %s.id, kind = %s.kind, error = %e, "parse stored schedule rule");
                return (0, false);
            }
        };
        let loc = self.cfg.location();
        let start = if s.next_run_at > 0 {
            datetime_in(s.next_run_at, &loc).unwrap_or(after)
        } else {
            after
        };
        let mut next = match rule.next(start) {
            Ok(n) => n,
            Err(e) => {
                error!(schedule = %s.id, error = %e, "compute next scheduled run");
                return (0, false);
            }
        };
        if rule.kind == schedule::KIND_INTERVAL && next <= after {
            if let Some(every) = rule.every {
                let every_ms = every.num_milliseconds();
                let diff = after.timestamp_millis() - next.timestamp_millis();
                if every_ms > 0 && diff >= 0 {
                    let steps = diff / every_ms + 1;
                    if let Some(add) =
                        ChronoDuration::try_milliseconds(every_ms.saturating_mul(steps))
                    {
                        if let Some(n) = next.checked_add_signed(add) {
                            next = n;
                        }
                    }
                }
            }
        }
        let mut i = 0;
        while next <= after {
            if i >= 10000 {
                error!(schedule = %s.id, "scheduled rule produced no future occurrence");
                return (0, false);
            }
            next = match rule.next(next) {
                Ok(n) => n,
                Err(e) => {
                    error!(schedule = %s.id, error = %e, "compute next scheduled run");
                    return (0, false);
                }
            };
            i += 1;
        }
        (next.timestamp_millis(), true)
    }

    async fn deliver_due_reports(self: &Arc<Self>, now: DateTime<Tz>) {
        let tasks = match self
            .store
            .list_due_task_reports(now.timestamp_millis(), REPORT_BATCH)
        {
            Ok(t) => t,
            Err(e) => {
                error!(error = %e, "list due task reports");
                return;
            }
        };
        for mut t in tasks {
            if t.finished_at == 0 {
                t.finished_at = now.timestamp_millis();
            }
            let text = task_notice(&t, &t.status, &t.result, &t.error);
            if !self.notify(&t.session_id, &text) {
                continue;
            }
            if let Err(e) = self.store.mark_task_reported(&t.id, now.timestamp_millis()) {
                error!(task = %t.id, error = %e, "mark scheduled report sent");
            }
            info!(task = %t.id, schedule = %t.schedule_id, title = %t.title, "scheduled report delivered");
        }
    }
}
