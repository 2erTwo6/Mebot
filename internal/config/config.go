// Package config loads and validates Mebot's YAML configuration.
package config

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration is a YAML-friendly time.Duration. It accepts "8s", "20m", or an
// integer number of seconds.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	if node.Tag == "!!int" {
		var secs int64
		if err := node.Decode(&secs); err != nil {
			return fmt.Errorf("invalid duration: %w", err)
		}
		*d = Duration(time.Duration(secs) * time.Second)
		return nil
	}
	var raw string
	if err := node.Decode(&raw); err != nil {
		return fmt.Errorf("duration must be a string like \"8s\" or an integer number of seconds")
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		*d = 0
		return nil
	}
	switch strings.ToLower(raw) {
	case "none", "off", "unlimited":
		*d = Duration(-1)
		return nil
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", raw, err)
	}
	*d = Duration(parsed)
	return nil
}

// D converts to time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// Config is the root Mebot configuration.
type Config struct {
	OwnerQQ   int64           `yaml:"owner_qq"`
	BotName   string          `yaml:"bot_name"`
	Persona   string          `yaml:"persona"`
	Timezone  string          `yaml:"timezone"`
	DataDir   string          `yaml:"data_dir"`
	OneBot    OneBotConfig    `yaml:"onebot"`
	Groups    GroupsConfig    `yaml:"groups"`
	LLM       LLMConfig       `yaml:"llm"`
	Image     ImageConfig     `yaml:"image"`
	Agent     AgentConfig     `yaml:"agent"`
	WebSearch WebSearchConfig `yaml:"web_search"`
	Webhook   WebhookConfig   `yaml:"webhook"`
	Log       LogConfig       `yaml:"log"`

	Loc        *time.Location `yaml:"-"`
	ConfigPath string         `yaml:"-"`
	ConfigDir  string         `yaml:"-"`
}

// OneBotConfig describes the reverse WebSocket endpoint Mebot exposes.
type OneBotConfig struct {
	Listen      string `yaml:"listen"`
	Path        string `yaml:"path"`
	AccessToken string `yaml:"access_token"`
	ReadLimit   int64  `yaml:"read_limit"`
}

// GroupsConfig controls group ACLs, triggers and reply behavior.
type GroupsConfig struct {
	Allow    []int64       `yaml:"allow"`
	AllowAll bool          `yaml:"allow_all"`
	Triggers TriggerConfig `yaml:"triggers"`
	Reply    ReplyConfig   `yaml:"reply"`
	// Proactive wakes the group model even when no explicit trigger matched.
	Proactive ProactiveConfig `yaml:"proactive"`
}

// TriggerConfig selects the events that wake the group model.
type TriggerConfig struct {
	Mention     bool     `yaml:"mention"`
	ReplyToBot  bool     `yaml:"reply_to_bot"`
	WakePrefix  []string `yaml:"wake_prefixes"`
	Keywords    []string `yaml:"keywords"`
	IgnoreAtAll bool     `yaml:"ignore_at_all"`
}

// ReplyConfig controls group reply shape and pacing.
type ReplyConfig struct {
	Quote    bool     `yaml:"quote"`
	AtSender bool     `yaml:"at_sender"`
	Cooldown Duration `yaml:"cooldown"`
	// Segment splits one group reply into several QQ messages at blank lines
	// (Markdown paragraph breaks) and sends them with a short random pause.
	Segment bool `yaml:"segment"`
}

// ProactiveConfig controls the two unprompted group reply mechanisms.
type ProactiveConfig struct {
	Probability ProbabilityConfig `yaml:"probability"`
	Scenario    ScenarioConfig    `yaml:"scenario"`
}

// ProbabilityConfig controls the per-message random wake-up. Threshold is a
// percentage: 0.005 means 0.005% (roughly one in twenty thousand messages).
type ProbabilityConfig struct {
	Enabled   bool    `yaml:"enabled"`
	Threshold float64 `yaml:"threshold"`
}

// ScenarioConfig keeps watching a group for Window after the bot last spoke.
// Every message in that window is first rated by the proactive judge model; the
// group model is only woken when the rating reaches Judge.Threshold.
type ScenarioConfig struct {
	Enabled bool        `yaml:"enabled"`
	Window  Duration    `yaml:"window"`
	Judge   JudgeConfig `yaml:"judge"`
}

// DefaultScenarioJudgeCriteria is the preset 0-3 rubric handed to the proactive
// judge model. Users may replace it with their own wording.
const DefaultScenarioJudgeCriteria = `0级：群内已经有人明确对你表达了不满，要求你闭嘴
1级：大家都只在说自己的，没有人接你的话
2级：群里的人接了你之前说过的话
3级：群里的人很明确在说你，要求你出来发言`

// DefaultScenarioJudgeMessages is the preset transcript size: the judge sees the
// most recent 30 messages of the group.
const DefaultScenarioJudgeMessages = 30

// DefaultScenarioJudgeThreshold is the lowest rating that wakes the group model.
const DefaultScenarioJudgeThreshold = 2

// JudgeConfig controls the scenario proactive judge. Threshold is the minimum
// 0-3 rating that triggers a reply; MaxMessages caps the transcript; Criteria
// replaces the preset rating rubric in the judge system prompt.
type JudgeConfig struct {
	Threshold   int    `yaml:"threshold"`
	MaxMessages int    `yaml:"max_messages"`
	Criteria    string `yaml:"criteria"`
}

// LLMConfig holds the models used for each role.
type LLMConfig struct {
	// Default is the fallback model connection. Any blank connection field on
	// the roles below is filled from here; explicit role values still win.
	Default DefaultModel `yaml:"default"`
	Group   Endpoint     `yaml:"group"`
	VLM     Endpoint     `yaml:"vlm"`
	// ProactiveJudge rates the current group situation before a scenario reply.
	// Blank connection fields inherit llm.group and then llm.default.
	ProactiveJudge Endpoint   `yaml:"proactive_judge"`
	Private        PrivateLLM `yaml:"private"`
}

// DefaultModel is the shared connection profile used to fill blank endpoint
// fields. It deliberately carries only connection identity: timeout,
// supports_vision and context_budget describe how a role is used, so they stay
// per-role instead of being inherited.
type DefaultModel struct {
	BaseURL      string            `yaml:"base_url"`
	APIKey       string            `yaml:"api_key"`
	Model        string            `yaml:"model"`
	ExtraHeaders map[string]string `yaml:"extra_headers"`
}

// PrivateLLM separates the user-facing orchestrator from workers.
type PrivateLLM struct {
	Orchestrator Endpoint `yaml:"orchestrator"`
	Worker       Endpoint `yaml:"worker"`
}

// Endpoint is an OpenAI-compatible chat completion endpoint.
type Endpoint struct {
	BaseURL        string            `yaml:"base_url"`
	APIKey         string            `yaml:"api_key"`
	Model          string            `yaml:"model"`
	SupportsVision bool              `yaml:"supports_vision"`
	ContextBudget  int               `yaml:"context_budget"`
	Timeout        Duration          `yaml:"timeout"`
	ExtraHeaders   map[string]string `yaml:"extra_headers"`
}

// ImageConfig controls download, dedup and VLM captioning.
type ImageConfig struct {
	MaxBytes        int64         `yaml:"max_bytes"`
	DownloadTimeout Duration      `yaml:"download_timeout"`
	Caption         CaptionConfig `yaml:"caption"`
	Dedup           DedupConfig   `yaml:"dedup"`
}

// CaptionConfig controls the VLM transcriber.
type CaptionConfig struct {
	Enabled       bool   `yaml:"enabled"`
	Concurrency   int    `yaml:"concurrency"`
	Retries       int    `yaml:"retries"`
	Prompt        string `yaml:"prompt"`
	VisionMaxEdge int    `yaml:"vision_max_edge"`
}

// DedupConfig controls perceptual hash matching.
type DedupConfig struct {
	PHashDistance int      `yaml:"phash_distance"`
	DHashDistance int      `yaml:"dhash_distance"`
	Window        Duration `yaml:"window"`
	Candidates    int      `yaml:"candidates"`
}

// WorkerPrompt is the fixed worker briefing. It opens the task's second user
// message and is not user-configurable. The %s placeholders are filled, in
// order, with the task workspace, the tool list and the task title.
const WorkerPrompt = `你是 Mebot 的执行 agent，在一个独立的工作目录里完成用户交给前台的任务。你不直接和用户聊天。
工作目录：%s
可用工具：
%s
规则：
- 修改文件时优先在任务工作目录内进行；需要读取工作目录外的文件可以直接读。
- 需要用户拿主意时用 ask，不要猜测；不要为了确认而频繁提问。
- 完成后用中文报告：做了什么、关键结果、失败或未完成的部分，以及最终产物。
- 最终产物只写用户真正可能要用到的文件或目录的绝对路径，一般 1~5 个就够了；不要把整个工作目录、缓存、.git、下载中间文件或解包出来的成千上万个文件列进报告，这类内容会直接把前台的上下文撑爆。没有可交付产物就写“无”。
- 需要从国际互联网拉取资源时，可尝试在本机的7890/7897端口上查找可用的代理或走镜像源。
任务标题：%s`

// DefaultMaxFileBytes is the delivery ceiling: 4 GiB, the file-upload ceiling
// of the OneBot protocol side (SnowLuma's FILE_UPLOAD_MAX_BYTES). Any larger
// file is rejected before the outbox copy, so it is never uploaded.
const (
	DefaultMaxFileBytes = 4 << 30
	// DefaultMaxDownloadBytes keeps incoming attachment downloads at the
	// historical 20 MiB so a huge file cannot stall ingestion.
	DefaultMaxDownloadBytes = 20 << 20
)

// AgentConfig controls the private frontdesk/worker runtime.
type AgentConfig struct {
	Workspace   string `yaml:"workspace"`
	Outbox      string `yaml:"outbox"`
	OutboxMount string `yaml:"outbox_mount"`
	// AppendPrompt is extra user guidance for worker tasks. It is injected
	// verbatim after the fixed briefing, inside <user-global-instructions>;
	// empty adds nothing.
	AppendPrompt string `yaml:"append_prompt"`
	// MaxParallelTasks is also the number of worker slots; dispatch fails
	// while all of them are busy.
	MaxParallelTasks int      `yaml:"max_parallel_tasks"`
	FrontdeskSteps   int      `yaml:"frontdesk_steps"`
	MaxSteps         int      `yaml:"max_steps"`
	TaskTimeout      Duration `yaml:"task_timeout"`
	AskTimeout       Duration `yaml:"ask_timeout"`
	// RevokeSteps is accepted for backward compatibility with older configs.
	// Revoke/restore runs no longer exist; interject is the sole control path.
	RevokeSteps int `yaml:"revoke_steps"`
	// MaxOutputBytes caps captured bash stdout+stderr. LLM tool results are not
	// truncated.
	MaxOutputBytes int `yaml:"max_output_bytes"`
	// BashMemoryMax caps the memory of each worker bash command. Commands run in
	// their own systemd scope, so exceeding the cap kills that command rather
	// than the whole bot. 0 selects an automatic cap (60% of physical memory);
	// a negative value disables the cap; a positive value is bytes.
	BashMemoryMax int64 `yaml:"bash_memory_max"`
	// MaxFileBytes caps send_file delivery. The default matches the protocol
	// side's 4 GiB upload ceiling.
	MaxFileBytes int64 `yaml:"max_file_bytes"`
	// MaxDownloadBytes caps incoming attachment downloads. It stays small
	// because ingestion is synchronous and each download has a fixed 60s
	// budget; a bigger value would stall the message queue and leave partial
	// files behind.
	MaxDownloadBytes int64 `yaml:"max_download_bytes"`
}

// WebSearchConfig controls the optional Tavily web search tool exposed to
// workers and group chat.
type WebSearchConfig struct {
	Enabled     bool     `yaml:"enabled"`
	Provider    string   `yaml:"provider"`
	APIKey      string   `yaml:"api_key"`
	BaseURL     string   `yaml:"base_url"`
	Timeout     Duration `yaml:"timeout"`
	MaxResults  int      `yaml:"max_results"`
	SearchDepth string   `yaml:"search_depth"`
}

// WebhookConfig controls the incoming-only HTTP webhook. The token is
// generated into the YAML file on first load when it is empty.
type WebhookConfig struct {
	Listen string `yaml:"listen"`
	Path   string `yaml:"path"`
	Token  string `yaml:"token"`
}

// LogConfig controls slog output.
type LogConfig struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
}

var envPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// Load reads, expands, parses and validates a YAML config file.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	cfg, err := Parse(raw, filepath.Dir(abs))
	if err != nil {
		return nil, err
	}
	cfg.ConfigPath = abs
	if err := cfg.ensureWebhookToken(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Parse parses config bytes. dir is used to resolve relative data/workspace
// paths, making systemd units independent of the working directory.
func Parse(raw []byte, dir string) (*Config, error) {
	expanded, err := expandEnv(string(raw))
	if err != nil {
		return nil, err
	}
	cfg := defaults()
	dec := yaml.NewDecoder(bytes.NewReader([]byte(expanded)))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	cfg.ConfigDir = dir
	if !filepath.IsAbs(cfg.DataDir) {
		cfg.DataDir = filepath.Join(dir, cfg.DataDir)
	}
	if !filepath.IsAbs(cfg.Agent.Workspace) {
		cfg.Agent.Workspace = filepath.Join(dir, cfg.Agent.Workspace)
	}
	if !filepath.IsAbs(cfg.Agent.Outbox) {
		cfg.Agent.Outbox = filepath.Join(dir, cfg.Agent.Outbox)
	}
	// Blank endpoint fields fall back to the default model first, then private
	// roles inherit the (already filled) group endpoint.
	inheritDefault(&cfg.LLM.Group, cfg.LLM.Default)
	inheritDefault(&cfg.LLM.VLM, cfg.LLM.Default)
	// The judge inherits the group connection, which already fell back to the
	// default model, so an explicit llm.group wins over llm.default.
	inheritEndpoint(&cfg.LLM.ProactiveJudge, cfg.LLM.Group)
	inheritEndpoint(&cfg.LLM.Private.Orchestrator, cfg.LLM.Group)
	inheritEndpoint(&cfg.LLM.Private.Worker, cfg.LLM.Group)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		return nil, fmt.Errorf("invalid timezone %q: %w", cfg.Timezone, err)
	}
	cfg.Loc = loc
	return cfg, nil
}

func expandEnv(s string) (string, error) {
	var missing []string
	out := envPattern.ReplaceAllStringFunc(s, func(match string) string {
		name := envPattern.FindStringSubmatch(match)[1]
		value, ok := os.LookupEnv(name)
		if !ok {
			missing = append(missing, name)
			return ""
		}
		return value
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("missing environment variable(s): %s", strings.Join(missing, ", "))
	}
	return out, nil
}

func inheritEndpoint(dst *Endpoint, src Endpoint) {
	if dst.BaseURL == "" {
		dst.BaseURL = src.BaseURL
	}
	if dst.APIKey == "" {
		dst.APIKey = src.APIKey
	}
	if dst.Model == "" {
		dst.Model = src.Model
	}
	if dst.Timeout == 0 {
		dst.Timeout = src.Timeout
	}
	if dst.ExtraHeaders == nil {
		dst.ExtraHeaders = src.ExtraHeaders
	}
}

func inheritDefault(dst *Endpoint, src DefaultModel) {
	if dst.BaseURL == "" {
		dst.BaseURL = src.BaseURL
	}
	if dst.APIKey == "" {
		dst.APIKey = src.APIKey
	}
	if dst.Model == "" {
		dst.Model = src.Model
	}
	if dst.ExtraHeaders == nil {
		dst.ExtraHeaders = src.ExtraHeaders
	}
}

func defaults() *Config {
	return &Config{
		BotName:  "Mebot",
		Timezone: "Asia/Shanghai",
		DataDir:  "./data",
		OneBot: OneBotConfig{
			Listen:    "127.0.0.1:6700",
			Path:      "/onebot/v11/ws",
			ReadLimit: 32 << 20,
		},
		Groups: GroupsConfig{
			Triggers: TriggerConfig{
				Mention:     true,
				ReplyToBot:  true,
				IgnoreAtAll: true,
			},
			Reply: ReplyConfig{
				Quote:    true,
				Cooldown: Duration(8 * time.Second),
			},
			Proactive: ProactiveConfig{
				Probability: ProbabilityConfig{
					Enabled:   true,
					Threshold: 0.005,
				},
				Scenario: ScenarioConfig{
					Enabled: true,
					Window:  Duration(3 * time.Minute),
					Judge: JudgeConfig{
						Threshold:   DefaultScenarioJudgeThreshold,
						MaxMessages: DefaultScenarioJudgeMessages,
						Criteria:    DefaultScenarioJudgeCriteria,
					},
				},
			},
		},
		LLM: LLMConfig{
			Group:          Endpoint{ContextBudget: 512 << 10, Timeout: Duration(120 * time.Second)},
			VLM:            Endpoint{Timeout: Duration(180 * time.Second)},
			ProactiveJudge: Endpoint{Timeout: Duration(30 * time.Second)},
			Private: PrivateLLM{
				Orchestrator: Endpoint{Timeout: Duration(300 * time.Second)},
				Worker:       Endpoint{Timeout: Duration(-1)},
			},
		},
		Image: ImageConfig{
			MaxBytes:        20 << 20,
			DownloadTimeout: Duration(30 * time.Second),
			Caption: CaptionConfig{
				Enabled:       true,
				Concurrency:   1,
				Retries:       2,
				VisionMaxEdge: 1568,
				Prompt: "请用中文客观描述这张图片，供无法看到图片的聊天模型使用。" +
					"保留图中可读的文字；说明主体、场景、动作和显著细节；不超过200字；" +
					"不要猜测人物身份，不要输出 Markdown。",
			},
			Dedup: DedupConfig{
				PHashDistance: 6,
				DHashDistance: 8,
				Window:        Duration(30 * 24 * time.Hour),
				Candidates:    5000,
			},
		},
		Webhook: WebhookConfig{
			Listen: "127.0.0.1:6285",
			Path:   "/webhook",
		},
		WebSearch: WebSearchConfig{
			Enabled:     false,
			Provider:    "tavily",
			BaseURL:     "https://api.tavily.com",
			Timeout:     Duration(30 * time.Second),
			MaxResults:  7,
			SearchDepth: "basic",
		},
		Agent: AgentConfig{
			Workspace:        "./data/workspace",
			Outbox:           "./data/outbox",
			OutboxMount:      "/outbox",
			MaxParallelTasks: 5,
			FrontdeskSteps:   0,
			MaxSteps:         0,
			TaskTimeout:      0,
			AskTimeout:       Duration(30 * time.Minute),
			MaxOutputBytes:   32768,
			BashMemoryMax:    0,
			MaxFileBytes:     DefaultMaxFileBytes,
			MaxDownloadBytes: DefaultMaxDownloadBytes,
		},
		Log: LogConfig{Level: "info", Format: "text"},
	}
}

// Validate checks required fields and normalizes defaults that depend on other
// fields.
func (c *Config) Validate() error {
	if c.OwnerQQ <= 0 {
		return fmt.Errorf("owner_qq is required and must be a positive QQ number")
	}
	if strings.TrimSpace(c.BotName) == "" {
		c.BotName = "Mebot"
	}
	c.Persona = strings.TrimSpace(c.Persona)
	if c.OneBot.Listen == "" {
		return fmt.Errorf("onebot.listen is required")
	}
	if !strings.HasPrefix(c.OneBot.Path, "/") {
		return fmt.Errorf("onebot.path must start with /")
	}
	if c.OneBot.ReadLimit <= 0 {
		c.OneBot.ReadLimit = 32 << 20
	}
	if c.LLM.Group.BaseURL == "" {
		return fmt.Errorf("llm.group.base_url is required (set it explicitly or via llm.default.base_url)")
	}
	if c.LLM.Group.Model == "" {
		return fmt.Errorf("llm.group.model is required (set it explicitly or via llm.default.model)")
	}
	if c.LLM.Group.ContextBudget < 0 {
		return fmt.Errorf("llm.group.context_budget must not be negative")
	}
	if c.LLM.Private.Orchestrator.BaseURL == "" || c.LLM.Private.Orchestrator.Model == "" {
		return fmt.Errorf("llm.private.orchestrator (base_url/model) is required")
	}
	if c.LLM.Private.Worker.BaseURL == "" || c.LLM.Private.Worker.Model == "" {
		return fmt.Errorf("llm.private.worker (base_url/model) is required")
	}
	if c.Image.Caption.Enabled {
		if c.LLM.VLM.BaseURL == "" {
			return fmt.Errorf("llm.vlm.base_url is required when group image captioning (image.caption.enabled) is true (set it explicitly or via llm.default.base_url)")
		}
		if c.LLM.VLM.Model == "" {
			return fmt.Errorf("llm.vlm.model is required when group image captioning (image.caption.enabled) is true (set it explicitly or via llm.default.model)")
		}
	}
	if c.Groups.Reply.Cooldown < 0 {
		return fmt.Errorf("groups.reply.cooldown must not be negative")
	}
	if t := c.Groups.Proactive.Probability.Threshold; math.IsNaN(t) || math.IsInf(t, 0) || t < 0 || t > 100 {
		return fmt.Errorf("groups.proactive.probability.threshold must be between 0 and 100 (percent)")
	}
	if c.Groups.Proactive.Scenario.Window < 0 {
		return fmt.Errorf("groups.proactive.scenario.window must not be negative")
	}
	judge := &c.Groups.Proactive.Scenario.Judge
	if judge.Threshold < 0 || judge.Threshold > 3 {
		return fmt.Errorf("groups.proactive.scenario.judge.threshold must be between 0 and 3")
	}
	if judge.MaxMessages <= 0 {
		judge.MaxMessages = DefaultScenarioJudgeMessages
	}
	if judge.MaxMessages > 200 {
		return fmt.Errorf("groups.proactive.scenario.judge.max_messages must not exceed 200")
	}
	judge.Criteria = strings.TrimSpace(judge.Criteria)
	if judge.Criteria == "" {
		judge.Criteria = DefaultScenarioJudgeCriteria
	}
	if c.Image.MaxBytes <= 0 {
		c.Image.MaxBytes = 20 << 20
	}
	if c.Image.Dedup.Window <= 0 {
		c.Image.Dedup.Window = Duration(30 * 24 * time.Hour)
	}
	if c.Image.Caption.Concurrency <= 0 {
		c.Image.Caption.Concurrency = 1
	}
	if c.Image.Caption.VisionMaxEdge <= 0 {
		c.Image.Caption.VisionMaxEdge = 1568
	}
	if c.Agent.MaxParallelTasks <= 0 {
		c.Agent.MaxParallelTasks = 5
	}
	if c.Agent.FrontdeskSteps < 0 {
		c.Agent.FrontdeskSteps = 0
	}
	if c.Agent.MaxSteps < 0 {
		c.Agent.MaxSteps = 0
	}
	if c.Agent.TaskTimeout < 0 {
		c.Agent.TaskTimeout = 0
	}
	if c.Agent.AskTimeout <= 0 {
		c.Agent.AskTimeout = Duration(30 * time.Minute)
	}
	if c.Agent.MaxOutputBytes <= 0 {
		c.Agent.MaxOutputBytes = 32768
	}
	if c.Agent.BashMemoryMax < 0 {
		c.Agent.BashMemoryMax = -1
	}
	if c.Agent.MaxFileBytes <= 0 {
		c.Agent.MaxFileBytes = DefaultMaxFileBytes
	}
	if c.Agent.MaxDownloadBytes <= 0 {
		c.Agent.MaxDownloadBytes = DefaultMaxDownloadBytes
	}
	if c.Agent.Outbox == "" {
		c.Agent.Outbox = filepath.Join(c.DataDir, "outbox")
	}
	if c.Agent.OutboxMount == "" {
		c.Agent.OutboxMount = "/outbox"
	}
	c.WebSearch.Provider = strings.ToLower(strings.TrimSpace(c.WebSearch.Provider))
	if c.WebSearch.Provider == "" {
		c.WebSearch.Provider = "tavily"
	}
	if c.WebSearch.Provider != "tavily" {
		return fmt.Errorf("web_search.provider 目前只支持 tavily")
	}
	if c.WebSearch.BaseURL == "" {
		c.WebSearch.BaseURL = "https://api.tavily.com"
	}
	if c.WebSearch.Timeout <= 0 {
		c.WebSearch.Timeout = Duration(30 * time.Second)
	}
	if c.WebSearch.MaxResults <= 0 {
		c.WebSearch.MaxResults = 7
	}
	if c.WebSearch.MaxResults > 20 {
		c.WebSearch.MaxResults = 20
	}
	switch strings.ToLower(c.WebSearch.SearchDepth) {
	case "", "basic":
		c.WebSearch.SearchDepth = "basic"
	case "advanced":
		c.WebSearch.SearchDepth = "advanced"
	default:
		return fmt.Errorf("web_search.search_depth must be basic or advanced")
	}
	if c.WebSearch.Enabled && strings.TrimSpace(c.WebSearch.APIKey) == "" {
		return fmt.Errorf("web_search.api_key is required when web_search.enabled is true")
	}
	if strings.TrimSpace(c.Webhook.Listen) == "" {
		c.Webhook.Listen = "127.0.0.1:6285"
	}
	if strings.TrimSpace(c.Webhook.Path) == "" {
		c.Webhook.Path = "/webhook"
	}
	if !strings.HasPrefix(c.Webhook.Path, "/") {
		return fmt.Errorf("webhook.path must start with /")
	}
	if c.Log.Level == "" {
		c.Log.Level = "info"
	}
	if c.Log.Format == "" {
		c.Log.Format = "text"
	}
	return nil
}

// ensureWebhookToken generates an incoming webhook token on first load and
// writes it back to the YAML config. Parse deliberately does not write files;
// only Load, which knows the original config path, performs this migration.
func (c *Config) ensureWebhookToken() error {
	if strings.TrimSpace(c.Webhook.Token) != "" {
		return nil
	}
	token, err := generateWebhookToken()
	if err != nil {
		return fmt.Errorf("generate webhook token: %w", err)
	}
	if err := persistWebhookToken(c.ConfigPath, token); err != nil {
		return fmt.Errorf("persist webhook token: %w", err)
	}
	c.Webhook.Token = token
	return nil
}

func generateWebhookToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// persistWebhookToken edits the YAML node tree rather than marshaling the
// parsed Config, so comments, ordering and ${ENV} references in the original
// file are preserved.
func persistWebhookToken(path, token string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return err
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("config root must be a YAML mapping")
	}
	root := doc.Content[0]
	webhook := yamlMappingValue(root, "webhook")
	if webhook == nil {
		webhook = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		root.Content = append(root.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "webhook"},
			webhook)
	} else if webhook.Kind == yaml.ScalarNode && webhook.Tag == "!!null" {
		webhook.Kind = yaml.MappingNode
		webhook.Tag = "!!map"
		webhook.Value = ""
		webhook.Content = nil
	}
	if webhook.Kind != yaml.MappingNode {
		return fmt.Errorf("webhook must be a YAML mapping")
	}
	tokenNode := yamlMappingValue(webhook, "token")
	if tokenNode == nil {
		tokenNode = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str"}
		webhook.Content = append(webhook.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "token"},
			tokenNode)
	}
	tokenNode.Kind = yaml.ScalarNode
	tokenNode.Tag = "!!str"
	tokenNode.Value = token
	tokenNode.Content = nil

	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		_ = enc.Close()
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(info.Mode().Perm()); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(out.Bytes()); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func yamlMappingValue(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// GroupAllowed reports whether a group may be processed.
func (c *Config) GroupAllowed(groupID int64) bool {
	if c.Groups.AllowAll {
		return true
	}
	for _, id := range c.Groups.Allow {
		if id == groupID {
			return true
		}
	}
	return false
}

// MediaDir returns the directory for downloaded images.
func (c *Config) MediaDir() string { return filepath.Join(c.DataDir, "media") }

// DBPath returns the SQLite file path.
func (c *Config) DBPath() string { return filepath.Join(c.DataDir, "mebot.db") }
