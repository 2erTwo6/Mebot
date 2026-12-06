package store

import (
	"context"
	"database/sql"
	"strconv"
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

	m1 := &model.Message{SessionID: s.ID, Role: "user", SenderName: "a", SenderNickname: "a-nick",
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
	if msgs[0].SenderNickname != "a-nick" || msgs[0].SenderName != "a" {
		t.Fatalf("sender fields = %#v", msgs[0])
	}
	n, err := st.ClearSessionUpTo(ctx, s.ID, msgs[0].ID)
	if err != nil || n != 1 {
		t.Fatalf("clear up to n=%d err=%v", n, err)
	}
	remaining, _ := st.ListMessagesUpTo(ctx, s.ID, max, 10)
	if len(remaining) != 1 || remaining[0].ID != msgs[1].ID {
		t.Fatalf("remaining = %#v", remaining)
	}
	n, err = st.ClearSessionUpTo(ctx, s.ID, max)
	if err != nil || n != 1 {
		t.Fatalf("clear n=%d err=%v", n, err)
	}
	msgs, _ = st.ListMessagesUpTo(ctx, s.ID, max, 10)
	if len(msgs) != 0 {
		t.Fatalf("messages after clear=%d", len(msgs))
	}
}

func TestTaskOrdering(t *testing.T) {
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
}

func TestImageAssetsAndLinks(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	s, _ := st.EnsureSession(ctx, model.ChatGroup, 8, "g")
	asset := model.ImageAsset{ID: "img-1", SourceURL: "https://example.com/a.jpg", IsSticker: true}
	msg := &model.Message{SessionID: s.ID, Role: "user",
		Parts: []model.Part{{Type: model.PartImage, ImageID: "img-1"}}}
	id, inserted, err := st.InsertMessageWithImages(ctx, msg, []model.ImageAsset{asset})
	if err != nil || !inserted {
		t.Fatal(err)
	}
	img, err := st.GetImage(ctx, "img-1")
	if err != nil || img == nil || img.SourceMessageID != id || !img.IsSticker {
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

func TestImageDuplicatePropagatesStickerFlag(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	s, _ := st.EnsureSession(ctx, model.ChatGroup, 8, "g")
	insert := func(id string) {
		msg := &model.Message{SessionID: s.ID, Role: "user",
			Parts: []model.Part{{Type: model.PartImage, ImageID: id}}}
		if _, _, err := st.InsertMessageWithImages(ctx, msg,
			[]model.ImageAsset{{ID: id, SourceURL: "https://example.com/" + id + ".gif"}}); err != nil {
			t.Fatal(err)
		}
	}
	insert("orig")
	insert("dup")
	if err := st.SetImageDuplicate(ctx, "dup", "orig", true); err != nil {
		t.Fatal(err)
	}
	orig, _ := st.GetImage(ctx, "orig")
	dup, _ := st.GetImage(ctx, "dup")
	if orig == nil || !orig.IsSticker {
		t.Fatalf("canonical sticker flag = %#v", orig)
	}
	if dup == nil || !dup.IsSticker || dup.CanonicalID != "orig" {
		t.Fatalf("duplicate = %#v", dup)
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

func TestScheduledTaskCRUDDueAndReport(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	s, _ := st.EnsureSession(ctx, model.ChatPrivate, 42, "owner")

	st1 := &model.ScheduledTask{
		ID: "sched-1", SessionID: s.ID, Title: "早报", Instructions: "汇总新闻",
		Kind: "daily", TimeOfDay: "05:00", ReportDelaySeconds: 3 * 3600,
		Enabled: true, NextRunAt: 1000,
	}
	if err := st.CreateScheduledTask(ctx, st1); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetScheduledTask(ctx, "sched-1")
	if err != nil || got == nil {
		t.Fatalf("get schedule: %v", err)
	}
	if got.Title != "早报" || got.Kind != "daily" || got.ReportDelaySeconds != 3*3600 || !got.Enabled {
		t.Fatalf("schedule = %#v", got)
	}

	due, err := st.ListDueScheduledTasks(ctx, 2000, 10)
	if err != nil || len(due) != 1 || due[0].ID != "sched-1" {
		t.Fatalf("due = %#v err=%v", due, err)
	}
	if err := st.AdvanceScheduledTask(ctx, "sched-1", 5000, 2000, "task-1", true); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetScheduledTask(ctx, "sched-1")
	if got.NextRunAt != 5000 || got.LastRunAt != 2000 || got.LastTaskID != "task-1" {
		t.Fatalf("advanced schedule = %#v", got)
	}
	if due, _ := st.ListDueScheduledTasks(ctx, 2000, 10); len(due) != 0 {
		t.Fatalf("advanced schedule still due: %#v", due)
	}

	got.Title = "晚报"
	got.Weekdays = []int{1, 3}
	if err := st.UpdateScheduledTask(ctx, got); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetScheduledTask(ctx, "sched-1")
	if got.Title != "晚报" || len(got.Weekdays) != 2 || got.Weekdays[1] != 3 {
		t.Fatalf("updated schedule = %#v", got)
	}

	// A finished scheduled task becomes a due report once report_at passes.
	task := &model.Task{
		ID: "task-1", SessionID: s.ID, Title: "早报", Status: model.TaskRunning,
		ScheduleID: "sched-1", ScheduledFor: 1000, ReportAt: 3000,
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishTask(ctx, task.ID, model.TaskFinished, "完成", "", nil); err != nil {
		t.Fatal(err)
	}
	if reports, _ := st.ListDueTaskReports(ctx, 2000, 10); len(reports) != 0 {
		t.Fatalf("report should not be due yet: %#v", reports)
	}
	reports, err := st.ListDueTaskReports(ctx, 3000, 10)
	if err != nil || len(reports) != 1 {
		t.Fatalf("reports = %#v err=%v", reports, err)
	}
	if reports[0].ScheduleID != "sched-1" || reports[0].Result != "完成" {
		t.Fatalf("report = %#v", reports[0])
	}
	if err := st.MarkTaskReported(ctx, task.ID, 3001); err != nil {
		t.Fatal(err)
	}
	if reports, _ := st.ListDueTaskReports(ctx, 4000, 10); len(reports) != 0 {
		t.Fatalf("reported task still due: %#v", reports)
	}

	if err := st.DeleteScheduledTask(ctx, "sched-1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetScheduledTask(ctx, "sched-1"); got != nil {
		t.Fatalf("schedule not deleted: %#v", got)
	}
}

func TestMarkMessageRecalled(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	s, _ := st.EnsureSession(ctx, model.ChatGroup, 9, "g")
	pm := int64(101)
	sender := int64(42)
	msg := &model.Message{SessionID: s.ID, Role: "user", SenderID: &sender, SenderName: "a",
		SenderRole: model.GroupRoleOwner, PlatformMessageID: &pm,
		Parts: []model.Part{{Type: model.PartText, Text: "hello"}}}
	if _, _, err := st.InsertMessageWithImages(ctx, msg, nil); err != nil {
		t.Fatal(err)
	}
	marked, err := st.MarkMessageRecalled(ctx, s.ID, pm, 7)
	if err != nil || !marked {
		t.Fatalf("first mark: marked=%v err=%v", marked, err)
	}
	got, err := st.GetMessageByPlatformID(ctx, s.ID, pm)
	if err != nil || got == nil || got.RecalledAt == 0 {
		t.Fatalf("message after recall = %#v, err=%v", got, err)
	}
	if got.SenderRole != model.GroupRoleOwner || got.RecallOperatorID != 7 {
		t.Fatalf("sender/recall fields = %#v", got)
	}
	if err := st.SetMessageRecallOperator(ctx, s.ID, pm, 7, "管理员甲", model.GroupRoleAdmin); err != nil {
		t.Fatal(err)
	}
	if got, _ = st.GetMessageByPlatformID(ctx, s.ID, pm); got.RecallOperatorName != "管理员甲" ||
		got.RecallOperatorRole != model.GroupRoleAdmin {
		t.Fatalf("recall operator = %#v", got)
	}
	marked, err = st.MarkMessageRecalled(ctx, s.ID, pm, 8)
	if err != nil || marked {
		t.Fatalf("second mark: marked=%v err=%v", marked, err)
	}
	if got, _ = st.GetMessageByPlatformID(ctx, s.ID, pm); got.RecallOperatorID != 7 {
		t.Fatalf("second mark overwrote operator: %#v", got)
	}
}

func TestGroupMuteState(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	s, err := st.EnsureSession(ctx, model.ChatGroup, 9, "g")
	if err != nil {
		t.Fatal(err)
	}
	// A newer ban replaces the earlier expected expiry.
	if err := st.PutGroupMute(ctx, s.ID, 42, 1800, 1700001800000); err != nil {
		t.Fatal(err)
	}
	if err := st.PutGroupMute(ctx, s.ID, 42, 600, 1700000600000); err != nil {
		t.Fatal(err)
	}
	expiresAt, ok, err := st.TakeGroupMute(ctx, s.ID, 42)
	if err != nil || !ok || expiresAt != 1700000600000 {
		t.Fatalf("take mute: expiresAt=%d ok=%v err=%v", expiresAt, ok, err)
	}
	if _, ok, err := st.TakeGroupMute(ctx, s.ID, 42); err != nil || ok {
		t.Fatalf("second take: ok=%v err=%v", ok, err)
	}
}

func TestTaskAbnormalStatusAndStartupReconcile(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	s, _ := st.EnsureSession(ctx, model.ChatPrivate, 42, "owner")
	task := &model.Task{ID: "abnormal-task", SessionID: s.ID, Title: "t", Status: model.TaskRunning}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	n, err := st.MarkRunningTasksAbnormal(ctx)
	if err != nil || n != 1 {
		t.Fatalf("mark running abnormal: n=%d err=%v", n, err)
	}
	got, err := st.GetTask(ctx, task.ID)
	if err != nil || got == nil || got.Status != model.TaskAbnormal || got.Error == "" {
		t.Fatalf("task after reconcile = %#v err=%v", got, err)
	}
	list, err := st.ListAbnormalTasks(ctx)
	if err != nil || len(list) != 1 || list[0].ID != task.ID {
		t.Fatalf("abnormal list = %#v err=%v", list, err)
	}
	if err := st.MarkTaskInterruptionNotice(ctx, task.ID, 0); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkTaskAbnormalNotified(ctx, task.ID, 0); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetTask(ctx, task.ID)
	if got.InterruptionNoticeAt == 0 || got.AbnormalNotifiedAt == 0 {
		t.Fatalf("abnormal flags = %#v", got)
	}
	// The new schema must reject the removed revoked status.
	if err := st.FinishTask(ctx, task.ID, "revoked", "", "", nil); err == nil {
		t.Fatal("revoked status should be rejected")
	}
}

func TestMigration008RebuildsTasksAndMapsRevoked(t *testing.T) {
	path := t.TempDir() + "/migration.db"
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	stmts := []string{
		`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`,
		`CREATE TABLE sessions (id TEXT PRIMARY KEY)`,
		// Later migrations (010) ALTER messages, which exists at real version 7.
		`CREATE TABLE messages (id INTEGER PRIMARY KEY)`,
		// Later migrations (012) ALTER image_assets, which also exists at v7.
		`CREATE TABLE image_assets (id TEXT PRIMARY KEY)`,
		`INSERT INTO sessions(id) VALUES('qq:private:42')`,
		`CREATE TABLE tasks (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			title TEXT NOT NULL DEFAULT '',
			instructions TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL CHECK (status IN ('running', 'finished', 'revoked')),
			result TEXT NOT NULL DEFAULT '',
			error TEXT NOT NULL DEFAULT '',
			artifacts TEXT NOT NULL DEFAULT '[]',
			created_at INTEGER NOT NULL,
			started_at INTEGER NOT NULL DEFAULT 0,
			finished_at INTEGER NOT NULL DEFAULT 0,
			schedule_id TEXT NOT NULL DEFAULT '',
			scheduled_for INTEGER NOT NULL DEFAULT 0,
			report_at INTEGER NOT NULL DEFAULT 0,
			reported_at INTEGER NOT NULL DEFAULT 0
		)`,
		`INSERT INTO tasks(id, session_id, title, status, created_at) VALUES('old-revoked', 'qq:private:42', 'x', 'revoked', 1)`,
	}
	for i := 1; i <= 7; i++ {
		stmts = append(stmts, `INSERT INTO schema_migrations(version, applied_at) VALUES(`+strconv.Itoa(i)+`, 1)`)
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("prepare old db: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	task, err := st.GetTask(context.Background(), "old-revoked")
	if err != nil || task == nil || task.Status != model.TaskFinished {
		t.Fatalf("migrated task = %#v err=%v", task, err)
	}
	if err := st.FinishTask(context.Background(), task.ID, model.TaskAbnormal, "", "x", nil); err != nil {
		t.Fatalf("abnormal status after migration: %v", err)
	}
}
