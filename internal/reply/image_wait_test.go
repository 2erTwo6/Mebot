package reply

import (
	"context"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/store"
)

func TestGroupWaitsForTriggerImageCaption(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, err := st.EnsureSession(ctx, model.ChatGroup, 1, "g")
	if err != nil {
		t.Fatal(err)
	}
	pm := int64(100)
	msg := &model.Message{
		SessionID:         s.ID,
		Role:              "user",
		SenderName:        "a",
		PlatformMessageID: &pm,
		Parts: []model.Part{
			{Type: model.PartText, Text: "看图"},
			{Type: model.PartImage, ImageID: "img1"},
		},
	}
	if _, _, err := st.InsertMessageWithImages(ctx, msg, []model.ImageAsset{{ID: "img1", SourceURL: "https://example.com/a.jpg"}}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Image: config.ImageConfig{Caption: config.CaptionConfig{Enabled: true}},
		LLM: config.LLMConfig{
			VLM: config.Endpoint{BaseURL: "http://vlm", Model: "vlm"},
		},
	}
	engine := New(st, cfg, nil, nil, nil)
	engine.Start(ctx)
	defer engine.Close()
	w := &groupWorker{engine: engine, sessionID: s.ID, groupID: 1}

	finished := make(chan struct{})
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = st.SetImageCaption(context.Background(), "img1", "一只橘猫", "vlm")
		close(finished)
	}()
	w.waitForTriggerImages(ctx, &model.Trigger{TriggerMessageID: pm})
	select {
	case <-finished:
	default:
		t.Fatal("group reply returned before image caption completed")
	}
}
