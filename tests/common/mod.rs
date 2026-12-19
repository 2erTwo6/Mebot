#![allow(dead_code)]

use async_trait::async_trait;
use axum::extract::State;
use axum::routing::post;
use axum::{Json, Router};
use mebot::config;
use mebot::model;
use mebot::onebot::{ForwardMessage, GroupMemberInfo, OneBotApi, Segment};
use serde_json::{json, Value};
use std::collections::{HashMap, VecDeque};
use std::sync::atomic::{AtomicI64, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

/// 本地模拟 LLM 服务，按请求顺序依次返回脚本化响应。
pub struct MockLlm {
    pub base_url: String,
    pub requests: Arc<Mutex<Vec<Value>>>,
    responses: Arc<Mutex<VecDeque<Value>>>,
}

impl MockLlm {
    pub async fn start(responses: Vec<Value>) -> Self {
        let queue: VecDeque<Value> = responses.into();
        let responses = Arc::new(Mutex::new(queue));
        let requests = Arc::new(Mutex::new(Vec::new()));
        #[derive(Clone)]
        struct StateData {
            responses: Arc<Mutex<VecDeque<Value>>>,
            requests: Arc<Mutex<Vec<Value>>>,
        }
        async fn handler(State(state): State<StateData>, Json(body): Json<Value>) -> Json<Value> {
            state.requests.lock().unwrap().push(body);
            let next = state.responses.lock().unwrap().pop_front().unwrap_or_else(|| {
                json!({"choices": [{"message": {"content": "<NONE>"}, "finish_reason": "stop"}]})
            });
            Json(next)
        }
        let state = StateData {
            responses: responses.clone(),
            requests: requests.clone(),
        };
        let app = Router::new()
            .route("/v1/chat/completions", post(handler))
            .with_state(state);
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        tokio::spawn(async move {
            let _ = axum::serve(listener, app).await;
        });
        Self {
            base_url: format!("http://{}/v1", addr),
            requests,
            responses,
        }
    }

    pub fn push(&self, response: Value) {
        self.responses.lock().unwrap().push_back(response);
    }

    pub fn request_count(&self) -> usize {
        self.requests.lock().unwrap().len()
    }
}

pub fn content_response(content: &str) -> Value {
    json!({"choices": [{"message": {"content": content}, "finish_reason": "stop"}]})
}

pub fn tool_call_response(calls: Vec<(&str, &str, &str)>) -> Value {
    // (id, name, arguments)
    let tool_calls: Vec<Value> = calls
        .into_iter()
        .map(|(id, name, args)| {
            json!({
                "id": id,
                "type": "function",
                "function": {"name": name, "arguments": args}
            })
        })
        .collect();
    json!({"choices": [{"message": {"content": "", "tool_calls": tool_calls}, "finish_reason": "tool_calls"}]})
}

pub fn test_config_yaml(llm_url: &str) -> String {
    format!(
        r#"
owner_qq: 10001
bot_name: TestBot
persona: 测试人设
data_dir: ./data
onebot:
  access_token: tok
groups:
  allow_all: true
  reply:
    quote: true
    cooldown: 0s
llm:
  group:
    base_url: {llm_url}
    api_key: key
    model: test-model
  private:
    orchestrator:
      model: frontdesk-model
    worker:
      model: worker-model
image:
  caption:
    enabled: false
agent:
  workspace: ./ws
"#
    )
}

pub fn test_config(dir: &std::path::Path, llm_url: &str) -> config::Config {
    config::parse(&test_config_yaml(llm_url), dir).unwrap()
}

#[derive(Default)]
pub struct MockOneBot {
    pub group_messages: Mutex<Vec<(i64, Vec<Segment>)>>,
    pub group_forwards: Mutex<Vec<(i64, Vec<Segment>)>>,
    pub private_messages: Mutex<PrivateSends>,
    pub uploads: Mutex<Vec<(i64, String, String)>>,
    pub member_info: Mutex<HashMap<(i64, i64), GroupMemberInfo>>,
    pub get_message_result: Mutex<Value>,
    pub forwards: Mutex<HashMap<String, Vec<ForwardMessage>>>,
    pub fail_group: Mutex<bool>,
    next_id: AtomicI64,
}

pub type PrivateSend = (i64, Vec<Segment>, Option<Duration>);
pub type PrivateSends = Vec<PrivateSend>;

impl MockOneBot {
    pub fn new() -> Arc<Self> {
        Arc::new(Self {
            next_id: AtomicI64::new(1000),
            ..Default::default()
        })
    }

    fn next_id(&self) -> i64 {
        self.next_id.fetch_add(1, Ordering::SeqCst)
    }

    pub fn group_sent(&self) -> Vec<(i64, Vec<Segment>)> {
        self.group_messages.lock().unwrap().clone()
    }

    pub fn forwards_sent(&self) -> Vec<(i64, Vec<Segment>)> {
        self.group_forwards.lock().unwrap().clone()
    }

    pub fn private_sent(&self) -> PrivateSends {
        self.private_messages.lock().unwrap().clone()
    }
}

#[async_trait]
impl OneBotApi for MockOneBot {
    async fn send_group(&self, group_id: i64, message: Vec<Segment>) -> Result<i64, String> {
        if *self.fail_group.lock().unwrap() {
            return Err("send failed".to_string());
        }
        self.group_messages
            .lock()
            .unwrap()
            .push((group_id, message));
        Ok(self.next_id())
    }

    async fn send_group_forward(
        &self,
        group_id: i64,
        _sender_name: &str,
        content: Vec<Segment>,
    ) -> Result<i64, String> {
        self.group_forwards
            .lock()
            .unwrap()
            .push((group_id, content));
        Ok(self.next_id())
    }

    async fn send_private(
        &self,
        user_id: i64,
        message: Vec<Segment>,
        timeout: Option<Duration>,
    ) -> Result<i64, String> {
        self.private_messages
            .lock()
            .unwrap()
            .push((user_id, message, timeout));
        Ok(self.next_id())
    }

    async fn send_private_forward(
        &self,
        user_id: i64,
        _sender_name: &str,
        content: Vec<Segment>,
        timeout: Option<Duration>,
    ) -> Result<i64, String> {
        self.private_messages
            .lock()
            .unwrap()
            .push((user_id, content, timeout));
        Ok(self.next_id())
    }

    async fn upload_private_file(
        &self,
        user_id: i64,
        path: &str,
        name: &str,
        _timeout: Option<Duration>,
    ) -> Result<(), String> {
        self.uploads
            .lock()
            .unwrap()
            .push((user_id, path.to_string(), name.to_string()));
        Ok(())
    }

    async fn get_message(&self, _message_id: i64) -> Result<Value, String> {
        Ok(self.get_message_result.lock().unwrap().clone())
    }

    async fn get_group_member_info(
        &self,
        group_id: i64,
        user_id: i64,
    ) -> Result<GroupMemberInfo, String> {
        if let Some(info) = self.member_info.lock().unwrap().get(&(group_id, user_id)) {
            return Ok(info.clone());
        }
        Ok(GroupMemberInfo {
            user_id: mebot::onebot::Int64(user_id),
            nickname: format!("用户{}", user_id),
            card: String::new(),
            role: model::GROUP_ROLE_MEMBER.to_string(),
        })
    }

    async fn get_forward_messages(&self, id: &str) -> Result<Vec<ForwardMessage>, String> {
        Ok(self
            .forwards
            .lock()
            .unwrap()
            .get(id)
            .cloned()
            .unwrap_or_default())
    }
}

pub async fn wait_for<F>(mut check: F, timeout: Duration) -> bool
where
    F: FnMut() -> bool,
{
    let deadline = tokio::time::Instant::now() + timeout;
    loop {
        if check() {
            return true;
        }
        if tokio::time::Instant::now() >= deadline {
            return false;
        }
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
}
