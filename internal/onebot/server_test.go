package onebot

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/2erTwo6/mebot/internal/config"
)

func testServer() *Server {
	return NewServer(config.OneBotConfig{
		Listen:      "127.0.0.1:0",
		Path:        "/onebot/v11/ws",
		AccessToken: "secret",
		ReadLimit:   1 << 20,
	}, nil)
}

func dial(t *testing.T, ts *httptest.Server, token string) *websocket.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/onebot/v11/ws"
	h := map[string][]string{"X-Self-ID": {"999"}}
	if token != "" {
		h["Authorization"] = []string{"Bearer " + token}
	}
	c, _, err := websocket.DefaultDialer.Dial(url, h)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return c
}

func TestServerReceivesEventAndAuth(t *testing.T) {
	s := testServer()
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	defer s.Close()

	if _, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/onebot/v11/ws", nil); err == nil {
		t.Fatal("expected auth failure")
	}
	c := dial(t, ts, "secret")
	defer c.Close()
	deadline := time.Now().Add(2 * time.Second)
	for !s.Connected() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !s.Connected() {
		t.Fatal("server not connected")
	}
	if err := c.WriteMessage(websocket.TextMessage, []byte(`{"time":1700000000,"self_id":999,"post_type":"message","message_type":"group","group_id":1,"user_id":2,"message_id":3,"sender":{"user_id":2,"nickname":"n"},"message":[{"type":"text","data":{"text":"hi"}}]}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-s.Events():
		if ev.GroupID != 1 || ev.MessageID != 3 {
			t.Fatalf("event = %#v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("event not delivered")
	}
}

func TestActionEcho(t *testing.T) {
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
		id, err := s.SendGroup(context.Background(), 123, []Segment{Text("hello")})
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
	if req.Action != "send_group_msg" || req.Echo == "" {
		t.Fatalf("action = %#v", req)
	}
	resp, _ := json.Marshal(map[string]any{
		"status": "ok", "retcode": 0, "data": map[string]any{"message_id": -77}, "echo": req.Echo,
	})
	if err := c.WriteMessage(websocket.TextMessage, resp); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-ch:
		if r.err != nil || r.id != -77 {
			t.Fatalf("result id=%d err=%v", r.id, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("action did not return")
	}
}

func TestGetGroupMemberInfo(t *testing.T) {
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
		info *GroupMemberInfo
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		info, err := s.GetGroupMemberInfo(context.Background(), 123, 77)
		ch <- result{info, err}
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
	if req.Action != "get_group_member_info" || req.Params["group_id"] != float64(123) ||
		req.Params["user_id"] != float64(77) {
		t.Fatalf("action = %#v", req)
	}
	resp, _ := json.Marshal(map[string]any{
		"status": "ok", "retcode": 0, "echo": req.Echo,
		"data": map[string]any{"user_id": 77, "nickname": "管理员甲", "card": "甲", "role": "admin"},
	})
	if err := c.WriteMessage(websocket.TextMessage, resp); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-ch:
		if r.err != nil || r.info == nil || r.info.Card != "甲" || r.info.Role != "admin" {
			t.Fatalf("result = %#v, err=%v", r.info, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("action did not return")
	}
}
