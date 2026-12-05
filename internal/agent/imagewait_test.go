package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/prompt"
	"github.com/2erTwo6/mebot/internal/store"
)

// TestWaitForImageDownloadLoadsCanonicalAfterDedup covers the image+text race:
// the turn starts while the image is still downloading, dedup finishes during
// the wait, and the canonical asset was never part of loadHistory. Without the
// post-wait canonical lookup, BuildPrivate falls back to "[图片]".
func TestWaitForImageDownloadLoadsCanonicalAfterDedup(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	session, err := st.EnsureSession(ctx, model.ChatPrivate, 42, "owner")
	if err != nil {
		t.Fatal(err)
	}
	msg := &model.Message{
		SessionID: session.ID,
		Role:      "user",
		Parts:     []model.Part{{Type: model.PartImage, ImageID: "dup"}},
	}
	if _, _, err := st.InsertMessageWithImages(ctx, msg, []model.ImageAsset{{ID: "dup"}, {ID: "orig"}}); err != nil {
		t.Fatal(err)
	}
	// Dedup completed after loadHistory: the duplicate now points at a
	// canonical image that loadHistory never saw.
	if err := st.SetImageDownloaded(ctx, &model.ImageAsset{
		ID: "orig", Status: model.ImageDone, MIME: "image/jpeg",
		LocalPath: "/data/media/orig.jpg", VisionPath: "/data/media/orig_vision.jpg",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetImageDuplicate(ctx, "dup", "orig", false); err != nil {
		t.Fatal(err)
	}

	m := &Manager{store: st}
	stale := map[string]model.ImageAsset{"dup": {ID: "dup", Status: model.ImagePendingDownload}}
	got := m.waitForImageDownload(ctx, []model.Message{*msg}, stale)

	canonical, ok := got["orig"]
	if !ok {
		t.Fatalf("canonical image missing after wait: %#v", got)
	}
	if got["dup"].Status != model.ImageDuplicate {
		t.Fatalf("duplicate status = %q", got["dup"].Status)
	}
	out := prompt.BuildPrivate("sys", []model.Message{*msg}, got, false)
	text, _ := out[len(out)-1].Content.(string)
	if !strings.Contains(text, canonical.LocalPath) {
		t.Fatalf("prompt missing canonical path: %q", text)
	}
}
