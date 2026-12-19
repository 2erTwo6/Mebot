mod common;

use axum::routing::get;
use axum::Router;
use common::wait_for;
use futures_util::{SinkExt, StreamExt};
use mebot::config::OneBotConfig;
use mebot::onebot::{self, OneBotApi, Segment};
use std::net::SocketAddr;
use std::time::Duration;
use tokio_tungstenite::tungstenite::client::IntoClientRequest;
use tokio_tungstenite::tungstenite::http::HeaderValue;
use tokio_tungstenite::tungstenite::Message as WsMessage;

async fn start_server(
    token: &str,
) -> (
    std::sync::Arc<onebot::Server>,
    String,
    tokio::sync::mpsc::Receiver<onebot::Event>,
) {
    let cfg = OneBotConfig {
        listen: "127.0.0.1:0".to_string(),
        path: "/onebot/v11/ws".to_string(),
        access_token: token.to_string(),
        read_limit: 1 << 20,
    };
    let (server, rx) = onebot::Server::new(cfg);
    let app = Router::new()
        .route("/onebot/v11/ws", get(onebot::Server::ws_route))
        .with_state(server.clone());
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    tokio::spawn(async move {
        let _ = axum::serve(
            listener,
            app.into_make_service_with_connect_info::<SocketAddr>(),
        )
        .await;
    });
    (server, format!("ws://{}/onebot/v11/ws", addr), rx)
}

fn request(
    url: &str,
    token: &str,
    self_id: &str,
) -> tokio_tungstenite::tungstenite::handshake::client::Request {
    let mut req = url.into_client_request().unwrap();
    if !token.is_empty() {
        req.headers_mut().insert(
            "Authorization",
            HeaderValue::from_str(&format!("Bearer {}", token)).unwrap(),
        );
    }
    req.headers_mut()
        .insert("X-Self-ID", HeaderValue::from_str(self_id).unwrap());
    req
}

#[tokio::test]
async fn reverse_ws_auth_events_and_action_rpc() {
    let (server, url, mut events) = start_server("secret").await;
    // 错误 token 在升级前即被拒绝。
    let bad = request(&url, "wrong", "999");
    match tokio_tungstenite::connect_async(bad).await {
        Err(tokio_tungstenite::tungstenite::Error::Http(resp)) => {
            assert_eq!(resp.status(), 401);
        }
        other => panic!("expected HTTP 401, got {:?}", other.map(|_| ())),
    }
    let (mut ws, _) = tokio_tungstenite::connect_async(request(&url, "secret", "999"))
        .await
        .unwrap();
    assert!(
        wait_for(|| server.connected(), Duration::from_secs(2)).await,
        "server did not attach websocket"
    );
    assert_eq!(server.self_id_sync(), 999);
    assert!(server.is_connected().await);

    let event = serde_json::json!({
        "time": 1_700_000_000,
        "self_id": 999,
        "post_type": "message",
        "message_type": "group",
        "group_id": 12345,
        "user_id": 42,
        "message_id": 101,
        "message": [
            {"type": "text", "data": {"text": "你好"}},
            {"type": "image", "data": {"url": "https://example.com/a.png", "file": "a.png", "summary": "[动画表情]", "sub_type": 1}}
        ],
        "sender": {"user_id": 42, "nickname": "小明", "card": "明哥", "role": "admin"}
    });
    ws.send(WsMessage::Text(event.to_string().into()))
        .await
        .unwrap();
    let ev = tokio::time::timeout(Duration::from_secs(2), events.recv())
        .await
        .unwrap()
        .unwrap();
    assert_eq!(ev.post_type, "message");
    assert_eq!(ev.group_id.0, 12345);
    assert!(!ev.raw.is_empty());
    let parsed = onebot::parse(&ev).unwrap();
    assert_eq!(parsed.kind, "group");
    assert_eq!(parsed.peer_id, 12345);
    assert_eq!(parsed.sender_id, 42);
    assert_eq!(parsed.sender_name, "明哥");
    assert_eq!(parsed.sender_role, "admin");
    assert_eq!(parsed.text, "你好");
    assert_eq!(parsed.images.len(), 1);
    assert!(parsed.images[0].is_sticker);
    assert!(parsed.parts.iter().any(|p| p.part_type == "image"));

    // action RPC：客户端读到请求后回显响应。
    let server_clone = server.clone();
    let call = tokio::spawn(async move {
        server_clone
            .send_group(12345, vec![Segment::text("hi")])
            .await
    });
    let frame = tokio::time::timeout(Duration::from_secs(2), ws.next())
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    let text = match frame {
        WsMessage::Text(t) => t.to_string(),
        other => panic!("unexpected frame {:?}", other),
    };
    let action: serde_json::Value = serde_json::from_str(&text).unwrap();
    assert_eq!(action["action"], "send_group_msg");
    assert_eq!(action["params"]["group_id"], 12345);
    assert_eq!(action["params"]["message"][0]["type"], "text");
    let echo = action["echo"].as_str().unwrap().to_string();
    ws.send(WsMessage::Text(
        serde_json::json!({"status": "ok", "retcode": 0, "data": {"message_id": 777}, "echo": echo})
            .to_string()
            .into(),
    ))
    .await
    .unwrap();
    let msg_id = tokio::time::timeout(Duration::from_secs(2), call)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    assert_eq!(msg_id, 777);

    // 失败响应会转成错误。
    let server_clone = server.clone();
    let call = tokio::spawn(async move {
        server_clone
            .send_group(12345, vec![Segment::text("fail")])
            .await
    });
    let frame = tokio::time::timeout(Duration::from_secs(2), ws.next())
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    let action: serde_json::Value =
        serde_json::from_str(frame.into_text().unwrap().as_str()).unwrap();
    let echo = action["echo"].as_str().unwrap().to_string();
    ws.send(WsMessage::Text(
        serde_json::json!({"status": "failed", "retcode": 1200, "message": "bad", "echo": echo})
            .to_string()
            .into(),
    ))
    .await
    .unwrap();
    let err = tokio::time::timeout(Duration::from_secs(2), call)
        .await
        .unwrap()
        .unwrap()
        .unwrap_err();
    assert!(err.contains("send_group_msg failed"));
    assert!(err.contains("bad"));

    ws.close(None).await.unwrap();
    let deadline = tokio::time::Instant::now() + Duration::from_secs(2);
    while server.is_connected().await {
        assert!(
            tokio::time::Instant::now() < deadline,
            "server did not detach"
        );
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    server.close().await;
    assert!(!server.connected());
}
