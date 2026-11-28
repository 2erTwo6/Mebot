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

func TestSessionIsSingleton(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	s1, err := st.EnsureSession(ctx, model.ChatGroup, 10001, "测试群")
	if err != nil {
		t.Fatal(err)
	}
	s2, err := st.EnsureSession(ctx, model.ChatGroup, 10001, "改名后的群")
	if err != nil {
		t.Fatal(err)
	}
	if s1.ID != s2.ID {
		t.Fatalf("expected same session, got %s and %s", s1.ID, s2.ID)
	}
	if s2.DisplayName != "改名后的群" {
		t.Fatalf("display name = %q", s2.DisplayName)
	}
}

func TestMessageInsertSnapshotClear(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	s, _ := st.EnsureSession(ctx, model.ChatGroup, 7, "g")

	m1 := &model.Message{SessionID: s.ID, Role: "user", SenderName: "a",
		Parts: []model.Part{{Type: model.PartText, Text: "hello"}}}
	id1, inserted, err := st.InsertMessageWithImages(ctx, m1, nil)
	if err != nil || !inserted {
		t.Fatalf("insert1 id=%d inserted=%v err=%v", id1, inserted, err)
	}
	pm := int64(12345)
	m2 := &model.Message{SessionID: s.ID, Role: "user", SenderName: "b",
		PlatformMessageID: &pm, Parts: []model.Part{{Type: model.PartText, Text: "world"}}}
	if _, inserted, err := st.InsertMessageWithImages(ctx, m2, nil); err != nil || !inserted {
		t.Fatalf("insert2 inserted=%v err=%v", inserted, err)
	}
	// Duplicate platform id must be idempotent.
	if _, inserted, err := st.InsertMessageWithImages(ctx, m2, nil); err != nil || inserted {
		t.Fatalf("duplicate inserted=%v err=%v", inserted, err)
	}
	max, err := st.MaxMessageID(ctx, s.ID)
	if err != nil || max < id1 {
		t.Fatalf("max=%d err=%v", max, err)
	}
	msgs, err := st.ListMessagesUpTo(ctx, s.ID, max, 10)
	if err != nil || len(msgs) != 2 {
		t.Fatalf("messages=%d err=%v", len(msgs), err)
	}
	if msgs[0].ID >= msgs[1].ID {
		t.Fatal("messages not ascending")
	}
	n, err := st.ClearSessionUpTo(ctx, s.ID, msgs[0].ID)
	if err != nil || n != 1 {
		t.Fatalf("clear up to n=%d err=%v", n, err)
	}
	remaining, _ := st.ListMessagesUpTo(ctx, s.ID, max, 10)
	if len(remaining) != 1 || remaining[0].ID != msgs[1].ID {
		t.Fatalf("remaining = %#v", remaining)
	}
	n, err = st.ClearSession(ctx, s.ID)
	if err != nil || n != 1 {
		t.Fatalf("clear n=%d err=%v", n, err)
	}
	msgs, _ = st.ListMessagesUpTo(ctx, s.ID, max, 10)
	if len(msgs) != 0 {
		t.Fatalf("messages after clear=%d", len(msgs))
	}
}

func TestTaskOrderingAndCounts(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	s, _ := st.EnsureSession(ctx, model.ChatPrivate, 42, "owner")
	t1 := &model.Task{ID: "task-1", SessionID: s.ID, Title: "old finished", Status: model.TaskFinished, CreatedAt: 100}
	t2 := &model.Task{ID: "task-2", SessionID: s.ID, Title: "running", Status: model.TaskRunning, CreatedAt: 200}
	t3 := &model.Task{ID: "task-3", SessionID: s.ID, Title: "new finished", Status: model.TaskFinished, CreatedAt: 300}
	for _, task := range []*model.Task{t1, t2, t3} {
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	list, err := st.ListTasks(ctx, s.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 || list[0].ID != "task-2" {
		t.Fatalf("running task should sort first: %#v", list)
	}
	if list[1].ID != "task-3" || list[2].ID != "task-1" {
		t.Fatalf("finished tasks should be newest first: %#v", list)
	}
	n, err := st.CountRunningTasks(ctx)
	if err != nil || n != 1 {
		t.Fatalf("running count = %d, err=%v", n, err)
	}
}

func TestImageAssetsAndLinks(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	s, _ := st.EnsureSession(ctx, model.ChatGroup, 8, "g")
	asset := model.ImageAsset{ID: "img-1", SourceURL: "https://example.com/a.jpg"}
	msg := &model.Message{SessionID: s.ID, Role: "user",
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

func TestMessageReasoningRoundTrip(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	s, _ := st.EnsureSession(ctx, model.ChatPrivate, 42, "owner")
	msg := &model.Message{
		SessionID: s.ID, Role: "assistant", SenderName: "bot", Reasoning: "先看文件再回答",
		Parts: []model.Part{{Type: model.PartText, Text: "答案是 42"}},
	}
	id, _, err := st.InsertMessageWithImages(ctx, msg, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := st.GetMessage(ctx, id)
	if err != nil || got == nil {
		t.Fatalf("get: %v", err)
	}
	if got.Reasoning != "先看文件再回答" {
		t.Fatalf("reasoning = %q", got.Reasoning)
	}
}

func TestBashCallsPerTask(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := st.AddBashCall(ctx, "task-a", "step", "echo hi"); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.AddBashCall(ctx, "task-b", "other", "true"); err != nil {
		t.Fatal(err)
	}
	all, err := st.ListBashCalls(ctx, "task-a", -1)
	if err != nil || len(all) != 3 {
		t.Fatalf("all=%d err=%v", len(all), err)
	}
	recent, err := st.ListBashCalls(ctx, "task-a", 2)
	if err != nil || len(recent) != 2 {
		t.Fatalf("recent=%d err=%v", len(recent), err)
	}
	if all[0].ID >= all[2].ID {
		t.Fatal("calls should be oldest first")
	}
}
