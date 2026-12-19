//! SQLite 持久化层。所有 SQL 都集中在这里。

use crate::model::{self, BashCall, ImageAsset, Message, Part, ScheduledTask, Session, Task};
use crate::util::now_ms;
use anyhow::{anyhow, Context, Result};
use rusqlite::{params, Connection, OptionalExtension, Row};
use std::fs;
use std::path::Path;
use std::sync::Mutex;
use std::time::Duration;

const MIGRATIONS: &[(i64, &str)] = &[
    (1, include_str!("../migrations/001_init.sql")),
    (2, include_str!("../migrations/002_session_only.sql")),
    (3, include_str!("../migrations/003_message_reasoning.sql")),
    (4, include_str!("../migrations/004_task_bash_calls.sql")),
    (
        5,
        include_str!("../migrations/005_message_context_trace.sql"),
    ),
    (6, include_str!("../migrations/006_scheduled_tasks.sql")),
    (7, include_str!("../migrations/007_message_recall.sql")),
    (8, include_str!("../migrations/008_task_abnormal.sql")),
    (
        9,
        include_str!("../migrations/009_group_context_summary.sql"),
    ),
    (
        10,
        include_str!("../migrations/010_sender_role_and_recall_operator.sql"),
    ),
    (11, include_str!("../migrations/011_group_mutes.sql")),
    (12, include_str!("../migrations/012_image_sticker.sql")),
    (
        13,
        include_str!("../migrations/013_message_sender_nickname.sql"),
    ),
    (14, include_str!("../migrations/014_task_inactive.sql")),
];

/// 单进程单写连接的 SQLite 仓库。
pub struct Store {
    conn: Mutex<Connection>,
}

fn split_statements(body: &str) -> Vec<String> {
    let mut out = Vec::new();
    let mut buf = String::new();
    for line in body.split('\n') {
        let trimmed = line.trim();
        if trimmed.is_empty() || trimmed.starts_with("--") {
            continue;
        }
        buf.push_str(line);
        buf.push('\n');
        if trimmed.ends_with(';') {
            let stmt = buf.trim().trim_end_matches(';').trim();
            if !stmt.is_empty() {
                out.push(stmt.to_string());
            }
            buf.clear();
        }
    }
    let rest = buf.trim().trim_end_matches(';').trim();
    if !rest.is_empty() {
        out.push(rest.to_string());
    }
    out
}

impl Store {
    /// 打开（并在需要时创建）数据库，执行迁移并配置 WAL/外键。
    pub fn open(path: &Path) -> Result<Self> {
        if path.as_os_str().is_empty() {
            return Err(anyhow!("database path is empty"));
        }
        if let Some(dir) = path.parent() {
            if !dir.as_os_str().is_empty() {
                fs::create_dir_all(dir).with_context(|| "create database directory")?;
            }
        }
        let conn = Connection::open(path).context("open sqlite")?;
        conn.busy_timeout(Duration::from_secs(5))?;
        conn.execute_batch("PRAGMA foreign_keys=ON; PRAGMA synchronous=NORMAL;")?;
        let _: String = conn.query_row("PRAGMA journal_mode=WAL", [], |r| r.get(0))?;
        let store = Store {
            conn: Mutex::new(conn),
        };
        store.migrate()?;
        Ok(store)
    }

    fn migrate(&self) -> Result<()> {
        let mut conn = self.conn.lock().unwrap();
        conn.execute_batch(
            "CREATE TABLE IF NOT EXISTS schema_migrations (
                version INTEGER PRIMARY KEY,
                applied_at INTEGER NOT NULL
            )",
        )?;
        for (version, body) in MIGRATIONS {
            let exists: i64 = conn.query_row(
                "SELECT COUNT(1) FROM schema_migrations WHERE version = ?",
                params![version],
                |r| r.get(0),
            )?;
            if exists > 0 {
                continue;
            }
            let tx = conn.transaction()?;
            for stmt in split_statements(body) {
                tx.execute_batch(&stmt)
                    .with_context(|| format!("apply migration {} statement {}", version, stmt))?;
            }
            tx.execute(
                "INSERT INTO schema_migrations(version, applied_at) VALUES (?, ?)",
                params![version, now_ms()],
            )?;
            tx.commit()?;
        }
        Ok(())
    }

    // ------------------------------------------------------------------
    // Sessions
    // ------------------------------------------------------------------

    pub fn ensure_session(&self, kind: &str, peer_id: i64, display_name: &str) -> Result<Session> {
        let id = format!("qq:{}:{}", kind, peer_id);
        let now = now_ms();
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "INSERT INTO sessions(id, platform, kind, peer_id, display_name, created_at, updated_at)
             VALUES(?, 'qq', ?, ?, ?, ?, ?)
             ON CONFLICT(id) DO UPDATE SET
                 display_name = CASE WHEN excluded.display_name <> '' THEN excluded.display_name ELSE sessions.display_name END,
                 updated_at = excluded.updated_at",
            params![id, kind, peer_id, display_name, now, now],
        )
        .context("ensure session")?;
        get_session_conn(&conn, &id)?
            .ok_or_else(|| anyhow!("ensure session: session missing after upsert"))
    }

    pub fn get_session(&self, id: &str) -> Result<Option<Session>> {
        let conn = self.conn.lock().unwrap();
        get_session_conn(&conn, id)
    }

    pub fn touch_session_bot_reply(&self, session_id: &str, at: i64) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE sessions SET last_bot_reply_at = ?, updated_at = ? WHERE id = ?",
            params![at, now_ms(), session_id],
        )?;
        Ok(())
    }

    // ------------------------------------------------------------------
    // Session history
    // ------------------------------------------------------------------

    pub fn clear_session_up_to(&self, session_id: &str, max_id: i64) -> Result<i64> {
        let mut conn = self.conn.lock().unwrap();
        let tx = conn.transaction()?;
        tx.execute(
            "DELETE FROM group_context_summaries WHERE session_id = ?",
            params![session_id],
        )?;
        let n = tx.execute(
            "DELETE FROM messages WHERE session_id = ? AND id <= ?",
            params![session_id, max_id],
        )?;
        tx.commit()?;
        Ok(n as i64)
    }

    pub fn get_group_context_summary(&self, session_id: &str) -> Result<(String, i64)> {
        let conn = self.conn.lock().unwrap();
        let row = conn
            .query_row(
                "SELECT summary, covered_until_id FROM group_context_summaries WHERE session_id = ?",
                params![session_id],
                |r| Ok((r.get::<_, String>(0)?, r.get::<_, i64>(1)?)),
            )
            .optional()?;
        Ok(row.unwrap_or_default())
    }

    pub fn set_group_context_summary(
        &self,
        session_id: &str,
        summary: &str,
        covered_until: i64,
    ) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "INSERT INTO group_context_summaries(session_id, summary, covered_until_id, updated_at)
             VALUES(?,?,?,?)
             ON CONFLICT(session_id) DO UPDATE SET summary = excluded.summary,
                 covered_until_id = excluded.covered_until_id, updated_at = excluded.updated_at",
            params![session_id, summary, covered_until, now_ms()],
        )?;
        Ok(())
    }

    pub fn list_messages_after_up_to(
        &self,
        session_id: &str,
        after_id: i64,
        max_id: i64,
        limit: i64,
    ) -> Result<Vec<Message>> {
        let conn = self.conn.lock().unwrap();
        let mut query = format!(
            "SELECT {} FROM messages WHERE session_id = ? AND id > ? AND id <= ? ORDER BY id",
            message_columns()
        );
        if limit > 0 {
            query.push_str(&format!(" LIMIT {}", limit));
        }
        let mut stmt = conn.prepare(&query)?;
        let rows = stmt.query_map(params![session_id, after_id, max_id], scan_message_row)?;
        let mut out = Vec::new();
        for row in rows {
            out.push(row?);
        }
        Ok(out)
    }

    pub fn max_message_id(&self, session_id: &str) -> Result<i64> {
        let conn = self.conn.lock().unwrap();
        let max: Option<i64> = conn.query_row(
            "SELECT MAX(id) FROM messages WHERE session_id = ?",
            params![session_id],
            |r| r.get(0),
        )?;
        Ok(max.unwrap_or(0))
    }

    // ------------------------------------------------------------------
    // Messages
    // ------------------------------------------------------------------

    /// 在同一事务里写入消息、图片占位与关联。重复的 (session_id, platform_message_id)
    /// 幂等返回已有消息 id 和 inserted=false。
    pub fn insert_message_with_images(
        &self,
        msg: &mut Message,
        assets: &[ImageAsset],
    ) -> Result<(i64, bool)> {
        let now = now_ms();
        if msg.created_at == 0 {
            msg.created_at = now;
        }
        if msg.event_time == 0 {
            msg.event_time = now;
        }
        let content = serde_json::to_string(&msg.parts)?;
        let mut conn = self.conn.lock().unwrap();
        let tx = conn.transaction()?;
        let affected = match msg.platform_message_id {
            Some(pid) => tx.execute(
                "INSERT OR IGNORE INTO messages
                    (session_id, role, sender_id, sender_name, sender_nickname, sender_role, content, platform_message_id, event_time, created_at, raw, reasoning, context_trace)
                    VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)",
                params![
                    msg.session_id,
                    msg.role,
                    msg.sender_id,
                    msg.sender_name,
                    msg.sender_nickname,
                    msg.sender_role,
                    content,
                    pid,
                    msg.event_time,
                    msg.created_at,
                    msg.raw,
                    msg.reasoning,
                    msg.context_trace
                ],
            )?,
            None => tx.execute(
                "INSERT INTO messages
                    (session_id, role, sender_id, sender_name, sender_nickname, sender_role, content, platform_message_id, event_time, created_at, raw, reasoning, context_trace)
                    VALUES(?,?,?,?,?,?,?,NULL,?,?,?,?,?)",
                params![
                    msg.session_id,
                    msg.role,
                    msg.sender_id,
                    msg.sender_name,
                    msg.sender_nickname,
                    msg.sender_role,
                    content,
                    msg.event_time,
                    msg.created_at,
                    msg.raw,
                    msg.reasoning,
                    msg.context_trace
                ],
            )?,
        };
        if affected == 0 {
            let pid = msg.platform_message_id.unwrap_or(0);
            let existing: i64 = tx.query_row(
                "SELECT id FROM messages WHERE session_id = ? AND platform_message_id = ?",
                params![msg.session_id, pid],
                |r| r.get(0),
            )?;
            tx.commit()?;
            return Ok((existing, false));
        }
        let id = tx.last_insert_rowid();
        msg.id = id;
        for a in assets {
            let sticker = if a.is_sticker { 1 } else { 0 };
            tx.execute(
                "INSERT OR IGNORE INTO image_assets
                    (id, status, sticker, source_url, source_message_id, created_at, updated_at)
                    VALUES(?,?,?,?,?,?,?)",
                params![
                    a.id,
                    model::IMAGE_PENDING_DOWNLOAD,
                    sticker,
                    a.source_url,
                    id,
                    now,
                    now
                ],
            )?;
        }
        for (i, p) in msg.parts.iter().enumerate() {
            if p.part_type == model::PART_IMAGE && !p.image_id.is_empty() {
                tx.execute(
                    "INSERT OR REPLACE INTO message_images(message_id, position, image_id) VALUES(?,?,?)",
                    params![id, i as i64, p.image_id],
                )?;
            }
        }
        tx.execute(
            "UPDATE sessions SET last_message_at = ?, updated_at = ? WHERE id = ?",
            params![msg.event_time, now, msg.session_id],
        )?;
        tx.commit()?;
        Ok((id, true))
    }

    pub fn set_message_context_trace(&self, message_id: i64, trace: &str) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE messages SET context_trace = ? WHERE id = ?",
            params![trace, message_id],
        )?;
        Ok(())
    }

    pub fn set_message_parts(&self, message_id: i64, parts: &[Part]) -> Result<()> {
        let content = serde_json::to_string(parts)?;
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE messages SET content = ? WHERE id = ?",
            params![content, message_id],
        )?;
        Ok(())
    }

    pub fn mark_message_recalled(
        &self,
        session_id: &str,
        platform_message_id: i64,
        operator_id: i64,
    ) -> Result<bool> {
        let conn = self.conn.lock().unwrap();
        let op = if operator_id != 0 {
            Some(operator_id)
        } else {
            None
        };
        let n = conn.execute(
            "UPDATE messages
             SET recalled_at = ?, recall_operator_id = ?
             WHERE session_id = ? AND platform_message_id = ? AND recalled_at = 0",
            params![now_ms(), op, session_id, platform_message_id],
        )?;
        Ok(n > 0)
    }

    pub fn set_message_recall_operator(
        &self,
        session_id: &str,
        platform_message_id: i64,
        operator_id: i64,
        name: &str,
        role: &str,
    ) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE messages
             SET recall_operator_name = ?, recall_operator_role = ?
             WHERE session_id = ? AND platform_message_id = ? AND recall_operator_id = ?",
            params![
                name.trim(),
                role.trim(),
                session_id,
                platform_message_id,
                operator_id
            ],
        )?;
        Ok(())
    }

    pub fn put_group_mute(
        &self,
        session_id: &str,
        target_id: i64,
        duration_seconds: i64,
        expires_at: i64,
    ) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "INSERT INTO group_mutes(session_id, target_id, duration_seconds, expires_at, created_at)
             VALUES(?,?,?,?,?)
             ON CONFLICT(session_id, target_id) DO UPDATE SET
                 duration_seconds = excluded.duration_seconds,
                 expires_at = excluded.expires_at,
                 created_at = excluded.created_at",
            params![session_id, target_id, duration_seconds, expires_at, now_ms()],
        )?;
        Ok(())
    }

    pub fn take_group_mute(&self, session_id: &str, target_id: i64) -> Result<(i64, bool)> {
        let mut conn = self.conn.lock().unwrap();
        let tx = conn.transaction()?;
        let expires: Option<i64> = tx
            .query_row(
                "SELECT expires_at FROM group_mutes WHERE session_id = ? AND target_id = ?",
                params![session_id, target_id],
                |r| r.get(0),
            )
            .optional()?;
        if let Some(expires) = expires {
            tx.execute(
                "DELETE FROM group_mutes WHERE session_id = ? AND target_id = ?",
                params![session_id, target_id],
            )?;
            tx.commit()?;
            return Ok((expires, true));
        }
        Ok((0, false))
    }

    pub fn get_message(&self, id: i64) -> Result<Option<Message>> {
        let conn = self.conn.lock().unwrap();
        let query = format!("SELECT {} FROM messages WHERE id = ?", message_columns());
        conn.query_row(&query, params![id], scan_message_row)
            .optional()
            .map_err(Into::into)
    }

    pub fn get_message_by_platform_id(
        &self,
        session_id: &str,
        platform_message_id: i64,
    ) -> Result<Option<Message>> {
        let conn = self.conn.lock().unwrap();
        let query = format!(
            "SELECT {} FROM messages WHERE session_id = ? AND platform_message_id = ?",
            message_columns()
        );
        conn.query_row(
            &query,
            params![session_id, platform_message_id],
            scan_message_row,
        )
        .optional()
        .map_err(Into::into)
    }

    /// 返回 id <= max_id 的最近 limit 条消息，按时间从旧到新；limit<=0 时不限制。
    pub fn list_messages_up_to(
        &self,
        session_id: &str,
        max_id: i64,
        limit: i64,
    ) -> Result<Vec<Message>> {
        let conn = self.conn.lock().unwrap();
        let mut query = format!(
            "SELECT {} FROM messages WHERE session_id = ? AND id <= ? ORDER BY id DESC",
            message_columns()
        );
        if limit > 0 {
            query.push_str(&format!(" LIMIT {}", limit));
        }
        let mut stmt = conn.prepare(&query)?;
        let rows = stmt.query_map(params![session_id, max_id], scan_message_row)?;
        let mut out = Vec::new();
        for row in rows {
            out.push(row?);
        }
        out.reverse();
        Ok(out)
    }

    pub fn list_messages_by_platform_ids(
        &self,
        session_id: &str,
        ids: &[i64],
    ) -> Result<std::collections::HashMap<i64, Message>> {
        let mut out = std::collections::HashMap::new();
        if ids.is_empty() {
            return Ok(out);
        }
        let conn = self.conn.lock().unwrap();
        let placeholders = vec!["?"; ids.len()].join(",");
        let query = format!(
            "SELECT {} FROM messages WHERE session_id = ? AND platform_message_id IN ({})",
            message_columns(),
            placeholders
        );
        let mut stmt = conn.prepare(&query)?;
        let mut params_vec: Vec<&dyn rusqlite::ToSql> = Vec::with_capacity(ids.len() + 1);
        params_vec.push(&session_id);
        for id in ids {
            params_vec.push(id);
        }
        let rows = stmt.query_map(params_vec.as_slice(), scan_message_row)?;
        for row in rows {
            let m = row?;
            if let Some(pid) = m.platform_message_id {
                out.insert(pid, m);
            }
        }
        Ok(out)
    }

    // ------------------------------------------------------------------
    // Images
    // ------------------------------------------------------------------

    pub fn get_image(&self, id: &str) -> Result<Option<ImageAsset>> {
        let conn = self.conn.lock().unwrap();
        let query = format!("SELECT {} FROM image_assets WHERE id = ?", image_columns());
        conn.query_row(&query, params![id], scan_image_row)
            .optional()
            .map_err(Into::into)
    }

    pub fn get_image_by_sha(&self, sha: &str) -> Result<Option<ImageAsset>> {
        let conn = self.conn.lock().unwrap();
        let query = format!(
            "SELECT {} FROM image_assets WHERE sha256 = ?",
            image_columns()
        );
        conn.query_row(&query, params![sha], scan_image_row)
            .optional()
            .map_err(Into::into)
    }

    /// 图片最初上传所在的聊天类型（用于保持 VLM 转述仅限群聊）。
    pub fn image_source_kind(&self, id: &str) -> Result<String> {
        let conn = self.conn.lock().unwrap();
        let kind: Option<String> = conn
            .query_row(
                "SELECT s.kind FROM image_assets a
                 JOIN messages m ON m.id = a.source_message_id
                 JOIN sessions s ON s.id = m.session_id
                 WHERE a.id = ?",
                params![id],
                |r| r.get(0),
            )
            .optional()?;
        Ok(kind.unwrap_or_default())
    }

    pub fn queue_image_caption(&self, id: &str) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE image_assets SET status = 'pending_caption', attempts = 0, last_error = '', updated_at = ?
             WHERE id = ? AND status = 'done' AND caption = ''",
            params![now_ms(), id],
        )?;
        Ok(())
    }

    pub fn claim_image_download(&self, id: &str) -> Result<bool> {
        let conn = self.conn.lock().unwrap();
        let n = conn.execute(
            "UPDATE image_assets SET status = 'downloading', updated_at = ? WHERE id = ? AND status = 'pending_download'",
            params![now_ms(), id],
        )?;
        Ok(n > 0)
    }

    pub fn claim_image_caption(&self, id: &str) -> Result<bool> {
        let conn = self.conn.lock().unwrap();
        let n = conn.execute(
            "UPDATE image_assets SET status = 'captioning', updated_at = ? WHERE id = ? AND status = 'pending_caption'",
            params![now_ms(), id],
        )?;
        Ok(n > 0)
    }

    pub fn set_image_downloaded(&self, a: &ImageAsset) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE image_assets SET
                sha256 = ?, phash = ?, dhash = ?, status = ?, local_path = ?, vision_path = ?,
                source_url = ?, mime = ?, width = ?, height = ?, size_bytes = ?, last_error = '', updated_at = ?
             WHERE id = ?",
            params![
                a.sha256,
                a.phash as i64,
                a.dhash as i64,
                a.status,
                a.local_path,
                a.vision_path,
                a.source_url,
                a.mime,
                a.width,
                a.height,
                a.size_bytes,
                now_ms(),
                a.id
            ],
        )?;
        Ok(())
    }

    pub fn set_image_duplicate(
        &self,
        id: &str,
        canonical_id: &str,
        is_sticker: bool,
    ) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        let sticker = if is_sticker { 1 } else { 0 };
        conn.execute(
            "UPDATE image_assets SET status = 'duplicate', canonical_id = ?, sticker = ?, local_path = '', vision_path = '', updated_at = ? WHERE id = ?",
            params![canonical_id, sticker, now_ms(), id],
        )?;
        if is_sticker {
            conn.execute(
                "UPDATE image_assets SET sticker = 1, updated_at = ? WHERE id = ? AND sticker = 0",
                params![now_ms(), canonical_id],
            )?;
        }
        Ok(())
    }

    pub fn set_image_source_url(&self, id: &str, url: &str) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE image_assets SET source_url = ?, updated_at = ? WHERE id = ?",
            params![url, now_ms(), id],
        )?;
        Ok(())
    }

    pub fn set_image_caption(&self, id: &str, caption: &str, model_name: &str) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE image_assets SET status = 'done', caption = ?, caption_model = ?, last_error = '', updated_at = ?
             WHERE id = ?",
            params![caption, model_name, now_ms(), id],
        )?;
        Ok(())
    }

    pub fn requeue_image(&self, id: &str) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE image_assets SET status = 'pending_caption', attempts = 0, last_error = '', updated_at = ?
             WHERE id = ? AND status = 'failed'",
            params![now_ms(), id],
        )?;
        Ok(())
    }

    pub fn requeue_image_caption(&self, id: &str) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE image_assets SET status = 'pending_caption', updated_at = ? WHERE id = ? AND status = 'captioning'",
            params![now_ms(), id],
        )?;
        Ok(())
    }

    pub fn set_image_failed(&self, id: &str, reason: &str) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE image_assets SET status = 'failed', last_error = ?, updated_at = ? WHERE id = ?",
            params![reason, now_ms(), id],
        )?;
        Ok(())
    }

    pub fn increment_image_attempts(&self, id: &str) -> Result<i32> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE image_assets SET attempts = attempts + 1, updated_at = ? WHERE id = ?",
            params![now_ms(), id],
        )?;
        let n: i32 = conn.query_row(
            "SELECT attempts FROM image_assets WHERE id = ?",
            params![id],
            |r| r.get(0),
        )?;
        Ok(n)
    }

    pub fn list_image_ids_by_status(&self, status: &str, limit: i64) -> Result<Vec<String>> {
        let limit = if limit <= 0 { 1000 } else { limit };
        let conn = self.conn.lock().unwrap();
        let mut stmt = conn
            .prepare("SELECT id FROM image_assets WHERE status = ? ORDER BY created_at LIMIT ?")?;
        let rows = stmt.query_map(params![status, limit], |r| r.get::<_, String>(0))?;
        let mut out = Vec::new();
        for row in rows {
            out.push(row?);
        }
        Ok(out)
    }

    /// 崩溃中断的任务恢复为可运行。
    pub fn reset_images_in_flight(&self) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE image_assets SET status = 'pending_download', updated_at = ? WHERE status = 'downloading'",
            params![now_ms()],
        )?;
        conn.execute(
            "UPDATE image_assets SET status = 'pending_caption', updated_at = ? WHERE status = 'captioning'",
            params![now_ms()],
        )?;
        Ok(())
    }

    pub fn list_hash_candidates(&self, since: i64, limit: i64) -> Result<Vec<ImageAsset>> {
        let limit = if limit <= 0 { 5000 } else { limit };
        let conn = self.conn.lock().unwrap();
        let query = format!(
            "SELECT {} FROM image_assets
             WHERE canonical_id IS NULL AND phash IS NOT NULL AND status <> 'failed' AND created_at >= ?
             ORDER BY created_at DESC LIMIT ?",
            image_columns()
        );
        let mut stmt = conn.prepare(&query)?;
        let rows = stmt.query_map(params![since, limit], scan_image_row)?;
        let mut out = Vec::new();
        for row in rows {
            out.push(row?);
        }
        Ok(out)
    }

    pub fn list_images_by_ids(
        &self,
        ids: &[String],
    ) -> Result<std::collections::HashMap<String, ImageAsset>> {
        let mut out = std::collections::HashMap::new();
        for id in ids {
            if let Some(a) = self.get_image(id)? {
                out.insert(id.clone(), a);
            }
        }
        Ok(out)
    }

    // ------------------------------------------------------------------
    // Tasks
    // ------------------------------------------------------------------

    /// 插入一个已经进入运行态的任务（只为有空闲 worker 槽位时派发）。
    pub fn create_task(&self, t: &mut Task) -> Result<()> {
        if t.created_at == 0 {
            t.created_at = now_ms();
        }
        if t.status.is_empty() {
            t.status = model::TASK_RUNNING.to_string();
        }
        if t.started_at == 0 {
            t.started_at = t.created_at;
        }
        let artifacts = serde_json::to_string(&t.artifacts)?;
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "INSERT INTO tasks(
                id, session_id, title, instructions, status, artifacts,
                schedule_id, scheduled_for, report_at, created_at, started_at)
             VALUES(?,?,?,?,?,?,?,?,?,?,?)",
            params![
                t.id,
                t.session_id,
                t.title,
                t.instructions,
                t.status,
                artifacts,
                t.schedule_id,
                t.scheduled_for,
                t.report_at,
                t.created_at,
                t.started_at
            ],
        )?;
        Ok(())
    }

    pub fn finish_task(
        &self,
        id: &str,
        status: &str,
        result: &str,
        err_text: &str,
        artifacts: &[String],
    ) -> Result<()> {
        let body = serde_json::to_string(artifacts)?;
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE tasks SET status = ?, result = ?, error = ?, artifacts = ?, finished_at = ? WHERE id = ?",
            params![status, result, err_text, body, now_ms(), id],
        )?;
        Ok(())
    }

    /// 恢复空闲的 worker，保留 transcript 与工作区。
    pub fn resume_task(&self, id: &str) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        let n = conn.execute(
            "UPDATE tasks
             SET status = 'running', result = '', error = '', artifacts = '[]',
                 finished_at = 0, reported_at = 0,
                 interruption_notice_at = 0, abnormal_notified_at = 0
             WHERE id = ? AND status <> 'running'",
            params![id],
        )?;
        if n == 0 {
            return Err(anyhow!("task {} is not resumable", id));
        }
        Ok(())
    }

    pub fn get_task(&self, id: &str) -> Result<Option<Task>> {
        let conn = self.conn.lock().unwrap();
        let query = format!("SELECT {} FROM tasks WHERE id = ?", task_columns());
        conn.query_row(&query, params![id], scan_task_row)
            .optional()
            .map_err(Into::into)
    }

    pub fn mark_task_reported(&self, id: &str, at: i64) -> Result<()> {
        let at = if at == 0 { now_ms() } else { at };
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE tasks SET reported_at = ? WHERE id = ?",
            params![at, id],
        )?;
        Ok(())
    }

    pub fn list_due_task_reports(&self, now: i64, limit: i64) -> Result<Vec<Task>> {
        let limit = if limit <= 0 { 20 } else { limit };
        let conn = self.conn.lock().unwrap();
        let query = format!(
            "SELECT {} FROM tasks
             WHERE schedule_id <> '' AND reported_at = 0 AND status <> 'running'
               AND (report_at = 0 OR report_at <= ?)
             ORDER BY CASE WHEN report_at = 0 THEN finished_at ELSE report_at END, rowid
             LIMIT ?",
            task_columns()
        );
        let mut stmt = conn.prepare(&query)?;
        let rows = stmt.query_map(params![now, limit], scan_task_row)?;
        let mut out = Vec::new();
        for row in rows {
            out.push(row?);
        }
        Ok(out)
    }

    pub fn list_tasks(&self, session_id: &str, limit: i64) -> Result<Vec<Task>> {
        let limit = if limit <= 0 { 5 } else { limit };
        let conn = self.conn.lock().unwrap();
        let query = format!(
            "SELECT {} FROM tasks WHERE session_id = ?
             ORDER BY CASE status WHEN 'running' THEN 0 ELSE 1 END, created_at DESC, rowid DESC LIMIT ?",
            task_columns()
        );
        let mut stmt = conn.prepare(&query)?;
        let rows = stmt.query_map(params![session_id, limit], scan_task_row)?;
        let mut out = Vec::new();
        for row in rows {
            out.push(row?);
        }
        Ok(out)
    }

    /// 启动时调用：进程退出时仍在 running 的任务标记为 abnormal。
    pub fn mark_running_tasks_abnormal(&self) -> Result<i64> {
        let conn = self.conn.lock().unwrap();
        let n = conn.execute(
            "UPDATE tasks SET status = 'abnormal', error = 'Mebot exited while the task was running', finished_at = ? WHERE status = 'running'",
            params![now_ms()],
        )?;
        Ok(n as i64)
    }

    pub fn list_abnormal_tasks(&self) -> Result<Vec<Task>> {
        let conn = self.conn.lock().unwrap();
        let query = format!(
            "SELECT {} FROM tasks WHERE status = 'abnormal' ORDER BY finished_at, rowid",
            task_columns()
        );
        let mut stmt = conn.prepare(&query)?;
        let rows = stmt.query_map([], scan_task_row)?;
        let mut out = Vec::new();
        for row in rows {
            out.push(row?);
        }
        Ok(out)
    }

    pub fn mark_task_interruption_notice(&self, id: &str, at: i64) -> Result<()> {
        let at = if at == 0 { now_ms() } else { at };
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE tasks SET interruption_notice_at = ? WHERE id = ?",
            params![at, id],
        )?;
        Ok(())
    }

    pub fn mark_task_abnormal_notified(&self, id: &str, at: i64) -> Result<()> {
        let at = if at == 0 { now_ms() } else { at };
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE tasks SET abnormal_notified_at = ?, reported_at = CASE WHEN schedule_id <> '' THEN ? ELSE reported_at END WHERE id = ?",
            params![at, at, id],
        )?;
        Ok(())
    }

    // ------------------------------------------------------------------
    // Scheduled tasks
    // ------------------------------------------------------------------

    pub fn create_scheduled_task(&self, t: &mut ScheduledTask) -> Result<()> {
        let now = now_ms();
        if t.created_at == 0 {
            t.created_at = now;
        }
        if t.updated_at == 0 {
            t.updated_at = now;
        }
        let weekdays = serde_json::to_string(&t.weekdays)?;
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "INSERT INTO scheduled_tasks(
                id, session_id, title, instructions, kind, time_of_day, weekdays,
                once_at, interval_seconds, report_delay_seconds, enabled,
                next_run_at, last_run_at, last_task_id, last_error, created_at, updated_at)
             VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
            params![
                t.id,
                t.session_id,
                t.title,
                t.instructions,
                t.kind,
                t.time_of_day,
                weekdays,
                t.once_at,
                t.interval_seconds,
                t.report_delay_seconds,
                t.enabled as i64,
                t.next_run_at,
                t.last_run_at,
                t.last_task_id,
                t.last_error,
                t.created_at,
                t.updated_at
            ],
        )?;
        Ok(())
    }

    pub fn update_scheduled_task(&self, t: &mut ScheduledTask) -> Result<()> {
        let weekdays = serde_json::to_string(&t.weekdays)?;
        t.updated_at = now_ms();
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE scheduled_tasks SET
                title = ?, instructions = ?, kind = ?, time_of_day = ?, weekdays = ?,
                once_at = ?, interval_seconds = ?, report_delay_seconds = ?, enabled = ?,
                next_run_at = ?, last_run_at = ?, last_task_id = ?, last_error = ?, updated_at = ?
             WHERE id = ?",
            params![
                t.title,
                t.instructions,
                t.kind,
                t.time_of_day,
                weekdays,
                t.once_at,
                t.interval_seconds,
                t.report_delay_seconds,
                t.enabled as i64,
                t.next_run_at,
                t.last_run_at,
                t.last_task_id,
                t.last_error,
                t.updated_at,
                t.id
            ],
        )?;
        Ok(())
    }

    pub fn delete_scheduled_task(&self, id: &str) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute("DELETE FROM scheduled_tasks WHERE id = ?", params![id])?;
        Ok(())
    }

    pub fn get_scheduled_task(&self, id: &str) -> Result<Option<ScheduledTask>> {
        let conn = self.conn.lock().unwrap();
        let query = format!(
            "SELECT {} FROM scheduled_tasks WHERE id = ?",
            scheduled_columns()
        );
        conn.query_row(&query, params![id], scan_scheduled_row)
            .optional()
            .map_err(Into::into)
    }

    pub fn list_scheduled_tasks(&self, session_id: &str, limit: i64) -> Result<Vec<ScheduledTask>> {
        let limit = if limit <= 0 { 20 } else { limit };
        let conn = self.conn.lock().unwrap();
        let query = format!(
            "SELECT {} FROM scheduled_tasks
             WHERE session_id = ?
             ORDER BY enabled DESC, next_run_at ASC, created_at DESC LIMIT ?",
            scheduled_columns()
        );
        let mut stmt = conn.prepare(&query)?;
        let rows = stmt.query_map(params![session_id, limit], scan_scheduled_row)?;
        let mut out = Vec::new();
        for row in rows {
            out.push(row?);
        }
        Ok(out)
    }

    pub fn list_due_scheduled_tasks(&self, now: i64, limit: i64) -> Result<Vec<ScheduledTask>> {
        let limit = if limit <= 0 { 20 } else { limit };
        let conn = self.conn.lock().unwrap();
        let query = format!(
            "SELECT {} FROM scheduled_tasks
             WHERE enabled = 1 AND next_run_at > 0 AND next_run_at <= ?
             ORDER BY next_run_at ASC, rowid ASC LIMIT ?",
            scheduled_columns()
        );
        let mut stmt = conn.prepare(&query)?;
        let rows = stmt.query_map(params![now, limit], scan_scheduled_row)?;
        let mut out = Vec::new();
        for row in rows {
            out.push(row?);
        }
        Ok(out)
    }

    pub fn advance_scheduled_task(
        &self,
        id: &str,
        next_run_at: i64,
        last_run_at: i64,
        task_id: &str,
        enabled: bool,
    ) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE scheduled_tasks SET
                next_run_at = ?, last_run_at = ?, last_task_id = ?, enabled = ?, last_error = '', updated_at = ?
             WHERE id = ?",
            params![
                next_run_at,
                last_run_at,
                task_id,
                enabled as i64,
                now_ms(),
                id
            ],
        )?;
        Ok(())
    }

    pub fn set_scheduled_task_error(&self, id: &str, message: &str) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE scheduled_tasks SET last_error = ?, updated_at = ? WHERE id = ?",
            params![message, now_ms(), id],
        )?;
        Ok(())
    }

    // ------------------------------------------------------------------
    // Agent runs (debug transcripts)
    // ------------------------------------------------------------------

    pub fn create_agent_run(
        &self,
        id: &str,
        session_id: &str,
        task_id: &str,
        kind: &str,
        model_name: &str,
        started_at: i64,
    ) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "INSERT INTO agent_runs(id, session_id, task_id, kind, model, transcript, status, started_at)
             VALUES(?,?,?,?,?,'[]','running',?)",
            params![id, session_id, task_id, kind, model_name, started_at],
        )?;
        Ok(())
    }

    pub fn finish_agent_run(
        &self,
        id: &str,
        status: &str,
        transcript: &str,
        err_text: &str,
        in_tokens: i32,
        out_tokens: i32,
    ) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE agent_runs SET status = ?, transcript = ?, error = ?, input_tokens = ?, output_tokens = ?, finished_at = ? WHERE id = ?",
            params![status, transcript, err_text, in_tokens, out_tokens, now_ms(), id],
        )?;
        Ok(())
    }

    pub fn save_agent_run_transcript(
        &self,
        id: &str,
        transcript: &str,
        in_tokens: i32,
        out_tokens: i32,
    ) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE agent_runs SET transcript = ?, input_tokens = ?, output_tokens = ? WHERE id = ?",
            params![transcript, in_tokens, out_tokens, id],
        )?;
        Ok(())
    }

    pub fn latest_agent_run(&self, task_id: &str) -> Result<(String, String)> {
        let conn = self.conn.lock().unwrap();
        let row = conn
            .query_row(
                "SELECT id, transcript FROM agent_runs WHERE task_id = ? ORDER BY started_at DESC, rowid DESC LIMIT 1",
                params![task_id],
                |r| Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?)),
            )
            .optional()?;
        Ok(row.unwrap_or_default())
    }

    pub fn add_bash_call(&self, task_id: &str, description: &str, command: &str) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "INSERT INTO task_bash_calls(task_id, description, command, created_at) VALUES(?,?,?,?)",
            params![task_id, description, command, now_ms()],
        )?;
        Ok(())
    }

    /// limit=0 默认最近 20 条；负值返回全部，按从旧到新。
    pub fn list_bash_calls(&self, task_id: &str, limit: i64) -> Result<Vec<BashCall>> {
        let limit = if limit == 0 { 20 } else { limit };
        let conn = self.conn.lock().unwrap();
        let mut query = String::from(
            "SELECT id, task_id, description, command, created_at FROM task_bash_calls WHERE task_id = ? ORDER BY id DESC",
        );
        if limit > 0 {
            query.push_str(&format!(" LIMIT {}", limit));
        }
        let mut stmt = conn.prepare(&query)?;
        let rows = stmt.query_map(params![task_id], |r| {
            Ok(BashCall {
                id: r.get(0)?,
                task_id: r.get(1)?,
                description: r.get(2)?,
                command: r.get(3)?,
                created_at: r.get(4)?,
            })
        })?;
        let mut out = Vec::new();
        for row in rows {
            out.push(row?);
        }
        out.reverse();
        Ok(out)
    }
}

// ---------------------------------------------------------------------------
// Row scanners
// ---------------------------------------------------------------------------

fn get_session_conn(conn: &Connection, id: &str) -> Result<Option<Session>> {
    let row = conn
        .query_row(
            "SELECT id, platform, kind, peer_id, display_name,
                    last_message_at, last_bot_reply_at, created_at, updated_at
             FROM sessions WHERE id = ?",
            params![id],
            |r| {
                Ok(Session {
                    id: r.get(0)?,
                    platform: r.get(1)?,
                    kind: r.get(2)?,
                    peer_id: r.get(3)?,
                    display_name: r.get(4)?,
                    last_message_at: r.get(5)?,
                    last_bot_reply_at: r.get(6)?,
                    created_at: r.get(7)?,
                    updated_at: r.get(8)?,
                })
            },
        )
        .optional()?;
    Ok(row)
}

fn message_columns() -> &'static str {
    "id, session_id, role, sender_id, sender_name, sender_nickname, sender_role, content, platform_message_id, event_time, created_at, raw, reasoning, context_trace, recalled_at, recall_operator_id, recall_operator_name, recall_operator_role"
}

fn scan_message_row(row: &Row<'_>) -> rusqlite::Result<Message> {
    let content: String = row.get(7)?;
    let parts: Vec<Part> = serde_json::from_str(&content).map_err(|e| {
        rusqlite::Error::FromSqlConversionFailure(7, rusqlite::types::Type::Text, Box::new(e))
    })?;
    let sender_id: Option<i64> = row.get(3)?;
    let platform_id: Option<i64> = row.get(8)?;
    let operator_id: Option<i64> = row.get(15)?;
    Ok(Message {
        id: row.get(0)?,
        session_id: row.get(1)?,
        role: row.get(2)?,
        sender_id,
        sender_name: row.get(4)?,
        sender_nickname: row.get(5)?,
        sender_role: row.get(6)?,
        parts,
        platform_message_id: platform_id,
        event_time: row.get(9)?,
        created_at: row.get(10)?,
        raw: row.get(11)?,
        reasoning: row.get(12)?,
        context_trace: row.get(13)?,
        recalled_at: row.get(14)?,
        recall_operator_id: operator_id.unwrap_or(0),
        recall_operator_name: row.get(16)?,
        recall_operator_role: row.get(17)?,
    })
}

fn image_columns() -> &'static str {
    "id, sha256, phash, dhash, canonical_id, status, local_path, vision_path,
     source_url, source_message_id, mime, width, height, size_bytes, caption, caption_model,
     attempts, last_error, created_at, updated_at, sticker"
}

fn scan_image_row(row: &Row<'_>) -> rusqlite::Result<ImageAsset> {
    let sha: Option<String> = row.get(1)?;
    let phash: Option<i64> = row.get(2)?;
    let dhash: Option<i64> = row.get(3)?;
    let canonical: Option<String> = row.get(4)?;
    let sticker: i64 = row.get(20)?;
    Ok(ImageAsset {
        id: row.get(0)?,
        sha256: sha.unwrap_or_default(),
        phash: phash.map(|v| v as u64).unwrap_or(0),
        dhash: dhash.map(|v| v as u64).unwrap_or(0),
        has_hashes: phash.is_some(),
        canonical_id: canonical.unwrap_or_default(),
        status: row.get(5)?,
        local_path: row.get(6)?,
        vision_path: row.get(7)?,
        source_url: row.get(8)?,
        source_message_id: row.get(9)?,
        mime: row.get(10)?,
        width: row.get(11)?,
        height: row.get(12)?,
        size_bytes: row.get(13)?,
        caption: row.get(14)?,
        caption_model: row.get(15)?,
        attempts: row.get(16)?,
        last_error: row.get(17)?,
        created_at: row.get(18)?,
        updated_at: row.get(19)?,
        is_sticker: sticker != 0,
    })
}

fn task_columns() -> &'static str {
    "id, session_id, title, instructions, status, result, error, artifacts,
     schedule_id, scheduled_for, report_at, reported_at,
     created_at, started_at, finished_at, interruption_notice_at, abnormal_notified_at"
}

fn scan_task_row(row: &Row<'_>) -> rusqlite::Result<Task> {
    let artifacts: String = row.get(7)?;
    let parsed: Vec<String> = if artifacts.is_empty() {
        Vec::new()
    } else {
        serde_json::from_str(&artifacts).unwrap_or_default()
    };
    Ok(Task {
        id: row.get(0)?,
        session_id: row.get(1)?,
        title: row.get(2)?,
        instructions: row.get(3)?,
        status: row.get(4)?,
        result: row.get(5)?,
        error: row.get(6)?,
        artifacts: parsed,
        schedule_id: row.get(8)?,
        scheduled_for: row.get(9)?,
        report_at: row.get(10)?,
        reported_at: row.get(11)?,
        created_at: row.get(12)?,
        started_at: row.get(13)?,
        finished_at: row.get(14)?,
        interruption_notice_at: row.get(15)?,
        abnormal_notified_at: row.get(16)?,
    })
}

fn scheduled_columns() -> &'static str {
    "id, session_id, title, instructions, kind, time_of_day,
     weekdays, once_at, interval_seconds, report_delay_seconds, enabled,
     next_run_at, last_run_at, last_task_id, last_error, created_at, updated_at"
}

fn scan_scheduled_row(row: &Row<'_>) -> rusqlite::Result<ScheduledTask> {
    let weekdays: String = row.get(6)?;
    let parsed: Vec<i64> = if weekdays.is_empty() {
        Vec::new()
    } else {
        serde_json::from_str(&weekdays).unwrap_or_default()
    };
    Ok(ScheduledTask {
        id: row.get(0)?,
        session_id: row.get(1)?,
        title: row.get(2)?,
        instructions: row.get(3)?,
        kind: row.get(4)?,
        time_of_day: row.get(5)?,
        weekdays: parsed,
        once_at: row.get(7)?,
        interval_seconds: row.get(8)?,
        report_delay_seconds: row.get(9)?,
        enabled: row.get::<_, i64>(10)? != 0,
        next_run_at: row.get(11)?,
        last_run_at: row.get(12)?,
        last_task_id: row.get(13)?,
        last_error: row.get(14)?,
        created_at: row.get(15)?,
        updated_at: row.get(16)?,
    })
}
