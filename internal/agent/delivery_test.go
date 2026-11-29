package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/store"
)

func TestChooseDelivery(t *testing.T) {
	cases := []struct {
		name  string
		path  string
		size  int64
		force bool
		want  deliveryChannel
	}{
		{"png", "a.png", 1024, false, channelImage},
		{"uppercase-jpg", "a.JPG", 1024, false, channelImage},
		{"gif", "a.gif", 1024, false, channelImage},
		{"webp", "a.webp", 1024, false, channelImage},
		{"mp4", "a.mp4", 1024, false, channelVideo},
		{"mp4-at-cap", "a.mp4", maxVideoMessageBytes, false, channelVideo},
		{"mp4-over-cap", "a.mp4", maxVideoMessageBytes + 1, false, channelFile},
		{"mov-over-cap", "a.mov", 200 << 20, false, channelFile},
		{"image-forced-file", "a.png", 1024, true, channelFile},
		{"video-forced-file", "a.mp4", 1024, true, channelFile},
		{"archive", "a.zip", 1024, false, channelFile},
		{"no-extension", "a", 1024, false, channelFile},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := chooseDelivery(tc.path, tc.size, tc.force); got != tc.want {
				t.Fatalf("chooseDelivery(%q, %d, %v) = %v, want %v", tc.path, tc.size, tc.force, got, tc.want)
			}
		})
	}
}

func TestDeliveryTimeout(t *testing.T) {
	if got := deliveryTimeout(1); got != deliveryBaseTimeout {
		t.Fatalf("small file timeout = %v, want %v", got, deliveryBaseTimeout)
	}
	if got := deliveryTimeout(4 << 30); got < 30*time.Minute || got > deliveryMaxTimeout {
		t.Fatalf("4 GiB timeout = %v, want between 30m and %v", got, deliveryMaxTimeout)
	}
	if got := deliveryTimeout(16 << 30); got != deliveryMaxTimeout {
		t.Fatalf("huge file timeout = %v, want cap %v", got, deliveryMaxTimeout)
	}
	small, big := deliveryTimeout(10<<20), deliveryTimeout(500<<20)
	if big <= small {
		t.Fatalf("timeout must grow with file size: 10MiB=%v 500MiB=%v", small, big)
	}
}

func newFileSender(t *testing.T) (*Manager, *fakeSender, *model.Session) {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{BotName: "Mebot", Agent: config.AgentConfig{
		Outbox:       filepath.Join(dir, "outbox"),
		OutboxMount:  "/outbox",
		MaxFileBytes: config.DefaultMaxFileBytes,
	}}
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	session, err := st.EnsureSession(context.Background(), model.ChatPrivate, 42, "owner")
	if err != nil {
		t.Fatal(err)
	}
	fs := &fakeSender{ch: make(chan sentMsg, 8)}
	return &Manager{store: st, cfg: cfg, api: fs}, fs, session
}

func writeSizedFile(t *testing.T, dir, name string, size int64) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if size > 1 {
		if err := os.Truncate(path, size); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestSendFileRoutesByType(t *testing.T) {
	m, fs, session := newFileSender(t)
	dir := t.TempDir()

	cases := []struct {
		name       string
		file       string
		channel    string
		wantMedia  string // "image", "video" or "" for the file channel
		wantResult string
	}{
		{"image", writeSizedFile(t, dir, "a.png", 4), "", "image", "已按图片消息发送"},
		{"video", writeSizedFile(t, dir, "b.mp4", 4), "", "video", "已按视频消息发送"},
		{"video-over-cap", writeSizedFile(t, dir, "c.mp4", maxVideoMessageBytes+1), "", "", "视频超过 100MB，已按文件发送"},
		{"image-forced-file", writeSizedFile(t, dir, "d.jpg", 4), "file", "", "已发送文件"},
		{"video-forced-file", writeSizedFile(t, dir, "f.mp4", 4), "file", "", "已发送文件"},
		{"archive", writeSizedFile(t, dir, "e.zip", 4), "", "", "已发送文件"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs.mu.Lock()
			fs.media = nil
			fs.files = nil
			fs.mu.Unlock()

			got, err := m.sendFile(context.Background(), session, tc.file, "", tc.channel, "")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(got, tc.wantResult) {
				t.Fatalf("result %q does not contain %q", got, tc.wantResult)
			}
			fs.mu.Lock()
			media := append([]string(nil), mediaTypes(fs.media)...)
			files := append([]string(nil), fs.files...)
			segFile := ""
			if len(fs.media) > 0 {
				if v, ok := fs.media[0].Data["file"].(string); ok {
					segFile = v
				}
			}
			fs.mu.Unlock()

			if tc.wantMedia == "" {
				if len(media) != 0 || len(files) != 1 {
					t.Fatalf("file channel expected: media=%v files=%v", media, files)
				}
				return
			}
			if len(media) != 1 || media[0] != tc.wantMedia || len(files) != 0 {
				t.Fatalf("media channel expected %q: media=%v files=%v", tc.wantMedia, media, files)
			}
			if !strings.HasPrefix(segFile, "file:///outbox/") {
				t.Fatalf("media segment file = %q", segFile)
			}
		})
	}
}

func TestSendFileFallsBackToFileChannel(t *testing.T) {
	m, fs, session := newFileSender(t)
	fs.mediaErr = errors.New("image upload rejected")

	got, err := m.sendFile(context.Background(), session, writeSizedFile(t, t.TempDir(), "a.png", 4), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "已回退为文件发送") || !strings.Contains(got, "image upload rejected") {
		t.Fatalf("fallback result = %q", got)
	}
	fs.mu.Lock()
	files := append([]string(nil), fs.files...)
	fs.mu.Unlock()
	if len(files) != 1 {
		t.Fatalf("expected one file upload, got %v", files)
	}
}

func TestSendFileRejectsUnknownChannel(t *testing.T) {
	m, _, session := newFileSender(t)
	_, err := m.sendFile(context.Background(), session, writeSizedFile(t, t.TempDir(), "a.png", 4), "", "video", "")
	if err == nil || !strings.Contains(err.Error(), "auto") {
		t.Fatalf("err = %v", err)
	}
}

func TestSendFileRejectsOversizedFile(t *testing.T) {
	m, _, session := newFileSender(t)
	m.cfg.Agent.MaxFileBytes = 8
	_, err := m.sendFile(context.Background(), session, writeSizedFile(t, t.TempDir(), "big.bin", 16), "", "", "")
	if err == nil || !strings.Contains(err.Error(), "文件过大") {
		t.Fatalf("err = %v", err)
	}
}

func mediaTypes(segments []onebot.Segment) []string {
	types := make([]string, 0, len(segments))
	for _, s := range segments {
		types = append(types, s.Type)
	}
	return types
}

func lastAssistantText(t *testing.T, st *store.Store, sessionID string) (string, bool) {
	t.Helper()
	maxID, err := st.MaxMessageID(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := st.ListMessagesUpTo(context.Background(), sessionID, maxID, 50)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" {
			return msgs[i].PlainText(), true
		}
	}
	return "", false
}

func TestSendFileCaptionRidesWithImage(t *testing.T) {
	m, fs, session := newFileSender(t)
	got, err := m.sendFile(context.Background(), session,
		writeSizedFile(t, t.TempDir(), "a.png", 4), "", "", "看这张图")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "文字随消息发出") {
		t.Fatalf("result = %q", got)
	}
	fs.mu.Lock()
	var sent []onebot.Segment
	if n := len(fs.sent); n > 0 {
		sent = fs.sent[n-1]
	}
	fs.mu.Unlock()
	if len(sent) != 2 || sent[0].Type != "text" || sent[1].Type != "image" {
		t.Fatalf("segments = %#v", sent)
	}
	if v, _ := sent[0].Data["text"].(string); v != "看这张图" {
		t.Fatalf("caption segment = %#v", sent[0])
	}
	text, ok := lastAssistantText(t, m.store, session.ID)
	if !ok || text != "看这张图" {
		t.Fatalf("persisted caption = %q ok=%v", text, ok)
	}
}

func TestSendFileCaptionDroppedOnFileChannel(t *testing.T) {
	m, fs, session := newFileSender(t)
	got, err := m.sendFile(context.Background(), session,
		writeSizedFile(t, t.TempDir(), "a.zip", 4), "", "", "看这个")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "文字未发出") {
		t.Fatalf("result = %q", got)
	}
	fs.mu.Lock()
	files := append([]string(nil), fs.files...)
	sent := len(fs.sent)
	fs.mu.Unlock()
	if len(files) != 1 || sent != 0 {
		t.Fatalf("files=%v sent=%d", files, sent)
	}
	if text, ok := lastAssistantText(t, m.store, session.ID); ok {
		t.Fatalf("caption must not be persisted when not sent: %q", text)
	}
}

func TestSendFileCaptionDroppedOnFallback(t *testing.T) {
	m, fs, session := newFileSender(t)
	fs.mediaErr = errors.New("image upload rejected")
	got, err := m.sendFile(context.Background(), session,
		writeSizedFile(t, t.TempDir(), "a.png", 4), "", "", "看这张图")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "附带的文字没有发出") {
		t.Fatalf("result = %q", got)
	}
	if text, ok := lastAssistantText(t, m.store, session.ID); ok {
		t.Fatalf("caption must not be persisted on fallback: %q", text)
	}
}
