mod common;

use axum::extract::State;
use axum::routing::post;
use axum::{Json, Router};
use chrono::{TimeZone, Utc};
use common::{content_response, test_config, tool_call_response, wait_for, MockLlm, MockOneBot};
use mebot::agent::Manager;
use mebot::llm;
use mebot::model::{self, ScheduledTask, Task};
use mebot::store::Store;
use serde_json::{json, Value};
use std::sync::{Arc, Mutex};
use std::time::Duration;

fn build_manager(
    dir: &std::path::Path,
    frontdesk: &MockLlm,
    worker: &MockLlm,
    api: Arc<MockOneBot>,
) -> (Arc<Store>, Arc<Manager>) {
    build_manager_urls(dir, &frontdesk.base_url, &worker.base_url, api)
}

fn build_manager_urls(
    dir: &std::path::Path,
    frontdesk_url: &str,
    worker_url: &str,
    api: Arc<MockOneBot>,
) -> (Arc<Store>, Arc<Manager>) {
    let mut cfg = test_config(dir, frontdesk_url);
    cfg.llm.private.worker.base_url = worker_url.to_string();
    let cfg = Arc::new(cfg);
    let store = Arc::new(Store::open(&dir.join("mebot.db")).unwrap());
    let frontdesk_client = Arc::new(llm::Client::new(&cfg.llm.private.orchestrator));
    let worker_client = Arc::new(llm::Client::new(&cfg.llm.private.worker));
    let api: Arc<dyn mebot::onebot::OneBotApi> = api;
    let manager = Manager::new(store.clone(), cfg, frontdesk_client, worker_client, api);
    manager.set_ready_check(Arc::new(|| true));
    (store, manager)
}

#[derive(Clone)]
struct DynamicFrontdesk {
    requests: Arc<Mutex<Vec<Value>>>,
}

async fn dynamic_frontdesk_handler(
    State(state): State<DynamicFrontdesk>,
    Json(body): Json<Value>,
) -> Json<Value> {
    state.requests.lock().unwrap().push(body.clone());
    let messages = body["messages"].as_array().cloned().unwrap_or_default();
    let last = messages.last().cloned().unwrap_or(Value::Null);
    if last["role"] == "user" {
        let content = last["content"].as_str().unwrap_or("");
        if content.contains("任务询问") {
            // 通知里只有 8 位短 id；answer_task 支持前缀匹配。
            let prefix: String = content
                .split('#')
                .nth(1)
                .unwrap_or("")
                .chars()
                .take(8)
                .collect();
            let args = json!({"task_id": prefix, "answer": "选A"}).to_string();
            return Json(json!({
                "choices": [{
                    "message": {
                        "content": "",
                        "tool_calls": [{
                            "id": "call-answer",
                            "type": "function",
                            "function": {"name": "answer_task", "arguments": args}
                        }]
                    },
                    "finish_reason": "tool_calls"
                }]
            }));
        }
    }
    Json(content_response("<NONE>"))
}

async fn start_dynamic_frontdesk() -> (String, Arc<Mutex<Vec<Value>>>) {
    let requests = Arc::new(Mutex::new(Vec::new()));
    let app = Router::new()
        .route("/v1/chat/completions", post(dynamic_frontdesk_handler))
        .with_state(DynamicFrontdesk {
            requests: requests.clone(),
        });
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    tokio::spawn(async move {
        let _ = axum::serve(listener, app).await;
    });
    (format!("http://{}/v1", addr), requests)
}

async fn wait_task_done(store: &Store, task_id: &str, want: &str) -> bool {
    wait_for(
        || {
            store
                .get_task(task_id)
                .ok()
                .flatten()
                .map(|t| t.status == model::TASK_INACTIVE && t.result == want)
                .unwrap_or(false)
        },
        Duration::from_secs(4),
    )
    .await
}

#[tokio::test]
async fn dispatch_worker_finishes_and_notifies_frontdesk() {
    let worker_llm = MockLlm::start(vec![content_response("完成了")]).await;
    let frontdesk_llm = MockLlm::start(vec![content_response("好的，任务完成")]).await;
    let dir = tempfile::tempdir().unwrap();
    let api = MockOneBot::new();
    let (store, manager) = build_manager(dir.path(), &frontdesk_llm, &worker_llm, api.clone());
    let session = store
        .ensure_session(model::CHAT_PRIVATE, 10001, "主人")
        .unwrap();
    manager.start();
    let task = manager.dispatch(&session, "测试任务", "做点事").unwrap();
    assert!(wait_task_done(&store, &task.id, "完成了").await);

    assert!(
        wait_for(|| !api.private_sent().is_empty(), Duration::from_secs(3)).await,
        "frontdesk did not send the notice reply"
    );
    let sent = api.private_sent();
    assert_eq!(sent[0].0, 10001);
    let text: String = sent[0]
        .1
        .iter()
        .filter(|s| s.seg_type == "text")
        .map(|s| s.data.get("text").unwrap().as_str().unwrap())
        .collect();
    assert_eq!(text, "好的，任务完成");

    let msgs = store
        .list_messages_up_to(&session.id, store.max_message_id(&session.id).unwrap(), 10)
        .unwrap();
    assert_eq!(msgs.len(), 2);
    assert!(msgs[0].plain_text().contains("[系统通知]"));
    assert!(msgs[0].plain_text().contains("[任务空闲]"));
    assert!(msgs[0].plain_text().contains("完成了"));
    let request = frontdesk_llm.requests.lock().unwrap()[0].clone();
    let tool = request["tools"]
        .as_array()
        .unwrap()
        .iter()
        .find(|tool| tool["function"]["name"] == "send_message_worker")
        .unwrap();
    assert_eq!(tool["function"]["description"], "Send a message to an worker. A working worker receives it at its next step; an idle worker starts a new turn with it.");
    assert_eq!(msgs[1].role, "assistant");
    assert_eq!(msgs[1].plain_text(), "好的，任务完成");

    let worker_req = worker_llm.requests.lock().unwrap()[0].clone();
    let msgs = worker_req["messages"].as_array().unwrap();
    assert_eq!(msgs[0]["role"], "system");
    assert_eq!(
        msgs[0]["content"],
        "You are a helpful software engineer assistant."
    );
    assert_eq!(msgs[1]["content"], "做点事");
    let reminder = msgs[2]["content"].as_str().unwrap();
    assert!(reminder.contains("<system-reminder>"));
    assert!(reminder.contains("任务标题：测试任务"));
    assert!(reminder.contains("工作目录"));

    let frontdesk_req = frontdesk_llm.requests.lock().unwrap()[0].clone();
    let msgs = frontdesk_req["messages"].as_array().unwrap();
    assert!(msgs[0]["content"].as_str().unwrap().contains("传话筒"));
    let last = msgs.last().unwrap()["content"].as_str().unwrap();
    assert!(last.contains("[系统通知]"));
    assert!(last.contains("完成了"));
    manager.close().await;
}

#[tokio::test]
async fn worker_bash_tool_runs_and_transcript_is_persisted() {
    let args = json!({
        "command": "printf hi",
        "timeout_seconds": 10,
        "description": "打印 hi"
    })
    .to_string();
    let worker_llm = MockLlm::start(vec![
        tool_call_response(vec![("call_1", "bash", &args)]),
        content_response("命令完成了"),
    ])
    .await;
    let frontdesk_llm = MockLlm::start(vec![]).await;
    let dir = tempfile::tempdir().unwrap();
    let api = MockOneBot::new();
    let (store, manager) = build_manager(dir.path(), &frontdesk_llm, &worker_llm, api.clone());
    let session = store
        .ensure_session(model::CHAT_PRIVATE, 10001, "主人")
        .unwrap();
    manager.start();
    let task = manager.dispatch(&session, "跑命令", "执行命令").unwrap();
    assert!(wait_task_done(&store, &task.id, "命令完成了").await);
    assert!(worker_llm.request_count() >= 2);
    let second = worker_llm.requests.lock().unwrap()[1].clone();
    let msgs = second["messages"].as_array().unwrap();
    let tool_msg = msgs.iter().rev().find(|m| m["role"] == "tool").unwrap();
    assert_eq!(tool_msg["content"], "hi");
    assert_eq!(tool_msg["tool_call_id"], "call_1");
    let calls = store.list_bash_calls(&task.id, 10).unwrap();
    assert_eq!(calls.len(), 1);
    assert_eq!(calls[0].description, "打印 hi");
    let (_, transcript) = store.latest_agent_run(&task.id).unwrap();
    let parsed: serde_json::Value = serde_json::from_str(&transcript).unwrap();
    let arr = parsed.as_array().unwrap();
    assert!(arr
        .iter()
        .any(|m| m["role"] == "tool" && m["content"] == "hi"));
    manager.close().await;
}

#[tokio::test]
async fn send_message_worker_delivers_to_running_task_at_next_step() {
    let worker = MockLlm::start(vec![content_response("完成")]).await;
    let frontdesk = MockLlm::start(vec![]).await;
    let dir = tempfile::tempdir().unwrap();
    let (store, manager) = build_manager(dir.path(), &frontdesk, &worker, MockOneBot::new());
    let session = store
        .ensure_session(model::CHAT_PRIVATE, 10001, "主人")
        .unwrap();
    manager.start();
    // 在单线程运行时让出执行权前发送消息，保证 worker 还没开始第一步。
    let task = manager.dispatch(&session, "运行中", "做事").unwrap();
    manager
        .send_message_worker(&session.id, &task.id, "补充要求")
        .await
        .unwrap();
    assert!(wait_task_done(&store, &task.id, "完成").await);
    assert_eq!(worker.request_count(), 1);
    let request = worker.requests.lock().unwrap()[0].clone();
    let last = request["messages"].as_array().unwrap().last().unwrap();
    assert_eq!(last["role"], "user");
    assert_eq!(last["content"], "[前台消息]\n补充要求");
    manager.close().await;
}

#[tokio::test]
async fn send_message_worker_resumes_inactive_task_with_original_context() {
    let worker_llm = MockLlm::start(vec![
        content_response("第一次完成"),
        content_response("第二次完成"),
    ])
    .await;
    let frontdesk_llm = MockLlm::start(vec![]).await;
    let dir = tempfile::tempdir().unwrap();
    let api = MockOneBot::new();
    let (store, manager) = build_manager(dir.path(), &frontdesk_llm, &worker_llm, api.clone());
    let session = store
        .ensure_session(model::CHAT_PRIVATE, 10001, "主人")
        .unwrap();
    manager.start();
    let task = manager.dispatch(&session, "续跑任务", "做事").unwrap();
    assert!(wait_task_done(&store, &task.id, "第一次完成").await);
    manager
        .send_message_worker(&session.id, &task.id, "继续做")
        .await
        .unwrap();
    assert!(wait_task_done(&store, &task.id, "第二次完成").await);
    assert!(worker_llm.request_count() >= 2);
    let second = worker_llm.requests.lock().unwrap()[1].clone();
    let msgs = second["messages"].as_array().unwrap();
    assert!(msgs.iter().any(|m| {
        m["role"] == "user"
            && m["content"]
                .as_str()
                .map(|s| s.contains("[前台消息]\n继续做"))
                .unwrap_or(false)
    }));
    let runs: Vec<String> = {
        let conn_check = store.latest_agent_run(&task.id).unwrap();
        vec![conn_check.0]
    };
    assert!(!runs[0].is_empty());
    manager.close().await;
}

// 同一会话的控制操作排在当前轮之后，避免用固定延时判断是否多发了一条消息。
async fn wait_for_turn(manager: &Arc<Manager>, session_id: &str) {
    let (tx, rx) = tokio::sync::oneshot::channel();
    manager.submit_control(
        session_id,
        Box::new(move || Box::pin(async move { tx.send(()).map_err(|_| "closed".to_string()) })),
    );
    tokio::time::timeout(Duration::from_secs(4), rx)
        .await
        .unwrap()
        .unwrap();
}

#[tokio::test]
async fn frontdesk_send_file_uses_image_channel_and_persists_caption() {
    let worker_llm = MockLlm::start(vec![content_response("生成了一张图片")]).await;
    let dir = tempfile::tempdir().unwrap();
    let image_path = dir.path().join("pic.png");
    std::fs::write(&image_path, b"fake-png-data").unwrap();
    let send_args = json!({
        "path": image_path.to_string_lossy(),
        "name": "pic.png",
        "channel": "auto",
        "text": "看图"
    })
    .to_string();
    let frontdesk_llm = MockLlm::start(vec![
        tool_call_response(vec![("call_1", "send_file", &send_args)]),
        content_response("多余的回复"),
    ])
    .await;
    let api = MockOneBot::new();
    let (store, manager) = build_manager(dir.path(), &frontdesk_llm, &worker_llm, api.clone());
    let session = store
        .ensure_session(model::CHAT_PRIVATE, 10001, "主人")
        .unwrap();
    manager.start();
    manager.dispatch(&session, "发图", "生成图片").unwrap();
    assert!(
        wait_for(|| !api.private_sent().is_empty(), Duration::from_secs(4)).await,
        "send_file did not deliver media"
    );
    let sent = api.private_sent();
    assert_eq!(sent.len(), 1);
    assert_eq!(sent[0].0, 10001);
    let segs = &sent[0].1;
    assert_eq!(segs.len(), 2);
    assert_eq!(segs[0].seg_type, "text");
    assert_eq!(segs[0].data.get("text").unwrap().as_str().unwrap(), "看图");
    assert_eq!(segs[1].seg_type, "image");
    let file = segs[1].data.get("file").unwrap().as_str().unwrap();
    assert!(file.starts_with("file:///outbox/"));
    assert!(file.ends_with("/pic.png"));
    let copied = dir.path().join("data/outbox/pic.png");
    assert!(copied.exists());
    assert_eq!(std::fs::read(&copied).unwrap(), b"fake-png-data");
    assert!(api.uploads.lock().unwrap().is_empty());
    wait_for_turn(&manager, &session.id).await;
    assert_eq!(frontdesk_llm.request_count(), 1);
    assert_eq!(api.private_sent().len(), 1);
    let msgs = store
        .list_messages_up_to(&session.id, store.max_message_id(&session.id).unwrap(), 10)
        .unwrap();
    assert_eq!(msgs.len(), 2);
    assert!(msgs[0].context_trace.contains("call_1"));
    assert!(msgs
        .iter()
        .any(|m| m.role == "assistant" && m.plain_text() == "看图"));
    assert!(msgs
        .iter()
        .any(|m| m.role == "user" && m.plain_text().contains("[系统通知]")));
    manager.close().await;
}

#[tokio::test]
async fn frontdesk_send_file_batch_completion() {
    let dir = tempfile::tempdir().unwrap();
    let image = dir.path().join("pic.png");
    let video = dir.path().join("clip.mp4");
    std::fs::write(&image, b"image").unwrap();
    std::fs::write(&video, b"video").unwrap();
    let caption = json!({"path": image, "text": "第一张"});
    let bare = json!({"path": image});
    let finish = json!({"path": image, "end_turn": true});
    let more = json!({"path": image, "text": "还有", "end_turn": false});
    let missing = json!({"path": dir.path().join("missing.png"), "end_turn": true});
    let file = json!({"path": image, "channel": "file", "text": "原图", "end_turn": true});
    let upload = json!({"path": image, "channel": "file"});
    let last_upload = json!({"path": image, "channel": "file", "end_turn": true});
    let clip = json!({"path": video, "text": "视频"});
    // 每批的调用、预期模型请求数、预期私聊消息数（文件上传单独统计）。
    for (calls, requests, sends) in [
        (vec![&caption, &clip], 1, 2),
        (vec![&more, &finish], 1, 2),
        (vec![&caption, &more], 2, 3),
        (vec![&bare], 2, 2),
        (vec![&missing, &caption], 2, 2),
        (vec![&file, &caption], 2, 2),
        (vec![&file], 2, 1),
        (vec![&upload], 2, 1),
        (vec![&last_upload], 1, 0),
    ] {
        let args: Vec<_> = calls.iter().map(|call| call.to_string()).collect();
        let batch = ["first", "second"]
            .into_iter()
            .zip(&args)
            .map(|(id, arg)| (id, "send_file", arg.as_str()))
            .collect();
        let llm = MockLlm::start(vec![tool_call_response(batch), content_response("补充")]).await;
        let api = MockOneBot::new();
        let db = tempfile::tempdir().unwrap();
        let (store, manager) = build_manager(db.path(), &llm, &llm, api.clone());
        let session = store
            .ensure_session(model::CHAT_PRIVATE, 10001, "主人")
            .unwrap();
        manager.start();
        let mut msg = model::Message {
            session_id: session.id.clone(),
            role: model::ROLE_USER.to_string(),
            parts: vec![model::Part::text("发送")],
            ..Default::default()
        };
        store.insert_message_with_images(&mut msg, &[]).unwrap();
        assert!(manager.submit_user(&session, &msg));
        wait_for_turn(&manager, &session.id).await;
        assert_eq!(llm.request_count(), requests, "{calls:?}");
        assert_eq!(api.private_sent().len(), sends, "{calls:?}");
        assert_eq!(
            api.uploads.lock().unwrap().len(),
            calls
                .iter()
                .filter(|call| call["channel"] == "file")
                .count()
        );
        let trace = store.get_message(msg.id).unwrap().unwrap().context_trace;
        let trace: Value = serde_json::from_str(&trace).unwrap();
        assert_eq!(trace.as_array().unwrap().len(), 1 + calls.len());
        manager.close().await;
    }
}

#[tokio::test]
async fn scheduler_tick_dispatches_due_rule_and_advances_next_run() {
    let worker_llm = MockLlm::start(vec![content_response("定时完成")]).await;
    let frontdesk_llm = MockLlm::start(vec![]).await;
    let dir = tempfile::tempdir().unwrap();
    let api = MockOneBot::new();
    let (store, manager) = build_manager(dir.path(), &frontdesk_llm, &worker_llm, api.clone());
    let session = store
        .ensure_session(model::CHAT_PRIVATE, 10001, "主人")
        .unwrap();
    let due = mebot::util::now_ms() - 1000;
    let mut st = ScheduledTask {
        id: "sched-test".to_string(),
        session_id: session.id.clone(),
        title: "每日任务".to_string(),
        instructions: "每天做事".to_string(),
        kind: "daily".to_string(),
        time_of_day: "05:00".to_string(),
        enabled: true,
        next_run_at: due,
        ..Default::default()
    };
    store.create_scheduled_task(&mut st).unwrap();
    manager.start();
    let cfg_loc = manager.cfg.location();
    let now = Utc::now().with_timezone(&cfg_loc);
    manager.scheduler_tick(now).await;
    assert!(
        wait_for(
            || !store.list_tasks(&session.id, 10).unwrap().is_empty(),
            Duration::from_secs(3)
        )
        .await
    );
    let tasks = store.list_tasks(&session.id, 10).unwrap();
    assert_eq!(tasks.len(), 1);
    assert_eq!(tasks[0].schedule_id, "sched-test");
    assert_eq!(tasks[0].scheduled_for, due);
    assert!(wait_task_done(&store, &tasks[0].id, "定时完成").await);
    let advanced = store.get_scheduled_task("sched-test").unwrap().unwrap();
    assert!(advanced.enabled);
    assert!(advanced.next_run_at > due);
    assert_eq!(advanced.last_task_id, tasks[0].id);
    assert!(advanced.last_run_at > 0);
    manager.close().await;
}

#[tokio::test]
async fn abnormal_tasks_are_annotated_and_notified_idempotently() {
    let worker_llm = MockLlm::start(vec![]).await;
    let frontdesk_llm = MockLlm::start(vec![content_response("<NONE>")]).await;
    let dir = tempfile::tempdir().unwrap();
    let api = MockOneBot::new();
    let (store, manager) = build_manager(dir.path(), &frontdesk_llm, &worker_llm, api.clone());
    let session = store
        .ensure_session(model::CHAT_PRIVATE, 10001, "主人")
        .unwrap();
    let mut task = Task {
        id: "abnormal-task".to_string(),
        session_id: session.id.clone(),
        title: "异常任务".to_string(),
        instructions: "做一半挂了".to_string(),
        ..Default::default()
    };
    store.create_task(&mut task).unwrap();
    assert_eq!(store.mark_running_tasks_abnormal().unwrap(), 1);
    manager.reconcile_abnormal_tasks().await;
    assert!(
        wait_for(
            || frontdesk_llm.request_count() >= 1,
            Duration::from_secs(3)
        )
        .await,
        "frontdesk was not notified about abnormal task"
    );
    let t = store.get_task("abnormal-task").unwrap().unwrap();
    assert_eq!(t.status, model::TASK_ABNORMAL);
    assert!(t.interruption_notice_at > 0);
    assert!(t.abnormal_notified_at > 0);
    let (_, transcript) = store.latest_agent_run("abnormal-task").unwrap();
    assert!(transcript.contains("任务被异常原因打断，当前状态不明"));
    let request = frontdesk_llm.requests.lock().unwrap()[0].clone();
    let last = request["messages"].as_array().unwrap().last().unwrap()["content"]
        .as_str()
        .unwrap()
        .to_string();
    assert!(last.contains("[异常任务]"));
    assert!(last.contains("当前状态不明"));
    // 幂等：第二次补救不再追加通知。
    let before = frontdesk_llm.request_count();
    manager.reconcile_abnormal_tasks().await;
    tokio::time::sleep(Duration::from_millis(100)).await;
    assert_eq!(frontdesk_llm.request_count(), before);
    manager.close().await;
}

#[tokio::test]
async fn scheduled_report_waits_for_report_after_offset() {
    let worker_llm = MockLlm::start(vec![content_response("定时任务执行完毕")]).await;
    let frontdesk_llm = MockLlm::start(vec![]).await;
    let dir = tempfile::tempdir().unwrap();
    let api = MockOneBot::new();
    let (store, manager) = build_manager(dir.path(), &frontdesk_llm, &worker_llm, api.clone());
    let session = store
        .ensure_session(model::CHAT_PRIVATE, 10001, "主人")
        .unwrap();
    let due = mebot::util::now_ms() - 1000;
    let report_at = due + 3600 * 1000;
    let mut st = ScheduledTask {
        id: "sched-once".to_string(),
        session_id: session.id.clone(),
        title: "延迟汇报".to_string(),
        instructions: "只做一次".to_string(),
        kind: "once".to_string(),
        once_at: due,
        enabled: true,
        next_run_at: due,
        report_delay_seconds: 3600,
        ..Default::default()
    };
    store.create_scheduled_task(&mut st).unwrap();
    manager.start();
    let loc = manager.cfg.location();
    manager.scheduler_tick(Utc::now().with_timezone(&loc)).await;
    assert!(
        wait_for(
            || {
                store
                    .list_tasks(&session.id, 10)
                    .map(|tasks| tasks.len() == 1 && tasks[0].status == model::TASK_INACTIVE)
                    .unwrap_or(false)
            },
            Duration::from_secs(3)
        )
        .await,
        "scheduled worker task did not finish"
    );
    let tasks = store.list_tasks(&session.id, 10).unwrap();
    assert_eq!(tasks[0].report_at, report_at);
    assert_eq!(tasks[0].reported_at, 0);
    tokio::time::sleep(Duration::from_millis(150)).await;
    assert_eq!(
        frontdesk_llm.request_count(),
        0,
        "report must wait until report_at"
    );
    let once = store.get_scheduled_task("sched-once").unwrap().unwrap();
    assert!(!once.enabled);
    assert_eq!(once.next_run_at, 0);
    let future = Utc
        .timestamp_millis_opt(report_at + 1000)
        .single()
        .unwrap()
        .with_timezone(&loc);
    manager.scheduler_tick(future).await;
    assert!(
        wait_for(
            || frontdesk_llm.request_count() >= 1,
            Duration::from_secs(3)
        )
        .await,
        "delayed report was not delivered"
    );
    assert!(
        wait_for(
            || store
                .get_task(&tasks[0].id)
                .ok()
                .flatten()
                .map(|t| t.reported_at > 0)
                .unwrap_or(false),
            Duration::from_secs(2)
        )
        .await,
        "delayed report did not mark task reported"
    );
    manager.close().await;
}

#[tokio::test]
async fn worker_ask_is_answered_by_frontdesk_and_task_continues() {
    let worker_llm = MockLlm::start(vec![
        tool_call_response(vec![("call-ask", "ask", r#"{"question":"用A还是B？"}"#)]),
        content_response("按A完成"),
    ])
    .await;
    let (frontdesk_url, frontdesk_requests) = start_dynamic_frontdesk().await;
    let dir = tempfile::tempdir().unwrap();
    let api = MockOneBot::new();
    let (store, manager) = build_manager_urls(
        dir.path(),
        &frontdesk_url,
        &worker_llm.base_url,
        api.clone(),
    );
    let session = store
        .ensure_session(model::CHAT_PRIVATE, 10001, "主人")
        .unwrap();
    manager.start();
    let task = manager.dispatch(&session, "问一下", "做个选择").unwrap();
    assert!(
        wait_task_done(&store, &task.id, "按A完成").await,
        "task did not resume after ask was answered"
    );
    {
        let worker_reqs = worker_llm.requests.lock().unwrap();
        assert_eq!(worker_reqs.len(), 2);
        let tool_msg = worker_reqs[1]["messages"]
            .as_array()
            .unwrap()
            .iter()
            .rev()
            .find(|m| m["role"] == "tool")
            .unwrap()
            .clone();
        assert_eq!(tool_msg["content"], "前台回答：选A");
    }
    {
        let fd = frontdesk_requests.lock().unwrap();
        assert!(fd.len() >= 2, "frontdesk should handle ask and tool result");
        let first_text = fd[0].to_string();
        assert!(first_text.contains("任务询问"));
        assert!(first_text.contains("用A还是B"));
        assert!(first_text.contains("answer_task"));
        let tool_result = fd[1]["messages"]
            .as_array()
            .unwrap()
            .last()
            .unwrap()
            .clone();
        assert_eq!(tool_result["role"], "tool");
        assert_eq!(tool_result["content"], "回答已送达后台。");
    }
    assert!(
        wait_for(
            || {
                store
                    .get_task(&task.id)
                    .ok()
                    .flatten()
                    .map(|t| t.status == model::TASK_INACTIVE)
                    .unwrap_or(false)
            },
            Duration::from_secs(2)
        )
        .await
    );
    manager.close().await;
}
