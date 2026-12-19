//! 前台 schedule_worker 工具：增删改查定时任务。

use super::*;
use crate::model::ScheduledTask;
use crate::schedule;
use crate::util::{format_ms_in, now_ms, short_id};
use chrono::Utc;
use serde::Deserialize;

#[derive(Deserialize, Default)]
struct ScheduleToolArgs {
    #[serde(default)]
    action: String,
    #[serde(default)]
    id: String,
    #[serde(default)]
    title: String,
    #[serde(default)]
    prompt: String,
    #[serde(default)]
    repeat: String,
    #[serde(default)]
    time: String,
    #[serde(default)]
    weekdays: Option<Vec<String>>,
    #[serde(default)]
    at: String,
    #[serde(default)]
    every: String,
    #[serde(default)]
    report_after: Option<String>,
    #[serde(default)]
    enabled: Option<bool>,
    #[serde(default)]
    limit: i64,
}

impl Manager {
    pub(super) fn schedule_tool(
        &self,
        session: &Session,
        raw: &str,
    ) -> std::result::Result<String, String> {
        let args: ScheduleToolArgs = serde_json::from_str(raw).map_err(|e| e.to_string())?;
        match args.action.trim().to_lowercase().as_str() {
            "add" => self.add_scheduled_task(session, &args),
            "list" => self.list_scheduled_tasks(session, &args),
            "update" => self.update_scheduled_task(session, &args),
            "delete" => self.delete_scheduled_task(session, &args),
            _ => Err("action 必须是 add、list、update 或 delete".to_string()),
        }
    }

    fn add_scheduled_task(
        &self,
        session: &Session,
        args: &ScheduleToolArgs,
    ) -> std::result::Result<String, String> {
        let title = args.title.trim().to_string();
        if title.is_empty() {
            return Err("title 不能为空".to_string());
        }
        let prompt = args.prompt.trim().to_string();
        if prompt.is_empty() {
            return Err("prompt 不能为空".to_string());
        }
        let loc = self.cfg.location();
        let weekdays = args.weekdays.clone().unwrap_or_default();
        let rule = schedule::parse_rule(
            &args.repeat,
            &args.time,
            &weekdays,
            &args.at,
            &args.every,
            loc,
        )?;
        let now = Utc::now().with_timezone(&loc);
        let next = rule.next(now)?;
        if rule.kind == schedule::KIND_ONCE && next <= now {
            return Err("一次性任务的 at 必须晚于当前时间".to_string());
        }
        let delay = parse_report_after(args.report_after.as_ref())?;
        let now_ms_value = now_ms();
        let mut st = ScheduledTask {
            id: Uuid::new_v4().to_string(),
            session_id: session.id.clone(),
            title,
            instructions: prompt,
            kind: rule.kind.clone(),
            time_of_day: rule.time_of_day.clone(),
            weekdays: rule.weekdays.clone(),
            report_delay_seconds: delay / 1000,
            enabled: true,
            next_run_at: next.timestamp_millis(),
            created_at: now_ms_value,
            updated_at: now_ms_value,
            ..Default::default()
        };
        if let Some(once_at) = rule.once_at {
            st.once_at = once_at.timestamp_millis();
        }
        if let Some(every) = rule.every {
            st.interval_seconds = every.num_seconds();
        }
        self.store
            .create_scheduled_task(&mut st)
            .map_err(|e| e.to_string())?;
        Ok(format!(
            "已创建定时任务 #{}《{}》。\n{}",
            short_id(&st.id),
            st.title,
            schedule::describe_task(&st, loc)
        ))
    }

    fn list_scheduled_tasks(
        &self,
        session: &Session,
        args: &ScheduleToolArgs,
    ) -> std::result::Result<String, String> {
        let loc = self.cfg.location();
        let reference = args.id.trim();
        if !reference.is_empty() {
            let st = self.find_scheduled_task(&session.id, reference)?;
            return Ok(scheduled_task_detail(&st, loc));
        }
        let mut limit = args.limit;
        if limit <= 0 {
            limit = 20;
        }
        if limit > 100 {
            limit = 100;
        }
        let list = self
            .store
            .list_scheduled_tasks(&session.id, limit)
            .map_err(|e| e.to_string())?;
        if list.is_empty() {
            return Ok("没有定时任务。".to_string());
        }
        let mut b = String::new();
        for st in &list {
            b.push_str(&format!(
                "#{} {} — {}\n",
                short_id(&st.id),
                schedule::describe_task(st, loc),
                st.title
            ));
        }
        Ok(b.trim().to_string())
    }

    fn update_scheduled_task(
        &self,
        session: &Session,
        args: &ScheduleToolArgs,
    ) -> std::result::Result<String, String> {
        let reference = args.id.trim();
        if reference.is_empty() {
            return Err("update 时必须提供 id".to_string());
        }
        let mut st = self.find_scheduled_task(&session.id, reference)?;
        let loc = self.cfg.location();
        if !args.title.trim().is_empty() {
            st.title = args.title.trim().to_string();
        }
        if !args.prompt.trim().is_empty() {
            st.instructions = args.prompt.trim().to_string();
        }
        if args.report_after.is_some() {
            let delay = parse_report_after(args.report_after.as_ref())?;
            st.report_delay_seconds = delay / 1000;
        }
        let rule_touched = !args.repeat.is_empty()
            || !args.time.trim().is_empty()
            || args.weekdays.is_some()
            || !args.at.trim().is_empty()
            || !args.every.trim().is_empty();
        if rule_touched {
            let rule = self.merged_rule(&st, args, loc)?;
            st.kind = rule.kind.clone();
            st.time_of_day = rule.time_of_day.clone();
            st.weekdays = rule.weekdays.clone();
            st.once_at = 0;
            st.interval_seconds = 0;
            if let Some(once_at) = rule.once_at {
                st.once_at = once_at.timestamp_millis();
            }
            if let Some(every) = rule.every {
                st.interval_seconds = every.num_seconds();
            }
        }
        if let Some(enabled) = args.enabled {
            if enabled {
                if !st.enabled {
                    st.enabled = true;
                    self.recompute_next_run(&mut st, Utc::now().with_timezone(&loc))?;
                }
            } else {
                st.enabled = false;
                st.next_run_at = 0;
            }
        }
        if rule_touched && st.enabled {
            self.recompute_next_run(&mut st, Utc::now().with_timezone(&loc))?;
        }
        self.store
            .update_scheduled_task(&mut st)
            .map_err(|e| e.to_string())?;
        match self
            .store
            .get_scheduled_task(&st.id)
            .map_err(|e| e.to_string())?
        {
            Some(reloaded) => Ok(format!(
                "已更新定时任务 #{}《{}》。\n{}",
                short_id(&reloaded.id),
                reloaded.title,
                schedule::describe_task(&reloaded, loc)
            )),
            None => Ok(format!("已更新定时任务 #{}。", short_id(&st.id))),
        }
    }

    fn delete_scheduled_task(
        &self,
        session: &Session,
        args: &ScheduleToolArgs,
    ) -> std::result::Result<String, String> {
        let reference = args.id.trim();
        if reference.is_empty() {
            return Err("delete 时必须提供 id".to_string());
        }
        let st = self.find_scheduled_task(&session.id, reference)?;
        self.store
            .delete_scheduled_task(&st.id)
            .map_err(|e| e.to_string())?;
        Ok(format!(
            "已删除定时任务 #{}《{}》。正在运行的那次任务不受影响。",
            short_id(&st.id),
            st.title
        ))
    }

    fn merged_rule(
        &self,
        st: &ScheduledTask,
        args: &ScheduleToolArgs,
        loc: chrono_tz::Tz,
    ) -> std::result::Result<schedule::Rule, String> {
        let kind = if args.repeat.is_empty() {
            st.kind.clone()
        } else {
            args.repeat.clone()
        };
        let time_of_day = if !args.time.trim().is_empty() {
            args.time.clone()
        } else {
            st.time_of_day.clone()
        };
        let weekdays = if let Some(days) = &args.weekdays {
            days.clone()
        } else {
            st.weekdays.iter().map(|d| d.to_string()).collect()
        };
        let mut at = if st.once_at > 0 {
            format_ms_in(st.once_at, &loc)
        } else {
            String::new()
        };
        if !args.at.trim().is_empty() {
            at = args.at.clone();
        }
        let mut every = if st.interval_seconds > 0 {
            format!("{}s", st.interval_seconds)
        } else {
            String::new()
        };
        if !args.every.trim().is_empty() {
            every = args.every.clone();
        }
        schedule::parse_rule(&kind, &time_of_day, &weekdays, &at, &every, loc)
    }

    fn recompute_next_run(
        &self,
        st: &mut ScheduledTask,
        now: chrono::DateTime<chrono_tz::Tz>,
    ) -> std::result::Result<(), String> {
        if st.kind == schedule::KIND_ONCE && st.once_at <= now.timestamp_millis() {
            return Err("一次性任务的 at 已经过去，请用 update 提供新的 at".to_string());
        }
        let rule = self.schedule_rule(st)?;
        let next = rule.next(now)?;
        if rule.kind == schedule::KIND_ONCE && next <= now {
            return Err("一次性任务的 at 必须晚于当前时间".to_string());
        }
        st.next_run_at = next.timestamp_millis();
        Ok(())
    }

    pub(super) fn schedule_rule(
        &self,
        t: &ScheduledTask,
    ) -> std::result::Result<schedule::Rule, String> {
        let loc = self.cfg.location();
        let weekdays: Vec<String> = t.weekdays.iter().map(|d| d.to_string()).collect();
        let at = if t.once_at > 0 {
            format_ms_in(t.once_at, &loc)
        } else {
            String::new()
        };
        let every = if t.interval_seconds > 0 {
            format!("{}s", t.interval_seconds)
        } else {
            String::new()
        };
        schedule::parse_rule(&t.kind, &t.time_of_day, &weekdays, &at, &every, loc)
    }

    pub(super) fn find_scheduled_task(
        &self,
        session_id: &str,
        reference: &str,
    ) -> std::result::Result<ScheduledTask, String> {
        let r = reference.trim().trim_start_matches('#').trim();
        if r.is_empty() {
            return Err("定时任务 id 为空".to_string());
        }
        if let Ok(Some(st)) = self.store.get_scheduled_task(r) {
            if st.session_id == session_id {
                return Ok(st);
            }
        }
        let list = self
            .store
            .list_scheduled_tasks(session_id, 200)
            .map_err(|e| e.to_string())?;
        for st in list {
            if st.id.starts_with(r) {
                return Ok(st);
            }
        }
        Err("定时任务不存在".to_string())
    }
}

fn scheduled_task_detail(st: &ScheduledTask, loc: chrono_tz::Tz) -> String {
    let mut b = format!("#{}《{}》\n", short_id(&st.id), st.title);
    b.push_str(&schedule::describe_task(st, loc));
    b.push('\n');
    if st.last_run_at > 0 {
        b.push_str(&format!("上次执行：{}", format_ms_in(st.last_run_at, &loc)));
        if !st.last_task_id.is_empty() {
            b.push_str(&format!("（任务 #{}）", short_id(&st.last_task_id)));
        }
        b.push('\n');
    }
    if !st.last_error.is_empty() {
        b.push_str(&format!("最近错误：{}\n", st.last_error));
    }
    b.push_str("提示词：\n");
    b.push_str(&st.instructions);
    b
}

fn parse_report_after(raw: Option<&String>) -> std::result::Result<i64, String> {
    match raw {
        None => Ok(0),
        Some(v) => crate::config::parse_report_delay(v),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::config;
    use crate::llm::Client as LlmClient;
    use crate::onebot::{ForwardMessage, GroupMemberInfo, OneBotApi, Segment};
    use async_trait::async_trait;
    use serde_json::{json, Value};

    struct NoopApi;

    #[async_trait]
    impl OneBotApi for NoopApi {
        async fn send_group(&self, _: i64, _: Vec<Segment>) -> std::result::Result<i64, String> {
            Err("noop".into())
        }
        async fn send_group_forward(
            &self,
            _: i64,
            _: &str,
            _: Vec<Segment>,
        ) -> std::result::Result<i64, String> {
            Err("noop".into())
        }
        async fn send_private(
            &self,
            _: i64,
            _: Vec<Segment>,
            _: Option<Duration>,
        ) -> std::result::Result<i64, String> {
            Err("noop".into())
        }
        async fn send_private_forward(
            &self,
            _: i64,
            _: &str,
            _: Vec<Segment>,
            _: Option<Duration>,
        ) -> std::result::Result<i64, String> {
            Err("noop".into())
        }
        async fn upload_private_file(
            &self,
            _: i64,
            _: &str,
            _: &str,
            _: Option<Duration>,
        ) -> std::result::Result<(), String> {
            Err("noop".into())
        }
        async fn get_message(&self, _: i64) -> std::result::Result<Value, String> {
            Err("noop".into())
        }
        async fn get_group_member_info(
            &self,
            _: i64,
            _: i64,
        ) -> std::result::Result<GroupMemberInfo, String> {
            Err("noop".into())
        }
        async fn get_forward_messages(
            &self,
            _: &str,
        ) -> std::result::Result<Vec<ForwardMessage>, String> {
            Err("noop".into())
        }
    }

    fn make_manager() -> (tempfile::TempDir, Arc<Store>, Arc<Manager>, Session) {
        let dir = tempfile::tempdir().unwrap();
        let raw = r#"
owner_qq: 1
onebot:
  access_token: tok
llm:
  group:
    base_url: http://127.0.0.1:1/v1
    model: group
  private:
    orchestrator:
      model: frontdesk
    worker:
      model: worker
image:
  caption:
    enabled: false
agent:
  workspace: ./ws
"#;
        let cfg = Arc::new(config::parse(raw, dir.path()).unwrap());
        let store = Arc::new(Store::open(&cfg.db_path()).unwrap());
        let session = store
            .ensure_session(model::CHAT_PRIVATE, 1, "owner")
            .unwrap();
        let manager = Manager::new(
            store.clone(),
            cfg.clone(),
            Arc::new(LlmClient::new(&cfg.llm.private.orchestrator)),
            Arc::new(LlmClient::new(&cfg.llm.private.worker)),
            Arc::new(NoopApi),
        );
        (dir, store, manager, session)
    }

    fn call(
        manager: &Arc<Manager>,
        session: &Session,
        args: Value,
    ) -> std::result::Result<String, String> {
        manager.schedule_tool(session, &args.to_string())
    }

    #[test]
    fn schedule_tool_add_list_update_pause_resume_delete() {
        let (_dir, store, manager, session) = make_manager();
        let out = call(
            &manager,
            &session,
            json!({
                "action": "add",
                "title": "日报",
                "prompt": "写日报",
                "repeat": "daily",
                "time": "5:00",
                "report_after": "3h"
            }),
        )
        .unwrap();
        assert!(out.contains("已创建定时任务"));
        assert!(out.contains("每天 05:00"));
        assert!(out.contains("计划执行后 3小时"));
        let list = store.list_scheduled_tasks(&session.id, 10).unwrap();
        assert_eq!(list.len(), 1);
        let id = list[0].id.clone();
        assert_eq!(list[0].kind, "daily");
        assert_eq!(list[0].time_of_day, "05:00");
        assert_eq!(list[0].report_delay_seconds, 3 * 3600);
        assert!(list[0].next_run_at > crate::util::now_ms());
        assert!(list[0].enabled);
        let prefix = &id[..8];

        let out = call(&manager, &session, json!({"action": "list"})).unwrap();
        assert!(out.contains(&format!("#{}", prefix)));
        assert!(out.contains("日报"));
        assert!(out.contains("每天 05:00"));
        let out = call(&manager, &session, json!({"action": "list", "id": prefix})).unwrap();
        assert!(out.contains(&format!("#{}《日报》", prefix)));
        assert!(out.contains("提示词：\n写日报"));
        assert!(out.contains("汇报：计划执行后 3小时"));

        let out = call(
            &manager,
            &session,
            json!({
                "action": "update",
                "id": id,
                "title": "新日报",
                "time": "06:30",
                "report_after": "30m"
            }),
        )
        .unwrap();
        assert!(out.contains("已更新定时任务"));
        assert!(out.contains("新日报"));
        assert!(out.contains("每天 06:30"));
        assert!(out.contains("计划执行后 30分钟"));
        let st = store.get_scheduled_task(&id).unwrap().unwrap();
        assert_eq!(st.title, "新日报");
        assert_eq!(st.time_of_day, "06:30");
        assert_eq!(st.report_delay_seconds, 1800);
        let before_pause = st.next_run_at;

        let out = call(
            &manager,
            &session,
            json!({"action": "update", "id": id, "enabled": false}),
        )
        .unwrap();
        assert!(out.contains("[暂停]"));
        let st = store.get_scheduled_task(&id).unwrap().unwrap();
        assert!(!st.enabled);
        assert_eq!(st.next_run_at, 0);

        let out = call(
            &manager,
            &session,
            json!({"action": "update", "id": id, "enabled": true}),
        )
        .unwrap();
        assert!(out.contains("[启用]"));
        let st = store.get_scheduled_task(&id).unwrap().unwrap();
        assert!(st.enabled);
        assert!(st.next_run_at > crate::util::now_ms());
        assert!(st.next_run_at != 0);
        let _ = before_pause;

        // 修改规则后会重算下一次执行时间；一次性任务时间已过去时拒绝。
        let err = call(
            &manager,
            &session,
            json!({
                "action": "add",
                "title": "过去",
                "prompt": "p",
                "repeat": "once",
                "at": "2020-01-01 00:00"
            }),
        )
        .unwrap_err();
        assert!(err.contains("晚于当前时间"));

        let out = call(
            &manager,
            &session,
            json!({
                "action": "add",
                "title": "间隔",
                "prompt": "p2",
                "repeat": "interval",
                "every": "1h30m"
            }),
        )
        .unwrap();
        assert!(out.contains("每 1小时30分钟"));
        let out = call(
            &manager,
            &session,
            json!({
                "action": "add",
                "title": "每周",
                "prompt": "p3",
                "repeat": "weekly",
                "time": "09:00",
                "weekdays": ["mon", "周三", "1"]
            }),
        )
        .unwrap();
        assert!(out.contains("每周一、三 09:00"));
        let list = store.list_scheduled_tasks(&session.id, 10).unwrap();
        assert_eq!(list.len(), 3);
        let weekly = list.iter().find(|s| s.title == "每周").unwrap();
        assert_eq!(weekly.weekdays, vec![1, 3]);

        let err = call(
            &manager,
            &session,
            json!({"action": "add", "title": "x", "prompt": "p", "repeat": "weekly", "time": "09:00"}),
        )
        .unwrap_err();
        assert!(err.contains("weekdays"));

        let err = call(
            &manager,
            &session,
            json!({"action": "add", "title": "x", "prompt": "p", "repeat": "bad"}),
        )
        .unwrap_err();
        assert!(err.contains("repeat 必须是"));

        let out = call(&manager, &session, json!({"action": "delete", "id": id})).unwrap();
        assert!(out.contains("已删除定时任务"));
        assert!(store.get_scheduled_task(&id).unwrap().is_none());

        // 删除不存在的任务报错；最后删光后 list 返回空提示。
        let err = call(&manager, &session, json!({"action": "delete", "id": id})).unwrap_err();
        assert!(err.contains("定时任务不存在"));
        for s in store.list_scheduled_tasks(&session.id, 10).unwrap() {
            call(&manager, &session, json!({"action": "delete", "id": s.id})).unwrap();
        }
        assert_eq!(
            call(&manager, &session, json!({"action": "list"})).unwrap(),
            "没有定时任务。"
        );
        assert!(call(&manager, &session, json!({"action": "bad"})).is_err());
    }
}
