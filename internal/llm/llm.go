// Package llm implements the OpenAI-compatible chat completions client used
// for group chat, vision captioning and the private agent.
package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
)

// Message is one chat message. Content is either a string or []ContentPart.
type Message struct {
	Role       string     `json:"role"`
	Content    any        `json:"content,omitempty"`
	Name       string     `json:"name,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	// ReasoningContent echoes a reasoning model's chain of thought back to the
	// provider on the next request, as required by some tool-calling APIs.
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

// ContentPart is a multimodal content part.
type ContentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
}

// ImageURL is the image_url payload.
type ImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

// Tool is an OpenAI function tool definition.
type Tool struct {
	Type     string   `json:"type"`
	Function Function `json:"function"`
}

// Function is the function half of a tool.
type Function struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

// ToolCall is an assistant tool invocation.
type ToolCall struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Function CallFunc `json:"function"`
}

// CallFunc is the function name/arguments of a tool call.
type CallFunc struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Usage reports token usage when the provider supplies it.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// Response is the normalized provider response.
type Response struct {
	Content          string
	ReasoningContent string
	ToolCalls        []ToolCall
	FinishReason     string
	Usage            Usage
	Model            string
}

// Request is a provider-neutral completion request.
type Request struct {
	Model       string
	Messages    []Message
	Temperature *float64
	MaxTokens   int
	Tools       []Tool
	ToolChoice  any
}

// Client talks to one OpenAI-compatible endpoint.
type Client struct {
	baseURL        string
	apiKey         string
	model          string
	maxTokens      int
	temperature    float64
	supportsVision bool
	http           *http.Client
	headers        map[string]string
	log            *slog.Logger
}

// New builds a client from config. It does not make a network request.
func New(cfg config.Endpoint, log *slog.Logger) *Client {
	if log == nil {
		log = slog.Default()
	}
	// A negative timeout means "no timeout"; zero keeps the legacy 120s
	// default for endpoints that never set one.
	timeout := cfg.Timeout.D()
	if timeout < 0 {
		timeout = 0
	} else if timeout == 0 {
		timeout = 120 * time.Second
	}
	base := strings.TrimRight(cfg.BaseURL, "/")
	return &Client{
		baseURL:        base,
		apiKey:         cfg.APIKey,
		model:          cfg.Model,
		maxTokens:      cfg.MaxTokens,
		temperature:    cfg.Temperature,
		supportsVision: cfg.SupportsVision,
		http:           &http.Client{Timeout: timeout},
		headers:        cfg.ExtraHeaders,
		log:            log.With("component", "llm", "model", cfg.Model),
	}
}

// Model returns the configured model id.
func (c *Client) Model() string { return c.model }

// SupportsVision reports the configured capability flag. It is kept on the
// caller side; this method exists for introspection only.
func (c *Client) SupportsVision() bool { return c.supportsVision }

// Complete sends one chat completion request with retries for transient
// failures.
func (c *Client) Complete(ctx context.Context, req Request) (*Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req.Model == "" {
		req.Model = c.model
	}
	if req.MaxTokens == 0 {
		req.MaxTokens = c.maxTokens
	}
	if req.Temperature == nil && c.temperature > 0 {
		t := c.temperature
		req.Temperature = &t
	}
	body := apiRequest{
		Model:       req.Model,
		Messages:    req.Messages,
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
		Tools:       req.Tools,
		ToolChoice:  req.ToolChoice,
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal completion request: %w", err)
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			delay := time.Duration(1<<uint(attempt-1)) * time.Second
			delay += time.Duration(rand.Intn(250)) * time.Millisecond
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}
		resp, retry, err := c.once(ctx, payload)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if !retry {
			return nil, err
		}
		c.log.Warn("llm request retrying", "attempt", attempt+1, "err", err)
	}
	return nil, lastErr
}

type apiRequest struct {
	Model       string    `json:"model"`
	Messages    []Message `json:"messages"`
	Temperature *float64  `json:"temperature,omitempty"`
	MaxTokens   int       `json:"max_tokens,omitempty"`
	Tools       []Tool    `json:"tools,omitempty"`
	ToolChoice  any       `json:"tool_choice,omitempty"`
}

type apiResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content          json.RawMessage `json:"content"`
			ToolCalls        []ToolCall      `json:"tool_calls"`
			ReasoningContent string          `json:"reasoning_content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage Usage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

func (c *Client) once(ctx context.Context, payload []byte) (*Response, bool, error) {
	url := c.baseURL
	if !strings.HasSuffix(url, "/chat/completions") {
		url += "/chat/completions"
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, false, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	for k, v := range c.headers {
		httpReq.Header.Set(k, v)
	}
	start := time.Now()
	httpResp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, true, fmt.Errorf("llm request: %w", err)
	}
	defer httpResp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(httpResp.Body, 8<<20))
	if readErr != nil {
		return nil, true, fmt.Errorf("read llm response: %w", readErr)
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		apiErr := &APIError{StatusCode: httpResp.StatusCode, Body: truncate(string(body), 2000)}
		var parsed apiResponse
		if json.Unmarshal(body, &parsed) == nil && parsed.Error != nil {
			apiErr.Message = parsed.Error.Message
		}
		if apiErr.Message == "" {
			apiErr.Message = httpResp.Status
		}
		retry := httpResp.StatusCode == 408 || httpResp.StatusCode == 409 ||
			httpResp.StatusCode == 429 || httpResp.StatusCode >= 500
		if retry {
			if ra := httpResp.Header.Get("Retry-After"); ra != "" {
				if secs, err := strconv.Atoi(ra); err == nil && secs > 0 && secs <= 30 {
					select {
					case <-ctx.Done():
						return nil, false, ctx.Err()
					case <-time.After(time.Duration(secs) * time.Second):
					}
				}
			}
		}
		return nil, retry, apiErr
	}
	var parsed apiResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, false, fmt.Errorf("decode llm response: %w", err)
	}
	if parsed.Error != nil {
		return nil, false, &APIError{StatusCode: httpResp.StatusCode, Message: parsed.Error.Message, Body: truncate(string(body), 2000)}
	}
	if len(parsed.Choices) == 0 {
		return nil, false, errors.New("llm returned no choices")
	}
	choice := parsed.Choices[0]
	resp := &Response{
		Content:          contentText(choice.Message.Content),
		ReasoningContent: choice.Message.ReasoningContent,
		ToolCalls:        choice.Message.ToolCalls,
		FinishReason:     choice.FinishReason,
		Usage:            parsed.Usage,
		Model:            parsed.Model,
	}
	c.log.Debug("llm completion", "duration_ms", time.Since(start).Milliseconds(),
		"prompt_tokens", resp.Usage.PromptTokens, "completion_tokens", resp.Usage.CompletionTokens,
		"finish_reason", resp.FinishReason, "tool_calls", len(resp.ToolCalls))
	return resp, false, nil
}

// contentText accepts both a plain string and an array of content parts,
// because a few OpenAI-compatible providers return arrays.
func contentText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []ContentPart
	if err := json.Unmarshal(raw, &parts); err == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "text" {
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	return string(raw)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// APIError describes a non-2xx provider response.
type APIError struct {
	StatusCode int
	Message    string
	Body       string
}

func (e *APIError) Error() string {
	if e.Body != "" && e.Message == "" {
		return fmt.Sprintf("llm http %d: %s", e.StatusCode, e.Body)
	}
	return fmt.Sprintf("llm http %d: %s", e.StatusCode, e.Message)
}

// UserText builds a plain user message.
func UserText(text string) Message { return Message{Role: "user", Content: text} }

// SystemText builds a system message.
func SystemText(text string) Message { return Message{Role: "system", Content: text} }

// AssistantText builds an assistant message.
func AssistantText(text string) Message { return Message{Role: "assistant", Content: text} }

// UserWithImages builds a multimodal user message. images must be data URLs or
// public HTTP URLs.
func UserWithImages(text string, images []string) Message {
	parts := []ContentPart{{Type: "text", Text: text}}
	for _, img := range images {
		parts = append(parts, ContentPart{Type: "image_url", ImageURL: &ImageURL{URL: img, Detail: "auto"}})
	}
	return Message{Role: "user", Content: parts}
}

// DataURL encodes bytes as a base64 data URL.
func DataURL(mime string, data []byte) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
}

// ToolResult builds a tool-role message answering one tool call.
func ToolResult(callID, content string) Message {
	return Message{Role: "tool", ToolCallID: callID, Content: content}
}

// AssistantToolCalls builds an assistant message carrying tool calls.
func AssistantToolCalls(content string, calls []ToolCall) Message {
	return Message{Role: "assistant", Content: content, ToolCalls: calls}
}

// NewTool builds a function tool with a JSON schema.
func NewTool(name, description string, parameters any) Tool {
	raw, _ := json.Marshal(parameters)
	return Tool{Type: "function", Function: Function{Name: name, Description: description, Parameters: raw}}
}
