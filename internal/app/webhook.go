package app

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/2erTwo6/mebot/internal/model"
)

const (
	webhookMaxBodyBytes = 1 << 20
	webhookUserPrefix   = "[webhook触发] "
)

// incomingWebhookRequest is the JSON contract for the incoming-only webhook.
// The camelCase/alias fields keep simple third-party integrations working
// without changing the documented snake_case contract.
type incomingWebhookRequest struct {
	SessionID      string `json:"session_id"`
	SessionIDCamel string `json:"sessionId"`
	Prompt         string `json:"prompt"`
	Message        string `json:"message"`
	Token          string `json:"token"`
	AuthToken      string `json:"auth_token"`
}

type webhookResponse struct {
	OK        bool   `json:"ok"`
	SessionID string `json:"session_id,omitempty"`
	MessageID int64  `json:"message_id,omitempty"`
	Error     string `json:"error,omitempty"`
}

// WebhookHandler serves the authenticated incoming webhook endpoint. It only
// accepts requests: no outbound callback is made by this feature.
func (a *App) WebhookHandler() http.Handler {
	return http.HandlerFunc(a.handleWebhook)
}

func (a *App) handleWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeWebhookJSON(w, http.StatusMethodNotAllowed, webhookResponse{Error: "method not allowed"})
		return
	}
	if a == nil || a.store == nil || a.cfg == nil {
		writeWebhookJSON(w, http.StatusServiceUnavailable, webhookResponse{Error: "webhook is not ready"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, webhookMaxBodyBytes)
	dec := json.NewDecoder(r.Body)
	var req incomingWebhookRequest
	if err := dec.Decode(&req); err != nil {
		status := http.StatusBadRequest
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			status = http.StatusRequestEntityTooLarge
		}
		writeWebhookJSON(w, status, webhookResponse{Error: "invalid JSON body"})
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		writeWebhookJSON(w, http.StatusBadRequest, webhookResponse{Error: "invalid JSON body"})
		return
	}

	if !a.validWebhookToken(webhookTokenFromRequest(r, &req)) {
		writeWebhookJSON(w, http.StatusUnauthorized, webhookResponse{Error: "invalid webhook token"})
		return
	}

	sessionID := strings.TrimSpace(firstNonEmpty(req.SessionID, req.SessionIDCamel))
	prompt := strings.TrimSpace(firstNonEmpty(req.Prompt, req.Message))
	if sessionID == "" {
		writeWebhookJSON(w, http.StatusBadRequest, webhookResponse{Error: "session_id is required"})
		return
	}
	if prompt == "" {
		writeWebhookJSON(w, http.StatusBadRequest, webhookResponse{Error: "prompt is required"})
		return
	}

	session, err := a.store.GetSession(r.Context(), sessionID)
	if err != nil {
		a.log.Error("load webhook session", "session", sessionID, "err", err)
		writeWebhookJSON(w, http.StatusInternalServerError, webhookResponse{Error: "failed to load session"})
		return
	}
	if session == nil {
		writeWebhookJSON(w, http.StatusNotFound, webhookResponse{Error: "session not found"})
		return
	}

	// Private sessions have a single frontdesk slot. Reserve it before
	// writing the webhook message, matching normal private ingestion: a busy
	// session must not accumulate a user turn that will never be answered.
	if session.Kind == model.ChatPrivate {
		if a.agent == nil || !a.agent.TryBeginUser(session.ID) {
			writeWebhookJSON(w, http.StatusConflict, webhookResponse{
				SessionID: session.ID,
				Error:     "session is busy",
			})
			return
		}
	}

	now := time.Now().UnixMilli()
	msg := &model.Message{
		SessionID:  session.ID,
		Role:       "user",
		SenderName: "webhook",
		Parts: []model.Part{{
			Type: model.PartText,
			Text: webhookUserPrefix + prompt,
		}},
		EventTime: now,
		CreatedAt: now,
	}
	msgID, _, err := a.store.InsertMessageWithImages(r.Context(), msg, nil)
	if err != nil {
		if session.Kind == model.ChatPrivate && a.agent != nil {
			a.agent.ReleaseUser(session.ID)
		}
		a.log.Error("insert webhook message", "session", session.ID, "err", err)
		writeWebhookJSON(w, http.StatusInternalServerError, webhookResponse{Error: "failed to store webhook message"})
		return
	}

	switch session.Kind {
	case model.ChatPrivate:
		if !a.agent.SubmitUser(session, msg) {
			a.agent.ReleaseUser(session.ID)
			writeWebhookJSON(w, http.StatusServiceUnavailable, webhookResponse{
				SessionID: session.ID,
				MessageID: msgID,
				Error:     "failed to enqueue LLM response",
			})
			return
		}
	case model.ChatGroup:
		if a.reply == nil {
			writeWebhookJSON(w, http.StatusServiceUnavailable, webhookResponse{
				SessionID: session.ID,
				MessageID: msgID,
				Error:     "group reply engine is not ready",
			})
			return
		}
		selfID := int64(0)
		if a.onebot != nil {
			selfID = a.onebot.SelfID()
		}
		a.reply.Submit(model.Trigger{
			SessionID:  session.ID,
			Reason:     model.TriggerManual,
			Hint:       "这是一条由 incoming webhook 注入并触发回复的消息。",
			SenderName: "webhook",
			GroupName:  session.DisplayName,
			SelfID:     selfID,
			At:         time.Now(),
		}, session.PeerID, session.DisplayName)
	default:
		if session.Kind == model.ChatPrivate && a.agent != nil {
			a.agent.ReleaseUser(session.ID)
		}
		writeWebhookJSON(w, http.StatusUnprocessableEntity, webhookResponse{
			SessionID: session.ID,
			Error:     "unsupported session kind",
		})
		return
	}

	a.log.Info("webhook triggered LLM response", "session", session.ID,
		"kind", session.Kind, "message_id", msgID)
	writeWebhookJSON(w, http.StatusAccepted, webhookResponse{
		OK:        true,
		SessionID: session.ID,
		MessageID: msgID,
	})
}

func (a *App) validWebhookToken(got string) bool {
	expected := a.cfg.Webhook.Token
	if expected == "" || got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

func webhookTokenFromRequest(r *http.Request, req *incomingWebhookRequest) string {
	if token := strings.TrimSpace(firstNonEmpty(req.Token, req.AuthToken)); token != "" {
		return token
	}
	if token := strings.TrimSpace(r.Header.Get("X-Webhook-Token")); token != "" {
		return token
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) >= 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func writeWebhookJSON(w http.ResponseWriter, status int, body webhookResponse) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
