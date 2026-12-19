//! 领域类型：会话、消息、图片、任务、定时任务等。

use serde::{Deserialize, Serialize};
use std::fmt;

pub const CHAT_GROUP: &str = "group";
pub const CHAT_PRIVATE: &str = "private";

pub const GROUP_ROLE_OWNER: &str = "owner";
pub const GROUP_ROLE_ADMIN: &str = "admin";
pub const GROUP_ROLE_MEMBER: &str = "member";

pub const ROLE_USER: &str = "user";
pub const ROLE_ASSISTANT: &str = "assistant";

pub const PART_TEXT: &str = "text";
pub const PART_IMAGE: &str = "image";
pub const PART_AT: &str = "at";
pub const PART_REPLY: &str = "reply";
pub const PART_FACE: &str = "face";
pub const PART_RECORD: &str = "record";
pub const PART_VIDEO: &str = "video";
pub const PART_FILE: &str = "file";
pub const PART_FORWARD: &str = "forward";
pub const PART_CARD: &str = "card";
pub const PART_NOTICE: &str = "notice";
pub const PART_UNKNOWN: &str = "unknown";

pub const UNAVAILABLE_PLACEHOLDER: &str = "[内容不可用]";
pub const NONE_REPLY: &str = "<NONE>";

pub const IMAGE_PENDING_DOWNLOAD: &str = "pending_download";
pub const IMAGE_DOWNLOADING: &str = "downloading";
pub const IMAGE_PENDING_CAPTION: &str = "pending_caption";
pub const IMAGE_CAPTIONING: &str = "captioning";
pub const IMAGE_DONE: &str = "done";
pub const IMAGE_DUPLICATE: &str = "duplicate";
pub const IMAGE_FAILED: &str = "failed";

pub const TASK_RUNNING: &str = "running";
pub const TASK_FINISHED: &str = "finished";
pub const TASK_ABNORMAL: &str = "abnormal";

pub const TRIGGER_MENTION: &str = "mention";
pub const TRIGGER_REPLY_TO_BOT: &str = "reply_to_bot";
pub const TRIGGER_WAKE_PREFIX: &str = "wake_prefix";
pub const TRIGGER_KEYWORD: &str = "keyword";
pub const TRIGGER_MANUAL: &str = "manual";
pub const TRIGGER_POKE: &str = "poke";
pub const TRIGGER_PROBABILITY: &str = "probability";
pub const TRIGGER_SCENARIO: &str = "scenario";

/// 规范化群身份，只保留 OneBot v11 定义的三种。
pub fn normalize_group_role(role: &str) -> String {
    match role.trim().to_lowercase().as_str() {
        GROUP_ROLE_OWNER | GROUP_ROLE_ADMIN | GROUP_ROLE_MEMBER => role.trim().to_lowercase(),
        _ => String::new(),
    }
}

pub fn is_none_reply(text: &str) -> bool {
    text.trim().eq_ignore_ascii_case(NONE_REPLY)
}

pub fn is_proactive_reason(reason: &str) -> bool {
    reason == TRIGGER_PROBABILITY || reason == TRIGGER_SCENARIO
}

#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct Session {
    pub id: String,
    pub platform: String,
    pub kind: String,
    pub peer_id: i64,
    pub display_name: String,
    pub last_message_at: i64,
    pub last_bot_reply_at: i64,
    pub created_at: i64,
    pub updated_at: i64,
}

impl Session {
    pub fn is_group(&self) -> bool {
        self.kind == CHAT_GROUP
    }
}

#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct Part {
    #[serde(rename = "type")]
    pub part_type: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub text: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub image_id: String,
    #[serde(default, skip_serializing_if = "is_zero_i64")]
    pub qq: i64,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub name: String,
    #[serde(default, skip_serializing_if = "is_zero_i64")]
    pub message_id: i64,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub sender_name: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub file_name: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub file_path: String,
    #[serde(default, skip_serializing_if = "is_zero_i64")]
    pub file_size: i64,
}

fn is_zero_i64(v: &i64) -> bool {
    *v == 0
}

impl Part {
    pub fn text(text: impl Into<String>) -> Self {
        Self {
            part_type: PART_TEXT.to_string(),
            text: text.into(),
            ..Default::default()
        }
    }

    pub fn notice(text: impl Into<String>) -> Self {
        Self {
            part_type: PART_NOTICE.to_string(),
            text: text.into(),
            ..Default::default()
        }
    }

    pub fn image(image_id: impl Into<String>) -> Self {
        Self {
            part_type: PART_IMAGE.to_string(),
            image_id: image_id.into(),
            ..Default::default()
        }
    }

    pub fn at(qq: i64, name: impl Into<String>) -> Self {
        Self {
            part_type: PART_AT.to_string(),
            qq,
            name: name.into(),
            ..Default::default()
        }
    }

    pub fn reply(message_id: i64) -> Self {
        Self {
            part_type: PART_REPLY.to_string(),
            message_id,
            ..Default::default()
        }
    }
}

#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct Message {
    #[serde(default)]
    pub id: i64,
    pub session_id: String,
    pub role: String,
    #[serde(default)]
    pub sender_id: Option<i64>,
    #[serde(default)]
    pub sender_name: String,
    #[serde(default)]
    pub sender_nickname: String,
    #[serde(default)]
    pub sender_role: String,
    #[serde(default)]
    pub parts: Vec<Part>,
    #[serde(default)]
    pub platform_message_id: Option<i64>,
    #[serde(default)]
    pub event_time: i64,
    #[serde(default)]
    pub created_at: i64,
    #[serde(default)]
    pub raw: String,
    #[serde(default)]
    pub recalled_at: i64,
    #[serde(default)]
    pub recall_operator_id: i64,
    #[serde(default)]
    pub recall_operator_name: String,
    #[serde(default)]
    pub recall_operator_role: String,
    #[serde(default)]
    pub reasoning: String,
    #[serde(default)]
    pub context_trace: String,
}

impl Message {
    /// 紧凑的纯文本表示，用于关键词匹配、标题与日志。
    pub fn plain_text(&self) -> String {
        let mut b = String::new();
        for p in &self.parts {
            match p.part_type.as_str() {
                PART_TEXT | PART_NOTICE => b.push_str(&p.text),
                PART_IMAGE => b.push_str("[图片]"),
                PART_AT => {
                    if !p.name.is_empty() {
                        b.push('@');
                        b.push_str(&p.name);
                    } else {
                        b.push_str(&format!("@{}", p.qq));
                    }
                }
                PART_REPLY => b.push_str("[引用]"),
                PART_FILE => {
                    if !p.file_path.is_empty() {
                        b.push_str(&format!("[文件: {} {}]", p.file_name, p.file_path));
                    } else if !p.file_name.is_empty() {
                        b.push_str(&format!("[文件: {}]", p.file_name));
                    } else {
                        b.push_str("[文件]");
                    }
                }
                _ => b.push_str(&p.text),
            }
        }
        b.trim().to_string()
    }

    pub fn has_notice(&self) -> bool {
        self.parts.iter().any(|p| p.part_type == PART_NOTICE)
    }

    pub fn sender_id_i64(&self) -> i64 {
        self.sender_id.unwrap_or(0)
    }
}

#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct ContextTraceMessage {
    pub role: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub content: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub reasoning_content: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub tool_calls: Vec<ContextTraceToolCall>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub tool_call_id: String,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct ContextTraceToolCall {
    #[serde(default)]
    pub id: String,
    #[serde(rename = "type", default)]
    pub call_type: String,
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub arguments: String,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct ImageAsset {
    pub id: String,
    #[serde(default)]
    pub sha256: String,
    #[serde(default)]
    pub phash: u64,
    #[serde(default)]
    pub dhash: u64,
    #[serde(default)]
    pub has_hashes: bool,
    #[serde(default)]
    pub canonical_id: String,
    pub status: String,
    #[serde(default)]
    pub local_path: String,
    #[serde(default)]
    pub vision_path: String,
    #[serde(default)]
    pub source_url: String,
    #[serde(default)]
    pub source_message_id: i64,
    #[serde(default)]
    pub mime: String,
    #[serde(default)]
    pub width: i32,
    #[serde(default)]
    pub height: i32,
    #[serde(default)]
    pub size_bytes: i64,
    #[serde(default)]
    pub is_sticker: bool,
    #[serde(default)]
    pub caption: String,
    #[serde(default)]
    pub caption_model: String,
    #[serde(default)]
    pub attempts: i32,
    #[serde(default)]
    pub last_error: String,
    #[serde(default)]
    pub created_at: i64,
    #[serde(default)]
    pub updated_at: i64,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct Task {
    pub id: String,
    pub session_id: String,
    pub title: String,
    pub instructions: String,
    pub status: String,
    pub result: String,
    pub error: String,
    pub artifacts: Vec<String>,
    pub schedule_id: String,
    pub scheduled_for: i64,
    pub report_at: i64,
    pub reported_at: i64,
    pub created_at: i64,
    pub started_at: i64,
    pub finished_at: i64,
    pub interruption_notice_at: i64,
    pub abnormal_notified_at: i64,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct ScheduledTask {
    pub id: String,
    pub session_id: String,
    pub title: String,
    pub instructions: String,
    pub kind: String,
    pub time_of_day: String,
    pub weekdays: Vec<i64>,
    pub once_at: i64,
    pub interval_seconds: i64,
    pub report_delay_seconds: i64,
    pub enabled: bool,
    pub next_run_at: i64,
    pub last_run_at: i64,
    pub last_task_id: String,
    pub last_error: String,
    pub created_at: i64,
    pub updated_at: i64,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct BashCall {
    pub id: i64,
    pub task_id: String,
    pub description: String,
    pub command: String,
    pub created_at: i64,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct Trigger {
    pub session_id: String,
    pub reason: String,
    #[serde(default)]
    pub hint: String,
    #[serde(default)]
    pub trigger_message_id: i64,
    #[serde(default)]
    pub sender_id: i64,
    #[serde(default)]
    pub sender_name: String,
    #[serde(default)]
    pub group_name: String,
    #[serde(default)]
    pub self_id: i64,
    #[serde(default)]
    pub at_ms: i64,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct ImageRef {
    pub part_index: usize,
    pub url: String,
    pub file: String,
    pub summary: String,
    pub is_sticker: bool,
}

#[derive(Clone, Debug)]
pub struct ImageHash {
    pub phash: u64,
    pub dhash: u64,
}

impl fmt::Display for Session {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}", self.id)
    }
}
