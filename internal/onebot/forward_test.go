package onebot

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestShouldForwardTextUsesCharacterCount(t *testing.T) {
	if ShouldForwardText(strings.Repeat("字", ForwardTextThreshold)) {
		t.Fatal("exactly 1500 characters must stay a normal message")
	}
	if !ShouldForwardText(strings.Repeat("字", ForwardTextThreshold+1)) {
		t.Fatal("1501 characters must use merged forward")
	}
}

func TestSendGroupForwardUsesForwardAction(t *testing.T) {
	s := testServer()
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	defer s.Close()
	c := dial(t, ts, "secret")
	defer c.Close()
	deadline := time.Now().Add(2 * time.Second)
	for !s.Connected() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	type result struct {
		id  int64
		err error
	}
	ch := make(chan result, 1)
	go func() {
		id, err := s.SendGroupForward(context.Background(), 123, "Mebot", []Segment{Text("long text")})
		ch <- result{id, err}
	}()
	_, data, err := c.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	var req struct {
		Action string         `json:"action"`
		Params map[string]any `json:"params"`
		Echo   string         `json:"echo"`
	}
	if err := json.Unmarshal(data, &req); err != nil {
		t.Fatal(err)
	}
	if req.Action != "send_group_forward_msg" {
		t.Fatalf("action = %q", req.Action)
	}
	if got := req.Params["group_id"]; got != float64(123) {
		t.Fatalf("group_id = %#v", got)
	}
	messages, ok := req.Params["messages"].([]any)
	if !ok || len(messages) != 1 {
		t.Fatalf("messages = %#v", req.Params["messages"])
	}
	node, _ := messages[0].(map[string]any)
	nodeData, _ := node["data"].(map[string]any)
	if node["type"] != "node" || nodeData["user_id"] != "999" || nodeData["nickname"] != "Mebot" {
		t.Fatalf("node = %#v", node)
	}
	content, _ := nodeData["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("node content = %#v", nodeData["content"])
	}
	textSeg, _ := content[0].(map[string]any)
	textData, _ := textSeg["data"].(map[string]any)
	if textSeg["type"] != "text" || textData["text"] != "long text" {
		t.Fatalf("text segment = %#v", textSeg)
	}

	resp, _ := json.Marshal(map[string]any{
		"status": "ok", "retcode": 0, "data": map[string]any{"message_id": -88}, "echo": req.Echo,
	})
	if err := c.WriteMessage(websocket.TextMessage, resp); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-ch:
		if r.err != nil || r.id != -88 {
			t.Fatalf("result id=%d err=%v", r.id, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("action did not return")
	}
}

func TestGetForwardMessagesDecodesSnowLumaNodes(t *testing.T) {
	s := testServer()
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	defer s.Close()
	c := dial(t, ts, "secret")
	defer c.Close()
	deadline := time.Now().Add(2 * time.Second)
	for !s.Connected() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	type result struct {
		nodes []ForwardMessage
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		nodes, err := s.GetForwardMessages(context.Background(), "forward-res-id")
		ch <- result{nodes, err}
	}()
	_, data, err := c.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	var req struct {
		Action string         `json:"action"`
		Params map[string]any `json:"params"`
		Echo   string         `json:"echo"`
	}
	if err := json.Unmarshal(data, &req); err != nil {
		t.Fatal(err)
	}
	if req.Action != "get_forward_msg" || req.Params["id"] != "forward-res-id" {
		t.Fatalf("request = %#v", req)
	}
	resp, _ := json.Marshal(map[string]any{
		"status":  "ok",
		"retcode": 0,
		"data": map[string]any{
			"messages": []any{
				map[string]any{
					"user_id": 20002,
					"sender":  map[string]any{"user_id": 20002, "nickname": "小明"},
					"message": []any{
						map[string]any{"type": "text", "data": map[string]any{"text": "转发里的第一句话"}},
					},
				},
			},
		},
		"echo": req.Echo,
	})
	if err := c.WriteMessage(websocket.TextMessage, resp); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatal(r.err)
		}
		if len(r.nodes) != 1 || r.nodes[0].Sender.Nickname != "小明" || len(r.nodes[0].Message) != 1 {
			t.Fatalf("nodes = %#v", r.nodes)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("action did not return")
	}
}
