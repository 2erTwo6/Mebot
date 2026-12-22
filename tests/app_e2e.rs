mod common;

use axum::routing::get;
use axum::Router;
use common::{content_response, test_config, wait_for, MockLlm};
use futures_util::{SinkExt, StreamExt};
use mebot::agent;
use mebot::app::App;
use mebot::llm;
use mebot::media;
use mebot::onebot::{self, OneBotApi};
use mebot::reply;
use mebot::store::Store;
use serde_json::{json, Value};
use std::net::SocketAddr;
use std::sync::Arc;
use std::time::Duration;
use tokio_tungstenite::tungstenite::client::IntoClientRequest;
use tokio_tungstenite::tungstenite::http::HeaderValue;
use tokio_tungstenite::tungstenite::Message as WsMessage;
use tokio_util::sync::CancellationToken;

struct Harness {
    _dir: tempfile::TempDir,
    app: Arc<App>,
    store: Arc<Store>,
    group_llm: MockLlm,
    frontdesk_llm: MockLlm,
    server: Arc<onebot::Server>,
    ws: tokio_tungstenite::WebSocketStream<
        tokio_tungstenite::MaybeTlsStream<tokio::net::TcpStream>,
    >,
    app_task: tokio::task::JoinHandle<()>,
    token: CancellationToken,
}

async fn connect_ws(
    url: &str,
) -> tokio_tungstenite::WebSocketStream<tokio_tungstenite::MaybeTlsStream<tokio::net::TcpStream>> {
    let mut req = url.into_client_request().unwrap();
    req.headers_mut().insert(
        "Authorization",
        HeaderValue::from_str("Bearer tok").unwrap(),
    );
    req.headers_mut()
        .insert("X-Self-ID", HeaderValue::from_static("999"));
    tokio_tungstenite::connect_async(req).await.unwrap().0
}

async fn build_harness() -> Harness {
    let group_llm = MockLlm::start(vec![content_response("收到啦")]).await;
    let frontdesk_llm = MockLlm::start(vec![content_response("你好，主人")]).await;
    let worker_llm = MockLlm::start(vec![]).await;
    let judge_llm = MockLlm::start(vec![]).await;
    let dir = tempfile::tempdir().unwrap();
    let mut cfg = test_config(dir.path(), &group_llm.base_url);
    cfg.llm.private.orchestrator.base_url = frontdesk_llm.base_url.clone();
    cfg.llm.private.worker.base_url = worker_llm.base_url.clone();
    cfg.llm.proactive_judge.base_url = judge_llm.base_url.clone();
    // 概率主动回复降为 0，避免非显式事件影响断言。
    cfg.groups.proactive.probability.threshold = 0.0;
    cfg.groups.proactive.scenario.enabled = false;
    let cfg = Arc::new(cfg);
    let store = Arc::new(Store::open(&cfg.db_path()).unwrap());
    let (ob, events) = onebot::Server::new(cfg.onebot.clone());
    let api: Arc<dyn OneBotApi> = ob.clone();
    let media_pipeline = media::Pipeline::new(
        store.clone(),
        cfg.image.clone(),
        cfg.media_dir(),
        None,
        api.clone(),
    );
    let group_client = Arc::new(llm::Client::new(&cfg.llm.group));
    let reply_engine = reply::Engine::new(store.clone(), cfg.clone(), group_client, api.clone());
    let frontdesk_client = Arc::new(llm::Client::new(&cfg.llm.private.orchestrator));
    let worker_client = Arc::new(llm::Client::new(&cfg.llm.private.worker));
    let manager = agent::Manager::new(
        store.clone(),
        cfg.clone(),
        frontdesk_client,
        worker_client,
        api.clone(),
    );
    manager.set_ready_check(Arc::new({
        let ready_ob = ob.clone();
        move || ready_ob.connected()
    }));
    let app = App::new(
        cfg.clone(),
        store.clone(),
        ob.clone(),
        media_pipeline.clone(),
        reply_engine.clone(),
        manager.clone(),
        events,
    );

    let router = Router::new()
        .route(&cfg.onebot.path, get(onebot::Server::ws_route))
        .with_state(ob.clone());
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    tokio::spawn(async move {
        let _ = axum::serve(
            listener,
            router.into_make_service_with_connect_info::<SocketAddr>(),
        )
        .await;
    });
    media_pipeline.start();
    manager.start();
    let token = CancellationToken::new();
    let app_task = {
        let app = app.clone();
        let token = token.clone();
        tokio::spawn(async move {
            app.run(token).await;
        })
    };
    let ws = connect_ws(&format!("ws://{}/onebot/v11/ws", addr)).await;
    assert!(wait_for(|| ob.connected(), Duration::from_secs(2)).await);
    Harness {
        _dir: dir,
        app,
        store,
        group_llm,
        frontdesk_llm,
        server: ob,
        ws,
        app_task,
        token,
    }
}

impl Harness {
    async fn send_event(&mut self, event: Value) {
        self.ws
            .send(WsMessage::Text(event.to_string().into()))
            .await
            .unwrap();
    }

    async fn next_action(&mut self) -> Value {
        loop {
            let frame = tokio::time::timeout(Duration::from_secs(3), self.ws.next())
                .await
                .expect("timed out waiting for action")
                .expect("ws closed")
                .expect("ws error");
            match frame {
                WsMessage::Text(text) => {
                    let value: Value = serde_json::from_str(text.as_str()).unwrap();
                    if value.get("action").is_some() {
                        return value;
                    }
                }
                WsMessage::Ping(_) | WsMessage::Pong(_) => continue,
                other => panic!("unexpected ws frame: {:?}", other),
            }
        }
    }

    async fn respond_action(&mut self, action: &Value, message_id: i64) {
        let echo = action["echo"].as_str().unwrap().to_string();
        self.ws
            .send(WsMessage::Text(
                json!({"status": "ok", "retcode": 0, "data": {"message_id": message_id}, "echo": echo})
                    .to_string()
                    .into(),
            ))
            .await
            .unwrap();
    }

    async fn shutdown(self) {
        self.token.cancel();
        let _ = tokio::time::timeout(Duration::from_secs(3), self.app_task).await;
        self.app.close().await;
        self.server.close().await;
    }
}

#[tokio::test]
async fn group_and_private_events_trigger_replies_and_commands() {
    let mut h = build_harness().await;
    h.send_event(json!({
        "time": 1_700_000_000,
        "self_id": 999,
        "post_type": "message",
        "message_type": "group",
        "group_id": 12345,
        "user_id": 42,
        "message_id": 101,
        "message": [
            {"type": "at", "data": {"qq": "999"}},
            {"type": "text", "data": {"text": " 你好"}}
        ],
        "sender": {"user_id": 42, "nickname": "小明", "card": "", "role": "member"}
    }))
    .await;
    let action = h.next_action().await;
    assert_eq!(action["action"], "send_group_msg");
    assert_eq!(action["params"]["group_id"], 12345);
    let segs = action["params"]["message"].as_array().unwrap();
    assert_eq!(segs[0]["type"], "reply");
    assert_eq!(segs[0]["data"]["id"], "101");
    let text: String = segs
        .iter()
        .filter(|s| s["type"] == "text")
        .map(|s| s["data"]["text"].as_str().unwrap())
        .collect();
    assert_eq!(text.trim(), "收到啦");
    h.respond_action(&action, 7001).await;
    assert!(
        wait_for(
            || {
                let session_id = "qq:group:12345";
                let max = h.store.max_message_id(session_id).unwrap_or(0);
                h.store
                    .list_messages_up_to(session_id, max, 10)
                    .map(|msgs| {
                        msgs.len() == 2
                            && msgs[1].role == "assistant"
                            && msgs[1].platform_message_id == Some(7001)
                    })
                    .unwrap_or(false)
            },
            Duration::from_secs(3)
        )
        .await,
        "group reply was not stored after send"
    );
    assert_eq!(h.group_llm.request_count(), 1);

    // 私聊消息 -> frontdesk -> send_private_msg。
    h.send_event(json!({
        "time": 1_700_000_001,
        "self_id": 999,
        "post_type": "message",
        "message_type": "private",
        "sub_type": "friend",
        "user_id": 10001,
        "message_id": 202,
        "message": [{"type": "text", "data": {"text": "在吗"}}],
        "sender": {"user_id": 10001, "nickname": "主人"}
    }))
    .await;
    let action = h.next_action().await;
    assert_eq!(action["action"], "send_private_msg");
    assert_eq!(action["params"]["user_id"], 10001);
    let text: String = action["params"]["message"]
        .as_array()
        .unwrap()
        .iter()
        .filter(|s| s["type"] == "text")
        .map(|s| s["data"]["text"].as_str().unwrap())
        .collect();
    assert_eq!(text, "你好，主人");
    h.respond_action(&action, 7002).await;
    assert!(
        wait_for(
            || {
                let session_id = "qq:private:10001";
                let max = h.store.max_message_id(session_id).unwrap_or(0);
                h.store
                    .list_messages_up_to(session_id, max, 10)
                    .map(|msgs| {
                        msgs.len() == 2
                            && msgs[1].role == "assistant"
                            && msgs[1].plain_text() == "你好，主人"
                    })
                    .unwrap_or(false)
            },
            Duration::from_secs(3)
        )
        .await,
        "private reply was not stored"
    );
    assert_eq!(h.frontdesk_llm.request_count(), 1);

    // 群命令 /sid 只走命令路径，不再唤醒群模型。
    h.send_event(json!({
        "time": 1_700_000_002,
        "self_id": 999,
        "post_type": "message",
        "message_type": "group",
        "group_id": 12345,
        "user_id": 10001,
        "message_id": 102,
        "message": [{"type": "text", "data": {"text": "/sid"}}],
        "sender": {"user_id": 10001, "nickname": "主人", "card": "", "role": "member"}
    }))
    .await;
    let action = h.next_action().await;
    assert_eq!(action["action"], "send_group_msg");
    let text: String = action["params"]["message"]
        .as_array()
        .unwrap()
        .iter()
        .filter(|s| s["type"] == "text")
        .map(|s| s["data"]["text"].as_str().unwrap())
        .collect();
    assert!(text.contains("群号：12345"));
    assert!(text.contains("会话：qq:group:12345"));
    h.respond_action(&action, 7003).await;
    assert_eq!(h.group_llm.request_count(), 1);

    // 非主人发送受保护命令不会得到回复。
    h.send_event(json!({
        "time": 1_700_000_003,
        "self_id": 999,
        "post_type": "message",
        "message_type": "group",
        "group_id": 12345,
        "user_id": 42,
        "message_id": 103,
        "message": [{"type": "text", "data": {"text": "/sid"}}],
        "sender": {"user_id": 42, "nickname": "小明", "card": "", "role": "member"}
    }))
    .await;
    // 不应产生任何模型请求；给事件一点处理时间后请求数仍为 1。
    tokio::time::sleep(Duration::from_millis(100)).await;
    assert_eq!(h.group_llm.request_count(), 1);

    // 普通群消息入库；随后主人 /clear，控制操作排队清空本群历史。
    h.send_event(json!({
        "time": 1_700_000_004,
        "self_id": 999,
        "post_type": "message",
        "message_type": "group",
        "group_id": 12345,
        "user_id": 42,
        "message_id": 104,
        "message": [{"type": "text", "data": {"text": "普通聊天"}}],
        "sender": {"user_id": 42, "nickname": "小明", "card": "", "role": "member"}
    }))
    .await;
    let session_id = "qq:group:12345";
    let target_count = 4usize; // @消息、bot 回复、非主人 /sid、上述普通聊天
    assert!(
        wait_for(
            || {
                let max = h.store.max_message_id(session_id).unwrap_or(0);
                h.store
                    .list_messages_up_to(session_id, max, 20)
                    .map(|m| m.len() == target_count)
                    .unwrap_or(false)
            },
            Duration::from_secs(2)
        )
        .await,
        "group messages were not ingested"
    );
    h.send_event(json!({
        "time": 1_700_000_005,
        "self_id": 999,
        "post_type": "message",
        "message_type": "group",
        "group_id": 12345,
        "user_id": 10001,
        "message_id": 105,
        "message": [{"type": "text", "data": {"text": "/clear"}}],
        "sender": {"user_id": 10001, "nickname": "主人", "card": "", "role": "member"}
    }))
    .await;
    let action = h.next_action().await;
    assert_eq!(action["action"], "send_group_msg");
    let text: String = action["params"]["message"]
        .as_array()
        .unwrap()
        .iter()
        .filter(|s| s["type"] == "text")
        .map(|s| s["data"]["text"].as_str().unwrap())
        .collect();
    assert_eq!(
        text,
        format!("已清空本群历史（删除 {} 条消息）。", target_count)
    );
    h.respond_action(&action, 7004).await;
    assert!(
        wait_for(
            || h.store.max_message_id(session_id).unwrap_or(-1) == 0,
            Duration::from_secs(2)
        )
        .await,
        "group history was not cleared"
    );

    h.shutdown().await;
}

#[tokio::test]
async fn flood_allows_first_mention_and_resets_after_interruption() {
    let mut h = build_harness().await;
    h.group_llm.push(content_response("又收到啦"));
    let event = |id, sender, mention| {
        let mut message = vec![json!({"type":"text","data":{"text":"你好"}})];
        if mention {
            message.insert(0, json!({"type":"at","data":{"qq":"999"}}));
        }
        json!({
            "time": 1_700_000_000, "self_id":999, "post_type":"message",
            "message_type":"group", "group_id":12345, "user_id":sender,
            "message_id":id, "message":message, "sender":{"user_id":sender,"role":"member"}
        })
    };
    for id in 1..=5 {
        h.send_event(event(id, 42, false)).await;
    }
    h.send_event(event(6, 42, true)).await;
    let first = h.next_action().await;
    assert_eq!(first["params"]["message"][0]["data"]["id"], "6");
    h.respond_action(&first, 7001).await;
    for id in 7..=11 {
        h.send_event(event(id, 42, true)).await;
    }
    assert!(
        wait_for(
            || h.store
                .get_message_by_platform_id("qq:group:12345", 11)
                .unwrap()
                .is_some(),
            Duration::from_secs(2)
        )
        .await
    );
    h.send_event(event(12, 43, false)).await;
    h.send_event(event(13, 42, true)).await;
    let second = h.next_action().await;
    assert_eq!(second["params"]["message"][0]["data"]["id"], "13");
    h.respond_action(&second, 7002).await;
    assert_eq!(h.group_llm.request_count(), 2);
    h.shutdown().await;
}
