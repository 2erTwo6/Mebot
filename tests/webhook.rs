mod common;

use axum::body::Body;
use axum::http::{Method, Request, StatusCode};
use axum::routing::any;
use axum::Router;
use common::{content_response, test_config, wait_for, MockLlm};
use http_body_util::BodyExt;
use mebot::agent;
use mebot::app::App;
use mebot::llm;
use mebot::media;
use mebot::model;
use mebot::onebot::{self, OneBotApi};
use mebot::reply;
use mebot::store::Store;
use serde_json::{json, Value};
use std::sync::Arc;
use std::time::Duration;
use tower::ServiceExt;

struct TestApp {
    _dir: tempfile::TempDir,
    app: Arc<App>,
    store: Arc<Store>,
    agent: Arc<agent::Manager>,
    owner_qq: i64,
    group_llm: MockLlm,
    frontdesk_llm: MockLlm,
    router: Router,
}

async fn build_app() -> TestApp {
    let group_llm = MockLlm::start(vec![content_response("<NONE>")]).await;
    let frontdesk_llm = MockLlm::start(vec![content_response("<NONE>")]).await;
    let worker_llm = MockLlm::start(vec![]).await;
    let dir = tempfile::tempdir().unwrap();
    let mut cfg = test_config(dir.path(), &group_llm.base_url);
    cfg.llm.private.orchestrator.base_url = frontdesk_llm.base_url.clone();
    cfg.llm.private.worker.base_url = worker_llm.base_url.clone();
    cfg.webhook.token = "test-token".to_string();
    let cfg = Arc::new(cfg);
    let store = Arc::new(Store::open(&cfg.db_path()).unwrap());
    store
        .ensure_session(model::CHAT_GROUP, 12345, "测试群")
        .unwrap();
    store
        .ensure_session(model::CHAT_PRIVATE, cfg.owner_qq, "主人")
        .unwrap();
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
    manager.set_ready_check(Arc::new(|| true));
    let app = App::new(
        cfg.clone(),
        store.clone(),
        ob,
        media_pipeline,
        reply_engine,
        manager.clone(),
        events,
    );
    let router = Router::new()
        .route(&cfg.webhook.path, any(App::webhook_route))
        .with_state(app.clone());
    TestApp {
        _dir: dir,
        app,
        store,
        agent: manager,
        owner_qq: cfg.owner_qq,
        group_llm,
        frontdesk_llm,
        router,
    }
}

async fn call(
    router: &Router,
    method: Method,
    token: Option<&str>,
    body: &str,
) -> (StatusCode, Value, Option<String>) {
    let mut builder = Request::builder().method(method).uri("/webhook");
    if let Some(token) = token {
        builder = builder.header("Authorization", format!("Bearer {}", token));
    }
    let req = builder
        .header("Content-Type", "application/json")
        .body(Body::from(body.to_string()))
        .unwrap();
    let resp = router.clone().oneshot(req).await.unwrap();
    let status = resp.status();
    let allow = resp
        .headers()
        .get("allow")
        .and_then(|v| v.to_str().ok())
        .map(|s| s.to_string());
    let bytes = resp.into_body().collect().await.unwrap().to_bytes();
    let val: Value = serde_json::from_slice(&bytes).unwrap();
    (status, val, allow)
}

#[tokio::test]
async fn webhook_method_json_token_and_session_errors() {
    let t = build_app().await;
    let (status, body, allow) = call(&t.router, Method::GET, None, "").await;
    assert_eq!(status, StatusCode::METHOD_NOT_ALLOWED);
    assert_eq!(allow.as_deref(), Some("POST"));
    assert_eq!(body["error"], "method not allowed");

    let (status, body, _) = call(&t.router, Method::POST, Some("test-token"), "{bad").await;
    assert_eq!(status, StatusCode::BAD_REQUEST);
    assert_eq!(body["error"], "invalid JSON body");

    let (status, body, _) = call(
        &t.router,
        Method::POST,
        None,
        &json!({"session_id": "qq:group:12345", "prompt": "hi", "token": "bad"}).to_string(),
    )
    .await;
    assert_eq!(status, StatusCode::UNAUTHORIZED);
    assert_eq!(body["error"], "invalid webhook token");
    assert_eq!(body["ok"], false);

    let (status, body, _) = call(
        &t.router,
        Method::POST,
        Some("test-token"),
        &json!({"session_id": "qq:group:999", "prompt": "hi"}).to_string(),
    )
    .await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    assert_eq!(body["error"], "session not found");

    let (status, body, _) = call(
        &t.router,
        Method::POST,
        Some("test-token"),
        &json!({"session_id": "qq:group:12345"}).to_string(),
    )
    .await;
    assert_eq!(status, StatusCode::BAD_REQUEST);
    assert_eq!(body["error"], "prompt is required");

    // camelCase 与 message 别名字段也可用；token 可放 JSON。
    let (status, body, _) = call(
        &t.router,
        Method::POST,
        None,
        &json!({"sessionId": "qq:group:12345", "message": "hello", "auth_token": "test-token"})
            .to_string(),
    )
    .await;
    assert_eq!(status, StatusCode::ACCEPTED);
    assert_eq!(body["ok"], true);
    assert_eq!(body["session_id"], "qq:group:12345");
    assert!(body["message_id"].as_i64().unwrap() > 0);
    let session = t.store.get_session("qq:group:12345").unwrap().unwrap();
    let msgs = t
        .store
        .list_messages_up_to(
            &session.id,
            t.store.max_message_id(&session.id).unwrap(),
            10,
        )
        .unwrap();
    assert_eq!(msgs[0].plain_text(), "[webhook触发] hello");
    assert_eq!(msgs[0].sender_name, "webhook");
    assert!(
        wait_for(|| t.group_llm.request_count() >= 1, Duration::from_secs(3)).await,
        "webhook should trigger group LLM reply"
    );
    t.app.close().await;
}

#[tokio::test]
async fn webhook_private_busy_returns_conflict() {
    let t = build_app().await;
    let private_id = format!("qq:private:{}", t.owner_qq);
    assert!(t.agent.try_begin_user(&private_id));
    let (status, body, _) = call(
        &t.router,
        Method::POST,
        Some("test-token"),
        &json!({"session_id": private_id, "prompt": "hello"}).to_string(),
    )
    .await;
    assert_eq!(status, StatusCode::CONFLICT);
    assert_eq!(body["error"], "session is busy");
    assert_eq!(body["session_id"], private_id);
    assert!(t
        .store
        .list_messages_up_to(
            &private_id,
            t.store.max_message_id(&private_id).unwrap(),
            10,
        )
        .unwrap()
        .is_empty());

    t.agent.release_user(&private_id);
    let (status, body, _) = call(
        &t.router,
        Method::POST,
        Some("test-token"),
        &json!({"session_id": private_id, "prompt": "hello"}).to_string(),
    )
    .await;
    assert_eq!(status, StatusCode::ACCEPTED);
    assert_eq!(body["ok"], true);
    assert!(
        wait_for(
            || t.frontdesk_llm.request_count() >= 1,
            Duration::from_secs(3)
        )
        .await,
        "webhook should trigger frontdesk"
    );
    t.app.close().await;
}
