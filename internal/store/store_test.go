package store

import (
	"context"
	"testing"

	"github.com/2erTwo6/mebot/internal/model"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	st, err := Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestGroupConversationIsSingleton(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	s, err := st.EnsureSession(ctx, model.ChatGroup, 10001, "测试群")
	if err != nil {
		t.Fatal(err)
	}
	c1, err := st.EnsureGroupConversation(ctx, s.ID, "测试群")
	if err != nil {
		t.Fatal(err)
	}
	c2, err := st.EnsureGroupConversation(ctx, s.ID, "测试群")
	if err != nil {
		t.Fatal(err)
	}
	if c1.ID != c2.ID {
		t.Fatalf("expected same conversation, got %s and %s", c1.ID, c2.ID)
	}
	// The partial unique index must reject a second group conversation even if
	// application code tries to insert one directly.
	_, err = st.db.Exec(`INSERT INTO conversations(id, session_id, kind, title, created_at, updated_at)
		VALUES('second', ?, 'group', 'x', 1, 1)`, s.ID)
	if err == nil {
		t.Fatal("expected unique group conversation violation")
	}
}

func TestPrivateConversations(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	s, err := st.EnsureSession(ctx, model.ChatPrivate, 42, "owner")
	if err != nil {
		t.Fatal(err)
	}
	c1, err := st.CreatePrivateConversation(ctx, s.ID, "one")
	if err != nil {
		t.Fatal(err)
	}
	c2, err := st.CreatePrivateConversation(ctx, s.ID, "two")
	if err != nil {
		t.Fatal(err)
	}
	active, err := st.GetActiveConversation(ctx, s.ID)
	if err != nil || active == nil || active.ID != c2.ID {
		t.Fatalf("active = %#v, err=%v", active, err)
	}
	list, err := st.ListConversations(ctx, s.ID)
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %d, err=%v", len(list), err)
	}
	if err := st.SetActiveConversation(ctx, s.ID, c1.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteConversation(ctx, s.ID, c1.ID); err != nil {
		t.Fatal(err)
	}
	active, err = st.GetActiveConversation(ctx, s.ID)
	if err != nil || active == nil || active.ID != c2.ID {
		t.Fatalf("after delete active = %#v, err=%v", active, err)
	}
}

func TestMessageInsertSnapshotClear(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	s, _ := st.EnsureSession(ctx, model.ChatGroup, 7, "g")
	c, _ := st.EnsureGroupConversation(ctx, s.ID, "g")

	m1 := &model.Message{SessionID: s.ID, ConversationID: c.ID, Role: "user", SenderName: "a",
		Parts: []model.Part{{Type: model.PartText, Text: "hello"}}}
	id1, inserted, err := st.InsertMessageWithImages(ctx, m1, nil)
	if err != nil || !inserted {
		t.Fatalf("insert1 id=%d inserted=%v err=%v", id1, inserted, err)
	}
	pm := int64(12345)
	m2 := &model.Message{SessionID: s.ID, ConversationID: c.ID, Role: "user", SenderName: "b",
		PlatformMessageID: &pm, Parts: []model.Part{{Type: model.PartText, Text: "world"}}}
	if _, inserted, err := st.InsertMessageWithImages(ctx, m2, nil); err != nil || !inserted {
		t.Fatalf("insert2 inserted=%v err=%v", inserted, err)
	}
	// Duplicate platform id must be idempotent.
	if _, inserted, err := st.InsertMessageWithImages(ctx, m2, nil); err != nil || inserted {
		t.Fatalf("duplicate inserted=%v err=%v", inserted, err)
	}
	max, err := st.MaxMessageID(ctx, c.ID)
	if err != nil || max < id1 {
		t.Fatalf("max=%d err=%v", max, err)
	}
	msgs, err := st.ListMessagesUpTo(ctx, c.ID, max, 10)
	if err != nil || len(msgs) != 2 {
		t.Fatalf("messages=%d err=%v", len(msgs), err)
	}
	if msgs[0].ID >= msgs[1].ID {
		t.Fatal("messages not ascending")
	}
	n, err := st.ClearConversationUpTo(ctx, c.ID, msgs[0].ID)
	if err != nil || n != 1 {
		t.Fatalf("clear up to n=%d err=%v", n, err)
	}
	remaining, _ := st.ListMessagesUpTo(ctx, c.ID, max, 10)
	if len(remaining) != 1 || remaining[0].ID != msgs[1].ID {
		t.Fatalf("remaining = %#v", remaining)
	}
	n, err = st.ClearConversation(ctx, c.ID)
	if err != nil || n != 1 {
		t.Fatalf("clear n=%d err=%v", n, err)
	}
	msgs, _ = st.ListMessagesUpTo(ctx, c.ID, max, 10)
	if len(msgs) != 0 {
		t.Fatalf("messages after clear=%d", len(msgs))
	}
}

func TestImageAssetsAndLinks(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	s, _ := st.EnsureSession(ctx, model.ChatGroup, 8, "g")
	c, _ := st.EnsureGroupConversation(ctx, s.ID, "g")
	asset := model.ImageAsset{ID: "img-1", SourceURL: "https://example.com/a.jpg"}
	msg := &model.Message{SessionID: s.ID, ConversationID: c.ID, Role: "user",
		Parts: []model.Part{{Type: model.PartImage, ImageID: "img-1"}}}
	id, inserted, err := st.InsertMessageWithImages(ctx, msg, []model.ImageAsset{asset})
	if err != nil || !inserted {
		t.Fatal(err)
	}
	img, err := st.GetImage(ctx, "img-1")
	if err != nil || img == nil || img.SourceMessageID != id {
		t.Fatalf("image=%#v err=%v", img, err)
	}
	a := &model.ImageAsset{ID: "img-1", Sha256: "abc", PHash: 1, DHash: 2, HasHashes: true,
		Status: model.ImagePendingCaption, LocalPath: "/tmp/a", MIME: "image/jpeg"}
	if err := st.SetImageDownloaded(ctx, a); err != nil {
		t.Fatal(err)
	}
	cands, err := st.ListHashCandidates(ctx, 0, 10)
	if err != nil || len(cands) != 1 || !cands[0].HasHashes {
		t.Fatalf("candidates=%#v err=%v", cands, err)
	}
	if err := st.SetImageCaption(ctx, "img-1", "一只猫", "vlm"); err != nil {
		t.Fatal(err)
	}
	img, _ = st.GetImage(ctx, "img-1")
	if img.Status != model.ImageDone || img.Caption != "一只猫" {
		t.Fatalf("img=%#v", img)
	}
}
