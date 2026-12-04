package onebot

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	"github.com/2erTwo6/mebot/internal/config"
)

// ErrNotConnected is returned when an action is attempted before SnowLuma has
// connected or after it disconnected.
var ErrNotConnected = errors.New("onebot is not connected")

// Server is a reverse WebSocket OneBot v11 endpoint.
type Server struct {
	cfg    config.OneBotConfig
	log    *slog.Logger
	events chan *Event

	mu      sync.Mutex
	conn    *wsConn
	pending map[string]chan *ActionResponse
	closed  bool

	upgrader websocket.Upgrader
}

type wsConn struct {
	ws      *websocket.Conn
	writeMu sync.Mutex
	selfID  atomic.Int64
}

// NewServer creates a reverse WS server. Start it by registering Handler on an
// http.Server.
func NewServer(cfg config.OneBotConfig, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{
		cfg:     cfg,
		log:     log.With("component", "onebot"),
		events:  make(chan *Event, 256),
		pending: make(map[string]chan *ActionResponse),
		upgrader: websocket.Upgrader{
			HandshakeTimeout: 10 * time.Second,
			ReadBufferSize:   4096,
			WriteBufferSize:  4096,
			CheckOrigin:      func(*http.Request) bool { return true },
		},
	}
}

// Events returns the incoming event stream. The channel is never closed.
func (s *Server) Events() <-chan *Event { return s.events }

// Handler serves the reverse WebSocket endpoint.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != s.cfg.Path {
			http.NotFound(w, r)
			return
		}
		if !s.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		selfID := parseHeaderInt(r.Header.Get("X-Self-ID"))
		conn, err := s.upgrader.Upgrade(w, r, nil)
		if err != nil {
			s.log.Warn("websocket upgrade failed", "err", err)
			return
		}
		c := &wsConn{ws: conn}
		c.selfID.Store(selfID)
		conn.SetReadLimit(s.cfg.ReadLimit)
		_ = conn.SetReadDeadline(time.Now().Add(120 * time.Second))
		conn.SetPongHandler(func(string) error {
			return conn.SetReadDeadline(time.Now().Add(120 * time.Second))
		})
		conn.SetPingHandler(func(appData string) error {
			_ = conn.SetReadDeadline(time.Now().Add(120 * time.Second))
			c.writeMu.Lock()
			defer c.writeMu.Unlock()
			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			return conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(5*time.Second))
		})
		s.attach(c)
		go s.readLoop(c)
	})
}

func (s *Server) authorized(r *http.Request) bool {
	token := s.cfg.AccessToken
	if token == "" {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			return false
		}
		ip := net.ParseIP(host)
		return ip != nil && ip.IsLoopback()
	}
	auth := r.Header.Get("Authorization")
	if subtle.ConstantTimeCompare([]byte(auth), []byte("Bearer "+token)) == 1 {
		return true
	}
	if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("access_token")), []byte(token)) == 1 {
		return true
	}
	return false
}

func parseHeaderInt(s string) int64 {
	v, _ := strconv.ParseInt(s, 10, 64)
	return v
}

func (s *Server) attach(c *wsConn) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = c.ws.Close()
		return
	}
	old := s.conn
	s.conn = c
	// Any action waiting on the old connection can no longer complete.
	s.failPendingLocked("connection replaced")
	s.mu.Unlock()
	if old != nil {
		_ = old.ws.Close()
	}
	s.log.Info("onebot connected", "self_id", c.selfID.Load(), "remote", c.ws.RemoteAddr().String())
}

func (s *Server) readLoop(c *wsConn) {
	defer s.detach(c)
	for {
		_, data, err := c.ws.ReadMessage()
		if err != nil {
			if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				s.log.Debug("onebot read ended", "err", err)
			}
			return
		}
		_ = c.ws.SetReadDeadline(time.Now().Add(120 * time.Second))
		var probe struct {
			PostType string `json:"post_type"`
			Echo     string `json:"echo"`
		}
		if err := json.Unmarshal(data, &probe); err != nil {
			s.log.Warn("drop malformed onebot frame", "err", err)
			continue
		}
		if probe.Echo != "" && probe.PostType == "" {
			s.handleResponse(probe.Echo, data)
			continue
		}
		var ev Event
		if err := json.Unmarshal(data, &ev); err != nil {
			s.log.Warn("drop malformed onebot event", "err", err)
			continue
		}
		ev.Raw = append([]byte(nil), data...)
		if ev.SelfID == 0 {
			ev.SelfID = Int64(c.selfID.Load())
		}
		if ev.SelfID != 0 {
			c.selfID.Store(int64(ev.SelfID))
		}
		select {
		case s.events <- &ev:
		default:
			s.log.Warn("onebot event queue full; dropping event", "post_type", ev.PostType, "message_id", ev.MessageID)
		}
	}
}

func (s *Server) detach(c *wsConn) {
	s.mu.Lock()
	active := s.conn == c
	if active {
		s.conn = nil
		s.failPendingLocked("connection closed")
	}
	s.mu.Unlock()
	s.log.Info("onebot disconnected", "self_id", c.selfID.Load(), "active", active)
}

func (s *Server) failPendingLocked(reason string) {
	for echo, ch := range s.pending {
		delete(s.pending, echo)
		select {
		case ch <- &ActionResponse{Status: "failed", Retcode: -1, Message: reason, Echo: echo}:
		default:
		}
	}
}

func (s *Server) handleResponse(echo string, data []byte) {
	var resp ActionResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		s.log.Warn("malformed action response", "err", err)
		return
	}
	s.mu.Lock()
	ch := s.pending[echo]
	delete(s.pending, echo)
	s.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- &resp:
	default:
	}
}

// Call sends one OneBot action and waits for its echoed response.
func (s *Server) Call(ctx context.Context, action string, params any) (json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	echo := uuid.NewString()
	ch := make(chan *ActionResponse, 1)

	s.mu.Lock()
	if s.closed || s.conn == nil {
		s.mu.Unlock()
		return nil, ErrNotConnected
	}
	s.pending[echo] = ch
	c := s.conn
	s.mu.Unlock()

	payload := map[string]any{"action": action, "params": params, "echo": echo}
	body, err := json.Marshal(payload)
	if err != nil {
		s.mu.Lock()
		delete(s.pending, echo)
		s.mu.Unlock()
		return nil, err
	}
	if err := s.write(c, body); err != nil {
		s.mu.Lock()
		delete(s.pending, echo)
		s.mu.Unlock()
		return nil, fmt.Errorf("write onebot action: %w", err)
	}

	select {
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.pending, echo)
		s.mu.Unlock()
		return nil, ctx.Err()
	case resp := <-ch:
		if resp == nil {
			return nil, ErrNotConnected
		}
		if resp.Retcode != 0 || resp.Status == "failed" {
			msg := resp.Message
			if msg == "" {
				msg = resp.Wording
			}
			if msg == "" {
				msg = "unknown action error"
			}
			return nil, fmt.Errorf("onebot %s failed (retcode=%d): %s", action, resp.Retcode, msg)
		}
		return resp.Data, nil
	}
}

func (s *Server) write(c *wsConn, body []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return c.ws.WriteMessage(websocket.TextMessage, body)
}

// SendGroup sends a group message and returns its OneBot message id.
func (s *Server) SendGroup(ctx context.Context, groupID int64, message []Segment) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	data, err := s.Call(ctx, "send_group_msg", map[string]any{
		"group_id":    groupID,
		"message":     message,
		"auto_escape": false,
	})
	if err != nil {
		return 0, err
	}
	return parseMessageID(data)
}

// SendPrivate sends a private message and returns its OneBot message id.
func (s *Server) SendPrivate(ctx context.Context, userID int64, message []Segment) (int64, error) {
	ctx, cancel := withDefaultTimeout(ctx, 30*time.Second)
	defer cancel()
	data, err := s.Call(ctx, "send_private_msg", map[string]any{
		"user_id":     userID,
		"message":     message,
		"auto_escape": false,
	})
	if err != nil {
		return 0, err
	}
	return parseMessageID(data)
}

// UploadPrivateFile uploads a file to the protocol side and sends it to a
// friend. path is a path visible to the protocol implementation (for example
// the container path of a mounted outbox), name is the displayed file name.
func (s *Server) UploadPrivateFile(ctx context.Context, userID int64, path, name string) error {
	ctx, cancel := withDefaultTimeout(ctx, 120*time.Second)
	defer cancel()
	_, err := s.Call(ctx, "upload_private_file", map[string]any{
		"user_id":     userID,
		"file":        "file://" + path,
		"name":        name,
		"upload_file": true,
	})
	return err
}

// withDefaultTimeout applies d only when the caller supplied no deadline, so a
// caller that knows how long its upload can take (large media or files) wins
// over the fixed defaults.
func withDefaultTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

// GetMessage fetches a message, used to refresh expired image URLs.
func (s *Server) GetMessage(ctx context.Context, messageID int64) (json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return s.Call(ctx, "get_msg", map[string]any{"message_id": messageID})
}

// GetGroupMemberInfo resolves a group member's display name and role. Recall
// notices only carry the operator's QQ, so this fills in who actually operated
// the recall. SnowLuma serves the cached record by default.
func (s *Server) GetGroupMemberInfo(ctx context.Context, groupID, userID int64) (*GroupMemberInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	data, err := s.Call(ctx, "get_group_member_info", map[string]any{
		"group_id": groupID,
		"user_id":  userID,
	})
	if err != nil {
		return nil, err
	}
	var info GroupMemberInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, fmt.Errorf("decode group member info: %w", err)
	}
	return &info, nil
}

func parseMessageID(data json.RawMessage) (int64, error) {
	var v struct {
		MessageID Int64 `json:"message_id"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return 0, fmt.Errorf("decode message_id: %w", err)
	}
	return int64(v.MessageID), nil
}

// Connected reports whether a protocol endpoint is attached.
func (s *Server) Connected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn != nil && !s.closed
}

// SelfID returns the currently attached account's QQ number, if known.
func (s *Server) SelfID() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil {
		return 0
	}
	return s.conn.selfID.Load()
}

// Close shuts down the protocol endpoint.
func (s *Server) Close() error {
	s.mu.Lock()
	s.closed = true
	c := s.conn
	s.conn = nil
	s.failPendingLocked("server closing")
	s.mu.Unlock()
	if c != nil {
		return c.ws.Close()
	}
	return nil
}
