// Package websearch implements the optional Tavily-backed web search and page
// extraction tools used by backend workers and group chat. The frontdesk does
// not receive these tools.
package websearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
)

// ErrNoResults is returned when Tavily answered successfully but had nothing.
var ErrNoResults = errors.New("没有搜索结果")

// SearchOptions are the per-call overrides for Tavily search.
type SearchOptions struct {
	MaxResults  int
	SearchDepth string
	Topic       string
	Days        int
	TimeRange   string
	StartDate   string
	EndDate     string
}

// Result is one normalized search hit.
type Result struct {
	Title         string `json:"title"`
	URL           string `json:"url"`
	Snippet       string `json:"snippet"`
	PublishedDate string `json:"published_date,omitempty"`
}

// Client talks to the Tavily API.
type Client struct {
	apiKey      string
	baseURL     string
	defaultMax  int
	defaultDeep string
	http        *http.Client
	log         *slog.Logger
}

// New builds a Tavily client. The returned client still checks the key on each
// call, so a misconfigured deployment fails with a clear tool result.
func New(cfg config.WebSearchConfig, log *slog.Logger) *Client {
	if log == nil {
		log = slog.Default()
	}
	timeout := cfg.Timeout.D()
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = "https://api.tavily.com"
	}
	maxResults := cfg.MaxResults
	if maxResults <= 0 {
		maxResults = 7
	}
	if maxResults > 20 {
		maxResults = 20
	}
	depth := strings.ToLower(strings.TrimSpace(cfg.SearchDepth))
	if depth != "advanced" {
		depth = "basic"
	}
	transport := http.DefaultTransport
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = t.Clone()
	}
	return &Client{
		apiKey:      strings.TrimSpace(cfg.APIKey),
		baseURL:     base,
		defaultMax:  maxResults,
		defaultDeep: depth,
		http:        &http.Client{Timeout: timeout, Transport: transport},
		log:         log.With("component", "websearch"),
	}
}

// Search calls Tavily's /search endpoint.
func (c *Client) Search(ctx context.Context, query string, opts SearchOptions) ([]Result, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, errors.New("搜索关键词不能为空")
	}
	if c == nil || c.apiKey == "" {
		return nil, errors.New("Tavily API key 未配置")
	}
	maxResults := opts.MaxResults
	if maxResults <= 0 {
		maxResults = c.defaultMax
	}
	if maxResults < 1 {
		maxResults = 1
	}
	if maxResults > 20 {
		maxResults = 20
	}
	depth := strings.ToLower(strings.TrimSpace(opts.SearchDepth))
	if depth != "basic" && depth != "advanced" {
		depth = c.defaultDeep
	}
	topic := strings.ToLower(strings.TrimSpace(opts.Topic))
	if topic != "news" {
		topic = "general"
	}
	request := tavilySearchRequest{
		Query:       query,
		MaxResults:  maxResults,
		SearchDepth: depth,
		Topic:       topic,
	}
	if topic == "news" {
		request.Days = opts.Days
		if request.Days <= 0 {
			request.Days = 3
		}
	}
	if start := strings.TrimSpace(opts.StartDate); start != "" {
		request.StartDate = start
	}
	if end := strings.TrimSpace(opts.EndDate); end != "" {
		request.EndDate = end
	}
	if request.StartDate == "" && request.EndDate == "" {
		switch strings.ToLower(strings.TrimSpace(opts.TimeRange)) {
		case "day", "week", "month", "year":
			request.TimeRange = strings.ToLower(strings.TrimSpace(opts.TimeRange))
		}
	}

	body, err := c.post(ctx, "/search", request)
	if err != nil {
		return nil, err
	}
	var parsed tavilySearchResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("解析 Tavily 搜索响应失败: %w", err)
	}
	if len(parsed.Results) == 0 {
		return nil, ErrNoResults
	}
	out := make([]Result, 0, len(parsed.Results))
	for _, item := range parsed.Results {
		out = append(out, Result{
			Title:         strings.TrimSpace(item.Title),
			URL:           strings.TrimSpace(item.URL),
			Snippet:       strings.TrimSpace(item.Content),
			PublishedDate: strings.TrimSpace(item.PublishedDate),
		})
	}
	c.log.Debug("tavily search", "query", query, "results", len(out), "depth", depth, "topic", topic)
	return out, nil
}

// Extract calls Tavily's /extract endpoint and returns the first page's raw
// content. The caller decides how much of it to show the model.
func (c *Client) Extract(ctx context.Context, pageURL, depth string) (string, error) {
	pageURL = strings.TrimSpace(pageURL)
	if pageURL == "" {
		return "", errors.New("url 不能为空")
	}
	if c == nil || c.apiKey == "" {
		return "", errors.New("Tavily API key 未配置")
	}
	depth = strings.ToLower(strings.TrimSpace(depth))
	if depth != "basic" && depth != "advanced" {
		depth = "basic"
	}
	body, err := c.post(ctx, "/extract", tavilyExtractRequest{
		URLs:         []string{pageURL},
		ExtractDepth: depth,
	})
	if err != nil {
		return "", err
	}
	var parsed tavilyExtractResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("解析 Tavily 提取响应失败: %w", err)
	}
	if len(parsed.Results) == 0 {
		if len(parsed.FailedResults) > 0 && strings.TrimSpace(parsed.FailedResults[0].Error) != "" {
			return "", fmt.Errorf("提取网页失败: %s", strings.TrimSpace(parsed.FailedResults[0].Error))
		}
		return "", ErrNoResults
	}
	return parsed.Results[0].RawContent, nil
}

func (c *Client) post(ctx context.Context, path string, payload any) ([]byte, error) {
	if c == nil || c.apiKey == "" {
		return nil, errors.New("Tavily API key 未配置")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 Tavily 失败: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("读取 Tavily 响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		detail := strings.TrimSpace(string(body))
		if len(detail) > 4096 {
			detail = detail[:4096] + "..."
		}
		if detail == "" {
			detail = http.StatusText(resp.StatusCode)
		}
		return nil, fmt.Errorf("Tavily 请求失败（HTTP %d）：%s", resp.StatusCode, detail)
	}
	return body, nil
}

type tavilySearchRequest struct {
	Query       string `json:"query"`
	MaxResults  int    `json:"max_results"`
	SearchDepth string `json:"search_depth"`
	Topic       string `json:"topic,omitempty"`
	Days        int    `json:"days,omitempty"`
	TimeRange   string `json:"time_range,omitempty"`
	StartDate   string `json:"start_date,omitempty"`
	EndDate     string `json:"end_date,omitempty"`
}

type tavilySearchResponse struct {
	Results []struct {
		Title         string `json:"title"`
		URL           string `json:"url"`
		Content       string `json:"content"`
		PublishedDate string `json:"published_date"`
	} `json:"results"`
}

type tavilyExtractRequest struct {
	URLs         []string `json:"urls"`
	ExtractDepth string   `json:"extract_depth"`
}

type tavilyExtractResponse struct {
	Results []struct {
		URL        string `json:"url"`
		RawContent string `json:"raw_content"`
	} `json:"results"`
	FailedResults []struct {
		URL   string `json:"url"`
		Error string `json:"error"`
	} `json:"failed_results"`
}
