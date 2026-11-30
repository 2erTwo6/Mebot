package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	if cfg.LLM.Private.Orchestrator.BaseURL != "https://example.com/v1" {
		t.Fatalf("orchestrator did not inherit base url: %#v", cfg.LLM.Private.Orchestrator)
	}
	if !cfg.GroupAllowed(67890) || cfg.GroupAllowed(1) {
		t.Fatal("group allowlist failed")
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

func TestParseActiveWindow(t *testing.T) {
	start, end, err := ParseActiveWindow("09:30-23:15")
	if err != nil || start != 9*60+30 || end != 23*60+15 {
		t.Fatalf("start=%d end=%d err=%v", start, end, err)
	}
	if _, _, err := ParseActiveWindow("bad"); err == nil {
		t.Fatal("expected error")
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

func TestAppendPromptDefaultAndOverride(t *testing.T) {
	t.Setenv("TEST_ONEBOT_TOKEN", "tok")
	t.Setenv("TEST_LLM_KEY", "key")
	cfg, err := Parse([]byte(minimalYAML), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Agent.AppendPrompt != DefaultAppendPrompt {
		t.Fatalf("append prompt = %q, want default", cfg.Agent.AppendPrompt)
	}
	if !strings.Contains(DefaultAppendPrompt, "%s") {
		t.Fatal("default append prompt must document the placeholder syntax")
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
