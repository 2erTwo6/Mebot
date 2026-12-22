//! 加载、展开、校验 Mebot 的 YAML 配置。

use crate::util::{parse_delay_ms, parse_duration_ms};
use chrono_tz::Tz;
use rand::RngCore;
use regex::Regex;
use serde::de::{self, Visitor};
use serde::{Deserialize, Deserializer, Serialize, Serializer};
use std::collections::HashMap;
use std::fmt;
use std::fs;
use std::path::{Path, PathBuf};
use std::sync::OnceLock;

/// YAML 友好的时长，以毫秒存储。接受 `"8s"`、`"20m"` 等字符串或整数秒。
#[derive(Clone, Copy, Debug, PartialEq, Eq, Default)]
pub struct DurationMs(pub i64);

impl DurationMs {
    pub const fn from_secs(s: i64) -> Self {
        Self(s * 1000)
    }
}

impl Serialize for DurationMs {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.serialize_i64(self.0)
    }
}

impl<'de> Deserialize<'de> for DurationMs {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        struct V;
        impl<'de> Visitor<'de> for V {
            type Value = DurationMs;
            fn expecting(&self, f: &mut fmt::Formatter) -> fmt::Result {
                f.write_str("a duration string like \"8s\" or an integer number of seconds")
            }
            fn visit_i64<E: de::Error>(self, v: i64) -> Result<Self::Value, E> {
                Ok(DurationMs(v * 1000))
            }
            fn visit_u64<E: de::Error>(self, v: u64) -> Result<Self::Value, E> {
                Ok(DurationMs(v as i64 * 1000))
            }
            fn visit_f64<E: de::Error>(self, v: f64) -> Result<Self::Value, E> {
                Ok(DurationMs((v * 1000.0) as i64))
            }
            fn visit_str<E: de::Error>(self, v: &str) -> Result<Self::Value, E> {
                parse_duration_ms(v).map(DurationMs).map_err(E::custom)
            }
            fn visit_string<E: de::Error>(self, v: String) -> Result<Self::Value, E> {
                self.visit_str(&v)
            }
        }
        deserializer.deserialize_any(V)
    }
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct Config {
    pub owner_qq: i64,
    pub bot_name: String,
    /// 旧配置的共享人设，仅在对应场景未配置时使用。
    pub persona: String,
    pub private_persona: Option<String>,
    pub group_persona: Option<String>,
    pub timezone: String,
    pub data_dir: PathBuf,
    pub onebot: OneBotConfig,
    pub groups: GroupsConfig,
    pub llm: LlmConfig,
    pub image: ImageConfig,
    pub agent: AgentConfig,
    pub web_search: WebSearchConfig,
    pub webhook: WebhookConfig,
    pub log: LogConfig,
    #[serde(skip)]
    pub config_path: PathBuf,
    #[serde(skip)]
    pub config_dir: PathBuf,
    #[serde(skip)]
    pub loc: Option<Tz>,
}

impl Default for Config {
    fn default() -> Self {
        Self {
            owner_qq: 0,
            bot_name: "Mebot".to_string(),
            persona: String::new(),
            private_persona: None,
            group_persona: None,
            timezone: "Asia/Shanghai".to_string(),
            data_dir: PathBuf::from("./data"),
            onebot: OneBotConfig::default(),
            groups: GroupsConfig::default(),
            llm: LlmConfig::default(),
            image: ImageConfig::default(),
            agent: AgentConfig::default(),
            web_search: WebSearchConfig::default(),
            webhook: WebhookConfig::default(),
            log: LogConfig::default(),
            config_path: PathBuf::new(),
            config_dir: PathBuf::new(),
            loc: None,
        }
    }
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct OneBotConfig {
    pub listen: String,
    pub path: String,
    pub access_token: String,
    pub read_limit: i64,
}

impl Default for OneBotConfig {
    fn default() -> Self {
        Self {
            listen: "127.0.0.1:6700".to_string(),
            path: "/onebot/v11/ws".to_string(),
            access_token: String::new(),
            read_limit: 32 << 20,
        }
    }
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct GroupsConfig {
    pub metacognition_file: String,
    #[serde(skip)]
    pub metacognition: Option<String>,
    pub allow: Vec<i64>,
    pub allow_all: bool,
    pub triggers: TriggerConfig,
    pub reply: ReplyConfig,
    pub proactive: ProactiveConfig,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct TriggerConfig {
    pub mention: bool,
    pub reply_to_bot: bool,
    pub wake_prefixes: Vec<String>,
    pub keywords: Vec<String>,
    pub ignore_at_all: bool,
}

impl Default for TriggerConfig {
    fn default() -> Self {
        Self {
            mention: true,
            reply_to_bot: true,
            wake_prefixes: Vec::new(),
            keywords: Vec::new(),
            ignore_at_all: true,
        }
    }
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct ReplyConfig {
    pub quote: bool,
    pub at_sender: bool,
    pub cooldown: DurationMs,
    pub segment: bool,
}

impl Default for ReplyConfig {
    fn default() -> Self {
        Self {
            quote: true,
            at_sender: false,
            cooldown: DurationMs::from_secs(8),
            segment: false,
        }
    }
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct ProactiveConfig {
    pub probability: ProbabilityConfig,
    pub scenario: ScenarioConfig,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct ProbabilityConfig {
    pub enabled: bool,
    pub threshold: f64,
}

impl Default for ProbabilityConfig {
    fn default() -> Self {
        Self {
            enabled: true,
            threshold: 0.005,
        }
    }
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct ScenarioConfig {
    pub enabled: bool,
    pub window: DurationMs,
    pub judge: JudgeConfig,
}

impl Default for ScenarioConfig {
    fn default() -> Self {
        Self {
            enabled: true,
            window: DurationMs::from_secs(180),
            judge: JudgeConfig::default(),
        }
    }
}

pub const DEFAULT_SCENARIO_JUDGE_CRITERIA: &str = "0级：群内已经有人明确对你表达了不满，要求你闭嘴\n1级：大家都只在说自己的，没有人接你的话\n2级：群里的人接了你之前说过的话\n3级：群里的人很明确在说你，要求你出来发言";
pub const DEFAULT_SCENARIO_JUDGE_MESSAGES: i32 = 30;
pub const DEFAULT_SCENARIO_JUDGE_THRESHOLD: i32 = 2;

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct JudgeConfig {
    pub threshold: i32,
    pub max_messages: i32,
    pub criteria: String,
}

impl Default for JudgeConfig {
    fn default() -> Self {
        Self {
            threshold: DEFAULT_SCENARIO_JUDGE_THRESHOLD,
            max_messages: DEFAULT_SCENARIO_JUDGE_MESSAGES,
            criteria: DEFAULT_SCENARIO_JUDGE_CRITERIA.to_string(),
        }
    }
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct LlmConfig {
    pub default: DefaultModel,
    pub group: Endpoint,
    pub vlm: Endpoint,
    pub proactive_judge: Endpoint,
    pub private: PrivateLlm,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct DefaultModel {
    pub base_url: String,
    pub api_key: String,
    pub model: String,
    pub extra_headers: Option<HashMap<String, String>>,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct PrivateLlm {
    pub orchestrator: Endpoint,
    pub worker: Endpoint,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct Endpoint {
    pub base_url: String,
    pub api_key: String,
    pub model: String,
    pub supports_vision: bool,
    pub context_budget: Option<i64>,
    pub timeout: Option<DurationMs>,
    pub extra_headers: Option<HashMap<String, String>>,
}

impl Endpoint {
    /// 毫秒超时；负数表示不限时，0 交给 LLM 客户端使用 120 秒默认值。
    pub fn timeout_ms(&self) -> i64 {
        self.timeout.unwrap_or(DurationMs(0)).0
    }

    pub fn context_budget(&self) -> i64 {
        self.context_budget.unwrap_or(0)
    }
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct ImageConfig {
    pub max_bytes: i64,
    pub download_timeout: DurationMs,
    pub caption: CaptionConfig,
    pub dedup: DedupConfig,
}

impl Default for ImageConfig {
    fn default() -> Self {
        Self {
            max_bytes: 20 << 20,
            download_timeout: DurationMs::from_secs(30),
            caption: CaptionConfig::default(),
            dedup: DedupConfig::default(),
        }
    }
}

pub const DEFAULT_IMAGE_CAPTION_PROMPT: &str = "请用中文客观描述这张图片，供无法看到图片的聊天模型使用。保留图中可读的文字；说明主体、场景、动作和显著细节；不超过200字；不要猜测人物身份，不要输出 Markdown。";

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct CaptionConfig {
    pub enabled: bool,
    pub concurrency: i32,
    pub retries: i32,
    pub prompt: String,
    pub vision_max_edge: i32,
}

impl Default for CaptionConfig {
    fn default() -> Self {
        Self {
            enabled: true,
            concurrency: 1,
            retries: 2,
            prompt: DEFAULT_IMAGE_CAPTION_PROMPT.to_string(),
            vision_max_edge: 1568,
        }
    }
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct DedupConfig {
    pub phash_distance: i32,
    pub dhash_distance: i32,
    pub window: DurationMs,
    pub candidates: i32,
}

impl Default for DedupConfig {
    fn default() -> Self {
        Self {
            phash_distance: 6,
            dhash_distance: 8,
            window: DurationMs(30 * 24 * 3600 * 1000),
            candidates: 5000,
        }
    }
}

/// 固定的 worker 任务说明。`%s` 依次填入工作目录、工具清单、任务标题。
pub const WORKER_PROMPT: &str = r#"你是 Mebot 的执行 agent，在一个独立的工作目录里完成用户交给前台的任务。你不直接和用户聊天。
工作目录：%s
可用工具：
%s
规则：
- 修改文件时优先在任务工作目录内进行；需要读取工作目录外的文件可以直接读。
- 需要用户拿主意时用 ask，不要猜测；不要为了确认而频繁提问。
- 完成后用中文报告：做了什么、关键结果、失败或未完成的部分，以及最终产物。
- 最终产物只写用户真正可能要用到的文件或目录的绝对路径，一般 1~5 个就够了；不要把整个工作目录、缓存、.git、下载中间文件或解包出来的成千上万个文件列进报告，这类内容会直接把前台的上下文撑爆。没有可交付产物就写“无”。
- 需要从国际互联网拉取资源时，可尝试在本机的7890/7897端口上查找可用的代理或走镜像源。
任务标题：%s"#;

pub const DEFAULT_MAX_FILE_BYTES: i64 = 4 << 30;
pub const DEFAULT_MAX_DOWNLOAD_BYTES: i64 = 20 << 20;

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct AgentConfig {
    pub workspace: PathBuf,
    pub outbox: PathBuf,
    pub outbox_mount: String,
    pub append_prompt: String,
    pub max_parallel_tasks: i32,
    pub frontdesk_steps: i32,
    pub view_tasks_keep_messages: usize,
    pub max_steps: i32,
    pub task_timeout: DurationMs,
    pub ask_timeout: DurationMs,
    pub revoke_steps: i32,
    pub max_output_bytes: i32,
    pub bash_memory_max: i64,
    pub max_file_bytes: i64,
    pub max_download_bytes: i64,
}

impl Default for AgentConfig {
    fn default() -> Self {
        Self {
            workspace: PathBuf::from("./data/workspace"),
            outbox: PathBuf::from("./data/outbox"),
            outbox_mount: "/outbox".to_string(),
            append_prompt: String::new(),
            max_parallel_tasks: 5,
            frontdesk_steps: 0,
            view_tasks_keep_messages: 7,
            max_steps: 0,
            task_timeout: DurationMs(0),
            ask_timeout: DurationMs::from_secs(30 * 60),
            revoke_steps: 0,
            max_output_bytes: 32768,
            bash_memory_max: 0,
            max_file_bytes: DEFAULT_MAX_FILE_BYTES,
            max_download_bytes: DEFAULT_MAX_DOWNLOAD_BYTES,
        }
    }
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct WebSearchConfig {
    pub enabled: bool,
    pub provider: String,
    pub api_key: String,
    pub base_url: String,
    pub timeout: DurationMs,
    pub max_results: i32,
    pub search_depth: String,
}

impl Default for WebSearchConfig {
    fn default() -> Self {
        Self {
            enabled: false,
            provider: "tavily".to_string(),
            api_key: String::new(),
            base_url: "https://api.tavily.com".to_string(),
            timeout: DurationMs::from_secs(30),
            max_results: 7,
            search_depth: "basic".to_string(),
        }
    }
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct WebhookConfig {
    pub listen: String,
    pub path: String,
    pub token: String,
}

impl Default for WebhookConfig {
    fn default() -> Self {
        Self {
            listen: "127.0.0.1:6285".to_string(),
            path: "/webhook".to_string(),
            token: String::new(),
        }
    }
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct LogConfig {
    pub level: String,
    pub format: String,
}

impl Default for LogConfig {
    fn default() -> Self {
        Self {
            level: "info".to_string(),
            format: "text".to_string(),
        }
    }
}

fn env_pattern() -> &'static Regex {
    static RE: OnceLock<Regex> = OnceLock::new();
    RE.get_or_init(|| Regex::new(r"\$\{([A-Za-z_][A-Za-z0-9_]*)\}").unwrap())
}

fn expand_env(s: &str) -> Result<String, String> {
    let re = env_pattern();
    let mut missing: Vec<String> = Vec::new();
    let out = re.replace_all(s, |caps: &regex::Captures| {
        let name = &caps[1];
        match std::env::var(name) {
            Ok(v) => v,
            Err(_) => {
                missing.push(name.to_string());
                String::new()
            }
        }
    });
    if !missing.is_empty() {
        return Err(format!(
            "missing environment variable(s): {}",
            missing.join(", ")
        ));
    }
    Ok(out.into_owned())
}

/// 读取、展开、解析并校验配置文件。
pub fn load(path: &Path) -> Result<Config, String> {
    let raw = fs::read_to_string(path).map_err(|e| format!("read config: {}", e))?;
    let abs = if path.is_absolute() {
        path.to_path_buf()
    } else {
        std::env::current_dir()
            .map_err(|e| e.to_string())?
            .join(path)
    };
    let dir = abs.parent().unwrap_or_else(|| Path::new(".")).to_path_buf();
    let mut cfg = parse(&raw, &dir)?;
    cfg.config_path = abs;
    cfg.ensure_webhook_token()?;
    Ok(cfg)
}

/// 解析配置文本。`dir` 用于解析相对的数据/工作区路径。
pub fn parse(raw: &str, dir: &Path) -> Result<Config, String> {
    let expanded = expand_env(raw)?;
    let mut cfg: Config =
        serde_yaml::from_str(&expanded).map_err(|e| format!("parse config: {}", e))?;
    cfg.config_dir = dir.to_path_buf();
    let file = cfg.groups.metacognition_file.trim();
    if !file.is_empty() {
        let path = dir.join(file);
        let text = fs::read_to_string(&path)
            .map_err(|e| format!("groups.metacognition_file ({}): {}", path.display(), e))?;
        if text.trim().is_empty() {
            return Err(format!("groups.metacognition_file 文件为空: {}", path.display()));
        }
        cfg.groups.metacognition = Some(text);
    }
    if cfg.data_dir.is_relative() {
        cfg.data_dir = dir.join(&cfg.data_dir);
    }
    if cfg.agent.workspace.is_relative() {
        cfg.agent.workspace = dir.join(&cfg.agent.workspace);
    }
    if cfg.agent.outbox.is_relative() {
        cfg.agent.outbox = dir.join(&cfg.agent.outbox);
    }
    resolve_llm(&mut cfg.llm);
    cfg.validate()?;
    let tz: Tz = cfg
        .timezone
        .parse()
        .map_err(|_| format!("invalid timezone {:?}", cfg.timezone))?;
    cfg.loc = Some(tz);
    Ok(cfg)
}

fn inherit_default(dst: &mut Endpoint, src: &DefaultModel) {
    if dst.base_url.is_empty() {
        dst.base_url = src.base_url.clone();
    }
    if dst.api_key.is_empty() {
        dst.api_key = src.api_key.clone();
    }
    if dst.model.is_empty() {
        dst.model = src.model.clone();
    }
    if dst.extra_headers.is_none() {
        dst.extra_headers = src.extra_headers.clone();
    }
}

fn inherit_endpoint(dst: &mut Endpoint, src: &Endpoint) {
    if dst.base_url.is_empty() {
        dst.base_url = src.base_url.clone();
    }
    if dst.api_key.is_empty() {
        dst.api_key = src.api_key.clone();
    }
    if dst.model.is_empty() {
        dst.model = src.model.clone();
    }
    if dst.timeout == Some(DurationMs(0)) || dst.timeout.is_none() {
        // 仅在显式写 0 时继承；缺失已经在上游填了角色默认值。
        if dst.timeout == Some(DurationMs(0)) {
            dst.timeout = src.timeout;
        }
    }
    if dst.extra_headers.is_none() {
        dst.extra_headers = src.extra_headers.clone();
    }
}

fn resolve_llm(llm: &mut LlmConfig) {
    // 角色默认超时先落地，这样 `timeout: 0` 才会触发对 group 的继承。
    if llm.group.timeout.is_none() {
        llm.group.timeout = Some(DurationMs::from_secs(120));
    }
    if llm.vlm.timeout.is_none() {
        llm.vlm.timeout = Some(DurationMs::from_secs(180));
    }
    if llm.proactive_judge.timeout.is_none() {
        llm.proactive_judge.timeout = Some(DurationMs::from_secs(30));
    }
    if llm.private.orchestrator.timeout.is_none() {
        llm.private.orchestrator.timeout = Some(DurationMs::from_secs(300));
    }
    if llm.private.worker.timeout.is_none() {
        llm.private.worker.timeout = Some(DurationMs(-1));
    }
    let default = llm.default.clone();
    inherit_default(&mut llm.group, &default);
    inherit_default(&mut llm.vlm, &default);
    let group = llm.group.clone();
    inherit_endpoint(&mut llm.proactive_judge, &group);
    inherit_endpoint(&mut llm.private.orchestrator, &group);
    inherit_endpoint(&mut llm.private.worker, &group);
    if llm.group.context_budget.is_none() {
        llm.group.context_budget = Some(512 << 10);
    }
    if llm.vlm.context_budget.is_some()
        || llm.private.orchestrator.context_budget.is_some()
        || llm.private.worker.context_budget.is_some()
        || llm.proactive_judge.context_budget.is_some()
    {
        // 其他角色不使用 context_budget，保留原值，不参与继承。
    }
}

impl Config {
    pub fn private_persona(&self) -> &str {
        self.private_persona.as_deref().unwrap_or(&self.persona).trim()
    }

    pub fn group_persona(&self) -> &str {
        self.group_persona.as_deref().unwrap_or(&self.persona).trim()
    }

    /// 校验字段并规范化依赖其他字段的默认值。
    pub fn validate(&mut self) -> Result<(), String> {
        if self.owner_qq <= 0 {
            return Err("owner_qq is required and must be a positive QQ number".to_string());
        }
        if self.bot_name.trim().is_empty() {
            self.bot_name = "Mebot".to_string();
        }
        self.persona = self.persona.trim().to_string();
        if self.onebot.listen.is_empty() {
            return Err("onebot.listen is required".to_string());
        }
        if !self.onebot.path.starts_with('/') {
            return Err("onebot.path must start with /".to_string());
        }
        if self.onebot.read_limit <= 0 {
            self.onebot.read_limit = 32 << 20;
        }
        if self.llm.group.base_url.is_empty() {
            return Err(
                "llm.group.base_url is required (set it explicitly or via llm.default.base_url)"
                    .to_string(),
            );
        }
        if self.llm.group.model.is_empty() {
            return Err(
                "llm.group.model is required (set it explicitly or via llm.default.model)"
                    .to_string(),
            );
        }
        if self.llm.group.context_budget() < 0 {
            return Err("llm.group.context_budget must not be negative".to_string());
        }
        if self.llm.private.orchestrator.base_url.is_empty()
            || self.llm.private.orchestrator.model.is_empty()
        {
            return Err("llm.private.orchestrator (base_url/model) is required".to_string());
        }
        if self.llm.private.worker.base_url.is_empty() || self.llm.private.worker.model.is_empty() {
            return Err("llm.private.worker (base_url/model) is required".to_string());
        }
        if self.image.caption.enabled {
            if self.llm.vlm.base_url.is_empty() {
                return Err("llm.vlm.base_url is required when group image captioning (image.caption.enabled) is true (set it explicitly or via llm.default.base_url)".to_string());
            }
            if self.llm.vlm.model.is_empty() {
                return Err("llm.vlm.model is required when group image captioning (image.caption.enabled) is true (set it explicitly or via llm.default.model)".to_string());
            }
        }
        if self.groups.reply.cooldown.0 < 0 {
            return Err("groups.reply.cooldown must not be negative".to_string());
        }
        let t = self.groups.proactive.probability.threshold;
        if !t.is_finite() || !(0.0..=100.0).contains(&t) {
            return Err(
                "groups.proactive.probability.threshold must be between 0 and 100 (percent)"
                    .to_string(),
            );
        }
        if self.groups.proactive.scenario.window.0 < 0 {
            return Err("groups.proactive.scenario.window must not be negative".to_string());
        }
        let judge = &mut self.groups.proactive.scenario.judge;
        if !(0..=3).contains(&judge.threshold) {
            return Err(
                "groups.proactive.scenario.judge.threshold must be between 0 and 3".to_string(),
            );
        }
        if judge.max_messages <= 0 {
            judge.max_messages = DEFAULT_SCENARIO_JUDGE_MESSAGES;
        }
        if judge.max_messages > 200 {
            return Err(
                "groups.proactive.scenario.judge.max_messages must not exceed 200".to_string(),
            );
        }
        judge.criteria = judge.criteria.trim().to_string();
        if judge.criteria.is_empty() {
            judge.criteria = DEFAULT_SCENARIO_JUDGE_CRITERIA.to_string();
        }
        if self.image.max_bytes <= 0 {
            self.image.max_bytes = 20 << 20;
        }
        if self.image.dedup.window.0 <= 0 {
            self.image.dedup.window = DurationMs(30 * 24 * 3600 * 1000);
        }
        if self.image.caption.concurrency <= 0 {
            self.image.caption.concurrency = 1;
        }
        if self.image.caption.vision_max_edge <= 0 {
            self.image.caption.vision_max_edge = 1568;
        }
        if self.agent.max_parallel_tasks <= 0 {
            self.agent.max_parallel_tasks = 5;
        }
        if self.agent.frontdesk_steps < 0 {
            self.agent.frontdesk_steps = 0;
        }
        if self.agent.max_steps < 0 {
            self.agent.max_steps = 0;
        }
        if self.agent.task_timeout.0 < 0 {
            self.agent.task_timeout.0 = 0;
        }
        if self.agent.ask_timeout.0 <= 0 {
            self.agent.ask_timeout = DurationMs::from_secs(30 * 60);
        }
        if self.agent.max_output_bytes <= 0 {
            self.agent.max_output_bytes = 32768;
        }
        if self.agent.bash_memory_max < 0 {
            self.agent.bash_memory_max = -1;
        }
        if self.agent.max_file_bytes <= 0 {
            self.agent.max_file_bytes = DEFAULT_MAX_FILE_BYTES;
        }
        if self.agent.max_download_bytes <= 0 {
            self.agent.max_download_bytes = DEFAULT_MAX_DOWNLOAD_BYTES;
        }
        if self.agent.outbox.as_os_str().is_empty() {
            self.agent.outbox = self.data_dir.join("outbox");
        }
        if self.agent.outbox_mount.is_empty() {
            self.agent.outbox_mount = "/outbox".to_string();
        }
        self.web_search.provider = self.web_search.provider.trim().to_lowercase();
        if self.web_search.provider.is_empty() {
            self.web_search.provider = "tavily".to_string();
        }
        if self.web_search.provider != "tavily" {
            return Err("web_search.provider 目前只支持 tavily".to_string());
        }
        if self.web_search.base_url.is_empty() {
            self.web_search.base_url = "https://api.tavily.com".to_string();
        }
        if self.web_search.timeout.0 <= 0 {
            self.web_search.timeout = DurationMs::from_secs(30);
        }
        if self.web_search.max_results <= 0 {
            self.web_search.max_results = 7;
        }
        if self.web_search.max_results > 20 {
            self.web_search.max_results = 20;
        }
        self.web_search.search_depth = self.web_search.search_depth.trim().to_lowercase();
        match self.web_search.search_depth.as_str() {
            "" | "basic" => self.web_search.search_depth = "basic".to_string(),
            "advanced" => {}
            _ => return Err("web_search.search_depth must be basic or advanced".to_string()),
        }
        if self.web_search.enabled && self.web_search.api_key.trim().is_empty() {
            return Err(
                "web_search.api_key is required when web_search.enabled is true".to_string(),
            );
        }
        if self.webhook.listen.trim().is_empty() {
            self.webhook.listen = "127.0.0.1:6285".to_string();
        }
        if self.webhook.path.trim().is_empty() {
            self.webhook.path = "/webhook".to_string();
        }
        if !self.webhook.path.starts_with('/') {
            return Err("webhook.path must start with /".to_string());
        }
        if self.log.level.is_empty() {
            self.log.level = "info".to_string();
        }
        if self.log.format.is_empty() {
            self.log.format = "text".to_string();
        }
        Ok(())
    }

    /// 群白名单判断。
    pub fn group_allowed(&self, group_id: i64) -> bool {
        if self.groups.allow_all {
            return true;
        }
        self.groups.allow.contains(&group_id)
    }

    pub fn media_dir(&self) -> PathBuf {
        self.data_dir.join("media")
    }

    pub fn db_path(&self) -> PathBuf {
        self.data_dir.join("mebot.db")
    }

    pub fn location(&self) -> Tz {
        self.loc.unwrap_or(chrono_tz::Asia::Shanghai)
    }

    fn ensure_webhook_token(&mut self) -> Result<(), String> {
        if !self.webhook.token.trim().is_empty() {
            return Ok(());
        }
        let token = generate_webhook_token();
        persist_webhook_token(&self.config_path, &token)
            .map_err(|e| format!("persist webhook token: {}", e))?;
        self.webhook.token = token;
        Ok(())
    }
}

fn generate_webhook_token() -> String {
    let mut raw = [0u8; 32];
    rand::thread_rng().fill_bytes(&mut raw);
    hex::encode(raw)
}

/// 仅在文本层面编辑 YAML 节点，保留注释、顺序和 `${ENV}` 引用。
fn persist_webhook_token(path: &Path, token: &str) -> std::io::Result<()> {
    let raw = fs::read_to_string(path)?;
    let mut lines: Vec<String> = raw.split('\n').map(|s| s.to_string()).collect();
    let webhook_re = Regex::new(r"^webhook\s*:\s*(#.*)?$").unwrap();
    let webhook_any_re = Regex::new(r"^webhook\s*:").unwrap();
    let token_re = Regex::new(r"^(\s+)token\s*:.*$").unwrap();

    if let Some(idx) = lines.iter().position(|l| webhook_re.is_match(l)) {
        // 找 webhook 块的子级缩进，并在块内定位 token。
        let mut child_indent = "  ".to_string();
        for l in lines.iter().skip(idx + 1) {
            if l.trim().is_empty() || l.trim_start().starts_with('#') {
                continue;
            }
            if !l.starts_with(' ') && !l.starts_with('\t') {
                break;
            }
            let indent: String = l.chars().take_while(|c| *c == ' ' || *c == '\t').collect();
            child_indent = indent;
            break;
        }
        let mut end = lines.len();
        for (j, l) in lines.iter().enumerate().skip(idx + 1) {
            if l.trim().is_empty() || l.trim_start().starts_with('#') {
                continue;
            }
            if !l.starts_with(' ') && !l.starts_with('\t') {
                end = j;
                break;
            }
        }
        let token_line = format!("{}token: {}", child_indent, token);
        let mut replaced = false;
        for l in lines.iter_mut().take(end).skip(idx + 1) {
            if token_re.is_match(l) && l.len() >= child_indent.len() {
                *l = token_line.clone();
                replaced = true;
                break;
            }
        }
        if !replaced {
            lines.insert(end, token_line);
        }
    } else if let Some(idx) = lines.iter().position(|l| webhook_any_re.is_match(l)) {
        // webhook 不是空映射（如 null / inline map）；替换成块格式。
        lines[idx] = "webhook:".to_string();
        lines.insert(idx + 1, format!("  token: {}", token));
    } else {
        if lines.last().map(|l| !l.is_empty()).unwrap_or(false) {
            lines.push(String::new());
        }
        lines.push("webhook:".to_string());
        lines.push(format!("  token: {}", token));
        lines.push(String::new());
    }
    let out = lines.join("\n");
    let meta = fs::metadata(path)?;
    let parent = path.parent().unwrap_or_else(|| Path::new("."));
    let tmp = parent.join(format!(
        ".{}.tmp-{}",
        path.file_name()
            .and_then(|n| n.to_str())
            .unwrap_or("mebot.yaml"),
        uuid::Uuid::new_v4()
    ));
    {
        use std::io::Write;
        let mut f = fs::File::create(&tmp)?;
        f.write_all(out.as_bytes())?;
        f.sync_all()?;
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = fs::set_permissions(&tmp, fs::Permissions::from_mode(meta.permissions().mode()));
    }
    let res = fs::rename(&tmp, path);
    if res.is_err() {
        let _ = fs::remove_file(&tmp);
    }
    res
}

/// 解析汇报延迟，供定时工具调用。
pub fn parse_report_delay(raw: &str) -> Result<i64, String> {
    parse_delay_ms(raw)
}

#[cfg(test)]
mod tests {
    use super::*;

    const MINIMAL: &str = r#"
owner_qq: 12345
bot_name: TestBot
data_dir: ./data
onebot:
  access_token: "__ONEBOT_TOKEN__"
groups:
  allow: [67890]
  reply:
    cooldown: 2s
    segment: true
llm:
  group:
    base_url: https://example.com/v1
    api_key: "__LLM_KEY__"
    model: group-model
    supports_vision: true
  private:
    orchestrator:
      model: orch-model
    worker:
      model: worker-model
image:
  caption:
    enabled: false
agent:
  workspace: ./ws
"#;

    fn minimal(token: &str, key: &str) -> String {
        MINIMAL
            .replace("__ONEBOT_TOKEN__", token)
            .replace("__LLM_KEY__", key)
    }

    #[test]
    fn parse_defaults_inheritance_and_paths() {
        let dir = tempfile::tempdir().unwrap();
        let cfg = parse(&minimal("tok", "key"), dir.path()).unwrap();
        assert_eq!(cfg.bot_name, "TestBot");
        assert_eq!(cfg.data_dir, dir.path().join("data"));
        assert_eq!(cfg.agent.workspace, dir.path().join("ws"));
        assert_eq!(cfg.agent.outbox, dir.path().join("data").join("outbox"));
        assert_eq!(cfg.groups.reply.cooldown.0, 2000);
        assert!(cfg.groups.reply.segment);
        assert_eq!(cfg.groups.proactive.probability.threshold, 0.005);
        assert_eq!(cfg.groups.proactive.scenario.window.0, 180_000);
        assert_eq!(cfg.groups.proactive.scenario.judge.threshold, 2);
        assert!(cfg.llm.group.supports_vision);
        assert_eq!(
            cfg.llm.private.orchestrator.base_url,
            "https://example.com/v1"
        );
        assert_eq!(cfg.llm.private.orchestrator.model, "orch-model");
        assert_eq!(cfg.llm.private.orchestrator.api_key, "key");
        assert_eq!(cfg.llm.proactive_judge.base_url, "https://example.com/v1");
        assert_eq!(cfg.llm.proactive_judge.model, "group-model");
        assert_eq!(cfg.llm.proactive_judge.timeout_ms(), 30_000);
        assert_eq!(cfg.llm.group.timeout_ms(), 120_000);
        assert_eq!(cfg.llm.private.orchestrator.timeout_ms(), 300_000);
        assert!(cfg.llm.private.worker.timeout_ms() < 0);
        assert_eq!(cfg.llm.group.context_budget(), 512 << 10);
        assert!(cfg.group_allowed(67890));
        assert!(!cfg.group_allowed(1));
    }

    #[test]
    fn default_model_fills_blank_roles() {
        let raw = r#"
owner_qq: 1
onebot:
  access_token: tok
llm:
  default:
    base_url: https://default.example/v1
    api_key: default-key
    model: default-model
    extra_headers:
      X-Tenant: acme
  private:
    orchestrator:
      supports_vision: true
image:
  caption:
    enabled: true
agent:
  workspace: ./ws
"#;
        let cfg = parse(raw, std::path::Path::new("/tmp/x")).unwrap();
        for ep in [
            &cfg.llm.group,
            &cfg.llm.vlm,
            &cfg.llm.proactive_judge,
            &cfg.llm.private.orchestrator,
            &cfg.llm.private.worker,
        ] {
            assert_eq!(ep.base_url, "https://default.example/v1");
            assert_eq!(ep.api_key, "default-key");
            assert_eq!(ep.model, "default-model");
            assert_eq!(
                ep.extra_headers.as_ref().unwrap().get("X-Tenant").unwrap(),
                "acme"
            );
        }
        assert!(cfg.llm.private.orchestrator.supports_vision);
        assert_eq!(cfg.llm.group.timeout_ms(), 120_000);
        assert!(cfg.llm.private.worker.timeout_ms() < 0);
    }

    #[test]
    fn explicit_group_wins_for_private_roles_and_judge() {
        let raw = r#"
owner_qq: 1
onebot:
  access_token: tok
llm:
  default:
    base_url: https://default.example/v1
    api_key: default-key
    model: default-model
  group:
    base_url: https://group.example/v1
    model: group-model
  vlm:
    model: vision-model
  private:
    orchestrator:
      model: orch-model
    worker:
      model: worker-model
image:
  caption:
    enabled: false
agent:
  workspace: ./ws
"#;
        let cfg = parse(raw, std::path::Path::new("/tmp/x")).unwrap();
        assert_eq!(cfg.llm.group.base_url, "https://group.example/v1");
        assert_eq!(cfg.llm.group.api_key, "default-key");
        assert_eq!(cfg.llm.group.model, "group-model");
        assert_eq!(cfg.llm.vlm.base_url, "https://default.example/v1");
        assert_eq!(cfg.llm.vlm.model, "vision-model");
        assert_eq!(
            cfg.llm.private.orchestrator.base_url,
            "https://group.example/v1"
        );
        assert_eq!(cfg.llm.private.orchestrator.model, "orch-model");
        assert_eq!(cfg.llm.private.worker.base_url, "https://group.example/v1");
        assert_eq!(cfg.llm.proactive_judge.base_url, "https://group.example/v1");
        assert_eq!(cfg.llm.proactive_judge.api_key, "default-key");
    }

    #[test]
    fn missing_env_and_unknown_fields_fail() {
        let raw = minimal("${MEBOT_CFG_MISSING_XYZ_1}", "key");
        let err = parse(&raw, std::path::Path::new("/tmp/x")).unwrap_err();
        assert!(err.contains("missing environment variable"));
        let unknown = format!("{}not_a_field: 1\n", minimal("tok", "key"));
        let err = parse(&unknown, std::path::Path::new("/tmp/x")).unwrap_err();
        assert!(err.contains("parse config"));
    }

    #[test]
    fn duration_accepts_integer_seconds_and_none() {
        let raw = r#"
owner_qq: 1
onebot:
  access_token: tok
groups:
  reply:
    cooldown: 5
llm:
  group:
    base_url: https://example.com/v1
    model: g
  private:
    worker:
      model: w
      timeout: none
image:
  caption:
    enabled: false
agent:
  workspace: ./ws
  task_timeout: 0s
"#;
        let cfg = parse(raw, std::path::Path::new("/tmp/x")).unwrap();
        assert_eq!(cfg.groups.reply.cooldown.0, 5000);
        assert!(cfg.llm.private.worker.timeout_ms() < 0);
        assert_eq!(cfg.agent.task_timeout.0, 0);
    }

    #[test]
    fn parse_requires_declared_fields() {
        let raw = "owner_qq: 1\nonebot:\n  access_token: tok\nllm:\n  default:\n    model: default-model\nimage:\n  caption:\n    enabled: false\n";
        let err = parse(raw, std::path::Path::new("/tmp/x")).unwrap_err();
        assert!(err.contains("llm.group.base_url"));
    }

    #[test]
    fn personas_override_legacy_independently() {
        let dir = tempfile::tempdir().unwrap();
        for (overrides, private, group) in [
            ("", "共享", "共享"),
            ("private_persona: 私聊", "私聊", "共享"),
            ("group_persona: 群聊", "共享", "群聊"),
            ("private_persona: ''\ngroup_persona: '  群聊  '", "", "群聊"),
            ("private_persona: 私聊\ngroup_persona: ''", "私聊", ""),
        ] {
            let raw = format!("{}\npersona: 共享\n{overrides}", minimal("tok", "key"));
            let cfg = parse(&raw, dir.path()).unwrap();
            assert_eq!(cfg.private_persona(), private);
            assert_eq!(cfg.group_persona(), group);
        }
    }

    #[test]
    fn example_config_parses_with_env() {
        let vars = [
            ("LLM_BASE_URL", "http://127.0.0.1:1/v1"),
            ("LLM_API_KEY", "x"),
            ("LLM_MODEL", "m"),
            ("ONEBOT_TOKEN", "x"),
            ("TAVILY_API_KEY", "x"),
        ];
        for (k, v) in vars {
            std::env::set_var(k, v);
        }
        let raw = include_str!("../mebot.example.yaml");
        let dir = tempfile::tempdir().unwrap();
        let cfg = parse(raw, dir.path()).unwrap();
        assert!(cfg.private_persona().contains("温和"));
        assert!(!cfg.private_persona().contains("毒舌群友"));
        let want = format!("主人是 QQ {}", cfg.owner_qq);
        assert!(cfg.group_persona().contains(&want), "persona missing owner line");
        for rule in ["毒舌群友", "1～4 句", "颜文字", "不冒充", "不编造"] {
            assert!(cfg.group_persona().contains(rule), "persona missing {:?}", rule);
        }
    }

    #[test]
    fn group_metacognition_override() {
        let dir = tempfile::tempdir().unwrap();
        let raw = minimal("tok", "key");
        assert!(parse(&raw, dir.path()).unwrap().groups.metacognition.is_none());
        let raw = raw.replace("groups:", "groups:\n  metacognition_file: group.md");
        let path = dir.path().join("group.md");
        for text in [None, Some("  ")] {
            if let Some(text) = text {
                fs::write(&path, text).unwrap();
            }
            assert!(parse(&raw, dir.path()).unwrap_err().contains("groups.metacognition_file"));
        }
        fs::write(&path, "自定义规则").unwrap();
        let cfg = parse(&raw, dir.path()).unwrap();
        assert_eq!(cfg.groups.metacognition.as_deref(), Some("自定义规则"));
    }

    #[test]
    fn load_expands_env_resolves_paths_and_persists_webhook_token() {
        let token_var = "MEBOT_TEST_CFG_ONEBOT_TOKEN";
        let key_var = "MEBOT_TEST_CFG_LLM_KEY";
        std::env::set_var(token_var, "tok");
        std::env::set_var(key_var, "key");
        let raw = minimal(&format!("${{{}}}", token_var), &format!("${{{}}}", key_var));
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("mebot.yaml");
        std::fs::write(&path, &raw).unwrap();
        let cfg = load(&path).unwrap();
        assert_eq!(cfg.onebot.access_token, "tok");
        assert_eq!(cfg.llm.group.api_key, "key");
        assert_eq!(cfg.data_dir, dir.path().join("data"));
        assert_eq!(cfg.agent.workspace, dir.path().join("ws"));
        assert_eq!(cfg.webhook.token.len(), 64);
        let persisted = std::fs::read_to_string(&path).unwrap();
        assert!(persisted.contains(&format!("token: {}", cfg.webhook.token)));
        assert!(persisted.contains(&format!("${{{}}}", token_var)));
        let again = load(&path).unwrap();
        assert_eq!(again.webhook.token, cfg.webhook.token);
    }

    #[test]
    fn load_keeps_configured_webhook_token() {
        let raw = format!(
            "{}\nwebhook:\n  token: explicitly-configured\n",
            minimal("tok", "key")
        );
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("mebot.yaml");
        std::fs::write(&path, raw).unwrap();
        let cfg = load(&path).unwrap();
        assert_eq!(cfg.webhook.token, "explicitly-configured");
    }

    #[test]
    fn web_search_validation() {
        let base = minimal("tok", "key");
        let body = format!(
            "{}\nweb_search:\n  enabled: true\n  provider: tavily\n  api_key: k\n  timeout: 12s\n  max_results: 50\n  search_depth: advanced\n",
            base
        );
        let cfg = parse(&body, std::path::Path::new("/tmp/x")).unwrap();
        assert!(cfg.web_search.enabled);
        assert_eq!(cfg.web_search.max_results, 20);
        assert_eq!(cfg.web_search.timeout.0, 12_000);
        assert_eq!(cfg.web_search.search_depth, "advanced");
        let bad_provider = body.replace("provider: tavily", "provider: brave");
        assert!(parse(&bad_provider, std::path::Path::new("/tmp/x")).is_err());
        let missing_key = body.replace("  api_key: k\n", "  api_key: \"\"\n");
        assert!(parse(&missing_key, std::path::Path::new("/tmp/x")).is_err());
    }
}
