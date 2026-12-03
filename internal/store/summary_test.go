package store

import (
	"context"
	"testing"

	"github.com/2erTwo6/mebot/internal/model"
)

func TestGroupContextSummaryLifecycle(t *testing.T) {
	st, err := Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	s, err := st.EnsureSession(ctx, model.ChatGroup, 1, "g")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetGroupContextSummary(ctx, s.ID, "旧概要", 42); err != nil {
		t.Fatal(err)
	}
	summary, covered, err := st.GetGroupContextSummary(ctx, s.ID)
	if err != nil || summary != "旧概要" || covered != 42 {
		t.Fatalf("summary=%q covered=%d err=%v", summary, covered, err)
	}
	pm := int64(100)
	msg := &model.Message{SessionID: s.ID, Role: "user", PlatformMessageID: &pm,
		Parts: []model.Part{{Type: model.PartText, Text: "hello"}}}
	if _, _, err := st.InsertMessageWithImages(ctx, msg, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClearSessionUpTo(ctx, s.ID, 1<<30); err != nil {
		t.Fatal(err)
	}
	summary, covered, err = st.GetGroupContextSummary(ctx, s.ID)
	if err != nil || summary != "" || covered != 0 {
		t.Fatalf("summary after clear=%q covered=%d err=%v", summary, covered, err)
	}
}
