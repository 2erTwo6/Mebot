package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

const minimalYAML = `
owner_qq: 12345
bot_name: TestBot
data_dir: ./data
onebot:
  access_token: "${TEST_ONEBOT_TOKEN}"
groups:
  allow: [67890]
  reply:
    cooldown: 2s
    segment: true
llm:
  group:
    base_url: https://example.com/v1
    api_key: "${TEST_LLM_KEY}"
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
`

func TestLoadExpandsEnvAndResolvesPaths(t *testing.T) {
	t.Setenv("TEST_ONEBOT_TOKEN", "tok")
	t.Setenv("TEST_LLM_KEY", "key")
	dir := t.TempDir()
	path := filepath.Join(dir, "mebot.yaml")
	if err := os.WriteFile(path, []byte(minimalYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OneBot.AccessToken != "tok" || cfg.LLM.Group.APIKey != "key" {
		t.Fatalf("env not expanded: %#v", cfg)
	}
	if cfg.DataDir != filepath.Join(dir, "data") {
		t.Fatalf("data dir = %q", cfg.DataDir)
	}
	if cfg.Agent.Workspace != filepath.Join(dir, "ws") {
		t.Fatalf("workspace = %q", cfg.Agent.Workspace)
	}
	if cfg.Groups.Reply.Cooldown.D().Seconds() != 2 {
		t.Fatalf("cooldown = %v", cfg.Groups.Reply.Cooldown)
	}
	if !cfg.Groups.Reply.Segment {
		t.Fatal("segment did not parse")
	}
	if !cfg.Groups.Proactive.Probability.Enabled || cfg.Groups.Proactive.Probability.Threshold != 0.005 {
		t.Fatalf("probability defaults = %#v", cfg.Groups.Proactive.Probability)
	}
	if !cfg.Groups.Proactive.Scenario.Enabled || cfg.Groups.Proactive.Scenario.Window.D() != 3*time.Minute {
		t.Fatalf("scenario defaults = %#v", cfg.Groups.Proactive.Scenario)
	}
	judge := cfg.Groups.Proactive.Scenario.Judge
	if judge.Threshold != 2 || judge.MaxMessages != 30 || !strings.Contains(judge.Criteria, "2级：群里的人接了你之前说过的话") {
		t.Fatalf("scenario judge defaults = %#v", judge)
	}
	if cfg.LLM.Private.Orchestrator.BaseURL != "https://example.com/v1" {
		t.Fatalf("orchestrator did not inherit base url: %#v", cfg.LLM.Private.Orchestrator)
	}
	if cfg.LLM.ProactiveJudge.BaseURL != "https://example.com/v1" || cfg.LLM.ProactiveJudge.Model != "group-model" {
		t.Fatalf("proactive judge did not inherit group endpoint: %#v", cfg.LLM.ProactiveJudge)
	}
	if cfg.LLM.ProactiveJudge.Timeout.D() != 30*time.Second {
		t.Fatalf("proactive judge timeout = %v", cfg.LLM.ProactiveJudge.Timeout.D())
	}
	if !cfg.GroupAllowed(67890) || cfg.GroupAllowed(1) {
		t.Fatal("group allowlist failed")
	}
}

func TestProactiveConfigOverridesAndValidation(t *testing.T) {
	t.Setenv("TEST_ONEBOT_TOKEN", "tok")
	t.Setenv("TEST_LLM_KEY", "key")
	override := strings.Replace(minimalYAML,
		"  reply:\n    cooldown: 2s\n    segment: true",
		"  reply:\n    cooldown: 2s\n    segment: true\n"+
			"  proactive:\n"+
			"    probability:\n"+
			"      enabled: false\n"+
			"      threshold: 12.5\n"+
			"    scenario:\n"+
			"      enabled: false\n"+
			"      window: 45s\n"+
			"      judge:\n"+
			"        threshold: 3\n"+
			"        max_messages: 50\n"+
			"        criteria: |\n"+
			"          自定义0级\n"+
			"          自定义3级", 1)
	cfg, err := Parse([]byte(override), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Groups.Proactive.Probability.Enabled || cfg.Groups.Proactive.Probability.Threshold != 12.5 {
		t.Fatalf("probability = %#v", cfg.Groups.Proactive.Probability)
	}
	if cfg.Groups.Proactive.Scenario.Enabled || cfg.Groups.Proactive.Scenario.Window.D() != 45*time.Second {
		t.Fatalf("scenario = %#v", cfg.Groups.Proactive.Scenario)
	}
	if cfg.Groups.Proactive.Scenario.Judge.Threshold != 3 ||
		cfg.Groups.Proactive.Scenario.Judge.MaxMessages != 50 ||
		cfg.Groups.Proactive.Scenario.Judge.Criteria != "自定义0级\n自定义3级" {
		t.Fatalf("scenario judge = %#v", cfg.Groups.Proactive.Scenario.Judge)
	}

	badThreshold := strings.Replace(override, "threshold: 12.5", "threshold: 101", 1)
	if _, err := Parse([]byte(badThreshold), t.TempDir()); err == nil {
		t.Fatal("expected probability threshold range error")
	}
	badWindow := strings.Replace(override, "window: 45s", "window: -1s", 1)
	if _, err := Parse([]byte(badWindow), t.TempDir()); err == nil {
		t.Fatal("expected scenario window error")
	}
	badJudgeThreshold := strings.Replace(override, "threshold: 3", "threshold: 4", 1)
	if _, err := Parse([]byte(badJudgeThreshold), t.TempDir()); err == nil {
		t.Fatal("expected scenario judge threshold error")
	}
}

func TestProactiveJudgeInheritsGroupBeforeDefault(t *testing.T) {
	raw := `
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
  private:
    orchestrator: {}
    worker: {}
image:
  caption:
    enabled: false
`
	cfg, err := Parse([]byte(raw), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	judge := cfg.LLM.ProactiveJudge
	if judge.BaseURL != "https://group.example/v1" || judge.Model != "group-model" {
		t.Fatalf("judge should inherit llm.group before llm.default: %#v", judge)
	}
	if judge.APIKey != "default-key" {
		t.Fatalf("judge should fall back to the default api key: %#v", judge)
	}
	if judge.Timeout.D() != 30*time.Second {
		t.Fatalf("judge timeout = %v", judge.Timeout.D())
	}
}

func TestExampleConfigPresetsOwnerPersona(t *testing.T) {
	for _, name := range []string{"LLM_BASE_URL", "LLM_API_KEY", "LLM_MODEL", "ONEBOT_TOKEN", "TAVILY_API_KEY"} {
		t.Setenv(name, "x")
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "mebot.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Parse(raw, t.TempDir())
	if err != nil {
		t.Fatalf("mebot.example.yaml must parse: %v", err)
	}
	want := fmt.Sprintf("ご主人様是 QQ %d", cfg.OwnerQQ)
	if !strings.Contains(cfg.Persona, want) {
		t.Fatalf("example persona should preset the owner line %q, got %q", want, cfg.Persona)
	}
	for _, rule := range []string{"本座", "吾辈", "ご主人様", "1～4 句", "颜文字", "句末本该是「。」的一律不写出来", "只依据上下文回答", "不冒充其他群成员"} {
		if !strings.Contains(cfg.Persona, rule) {
			t.Fatalf("example persona should preset the reply style rule %q, got %q", rule, cfg.Persona)
		}
	}
}

func TestMissingEnvFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mebot.yaml")
	if err := os.WriteFile(path, []byte(minimalYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected missing env error")
	}
}

func TestUnknownFieldFails(t *testing.T) {
	dir := t.TempDir()
	body := minimalYAML + "\nnot_a_field: 1\n"
	path := filepath.Join(dir, "mebot.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_ONEBOT_TOKEN", "tok")
	t.Setenv("TEST_LLM_KEY", "key")
	if _, err := Load(path); err == nil {
		t.Fatal("expected strict YAML error")
	}
}

func TestDurationAcceptsSecondsInteger(t *testing.T) {
	var d Duration
	if err := yaml.Unmarshal([]byte("5"), &d); err != nil {
		t.Fatal(err)
	}
	if d.D().Seconds() != 5 {
		t.Fatalf("duration = %v", d.D())
	}
}

func TestNoTimeoutEndpoints(t *testing.T) {
	raw := `
owner_qq: 1
onebot:
  access_token: tok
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
  task_timeout: 0s
`
	cfg, err := Parse([]byte(raw), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.Private.Worker.Timeout.D() >= 0 {
		t.Fatalf("worker timeout = %v, want negative (no timeout)", cfg.LLM.Private.Worker.Timeout.D())
	}
	if cfg.Agent.TaskTimeout.D() != 0 {
		t.Fatalf("task timeout = %v, want 0", cfg.Agent.TaskTimeout.D())
	}
}

func TestDefaultModelFillsBlankEndpoints(t *testing.T) {
	raw := `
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
`
	cfg, err := Parse([]byte(raw), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	endpoints := map[string]Endpoint{
		"group":        cfg.LLM.Group,
		"vlm":          cfg.LLM.VLM,
		"orchestrator": cfg.LLM.Private.Orchestrator,
		"worker":       cfg.LLM.Private.Worker,
	}
	for name, ep := range endpoints {
		if ep.BaseURL != "https://default.example/v1" || ep.APIKey != "default-key" || ep.Model != "default-model" {
			t.Fatalf("%s did not inherit the default model: %#v", name, ep)
		}
		if ep.ExtraHeaders["X-Tenant"] != "acme" {
			t.Fatalf("%s did not inherit default extra_headers: %#v", name, ep.ExtraHeaders)
		}
	}
	// The default model carries connection identity only; role behavior stays
	// with each role.
	if cfg.LLM.Group.Timeout.D() != 120*time.Second {
		t.Fatalf("group timeout = %v, want role default", cfg.LLM.Group.Timeout.D())
	}
	if cfg.LLM.Private.Worker.Timeout.D() >= 0 {
		t.Fatalf("worker timeout = %v, want role default (no timeout)", cfg.LLM.Private.Worker.Timeout.D())
	}
	if !cfg.LLM.Private.Orchestrator.SupportsVision {
		t.Fatal("orchestrator supports_vision should stay per-role")
	}
}

func TestExplicitEndpointsOverrideDefaultModel(t *testing.T) {
	raw := `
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
`
	cfg, err := Parse([]byte(raw), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.Group.BaseURL != "https://group.example/v1" ||
		cfg.LLM.Group.APIKey != "default-key" ||
		cfg.LLM.Group.Model != "group-model" {
		t.Fatalf("group = %#v", cfg.LLM.Group)
	}
	if cfg.LLM.VLM.BaseURL != "https://default.example/v1" || cfg.LLM.VLM.Model != "vision-model" {
		t.Fatalf("vlm = %#v", cfg.LLM.VLM)
	}
	// Private roles inherit the explicit group endpoint before the default.
	if cfg.LLM.Private.Orchestrator.BaseURL != "https://group.example/v1" ||
		cfg.LLM.Private.Orchestrator.APIKey != "default-key" ||
		cfg.LLM.Private.Orchestrator.Model != "orch-model" {
		t.Fatalf("orchestrator = %#v", cfg.LLM.Private.Orchestrator)
	}
	if cfg.LLM.Private.Worker.BaseURL != "https://group.example/v1" ||
		cfg.LLM.Private.Worker.Model != "worker-model" {
		t.Fatalf("worker = %#v", cfg.LLM.Private.Worker)
	}
}

func TestBlankEndpointStillRequiresCompleteDefaultModel(t *testing.T) {
	raw := `
owner_qq: 1
onebot:
  access_token: tok
llm:
  default:
    model: default-model
image:
  caption:
    enabled: false
agent:
  workspace: ./ws
`
	if _, err := Parse([]byte(raw), t.TempDir()); err == nil ||
		!strings.Contains(err.Error(), "llm.group.base_url") {
		t.Fatalf("err = %v, want llm.group.base_url required error", err)
	}
}

func TestWebSearchConfig(t *testing.T) {
	t.Setenv("TEST_ONEBOT_TOKEN", "tok")
	t.Setenv("TEST_LLM_KEY", "key")
	t.Setenv("TEST_TAVILY_KEY", "tvly-test")
	dir := t.TempDir()
	path := filepath.Join(dir, "mebot.yaml")
	body := minimalYAML + `
web_search:
  enabled: true
  provider: tavily
  api_key: "${TEST_TAVILY_KEY}"
  timeout: 12s
  max_results: 50
  search_depth: advanced
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.WebSearch.Enabled || cfg.WebSearch.APIKey != "tvly-test" {
		t.Fatalf("web search = %#v", cfg.WebSearch)
	}
	if cfg.WebSearch.MaxResults != 20 || cfg.WebSearch.Timeout.D().Seconds() != 12 ||
		cfg.WebSearch.SearchDepth != "advanced" {
		t.Fatalf("web search normalized = %#v", cfg.WebSearch)
	}

	badProvider := strings.Replace(body, "provider: tavily", "provider: brave", 1)
	if err := os.WriteFile(path, []byte(badProvider), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected unsupported provider error")
	}

	missingKey := strings.Replace(body, `api_key: "${TEST_TAVILY_KEY}"`, `api_key: ""`, 1)
	if err := os.WriteFile(path, []byte(missingKey), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected missing api key error")
	}
}

func TestAppendPromptDefaultEmptyAndOverride(t *testing.T) {
	t.Setenv("TEST_ONEBOT_TOKEN", "tok")
	t.Setenv("TEST_LLM_KEY", "key")
	cfg, err := Parse([]byte(minimalYAML), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Agent.AppendPrompt != "" {
		t.Fatalf("append prompt = %q, want empty by default", cfg.Agent.AppendPrompt)
	}
	if !strings.Contains(WorkerPrompt, "%s") {
		t.Fatal("fixed worker briefing must document the placeholder syntax")
	}

	overridden := strings.Replace(minimalYAML, "agent:\n  workspace: ./ws",
		"agent:\n  workspace: ./ws\n  append_prompt: \"你好\"", 1)
	cfg, err = Parse([]byte(overridden), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Agent.AppendPrompt != "你好" {
		t.Fatalf("append prompt = %q, want 你好", cfg.Agent.AppendPrompt)
	}
}

func TestDefaultMaxFileBytes(t *testing.T) {
	t.Setenv("TEST_ONEBOT_TOKEN", "tok")
	t.Setenv("TEST_LLM_KEY", "key")
	dir := t.TempDir()
	path := filepath.Join(dir, "mebot.yaml")
	if err := os.WriteFile(path, []byte(minimalYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Agent.MaxFileBytes != 4<<30 {
		t.Fatalf("max_file_bytes = %d, want 4 GiB", cfg.Agent.MaxFileBytes)
	}
	if cfg.Agent.MaxDownloadBytes != 20<<20 {
		t.Fatalf("max_download_bytes = %d, want 20 MiB", cfg.Agent.MaxDownloadBytes)
	}
}

func TestLoadGeneratesAndPersistsWebhookToken(t *testing.T) {
	t.Setenv("TEST_ONEBOT_TOKEN", "tok")
	t.Setenv("TEST_LLM_KEY", "key")
	dir := t.TempDir()
	path := filepath.Join(dir, "mebot.yaml")
	if err := os.WriteFile(path, []byte(minimalYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Webhook.Token) != 64 {
		t.Fatalf("webhook token = %q, want 64 hex characters", cfg.Webhook.Token)
	}
	if cfg.Webhook.Listen != "127.0.0.1:6285" || cfg.Webhook.Path != "/webhook" {
		t.Fatalf("webhook defaults = %#v", cfg.Webhook)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "token: "+cfg.Webhook.Token) {
		t.Fatalf("generated token was not written to config:\n%s", raw)
	}
	if !strings.Contains(string(raw), "${TEST_ONEBOT_TOKEN}") {
		t.Fatal("token persistence should not expand or rewrite existing ${ENV} values")
	}

	again, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if again.Webhook.Token != cfg.Webhook.Token {
		t.Fatalf("token changed between loads: %q != %q", again.Webhook.Token, cfg.Webhook.Token)
	}
}

func TestLoadKeepsConfiguredWebhookToken(t *testing.T) {
	t.Setenv("TEST_ONEBOT_TOKEN", "tok")
	t.Setenv("TEST_LLM_KEY", "key")
	dir := t.TempDir()
	path := filepath.Join(dir, "mebot.yaml")
	body := minimalYAML + "\nwebhook:\n  token: explicitly-configured\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Webhook.Token != "explicitly-configured" {
		t.Fatalf("webhook token = %q", cfg.Webhook.Token)
	}
}
