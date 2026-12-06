// Package store owns Mebot's SQLite persistence. All SQL lives here so the
// rest of the application never depends on driver details.
package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/2erTwo6/mebot/internal/model"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// Store is a SQLite-backed repository. One process owns one Store; writes are
// serialized by a single connection to avoid SQLITE_BUSY under personal-scale
// load.
type Store struct {
	db *sql.DB
}

// Open opens (and creates if needed) the database, applies migrations and
// configures WAL/foreign keys.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("database path is empty")
	}
	path = filepath.Clean(path)
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create database directory: %w", err)
		}
	}
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at INTEGER NOT NULL
	)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return fmt.Errorf("read embedded migrations: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, name := range names {
		version, err := strconv.Atoi(strings.SplitN(name, "_", 2)[0])
		if err != nil {
			return fmt.Errorf("invalid migration name %q: %w", name, err)
		}
		var exists int
		err = s.db.QueryRow(`SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, version).Scan(&exists)
		if err != nil {
			return fmt.Errorf("check migration %d: %w", version, err)
		}
		if exists > 0 {
			continue
		}
		body, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}
		if err := s.applyMigration(version, string(body)); err != nil {
			return fmt.Errorf("apply migration %s: %w", name, err)
		}
	}
	return nil
}

func (s *Store) applyMigration(version int, body string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range splitStatements(body) {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("statement %q: %w", firstLine(stmt), err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO schema_migrations(version, applied_at) VALUES (?, ?)`, version, NowMS()); err != nil {
		return err
	}
	return tx.Commit()
}

func splitStatements(body string) []string {
	var out []string
	var b strings.Builder
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "--") {
			continue
		}
		b.WriteString(line)
		b.WriteString("\n")
		if strings.HasSuffix(trimmed, ";") {
			stmt := strings.TrimSpace(b.String())
			stmt = strings.TrimSuffix(stmt, ";")
			stmt = strings.TrimSpace(stmt)
			if stmt != "" {
				out = append(out, stmt)
			}
			b.Reset()
		}
	}
	if rest := strings.TrimSpace(b.String()); rest != "" {
		out = append(out, strings.TrimSuffix(rest, ";"))
	}
	return out
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// NowMS returns the current Unix time in milliseconds.
func NowMS() int64 { return time.Now().UnixMilli() }

// ---------------------------------------------------------------------------
// Sessions
// ---------------------------------------------------------------------------

func (s *Store) EnsureSession(ctx context.Context, kind model.ChatKind, peerID int64, displayName string) (*model.Session, error) {
	id := fmt.Sprintf("qq:%s:%d", kind, peerID)
	now := NowMS()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO sessions(id, platform, kind, peer_id, display_name, created_at, updated_at)
		VALUES(?, 'qq', ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			display_name = CASE WHEN excluded.display_name <> '' THEN excluded.display_name ELSE sessions.display_name END,
			updated_at = excluded.updated_at`,
		id, string(kind), peerID, displayName, now, now)
	if err != nil {
		return nil, fmt.Errorf("ensure session: %w", err)
	}
	return s.GetSession(ctx, id)
}

func (s *Store) GetSession(ctx context.Context, id string) (*model.Session, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, platform, kind, peer_id, display_name,
		       last_message_at, last_bot_reply_at, created_at, updated_at
		FROM sessions WHERE id = ?`, id)
	return scanSession(row)
}

func scanSession(row interface{ Scan(...any) error }) (*model.Session, error) {
	var v model.Session
	err := row.Scan(&v.ID, &v.Platform, &v.Kind, &v.PeerID, &v.DisplayName,
		&v.LastMessageAt, &v.LastBotReplyAt, &v.CreatedAt, &v.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (s *Store) TouchSessionBotReply(ctx context.Context, sessionID string, at int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET last_bot_reply_at = ?, updated_at = ? WHERE id = ?`, at, NowMS(), sessionID)
	return err
}

// ---------------------------------------------------------------------------
// Session history
// ---------------------------------------------------------------------------

// ClearSessionUpTo deletes messages with id <= maxID and drops the rolling
// context summary. This is used by /clear after capturing a boundary, so
// messages sent after the command are not accidentally removed while the
// command waits behind a generation.
func (s *Store) ClearSessionUpTo(ctx context.Context, sessionID string, maxID int64) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM group_context_summaries WHERE session_id = ?`, sessionID); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE session_id = ? AND id <= ?`, sessionID, maxID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// GetGroupContextSummary returns the rolling summary and the newest message id
// already covered by it.
func (s *Store) GetGroupContextSummary(ctx context.Context, sessionID string) (summary string, coveredUntil int64, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT summary, covered_until_id FROM group_context_summaries WHERE session_id = ?`, sessionID).Scan(&summary, &coveredUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	return summary, coveredUntil, err
}

// SetGroupContextSummary stores the rolling summary and the message boundary it
// covers.
func (s *Store) SetGroupContextSummary(ctx context.Context, sessionID, summary string, coveredUntil int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO group_context_summaries(session_id, summary, covered_until_id, updated_at)
		VALUES(?,?,?,?)
		ON CONFLICT(session_id) DO UPDATE SET summary = excluded.summary,
			covered_until_id = excluded.covered_until_id, updated_at = excluded.updated_at`,
		sessionID, summary, coveredUntil, NowMS())
	return err
}

// ListMessagesAfterUpTo returns messages with afterID < id <= maxID, oldest
// first. A non-positive limit means no cap.
func (s *Store) ListMessagesAfterUpTo(ctx context.Context, sessionID string, afterID, maxID int64, limit int) ([]model.Message, error) {
	query := `SELECT ` + messageColumns + ` FROM messages
		WHERE session_id = ? AND id > ? AND id <= ? ORDER BY id`
	args := []any{sessionID, afterID, maxID}
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, rows.Err()
}

// MaxMessageID returns the newest message id of a session (0 when empty).
func (s *Store) MaxMessageID(ctx context.Context, sessionID string) (int64, error) {
	var max sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MAX(id) FROM messages WHERE session_id = ?`, sessionID).Scan(&max)
	if err != nil {
		return 0, err
	}
	if max.Valid {
		return max.Int64, nil
	}
	return 0, nil
}

// ---------------------------------------------------------------------------
// Messages
// ---------------------------------------------------------------------------

const messageColumns = `id, session_id, role, sender_id, sender_name, sender_nickname, sender_role, content, platform_message_id, event_time, created_at, raw, reasoning, context_trace, recalled_at, recall_operator_id, recall_operator_name, recall_operator_role`

func scanMessage(row interface{ Scan(...any) error }) (*model.Message, error) {
	var (
		v                model.Message
		senderID         sql.NullInt64
		platformID       sql.NullInt64
		recallOperatorID sql.NullInt64
		content          string
	)
	err := row.Scan(&v.ID, &v.SessionID, &v.Role, &senderID, &v.SenderName, &v.SenderNickname, &v.SenderRole,
		&content, &platformID, &v.EventTime, &v.CreatedAt, &v.Raw, &v.Reasoning, &v.ContextTrace, &v.RecalledAt,
		&recallOperatorID, &v.RecallOperatorName, &v.RecallOperatorRole)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if senderID.Valid {
		id := senderID.Int64
		v.SenderID = &id
	}
	if platformID.Valid {
		id := platformID.Int64
		v.PlatformMessageID = &id
	}
	if recallOperatorID.Valid {
		v.RecallOperatorID = recallOperatorID.Int64
	}
	if err := json.Unmarshal([]byte(content), &v.Parts); err != nil {
		return nil, fmt.Errorf("decode message %d parts: %w", v.ID, err)
	}
	return &v, nil
}

// InsertMessageWithImages inserts a message, its image placeholders and links
// in one transaction. It is idempotent on (session_id, platform_message_id):
// a duplicate returns the existing message id with inserted=false.
func (s *Store) InsertMessageWithImages(ctx context.Context, msg *model.Message, assets []model.ImageAsset) (id int64, inserted bool, err error) {
	now := NowMS()
	if msg.CreatedAt == 0 {
		msg.CreatedAt = now
	}
	if msg.EventTime == 0 {
		msg.EventTime = now
	}
	content, err := json.Marshal(msg.Parts)
	if err != nil {
		return 0, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var res sql.Result
	if msg.PlatformMessageID != nil {
		res, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO messages
			(session_id, role, sender_id, sender_name, sender_nickname, sender_role, content, platform_message_id, event_time, created_at, raw, reasoning, context_trace)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			msg.SessionID, msg.Role, nullableInt64(msg.SenderID), msg.SenderName, msg.SenderNickname, msg.SenderRole,
			string(content), *msg.PlatformMessageID, msg.EventTime, msg.CreatedAt, msg.Raw, msg.Reasoning, msg.ContextTrace)
	} else {
		res, err = tx.ExecContext(ctx, `INSERT INTO messages
			(session_id, role, sender_id, sender_name, sender_nickname, sender_role, content, platform_message_id, event_time, created_at, raw, reasoning, context_trace)
			VALUES(?,?,?,?,?,?,?,NULL,?,?,?,?,?)`,
			msg.SessionID, msg.Role, nullableInt64(msg.SenderID), msg.SenderName, msg.SenderNickname, msg.SenderRole,
			string(content), msg.EventTime, msg.CreatedAt, msg.Raw, msg.Reasoning, msg.ContextTrace)
	}
	if err != nil {
		return 0, false, fmt.Errorf("insert message: %w", err)
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		// Duplicate platform message: return the existing row unchanged.
		var existing int64
		if err := tx.QueryRowContext(ctx, `SELECT id FROM messages WHERE session_id = ? AND platform_message_id = ?`,
			msg.SessionID, *msg.PlatformMessageID).Scan(&existing); err != nil {
			return 0, false, err
		}
		if err := tx.Commit(); err != nil {
			return 0, false, err
		}
		return existing, false, nil
	}
	msg.ID, err = res.LastInsertId()
	if err != nil {
		return 0, false, err
	}
	for _, a := range assets {
		sticker := 0
		if a.IsSticker {
			sticker = 1
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO image_assets
			(id, status, sticker, source_url, source_message_id, created_at, updated_at)
			VALUES(?,?,?,?,?,?,?)`,
			a.ID, model.ImagePendingDownload, sticker, a.SourceURL, msg.ID, now, now); err != nil {
			return 0, false, fmt.Errorf("insert image placeholder: %w", err)
		}
	}
	for i, p := range msg.Parts {
		if p.Type == model.PartImage && p.ImageID != "" {
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO message_images(message_id, position, image_id) VALUES(?,?,?)`,
				msg.ID, i, p.ImageID); err != nil {
				return 0, false, fmt.Errorf("insert message image: %w", err)
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET last_message_at = ?, updated_at = ? WHERE id = ?`, msg.EventTime, now, msg.SessionID); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return msg.ID, true, nil
}

func nullableInt64(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

// SetMessageContextTrace stores model-context messages that should be
// replayed after a persisted message. It is used to preserve partial
// frontdesk tool calls when the user stops a turn.
func (s *Store) SetMessageContextTrace(ctx context.Context, messageID int64, trace string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE messages SET context_trace = ? WHERE id = ?`, trace, messageID)
	return err
}

// SetMessageParts replaces a stored message's content. Group mute notices are
// inserted with QQ-only text so the OneBot event loop never waits on member
// lookups; the app rewrites them once the display names are known.
func (s *Store) SetMessageParts(ctx context.Context, messageID int64, parts []model.Part) error {
	content, err := json.Marshal(parts)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE messages SET content = ? WHERE id = ?`, string(content), messageID)
	return err
}

// MarkMessageRecalled marks the platform message as recalled and records the
// QQ that operated the recall (0 when the platform did not report one). The
// original content is retained so the conversation keeps its history, while
// prompts can annotate it as no longer available.
func (s *Store) MarkMessageRecalled(ctx context.Context, sessionID string, platformMessageID, operatorID int64) (bool, error) {
	var operator any
	if operatorID != 0 {
		operator = operatorID
	}
	res, err := s.db.ExecContext(ctx, `UPDATE messages
		SET recalled_at = ?, recall_operator_id = ?
		WHERE session_id = ? AND platform_message_id = ? AND recalled_at = 0`,
		NowMS(), operator, sessionID, platformMessageID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SetMessageRecallOperator fills in the resolved name and role of the QQ that
// operated a recall. Group recall events only carry an operator QQ, so the app
// resolves the human-readable identity asynchronously via get_group_member_info
// and writes it here; a later prompt always falls back to the QQ when empty.
func (s *Store) SetMessageRecallOperator(ctx context.Context, sessionID string, platformMessageID, operatorID int64, name, role string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE messages
		SET recall_operator_name = ?, recall_operator_role = ?
		WHERE session_id = ? AND platform_message_id = ? AND recall_operator_id = ?`,
		strings.TrimSpace(name), strings.TrimSpace(role), sessionID, platformMessageID, operatorID)
	return err
}

// PutGroupMute records an active mute for one group member, replacing any
// previous record for that member. expiresAt is 0 for permanent mutes.
func (s *Store) PutGroupMute(ctx context.Context, sessionID string, targetID, durationSeconds, expiresAt int64) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO group_mutes(session_id, target_id, duration_seconds, expires_at, created_at)
		VALUES(?,?,?,?,?)
		ON CONFLICT(session_id, target_id) DO UPDATE SET
			duration_seconds = excluded.duration_seconds,
			expires_at = excluded.expires_at,
			created_at = excluded.created_at`,
		sessionID, targetID, durationSeconds, expiresAt, NowMS())
	return err
}

// TakeGroupMute returns and clears the active mute record for one member. ok is
// false when no record exists, for example when the mute was issued before
// Mebot started.
func (s *Store) TakeGroupMute(ctx context.Context, sessionID string, targetID int64) (expiresAt int64, ok bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()
	err = tx.QueryRowContext(ctx, `SELECT expires_at FROM group_mutes WHERE session_id = ? AND target_id = ?`,
		sessionID, targetID).Scan(&expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM group_mutes WHERE session_id = ? AND target_id = ?`,
		sessionID, targetID); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return expiresAt, true, nil
}

func (s *Store) GetMessage(ctx context.Context, id int64) (*model.Message, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+messageColumns+` FROM messages WHERE id = ?`, id)
	return scanMessage(row)
}

func (s *Store) GetMessageByPlatformID(ctx context.Context, sessionID string, platformMessageID int64) (*model.Message, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND platform_message_id = ?`, sessionID, platformMessageID)
	return scanMessage(row)
}

// ListMessagesUpTo returns up to limit messages with id <= maxID, oldest first.
// limit <= 0 means no explicit cap (callers should pass one).
func (s *Store) ListMessagesUpTo(ctx context.Context, sessionID string, maxID int64, limit int) ([]model.Message, error) {
	query := `SELECT ` + messageColumns + ` FROM messages WHERE session_id = ? AND id <= ? ORDER BY id DESC`
	args := []any{sessionID, maxID}
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// ListMessagesByPlatformIDs loads quoted messages in one query.
func (s *Store) ListMessagesByPlatformIDs(ctx context.Context, sessionID string, ids []int64) (map[int64]model.Message, error) {
	out := make(map[int64]model.Message)
	if len(ids) == 0 {
		return out, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, 0, len(ids)+1)
	args = append(args, sessionID)
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND platform_message_id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		if m.PlatformMessageID != nil {
			out[*m.PlatformMessageID] = *m
		}
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Images
// ---------------------------------------------------------------------------

const imageColumns = `id, sha256, phash, dhash, canonical_id, status, local_path, vision_path,
	source_url, source_message_id, mime, width, height, size_bytes, caption, caption_model,
	attempts, last_error, created_at, updated_at, sticker`

func scanImage(row interface{ Scan(...any) error }) (*model.ImageAsset, error) {
	var (
		v              model.ImageAsset
		sha, canonical sql.NullString
		ph, dh         sql.NullInt64
		sticker        int
	)
	err := row.Scan(&v.ID, &sha, &ph, &dh, &canonical, &v.Status, &v.LocalPath, &v.VisionPath,
		&v.SourceURL, &v.SourceMessageID, &v.MIME, &v.Width, &v.Height, &v.SizeBytes,
		&v.Caption, &v.CaptionModel, &v.Attempts, &v.LastError, &v.CreatedAt, &v.UpdatedAt, &sticker)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	v.IsSticker = sticker != 0
	if sha.Valid {
		v.Sha256 = sha.String
	}
	if canonical.Valid {
		v.CanonicalID = canonical.String
	}
	if ph.Valid {
		v.PHash = uint64(ph.Int64)
		v.HasHashes = true
	}
	if dh.Valid {
		v.DHash = uint64(dh.Int64)
	}
	return &v, nil
}

func (s *Store) GetImage(ctx context.Context, id string) (*model.ImageAsset, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+imageColumns+` FROM image_assets WHERE id = ?`, id)
	return scanImage(row)
}

func (s *Store) GetImageBySHA(ctx context.Context, sha string) (*model.ImageAsset, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+imageColumns+` FROM image_assets WHERE sha256 = ?`, sha)
	return scanImage(row)
}

// ImageSourceKind returns the chat kind of the message that first uploaded an
// image. It is used to keep VLM captioning group-only.
func (s *Store) ImageSourceKind(ctx context.Context, id string) (model.ChatKind, error) {
	var kind string
	err := s.db.QueryRowContext(ctx, `SELECT s.kind FROM image_assets a
		JOIN messages m ON m.id = a.source_message_id
		JOIN sessions s ON s.id = m.session_id
		WHERE a.id = ?`, id).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return model.ChatKind(kind), nil
}

// QueueImageCaption makes an already-downloaded, uncaptioned canonical image
// eligible for a group caption. This happens when a group image duplicates an
// image first seen in private chat.
func (s *Store) QueueImageCaption(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE image_assets SET status = 'pending_caption', attempts = 0, last_error = '', updated_at = ?
		WHERE id = ? AND status = 'done' AND caption = ''`, NowMS(), id)
	return err
}

// ClaimImageDownload atomically moves a pending image to downloading.
func (s *Store) ClaimImageDownload(ctx context.Context, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE image_assets SET status = 'downloading', updated_at = ? WHERE id = ? AND status = 'pending_download'`, NowMS(), id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ClaimImageCaption atomically moves a pending-caption image to captioning.
func (s *Store) ClaimImageCaption(ctx context.Context, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE image_assets SET status = 'captioning', updated_at = ? WHERE id = ? AND status = 'pending_caption'`, NowMS(), id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (s *Store) SetImageDownloaded(ctx context.Context, a *model.ImageAsset) error {
	_, err := s.db.ExecContext(ctx, `UPDATE image_assets SET
		sha256 = ?, phash = ?, dhash = ?, status = ?, local_path = ?, vision_path = ?,
		source_url = ?, mime = ?, width = ?, height = ?, size_bytes = ?, last_error = '', updated_at = ?
		WHERE id = ?`,
		a.Sha256, int64(a.PHash), int64(a.DHash), a.Status, a.LocalPath, a.VisionPath,
		a.SourceURL, a.MIME, a.Width, a.Height, a.SizeBytes, NowMS(), a.ID)
	return err
}

func (s *Store) SetImageDuplicate(ctx context.Context, id, canonicalID string, isSticker bool) error {
	sticker := 0
	if isSticker {
		sticker = 1
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE image_assets SET status = 'duplicate', canonical_id = ?, sticker = ?, local_path = '', vision_path = '', updated_at = ? WHERE id = ?`,
		canonicalID, sticker, NowMS(), id); err != nil {
		return err
	}
	if !isSticker {
		return nil
	}
	// The canonical asset owns the caption. If the same bytes were first seen
	// as a plain image, upgrade it so the shared caption is tagged as a sticker
	// and future group prompts render [表情包: ...].
	_, err := s.db.ExecContext(ctx, `UPDATE image_assets SET sticker = 1, updated_at = ? WHERE id = ? AND sticker = 0`, NowMS(), canonicalID)
	return err
}

func (s *Store) SetImageSourceURL(ctx context.Context, id, url string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE image_assets SET source_url = ?, updated_at = ? WHERE id = ?`, url, NowMS(), id)
	return err
}

func (s *Store) SetImageCaption(ctx context.Context, id, caption, modelName string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE image_assets SET status = 'done', caption = ?, caption_model = ?, last_error = '', updated_at = ? WHERE id = ?`,
		caption, modelName, NowMS(), id)
	return err
}

// RequeueImage makes a failed canonical image eligible for captioning again.
func (s *Store) RequeueImage(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE image_assets SET status = 'pending_caption', attempts = 0, last_error = '', updated_at = ? WHERE id = ? AND status = 'failed'`, NowMS(), id)
	return err
}

// RequeueImageCaption resets a captioning image after a retryable failure.
func (s *Store) RequeueImageCaption(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE image_assets SET status = 'pending_caption', updated_at = ? WHERE id = ? AND status = 'captioning'`, NowMS(), id)
	return err
}

func (s *Store) SetImageFailed(ctx context.Context, id, reason string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE image_assets SET status = 'failed', last_error = ?, updated_at = ? WHERE id = ?`,
		reason, NowMS(), id)
	return err
}

func (s *Store) IncrementImageAttempts(ctx context.Context, id string) (int, error) {
	if _, err := s.db.ExecContext(ctx, `UPDATE image_assets SET attempts = attempts + 1, updated_at = ? WHERE id = ?`, NowMS(), id); err != nil {
		return 0, err
	}
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT attempts FROM image_assets WHERE id = ?`, id).Scan(&n)
	return n, err
}

func (s *Store) ListImageIDsByStatus(ctx context.Context, status string, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 1000
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM image_assets WHERE status = ? ORDER BY created_at LIMIT ?`, status, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ResetImagesInFlight makes crash-interrupted jobs runnable again.
func (s *Store) ResetImagesInFlight(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE image_assets SET status = 'pending_download', updated_at = ? WHERE status = 'downloading'`, NowMS()); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE image_assets SET status = 'pending_caption', updated_at = ? WHERE status = 'captioning'`, NowMS())
	return err
}

// ListHashCandidates returns canonical, hashed images created since a
// timestamp. Near-duplicate detection scans these in Go.
func (s *Store) ListHashCandidates(ctx context.Context, since int64, limit int) ([]model.ImageAsset, error) {
	if limit <= 0 {
		limit = 5000
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+imageColumns+` FROM image_assets
		WHERE canonical_id IS NULL AND phash IS NOT NULL AND status <> 'failed' AND created_at >= ?
		ORDER BY created_at DESC LIMIT ?`, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.ImageAsset
	for rows.Next() {
		a, err := scanImage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

func (s *Store) ListImagesByIDs(ctx context.Context, ids []string) (map[string]model.ImageAsset, error) {
	out := make(map[string]model.ImageAsset)
	if len(ids) == 0 {
		return out, nil
	}
	// Keep the query simple for personal-scale batches.
	for _, id := range ids {
		a, err := s.GetImage(ctx, id)
		if err != nil {
			return nil, err
		}
		if a != nil {
			out[id] = *a
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Tasks
// ---------------------------------------------------------------------------

const taskColumns = `id, session_id, title, instructions, status, result, error, artifacts,
	schedule_id, scheduled_for, report_at, reported_at,
	created_at, started_at, finished_at, interruption_notice_at, abnormal_notified_at`

func scanTask(row interface{ Scan(...any) error }) (*model.Task, error) {
	var v model.Task
	var artifacts string
	err := row.Scan(&v.ID, &v.SessionID, &v.Title, &v.Instructions, &v.Status,
		&v.Result, &v.Error, &artifacts, &v.ScheduleID, &v.ScheduledFor, &v.ReportAt, &v.ReportedAt,
		&v.CreatedAt, &v.StartedAt, &v.FinishedAt, &v.InterruptionNoticeAt, &v.AbnormalNotifiedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if artifacts != "" {
		_ = json.Unmarshal([]byte(artifacts), &v.Artifacts)
	}
	return &v, nil
}

// CreateTask inserts a task that is already running: dispatch only succeeds
// while a worker slot is free, so there is no queued state.
func (s *Store) CreateTask(ctx context.Context, t *model.Task) error {
	if t.CreatedAt == 0 {
		t.CreatedAt = NowMS()
	}
	if t.Status == "" {
		t.Status = model.TaskRunning
	}
	if t.StartedAt == 0 {
		t.StartedAt = t.CreatedAt
	}
	if t.Artifacts == nil {
		t.Artifacts = []string{}
	}
	artifacts, _ := json.Marshal(t.Artifacts)
	_, err := s.db.ExecContext(ctx, `INSERT INTO tasks(
			id, session_id, title, instructions, status, artifacts,
			schedule_id, scheduled_for, report_at, created_at, started_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		t.ID, t.SessionID, t.Title, t.Instructions, t.Status, string(artifacts),
		t.ScheduleID, t.ScheduledFor, t.ReportAt, t.CreatedAt, t.StartedAt)
	return err
}

func (s *Store) FinishTask(ctx context.Context, id, status, result, errText string, artifacts []string) error {
	if artifacts == nil {
		artifacts = []string{}
	}
	body, _ := json.Marshal(artifacts)
	_, err := s.db.ExecContext(ctx, `UPDATE tasks SET status = ?, result = ?, error = ?, artifacts = ?, finished_at = ? WHERE id = ?`,
		status, result, errText, string(body), NowMS(), id)
	return err
}

// ResumeTask reopens an ended task for another worker run. The previous
// transcript and workspace stay intact; stale final-report state and abnormal
// recovery flags are cleared so the resumed run is reported normally.
func (s *Store) ResumeTask(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE tasks
		SET status = 'running', result = '', error = '', artifacts = '[]',
		    finished_at = 0, reported_at = 0,
		    interruption_notice_at = 0, abnormal_notified_at = 0
		WHERE id = ? AND status <> 'running'`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("task %s is not resumable", id)
	}
	return nil
}

func (s *Store) GetTask(ctx context.Context, id string) (*model.Task, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE id = ?`, id)
	return scanTask(row)
}

// MarkTaskReported records that the frontdesk was handed the task's final
// notice. Scheduled tasks use it to make delayed delivery retryable.
func (s *Store) MarkTaskReported(ctx context.Context, id string, at int64) error {
	if at == 0 {
		at = NowMS()
	}
	_, err := s.db.ExecContext(ctx, `UPDATE tasks SET reported_at = ? WHERE id = ?`, at, id)
	return err
}

// ListDueTaskReports returns finished scheduled tasks whose final notice has
// not reached the frontdesk yet. ReportAt=0 means "report immediately".
func (s *Store) ListDueTaskReports(ctx context.Context, now int64, limit int) ([]model.Task, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskColumns+` FROM tasks
		WHERE schedule_id <> '' AND reported_at = 0 AND status <> 'running'
		  AND (report_at = 0 OR report_at <= ?)
		ORDER BY CASE WHEN report_at = 0 THEN finished_at ELSE report_at END, rowid
		LIMIT ?`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// ListTasks returns running tasks first, then the newest finished/abnormal ones.
func (s *Store) ListTasks(ctx context.Context, sessionID string, limit int) ([]model.Task, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE session_id = ?
		ORDER BY CASE status WHEN 'running' THEN 0 ELSE 1 END, created_at DESC, rowid DESC LIMIT ?`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// MarkRunningTasksAbnormal is called at startup: worker goroutines do not
// survive a restart, so tasks that were running are marked abnormal rather
// than being reported as successful/failed worker runs.
func (s *Store) MarkRunningTasksAbnormal(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE tasks SET status = 'abnormal', error = 'Mebot exited while the task was running', finished_at = ? WHERE status = 'running'`, NowMS())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ListAbnormalTasks returns all abnormal tasks, oldest first.
func (s *Store) ListAbnormalTasks(ctx context.Context) ([]model.Task, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE status = 'abnormal' ORDER BY finished_at, rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// MarkTaskInterruptionNotice records that the abnormal-task context message
// has been appended exactly once.
func (s *Store) MarkTaskInterruptionNotice(ctx context.Context, id string, at int64) error {
	if at == 0 {
		at = NowMS()
	}
	_, err := s.db.ExecContext(ctx, `UPDATE tasks SET interruption_notice_at = ? WHERE id = ?`, at, id)
	return err
}

// MarkTaskAbnormalNotified records that the frontdesk has received the
// abnormal-task reminder. Scheduled tasks also mark their final report as
// delivered so the normal report loop does not send a duplicate.
func (s *Store) MarkTaskAbnormalNotified(ctx context.Context, id string, at int64) error {
	if at == 0 {
		at = NowMS()
	}
	_, err := s.db.ExecContext(ctx, `UPDATE tasks SET abnormal_notified_at = ?, reported_at = CASE WHEN schedule_id <> '' THEN ? ELSE reported_at END WHERE id = ?`, at, at, id)
	return err
}

// ---------------------------------------------------------------------------
// Scheduled tasks
// ---------------------------------------------------------------------------

const scheduledTaskColumns = `id, session_id, title, instructions, kind, time_of_day,
	weekdays, once_at, interval_seconds, report_delay_seconds, enabled,
	next_run_at, last_run_at, last_task_id, last_error, created_at, updated_at`

func scanScheduledTask(row interface{ Scan(...any) error }) (*model.ScheduledTask, error) {
	var (
		v        model.ScheduledTask
		weekdays string
	)
	err := row.Scan(&v.ID, &v.SessionID, &v.Title, &v.Instructions, &v.Kind, &v.TimeOfDay,
		&weekdays, &v.OnceAt, &v.IntervalSeconds, &v.ReportDelaySeconds, &v.Enabled,
		&v.NextRunAt, &v.LastRunAt, &v.LastTaskID, &v.LastError, &v.CreatedAt, &v.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if weekdays != "" {
		_ = json.Unmarshal([]byte(weekdays), &v.Weekdays)
	}
	return &v, nil
}

func (s *Store) CreateScheduledTask(ctx context.Context, t *model.ScheduledTask) error {
	now := NowMS()
	if t.CreatedAt == 0 {
		t.CreatedAt = now
	}
	if t.UpdatedAt == 0 {
		t.UpdatedAt = now
	}
	if t.Weekdays == nil {
		t.Weekdays = []int{}
	}
	weekdays, _ := json.Marshal(t.Weekdays)
	_, err := s.db.ExecContext(ctx, `INSERT INTO scheduled_tasks(
			id, session_id, title, instructions, kind, time_of_day, weekdays,
			once_at, interval_seconds, report_delay_seconds, enabled,
			next_run_at, last_run_at, last_task_id, last_error, created_at, updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		t.ID, t.SessionID, t.Title, t.Instructions, t.Kind, t.TimeOfDay, string(weekdays),
		t.OnceAt, t.IntervalSeconds, t.ReportDelaySeconds, t.Enabled,
		t.NextRunAt, t.LastRunAt, t.LastTaskID, t.LastError, t.CreatedAt, t.UpdatedAt)
	return err
}

func (s *Store) UpdateScheduledTask(ctx context.Context, t *model.ScheduledTask) error {
	if t.Weekdays == nil {
		t.Weekdays = []int{}
	}
	weekdays, _ := json.Marshal(t.Weekdays)
	t.UpdatedAt = NowMS()
	_, err := s.db.ExecContext(ctx, `UPDATE scheduled_tasks SET
			title = ?, instructions = ?, kind = ?, time_of_day = ?, weekdays = ?,
			once_at = ?, interval_seconds = ?, report_delay_seconds = ?, enabled = ?,
			next_run_at = ?, last_run_at = ?, last_task_id = ?, last_error = ?, updated_at = ?
		WHERE id = ?`,
		t.Title, t.Instructions, t.Kind, t.TimeOfDay, string(weekdays),
		t.OnceAt, t.IntervalSeconds, t.ReportDelaySeconds, t.Enabled,
		t.NextRunAt, t.LastRunAt, t.LastTaskID, t.LastError, t.UpdatedAt, t.ID)
	return err
}

func (s *Store) DeleteScheduledTask(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM scheduled_tasks WHERE id = ?`, id)
	return err
}

func (s *Store) GetScheduledTask(ctx context.Context, id string) (*model.ScheduledTask, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+scheduledTaskColumns+` FROM scheduled_tasks WHERE id = ?`, id)
	return scanScheduledTask(row)
}

func (s *Store) ListScheduledTasks(ctx context.Context, sessionID string, limit int) ([]model.ScheduledTask, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+scheduledTaskColumns+` FROM scheduled_tasks
		WHERE session_id = ?
		ORDER BY enabled DESC, next_run_at ASC, created_at DESC LIMIT ?`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.ScheduledTask
	for rows.Next() {
		t, err := scanScheduledTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// ListDueScheduledTasks returns enabled rules whose next run has arrived.
func (s *Store) ListDueScheduledTasks(ctx context.Context, now int64, limit int) ([]model.ScheduledTask, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+scheduledTaskColumns+` FROM scheduled_tasks
		WHERE enabled = 1 AND next_run_at > 0 AND next_run_at <= ?
		ORDER BY next_run_at ASC, rowid ASC LIMIT ?`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.ScheduledTask
	for rows.Next() {
		t, err := scanScheduledTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// AdvanceScheduledTask records a run and moves the rule to its next occurrence.
// Once-only rules are disabled by passing enabled=false and nextRunAt=0.
func (s *Store) AdvanceScheduledTask(ctx context.Context, id string, nextRunAt, lastRunAt int64, taskID string, enabled bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE scheduled_tasks SET
			next_run_at = ?, last_run_at = ?, last_task_id = ?, enabled = ?, last_error = '', updated_at = ?
		WHERE id = ?`, nextRunAt, lastRunAt, taskID, enabled, NowMS(), id)
	return err
}

// SetScheduledTaskError records why a due rule could not start; the next run
// timestamp is left untouched so the scheduler can retry.
func (s *Store) SetScheduledTaskError(ctx context.Context, id, message string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE scheduled_tasks SET last_error = ?, updated_at = ? WHERE id = ?`,
		message, NowMS(), id)
	return err
}

// ---------------------------------------------------------------------------
// Agent runs (debug transcripts)
// ---------------------------------------------------------------------------

func (s *Store) CreateAgentRun(ctx context.Context, id, sessionID, taskID, kind, modelName string, startedAt int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO agent_runs(id, session_id, task_id, kind, model, transcript, status, started_at)
		VALUES(?,?,?,?,?,'[]','running',?)`, id, sessionID, taskID, kind, modelName, startedAt)
	return err
}

func (s *Store) FinishAgentRun(ctx context.Context, id, status, transcript, errText string, in, out int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE agent_runs SET status = ?, transcript = ?, error = ?, input_tokens = ?, output_tokens = ?, finished_at = ? WHERE id = ?`,
		status, transcript, errText, in, out, NowMS(), id)
	return err
}

// SaveAgentRunTranscript persists the latest worker transcript after each
// model/tool step so a process exit cannot leave the task with only an empty
// or stale in-memory history.
func (s *Store) SaveAgentRunTranscript(ctx context.Context, id, transcript string, in, out int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE agent_runs SET transcript = ?, input_tokens = ?, output_tokens = ? WHERE id = ?`,
		transcript, in, out, id)
	return err
}

// LatestAgentRun returns the newest run id and transcript for a task.
func (s *Store) LatestAgentRun(ctx context.Context, taskID string) (id, transcript string, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT id, transcript FROM agent_runs WHERE task_id = ? ORDER BY started_at DESC, rowid DESC LIMIT 1`, taskID).Scan(&id, &transcript)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return id, transcript, err
}

// AddBashCall records one worker bash invocation.
func (s *Store) AddBashCall(ctx context.Context, taskID, description, command string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO task_bash_calls(task_id, description, command, created_at) VALUES(?,?,?,?)`,
		taskID, description, command, NowMS())
	return err
}

// ListBashCalls returns bash records for a task, oldest first. A negative limit
// returns everything; zero defaults to the newest 20.
func (s *Store) ListBashCalls(ctx context.Context, taskID string, limit int) ([]model.BashCall, error) {
	if limit == 0 {
		limit = 20
	}
	query := `SELECT id, task_id, description, command, created_at FROM task_bash_calls WHERE task_id = ? ORDER BY id DESC`
	args := []any{taskID}
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.BashCall
	for rows.Next() {
		var c model.BashCall
		if err := rows.Scan(&c.ID, &c.TaskID, &c.Description, &c.Command, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}
