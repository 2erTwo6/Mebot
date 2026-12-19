//! OpenAI-compatible Chat Completions 客户端。

use crate::config::Endpoint;
use anyhow::{anyhow, Result};
use base64::Engine;
use futures_util::StreamExt;
use rand::Rng;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::fmt;
use std::time::{Duration, Instant};
use tracing::{debug, warn};

/// 消息内容：普通字符串或多模态内容块数组。
#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(untagged)]
pub enum Content {
    Text(String),
    Parts(Vec<ContentPart>),
}

impl Default for Content {
    fn default() -> Self {
        Content::Text(String::new())
    }
}

impl Content {
    pub fn as_text(&self) -> String {
        match self {
            Content::Text(t) => t.clone(),
            Content::Parts(parts) => parts
                .iter()
                .filter(|p| p.part_type != "image_url")
                .filter_map(|p| p.text.clone())
                .collect::<Vec<_>>()
                .join(""),
        }
    }
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct ContentPart {
    #[serde(rename = "type")]
    pub part_type: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub text: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub image_url: Option<ImageUrl>,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct ImageUrl {
    pub url: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub detail: Option<String>,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct Message {
    pub role: String,
    #[serde(default)]
    pub content: Content,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub name: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub tool_calls: Vec<ToolCall>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tool_call_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reasoning_content: Option<String>,
}

impl Message {
    pub fn is_empty_content(&self) -> bool {
        match &self.content {
            Content::Text(t) => t.trim().is_empty(),
            Content::Parts(p) => p.is_empty(),
        }
    }
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct ToolCall {
    #[serde(default)]
    pub id: String,
    #[serde(rename = "type", default)]
    pub call_type: String,
    #[serde(default)]
    pub function: CallFunc,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct CallFunc {
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub arguments: String,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct Tool {
    #[serde(rename = "type", default = "function_type")]
    pub tool_type: String,
    pub function: Function,
}

fn function_type() -> String {
    "function".to_string()
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct Function {
    pub name: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub description: String,
    #[serde(default)]
    pub parameters: Value,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct Usage {
    #[serde(default)]
    pub prompt_tokens: i32,
    #[serde(default)]
    pub completion_tokens: i32,
    #[serde(default)]
    pub total_tokens: i32,
}

impl Usage {
    pub fn add(&self, other: &Usage) -> Usage {
        Usage {
            prompt_tokens: self.prompt_tokens + other.prompt_tokens,
            completion_tokens: self.completion_tokens + other.completion_tokens,
            total_tokens: self.total_tokens + other.total_tokens,
        }
    }
}

#[derive(Clone, Debug, Default)]
pub struct Response {
    pub content: String,
    pub reasoning_content: String,
    pub tool_calls: Vec<ToolCall>,
    pub finish_reason: String,
    pub usage: Usage,
    pub model: String,
}

#[derive(Clone, Debug, Default)]
pub struct Request {
    pub messages: Vec<Message>,
    pub tools: Vec<Tool>,
}

#[derive(Debug, Clone)]
pub struct ApiError {
    pub status_code: u16,
    pub message: String,
    pub body: String,
}

impl fmt::Display for ApiError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        if !self.body.is_empty() && self.message.is_empty() {
            write!(f, "llm http {}: {}", self.status_code, self.body)
        } else {
            write!(f, "llm http {}: {}", self.status_code, self.message)
        }
    }
}

impl std::error::Error for ApiError {}

#[derive(Clone)]
pub struct Client {
    base_url: String,
    api_key: String,
    model: String,
    http: reqwest::Client,
    headers: Vec<(String, String)>,
}

impl Client {
    /// 从配置构建客户端；不会发起网络请求。
    pub fn new(cfg: &Endpoint) -> Self {
        let timeout_ms = cfg.timeout_ms();
        let timeout = if timeout_ms < 0 {
            None
        } else if timeout_ms == 0 {
            Some(Duration::from_secs(120))
        } else {
            Some(Duration::from_millis(timeout_ms as u64))
        };
        let mut builder = reqwest::Client::builder();
        if let Some(t) = timeout {
            builder = builder.timeout(t);
        }
        let http = builder.build().unwrap_or_else(|_| reqwest::Client::new());
        let headers = cfg
            .extra_headers
            .as_ref()
            .map(|m| m.iter().map(|(k, v)| (k.clone(), v.clone())).collect())
            .unwrap_or_default();
        Self {
            base_url: cfg.base_url.trim_end_matches('/').to_string(),
            api_key: cfg.api_key.clone(),
            model: cfg.model.clone(),
            http,
            headers,
        }
    }

    pub fn model(&self) -> &str {
        &self.model
    }

    /// 发送一次 chat completion，遇到瞬时错误重试最多三次。
    pub async fn complete(&self, req: Request) -> Result<Response> {
        let mut messages = req.messages;
        // 一部分兼容实现拒绝 content:null 的 assistant 工具调用消息。
        for m in &mut messages {
            if matches!(m.content, Content::Text(ref t) if t.is_empty())
                && m.tool_calls.is_empty()
                && m.role == "assistant"
            {
                // 空字符串对 assistant 工具调用消息有效，保持 Content::Text("")。
            }
        }
        #[derive(Serialize)]
        struct ApiRequest<'a> {
            model: &'a str,
            messages: &'a [Message],
            #[serde(skip_serializing_if = "Option::is_none")]
            tools: Option<&'a [Tool]>,
        }
        let body = ApiRequest {
            model: &self.model,
            messages: &messages,
            tools: if req.tools.is_empty() {
                None
            } else {
                Some(&req.tools)
            },
        };
        let payload =
            serde_json::to_vec(&body).map_err(|e| anyhow!("marshal completion request: {}", e))?;

        let mut last_err: Option<anyhow::Error> = None;
        for attempt in 0..3 {
            if attempt > 0 {
                let delay = Duration::from_secs(1 << (attempt - 1))
                    + Duration::from_millis(rand::thread_rng().gen_range(0..250));
                tokio::time::sleep(delay).await;
            }
            match self.once(&payload).await {
                Ok(resp) => return Ok(resp),
                Err((err, retry)) => {
                    last_err = Some(err);
                    if !retry {
                        break;
                    }
                    warn!(attempt = attempt + 1, error = %last_err.as_ref().unwrap(), "llm request retrying");
                }
            }
        }
        Err(last_err.unwrap_or_else(|| anyhow!("llm request failed")))
    }

    async fn once(&self, payload: &[u8]) -> std::result::Result<Response, (anyhow::Error, bool)> {
        let mut url = self.base_url.clone();
        if !url.ends_with("/chat/completions") {
            url.push_str("/chat/completions");
        }
        let start = Instant::now();
        let mut builder = self
            .http
            .post(&url)
            .header("Content-Type", "application/json")
            .body(payload.to_vec());
        if !self.api_key.is_empty() {
            builder = builder.header("Authorization", format!("Bearer {}", self.api_key));
        }
        for (k, v) in &self.headers {
            builder = builder.header(k.as_str(), v.as_str());
        }
        let resp = builder
            .send()
            .await
            .map_err(|e| (anyhow!("llm request: {}", e), true))?;
        let status = resp.status();
        let retry_after = resp
            .headers()
            .get("retry-after")
            .and_then(|v| v.to_str().ok())
            .and_then(|s| s.parse::<u64>().ok());
        let body = read_limited(resp, 8 << 20)
            .await
            .map_err(|e| (anyhow!("read llm response: {}", e), true))?;
        if !status.is_success() {
            let text = String::from_utf8_lossy(&body);
            let body_trunc = truncate_str(&text, 2000);
            let mut message = String::new();
            if let Ok(parsed) = serde_json::from_slice::<ApiResponse>(&body) {
                if let Some(err) = parsed.error {
                    message = err.message.unwrap_or_default();
                }
            }
            if message.is_empty() {
                message = status.canonical_reason().unwrap_or("").to_string();
                if message.is_empty() {
                    message = format!("HTTP {}", status.as_u16());
                }
            }
            let retry = matches!(status.as_u16(), 408 | 409 | 429) || status.as_u16() >= 500;
            if retry {
                if let Some(secs) = retry_after {
                    if secs > 0 && secs <= 30 {
                        tokio::time::sleep(Duration::from_secs(secs)).await;
                    }
                }
            }
            return Err((
                ApiError {
                    status_code: status.as_u16(),
                    message,
                    body: body_trunc,
                }
                .into(),
                retry,
            ));
        }
        let parsed: ApiResponse = serde_json::from_slice(&body)
            .map_err(|e| (anyhow!("decode llm response: {}", e), false))?;
        if let Some(err) = parsed.error {
            return Err((
                ApiError {
                    status_code: status.as_u16(),
                    message: err.message.unwrap_or_default(),
                    body: truncate_str(&String::from_utf8_lossy(&body), 2000),
                }
                .into(),
                false,
            ));
        }
        let mut choices = parsed.choices;
        if choices.is_empty() {
            return Err((anyhow!("llm returned no choices"), false));
        }
        let choice = choices.remove(0);
        let content = content_text(choice.message.content);
        let reasoning = choice.message.reasoning_content.unwrap_or_default();
        let tool_calls = choice.message.tool_calls;
        let resp = Response {
            content,
            reasoning_content: reasoning.clone(),
            tool_calls,
            finish_reason: choice.finish_reason.unwrap_or_default(),
            usage: parsed.usage.unwrap_or_default(),
            model: parsed.model.unwrap_or_default(),
        };
        if resp.content.is_empty() && resp.tool_calls.is_empty() {
            warn!(
                finish_reason = %resp.finish_reason,
                reasoning_len = reasoning.len(),
                body = %truncate_str(&String::from_utf8_lossy(&body), 1200),
                "provider returned empty completion"
            );
        }
        debug!(
            duration_ms = start.elapsed().as_millis() as i64,
            prompt_tokens = resp.usage.prompt_tokens,
            completion_tokens = resp.usage.completion_tokens,
            finish_reason = %resp.finish_reason,
            tool_calls = resp.tool_calls.len(),
            "llm completion"
        );
        Ok(resp)
    }
}

fn truncate_str(s: &str, n: usize) -> String {
    if s.len() <= n {
        return s.to_string();
    }
    let mut cut = n;
    while cut > 0 && !s.is_char_boundary(cut) {
        cut -= 1;
    }
    format!("{}...", &s[..cut])
}

async fn read_limited(resp: reqwest::Response, max: usize) -> Result<Vec<u8>> {
    if let Some(len) = resp.content_length() {
        if len as usize > max {
            return Err(anyhow!("response exceeds {} bytes", max));
        }
    }
    let mut out = Vec::new();
    let mut stream = resp.bytes_stream();
    while let Some(chunk) = stream.next().await {
        let chunk = chunk.map_err(|e| anyhow!("read body: {}", e))?;
        if out.len() + chunk.len() > max {
            return Err(anyhow!("response exceeds {} bytes", max));
        }
        out.extend_from_slice(&chunk);
    }
    Ok(out)
}

#[derive(Deserialize)]
struct ApiResponse {
    #[serde(default)]
    model: Option<String>,
    #[serde(default)]
    choices: Vec<ApiChoice>,
    #[serde(default)]
    usage: Option<Usage>,
    #[serde(default)]
    error: Option<ApiErrorBody>,
}

#[derive(Deserialize)]
struct ApiChoice {
    message: ApiMessage,
    #[serde(default)]
    finish_reason: Option<String>,
}

#[derive(Deserialize, Default)]
struct ApiMessage {
    #[serde(default)]
    content: Option<Value>,
    #[serde(default)]
    tool_calls: Vec<ToolCall>,
    #[serde(default)]
    reasoning_content: Option<String>,
}

#[derive(Deserialize)]
struct ApiErrorBody {
    #[serde(default)]
    message: Option<String>,
}

fn content_text(raw: Option<Value>) -> String {
    match raw {
        None | Some(Value::Null) => String::new(),
        Some(Value::String(s)) => s,
        Some(Value::Array(items)) => {
            let mut b = String::new();
            for item in items {
                let typ = item.get("type").and_then(|v| v.as_str()).unwrap_or("");
                if typ == "reasoning" || typ == "reasoning_content" {
                    continue;
                }
                if let Some(text) = item.get("text").and_then(|v| v.as_str()) {
                    b.push_str(text);
                }
            }
            b
        }
        Some(other) => other.to_string(),
    }
}

pub fn user_text(text: impl Into<String>) -> Message {
    Message {
        role: "user".to_string(),
        content: Content::Text(text.into()),
        ..Default::default()
    }
}

pub fn system_text(text: impl Into<String>) -> Message {
    Message {
        role: "system".to_string(),
        content: Content::Text(text.into()),
        ..Default::default()
    }
}

pub fn user_with_images(text: impl Into<String>, images: &[String]) -> Message {
    let mut parts = vec![ContentPart {
        part_type: "text".to_string(),
        text: Some(text.into()),
        image_url: None,
    }];
    for img in images {
        parts.push(ContentPart {
            part_type: "image_url".to_string(),
            text: None,
            image_url: Some(ImageUrl {
                url: img.clone(),
                detail: Some("auto".to_string()),
            }),
        });
    }
    Message {
        role: "user".to_string(),
        content: Content::Parts(parts),
        ..Default::default()
    }
}

pub fn data_url(mime: &str, data: &[u8]) -> String {
    format!(
        "data:{};base64,{}",
        mime,
        base64::engine::general_purpose::STANDARD.encode(data)
    )
}

pub fn tool_result(call_id: impl Into<String>, content: impl Into<String>) -> Message {
    Message {
        role: "tool".to_string(),
        content: Content::Text(content.into()),
        tool_call_id: Some(call_id.into()),
        ..Default::default()
    }
}

pub fn new_tool(name: &str, description: &str, parameters: Value) -> Tool {
    Tool {
        tool_type: "function".to_string(),
        function: Function {
            name: name.to_string(),
            description: description.to_string(),
            parameters,
        },
    }
}
