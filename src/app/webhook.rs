//! Incoming-only HTTP Webhook：鉴权后向指定会话注入 user 消息并触发回复。

use super::*;
use axum::body::to_bytes;
use axum::extract::Request;
use axum::http::header::{self, HeaderValue};
use axum::http::StatusCode;
use axum::response::{IntoResponse, Response};
use serde::{Deserialize, Serialize};
use subtle::ConstantTimeEq;

const WEBHOOK_MAX_BODY_BYTES: usize = 1 << 20;
const WEBHOOK_USER_PREFIX: &str = "[webhook触发] ";

#[derive(Deserialize, Default)]
struct IncomingWebhookRequest {
    #[serde(default)]
    session_id: String,
    #[serde(rename = "sessionId", default)]
    session_id_camel: String,
    #[serde(default)]
    prompt: String,
    #[serde(default)]
    message: String,
    #[serde(default)]
    token: String,
    #[serde(default)]
    auth_token: String,
}

impl App {
    /// Axum 路由处理器：只接受 POST。
    pub async fn webhook_route(State(app): State<Arc<App>>, req: Request) -> Response {
        if req.method() != axum::http::Method::POST {
            let mut resp = webhook_json(
                StatusCode::METHOD_NOT_ALLOWED,
                false,
                "",
                0,
                "method not allowed",
            );
            resp.headers_mut()
                .insert(header::ALLOW, HeaderValue::from_static("POST"));
            return resp;
        }
        let headers = req.headers().clone();
        let body = match to_bytes(req.into_body(), WEBHOOK_MAX_BODY_BYTES).await {
            Ok(b) => b,
            Err(_) => {
                return webhook_json(
                    StatusCode::PAYLOAD_TOO_LARGE,
                    false,
                    "",
                    0,
                    "invalid JSON body",
                );
            }
        };
        let parsed: IncomingWebhookRequest = match serde_json::from_slice(&body) {
            Ok(v) => v,
            Err(_) => {
                return webhook_json(StatusCode::BAD_REQUEST, false, "", 0, "invalid JSON body");
            }
        };
        let got_token = webhook_token_from_request(&headers, &parsed);
        if !app.valid_webhook_token(&got_token) {
            return webhook_json(
                StatusCode::UNAUTHORIZED,
                false,
                "",
                0,
                "invalid webhook token",
            );
        }
        let session_id = first_non_empty(&[&parsed.session_id, &parsed.session_id_camel])
            .trim()
            .to_string();
        let prompt = first_non_empty(&[&parsed.prompt, &parsed.message])
            .trim()
            .to_string();
        if session_id.is_empty() {
            return webhook_json(
                StatusCode::BAD_REQUEST,
                false,
                "",
                0,
                "session_id is required",
            );
        }
        if prompt.is_empty() {
            return webhook_json(StatusCode::BAD_REQUEST, false, "", 0, "prompt is required");
        }
        let session = match app.store.get_session(&session_id) {
            Ok(Some(s)) => s,
            Ok(None) => {
                return webhook_json(StatusCode::NOT_FOUND, false, "", 0, "session not found");
            }
            Err(e) => {
                error!(session = %session_id, error = %e, "load webhook session");
                return webhook_json(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    false,
                    "",
                    0,
                    "failed to load session",
                );
            }
        };
        let mut reserved = false;
        if session.kind == model::CHAT_PRIVATE {
            if !app.agent.try_begin_user(&session.id) {
                return webhook_json_extra(
                    StatusCode::CONFLICT,
                    false,
                    &session.id,
                    0,
                    "session is busy",
                );
            }
            reserved = true;
        }
        let now = crate::util::now_ms();
        let mut msg = Message {
            session_id: session.id.clone(),
            role: model::ROLE_USER.to_string(),
            sender_name: "webhook".to_string(),
            parts: vec![Part::text(format!("{}{}", WEBHOOK_USER_PREFIX, prompt))],
            event_time: now,
            created_at: now,
            ..Default::default()
        };
        let msg_id = match app.store.insert_message_with_images(&mut msg, &[]) {
            Ok((id, _)) => id,
            Err(e) => {
                if reserved {
                    app.agent.release_user(&session.id);
                }
                error!(session = %session.id, error = %e, "insert webhook message");
                return webhook_json(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    false,
                    "",
                    0,
                    "failed to store webhook message",
                );
            }
        };
        msg.id = msg_id;
        match session.kind.as_str() {
            model::CHAT_PRIVATE => {
                if !app.agent.submit_user(&session, &msg) {
                    app.agent.release_user(&session.id);
                    return webhook_json(
                        StatusCode::SERVICE_UNAVAILABLE,
                        false,
                        &session.id,
                        msg_id,
                        "failed to enqueue LLM response",
                    );
                }
            }
            model::CHAT_GROUP => {
                app.reply.submit(
                    model::Trigger {
                        session_id: session.id.clone(),
                        reason: model::TRIGGER_MANUAL.to_string(),
                        hint: "这是一条由 incoming webhook 注入并触发回复的消息。".to_string(),
                        sender_name: "webhook".to_string(),
                        group_name: session.display_name.clone(),
                        self_id: app.onebot.self_id_sync(),
                        at_ms: now,
                        ..Default::default()
                    },
                    session.peer_id,
                    &session.display_name,
                );
            }
            _ => {
                if reserved {
                    app.agent.release_user(&session.id);
                }
                return webhook_json(
                    StatusCode::UNPROCESSABLE_ENTITY,
                    false,
                    &session.id,
                    0,
                    "unsupported session kind",
                );
            }
        }
        info!(session = %session.id, kind = %session.kind, message_id = msg_id, "webhook triggered LLM response");
        webhook_json(StatusCode::ACCEPTED, true, &session.id, msg_id, "")
    }

    fn valid_webhook_token(&self, got: &str) -> bool {
        let expected = &self.cfg.webhook.token;
        if expected.is_empty() || got.is_empty() {
            return false;
        }
        got.as_bytes().ct_eq(expected.as_bytes()).into()
    }
}

fn webhook_token_from_request(
    headers: &axum::http::HeaderMap,
    req: &IncomingWebhookRequest,
) -> String {
    let body = first_non_empty(&[&req.token, &req.auth_token]);
    if !body.trim().is_empty() {
        return body.trim().to_string();
    }
    if let Some(token) = headers.get("x-webhook-token").and_then(|v| v.to_str().ok()) {
        let token = token.trim();
        if !token.is_empty() {
            return token.to_string();
        }
    }
    if let Some(auth) = headers.get("authorization").and_then(|v| v.to_str().ok()) {
        let auth = auth.trim();
        if auth.len() >= 7 && auth.as_bytes()[..7].eq_ignore_ascii_case(b"Bearer ") {
            return auth[7..].trim().to_string();
        }
    }
    String::new()
}

fn first_non_empty<'a>(values: &[&'a str]) -> &'a str {
    for value in values {
        if !value.trim().is_empty() {
            return value;
        }
    }
    ""
}

fn webhook_json(
    status: StatusCode,
    ok: bool,
    session_id: &str,
    message_id: i64,
    error: &str,
) -> Response {
    webhook_json_extra(status, ok, session_id, message_id, error)
}

fn webhook_json_extra(
    status: StatusCode,
    ok: bool,
    session_id: &str,
    message_id: i64,
    error: &str,
) -> Response {
    #[derive(Serialize)]
    struct WireResponse<'a> {
        ok: bool,
        #[serde(skip_serializing_if = "is_empty_str")]
        session_id: &'a str,
        #[serde(skip_serializing_if = "is_zero_i64")]
        message_id: i64,
        #[serde(skip_serializing_if = "is_empty_str")]
        error: &'a str,
    }
    fn is_empty_str(value: &&str) -> bool {
        value.is_empty()
    }
    fn is_zero_i64(value: &i64) -> bool {
        *value == 0
    }
    let mut body = serde_json::to_string(&WireResponse {
        ok,
        session_id,
        message_id,
        error,
    })
    .unwrap_or_default();
    body.push('\n');
    (
        status,
        [(header::CONTENT_TYPE, "application/json; charset=utf-8")],
        body,
    )
        .into_response()
}
