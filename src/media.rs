//! 下载聊天图片、计算感知哈希、去重并用 VLM 转述。

use crate::config::ImageConfig;
use crate::imagehash;
use crate::llm::{self, Client as LlmClient, Request as LlmRequest};
use crate::model::{self, ImageAsset};
use crate::onebot::{self, OneBotApi};
use crate::store::Store;
use crate::util::{now_ms, truncate};
use image::codecs::jpeg::JpegEncoder;
use image::imageops::FilterType;
use image::{DynamicImage, ImageReader};
use sha2::{Digest, Sha256};
use std::collections::HashSet;
use std::fs;
use std::io::Cursor;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;
use tokio::sync::mpsc;
use tokio::task::JoinHandle;
use tokio_util::sync::CancellationToken;
use tracing::{error, info, warn};

pub struct Pipeline {
    store: Arc<Store>,
    cfg: ImageConfig,
    media_dir: PathBuf,
    vlm: Option<Arc<LlmClient>>,
    api: Arc<dyn OneBotApi>,
    http: reqwest::Client,
    download_tx: mpsc::Sender<String>,
    download_rx: Mutex<Option<mpsc::Receiver<String>>>,
    caption_tx: mpsc::Sender<String>,
    caption_rx: Mutex<Option<mpsc::Receiver<String>>>,
    queued: Mutex<HashSet<String>>,
    registry: Mutex<()>,
    token: CancellationToken,
    started: AtomicBool,
    handles: Mutex<Vec<JoinHandle<()>>>,
}

impl Pipeline {
    pub fn new(
        store: Arc<Store>,
        cfg: ImageConfig,
        media_dir: PathBuf,
        vlm: Option<Arc<LlmClient>>,
        api: Arc<dyn OneBotApi>,
    ) -> Arc<Self> {
        let timeout_ms = if cfg.download_timeout.0 <= 0 {
            30_000
        } else {
            cfg.download_timeout.0
        };
        let http = reqwest::Client::builder()
            .timeout(Duration::from_millis(timeout_ms as u64))
            .build()
            .unwrap_or_else(|_| reqwest::Client::new());
        let (download_tx, download_rx) = mpsc::channel(256);
        let (caption_tx, caption_rx) = mpsc::channel(256);
        Arc::new(Self {
            store,
            cfg,
            media_dir,
            vlm,
            api,
            http,
            download_tx,
            download_rx: Mutex::new(Some(download_rx)),
            caption_tx,
            caption_rx: Mutex::new(Some(caption_rx)),
            queued: Mutex::new(HashSet::new()),
            registry: Mutex::new(()),
            token: CancellationToken::new(),
            started: AtomicBool::new(false),
            handles: Mutex::new(Vec::new()),
        })
    }

    /// 启动下载/转述 worker，并恢复上次运行遗留的任务。
    pub fn start(self: &Arc<Self>) {
        if self.started.swap(true, Ordering::SeqCst) {
            return;
        }
        let me = self.clone();
        let handle = tokio::spawn(async move {
            me.requeue_pending().await;
        });
        self.handles.lock().unwrap().push(handle);
        if let Some(rx) = self.download_rx.lock().unwrap().take() {
            let rx = Arc::new(tokio::sync::Mutex::new(rx));
            for _ in 0..2 {
                let me = self.clone();
                let rx = rx.clone();
                let handle = tokio::spawn(async move {
                    loop {
                        let id = {
                            let mut guard = rx.lock().await;
                            tokio::select! {
                                _ = me.token.cancelled() => break,
                                v = guard.recv() => v,
                            }
                        };
                        let Some(id) = id else { break };
                        me.unqueue("d:", &id);
                        me.process_download(&id).await;
                    }
                });
                self.handles.lock().unwrap().push(handle);
            }
        }
        if self.caption_enabled() {
            if let Some(rx) = self.caption_rx.lock().unwrap().take() {
                let rx = Arc::new(tokio::sync::Mutex::new(rx));
                let workers = self.cfg.caption.concurrency.max(1) as usize;
                for _ in 0..workers {
                    let me = self.clone();
                    let rx = rx.clone();
                    let handle = tokio::spawn(async move {
                        loop {
                            let id = {
                                let mut guard = rx.lock().await;
                                tokio::select! {
                                    _ = me.token.cancelled() => break,
                                    v = guard.recv() => v,
                                }
                            };
                            let Some(id) = id else { break };
                            me.unqueue("c:", &id);
                            me.process_caption(&id).await;
                        }
                    });
                    self.handles.lock().unwrap().push(handle);
                }
            }
        }
        info!(dir = %self.media_dir.display(), "media pipeline started");
    }

    pub async fn close(&self) {
        self.token.cancel();
        let handles: Vec<JoinHandle<()>> = {
            let mut h = self.handles.lock().unwrap();
            h.drain(..).collect()
        };
        for h in handles {
            let _ = h.await;
        }
    }

    fn caption_enabled(&self) -> bool {
        self.cfg.caption.enabled && self.vlm.is_some()
    }

    fn enqueue(&self, key_prefix: &str, queue: &mpsc::Sender<String>, id: &str) {
        let key = format!("{}{}", key_prefix, id);
        {
            let mut queued = self.queued.lock().unwrap();
            if queued.contains(&key) {
                return;
            }
            queued.insert(key.clone());
        }
        if queue.try_send(id.to_string()).is_err() {
            self.queued.lock().unwrap().remove(&key);
            warn!(id, "media queue full; dropping job");
        }
    }

    fn unqueue(&self, prefix: &str, id: &str) {
        self.queued
            .lock()
            .unwrap()
            .remove(&format!("{}{}", prefix, id));
    }

    pub fn enqueue_download(&self, id: &str) {
        self.enqueue("d:", &self.download_tx, id);
    }

    pub fn enqueue_caption(&self, id: &str) {
        if !self.caption_enabled() {
            return;
        }
        self.enqueue("c:", &self.caption_tx, id);
    }

    async fn requeue_pending(&self) {
        match self
            .store
            .list_image_ids_by_status(model::IMAGE_PENDING_DOWNLOAD, 2000)
        {
            Ok(ids) => {
                for id in ids {
                    self.enqueue_download(&id);
                }
            }
            Err(e) => error!(error = %e, "list pending downloads"),
        }
        if self.caption_enabled() {
            match self
                .store
                .list_image_ids_by_status(model::IMAGE_PENDING_CAPTION, 2000)
            {
                Ok(ids) => {
                    for id in ids {
                        match self.store.image_source_kind(&id) {
                            Ok(kind) if kind == model::CHAT_GROUP => self.enqueue_caption(&id),
                            Ok(_) => {
                                let _ = self.store.set_image_caption(&id, "", "");
                            }
                            Err(e) => error!(id, error = %e, "resolve pending caption source"),
                        }
                    }
                }
                Err(e) => error!(error = %e, "list pending captions"),
            }
        }
    }

    async fn process_download(&self, id: &str) {
        match self.store.claim_image_download(id) {
            Ok(true) => {}
            Ok(false) => return,
            Err(e) => {
                error!(id, error = %e, "claim image download");
                return;
            }
        }
        let Some(mut a) = (match self.store.get_image(id) {
            Ok(a) => a,
            Err(e) => {
                error!(id, error = %e, "load image");
                return;
            }
        }) else {
            error!(id, "load image: not found");
            return;
        };
        if a.source_url.is_empty() {
            let _ = self.store.set_image_failed(id, "image has no URL");
            return;
        }
        let mut fetched = self.fetch_with_retry(&a.source_url).await;
        if fetched.is_err() {
            if let Some(refreshed) = self.refresh_url(&a).await {
                a.source_url = refreshed.clone();
                fetched = self.fetch_with_retry(&refreshed).await;
            }
        }
        let (data, mime) = match fetched {
            Ok(v) => v,
            Err(e) => {
                if self.token.is_cancelled() {
                    return;
                }
                warn!(id, error = %e, "download image failed");
                let _ = self.store.set_image_failed(id, &truncate(&e, 500));
                return;
            }
        };
        let sha_hex = hex::encode(Sha256::digest(&data));
        let kind = self.store.image_source_kind(id).unwrap_or_default();
        let caption_group = self.caption_enabled() && kind == model::CHAT_GROUP;

        let _guard = self.registry.lock().unwrap();
        match self.store.get_image_by_sha(&sha_hex) {
            Ok(Some(existing)) if existing.id != id => {
                let _ = self
                    .store
                    .set_image_duplicate(id, &existing.id, a.is_sticker);
                if caption_group {
                    if existing.status == model::IMAGE_FAILED {
                        if self.store.requeue_image(&existing.id).is_ok() {
                            self.enqueue_caption(&existing.id);
                        }
                    } else if existing.status == model::IMAGE_DONE
                        && existing.caption.is_empty()
                        && self.store.queue_image_caption(&existing.id).is_ok()
                    {
                        self.enqueue_caption(&existing.id);
                    }
                }
                return;
            }
            Ok(_) => {}
            Err(e) => error!(id, error = %e, "lookup image by sha"),
        }

        let dims = match image_dimensions(&data) {
            Ok(d) => d,
            Err(e) => {
                let _ = self
                    .store
                    .set_image_failed(id, &format!("unsupported image: {}", truncate(&e, 300)));
                return;
            }
        };
        if dims.0 == 0 || dims.1 == 0 || (dims.0 as i64) * (dims.1 as i64) > 40_000_000 {
            let _ = self.store.set_image_failed(
                id,
                &format!("image dimensions too large: {}x{}", dims.0, dims.1),
            );
            return;
        }
        let (hash, width, height) = match imagehash::decode(&data) {
            Ok(v) => v,
            Err(e) => {
                let _ = self
                    .store
                    .set_image_failed(id, &format!("unsupported image: {}", truncate(&e, 300)));
                return;
            }
        };
        if let Some(best) = self.find_near_duplicate(&hash) {
            let _ = self.store.set_image_duplicate(id, &best.id, a.is_sticker);
            return;
        }
        let media_root = self.media_dir.join("images");
        let (local, vision) = match self.save(&media_root, id, &data, &mime) {
            Ok(v) => v,
            Err(e) => {
                let _ = self
                    .store
                    .set_image_failed(id, &format!("save image: {}", truncate(&e, 300)));
                return;
            }
        };
        a.sha256 = sha_hex;
        a.phash = hash.phash;
        a.dhash = hash.dhash;
        a.has_hashes = true;
        a.status = if caption_group {
            model::IMAGE_PENDING_CAPTION.to_string()
        } else {
            model::IMAGE_DONE.to_string()
        };
        a.local_path = local.to_string_lossy().to_string();
        a.vision_path = vision.to_string_lossy().to_string();
        a.mime = mime;
        a.width = width as i32;
        a.height = height as i32;
        a.size_bytes = data.len() as i64;
        if let Err(e) = self.store.set_image_downloaded(&a) {
            error!(id, error = %e, "save image metadata");
            return;
        }
        if a.status == model::IMAGE_PENDING_CAPTION {
            self.enqueue_caption(id);
        }
    }

    fn find_near_duplicate(&self, hash: &model::ImageHash) -> Option<ImageAsset> {
        let since = now_ms() - self.cfg.dedup.window.0;
        let candidates = match self
            .store
            .list_hash_candidates(since, self.cfg.dedup.candidates as i64)
        {
            Ok(c) => c,
            Err(e) => {
                warn!(error = %e, "list hash candidates");
                return None;
            }
        };
        let mut best: Option<ImageAsset> = None;
        let mut best_score = i64::MAX;
        for c in candidates {
            if !c.has_hashes {
                continue;
            }
            let pd = imagehash::distance(c.phash, hash.phash) as i64;
            let dd = imagehash::distance(c.dhash, hash.dhash) as i64;
            if pd <= self.cfg.dedup.phash_distance as i64
                && dd <= self.cfg.dedup.dhash_distance as i64
            {
                let score = pd + dd;
                if score < best_score {
                    best_score = score;
                    best = Some(c);
                }
            }
        }
        best
    }

    async fn fetch_with_retry(&self, url: &str) -> Result<(Vec<u8>, String), String> {
        let mut last_err = String::new();
        for attempt in 0..3u64 {
            if attempt > 0 {
                tokio::select! {
                    _ = self.token.cancelled() => return Err("canceled".to_string()),
                    _ = tokio::time::sleep(Duration::from_secs(attempt)) => {}
                }
            }
            let fetched = tokio::select! {
                _ = self.token.cancelled() => return Err("canceled".to_string()),
                v = self.fetch(url) => v,
            };
            match fetched {
                Ok(v) => return Ok(v),
                Err(e) => last_err = e,
            }
        }
        Err(last_err)
    }

    async fn fetch(&self, url: &str) -> Result<(Vec<u8>, String), String> {
        if !url.starts_with("http://") && !url.starts_with("https://") {
            return Err("unsupported image URL scheme".to_string());
        }
        let resp = self
            .http
            .get(url)
            .header("User-Agent", "Mebot/1.0")
            .send()
            .await
            .map_err(|e| e.to_string())?;
        let status = resp.status();
        if status.as_u16() != 200 {
            return Err(format!(
                "image server returned {} {}",
                status.as_u16(),
                status.canonical_reason().unwrap_or("")
            ));
        }
        let max_bytes = if self.cfg.max_bytes <= 0 {
            20 << 20
        } else {
            self.cfg.max_bytes
        } as usize;
        let mut data = Vec::new();
        let mut stream = resp.bytes_stream();
        use futures_util::StreamExt;
        while let Some(chunk) = stream.next().await {
            let chunk = chunk.map_err(|e| e.to_string())?;
            if data.len() + chunk.len() > max_bytes {
                return Err(format!("image exceeds {} bytes", max_bytes));
            }
            data.extend_from_slice(&chunk);
        }
        let mime = detect_image_mime(&data);
        if !mime.starts_with("image/") {
            return Err(format!("unexpected content type {:?}", mime));
        }
        Ok((data, mime.to_string()))
    }

    fn save(
        &self,
        media_root: &Path,
        id: &str,
        data: &[u8],
        mime: &str,
    ) -> Result<(PathBuf, PathBuf), String> {
        let now = chrono::Local::now();
        let dir = media_root
            .join(now.format("%Y").to_string())
            .join(now.format("%m").to_string());
        fs::create_dir_all(&dir).map_err(|e| e.to_string())?;
        let ext = extension_for_mime(mime);
        let local = dir.join(format!("{}{}", id, ext));
        fs::write(&local, data).map_err(|e| e.to_string())?;
        let vision = dir.join(format!("{}_vision.jpg", id));
        match self.make_vision(&local, &vision) {
            Ok(()) => Ok((local, vision)),
            Err(_) => Ok((local.clone(), local)),
        }
    }

    fn make_vision(&self, src: &Path, dst: &Path) -> Result<(), String> {
        let img = image::open(src).map_err(|e| e.to_string())?;
        let (mut w, mut h) = (img.width(), img.height());
        let max_edge = if self.cfg.caption.vision_max_edge <= 0 {
            1568
        } else {
            self.cfg.caption.vision_max_edge as u32
        };
        if w > max_edge || h > max_edge {
            let scale = (max_edge as f64 / w as f64).min(max_edge as f64 / h as f64);
            w = ((w as f64 * scale) as u32).max(1);
            h = ((h as f64 * scale) as u32).max(1);
        }
        let resized = img.resize_exact(w, h, FilterType::CatmullRom);
        let rgb = DynamicImage::ImageRgb8(resized.to_rgb8());
        let file = fs::File::create(dst).map_err(|e| e.to_string())?;
        let mut encoder = JpegEncoder::new_with_quality(file, 85);
        encoder.encode_image(&rgb).map_err(|e| e.to_string())?;
        Ok(())
    }

    async fn process_caption(&self, id: &str) {
        let Some(vlm) = self.vlm.clone() else {
            return;
        };
        if !self.cfg.caption.enabled {
            return;
        }
        match self.store.claim_image_caption(id) {
            Ok(true) => {}
            Ok(false) => return,
            Err(e) => {
                error!(id, error = %e, "claim image caption");
                return;
            }
        }
        let Some(a) = self.store.get_image(id).ok().flatten() else {
            return;
        };
        let path = if a.vision_path.is_empty() {
            a.local_path.clone()
        } else {
            a.vision_path.clone()
        };
        let data = match fs::read(&path) {
            Ok(d) => d,
            Err(e) => {
                let _ = self
                    .store
                    .set_image_failed(id, &format!("read image for caption: {}", e));
                return;
            }
        };
        let mime = if path == a.local_path || a.vision_path.is_empty() {
            if !a.mime.is_empty() {
                a.mime.clone()
            } else {
                "image/jpeg".to_string()
            }
        } else {
            "image/jpeg".to_string()
        };
        let attempts = self.store.increment_image_attempts(id).unwrap_or(0);
        let req = LlmRequest {
            messages: vec![llm::user_with_images(
                self.caption_prompt(a.is_sticker),
                &[llm::data_url(&mime, &data)],
            )],
            tools: Vec::new(),
        };
        let resp = tokio::select! {
            _ = self.token.cancelled() => return,
            r = vlm.complete(req) => r,
        };
        match resp {
            Ok(resp) => {
                let mut caption = resp.content.trim().to_string();
                if caption.is_empty() {
                    caption = model::UNAVAILABLE_PLACEHOLDER.to_string();
                }
                let _ = self.store.set_image_caption(id, &caption, vlm.model());
            }
            Err(e) => {
                if attempts <= self.cfg.caption.retries {
                    warn!(id, attempt = attempts, error = %e, "vlm caption failed; retrying");
                    if self.store.requeue_image_caption(id).is_ok() {
                        self.enqueue_caption(id);
                    }
                } else {
                    let _ = self
                        .store
                        .set_image_failed(id, &format!("vlm: {}", truncate(&e.to_string(), 500)));
                }
            }
        }
    }

    fn caption_prompt(&self, is_sticker: bool) -> String {
        let custom = self.cfg.caption.prompt.trim();
        if !custom.is_empty() {
            if is_sticker {
                return format!(
                    "{}\n\n这次要转述的是 QQ 聊天表情包（贴纸/梗图），不是普通照片。请在转述中先给它定性，再给出3到5个简短标签，然后描述画面和文字。",
                    custom
                );
            }
            return format!("{}\n\n这次要转述的是普通聊天图片，不是表情包。", custom);
        }
        if is_sticker {
            return "这是一张 QQ 聊天表情包（贴纸/梗图），不是普通照片。请用中文输出一行转述，不要换行，总字数不超过200字，并按以下顺序写：\n定性：用一句话判断它的情绪和用途，例如搞笑吐槽、卖萌、嘲讽、无语、惊讶、庆祝、安慰或抽象。\n标签：给出3到5个简短标签，用顿号分隔，覆盖情绪、主体、梗或使用场景。\n画面：客观描述画面主体、可读文字和它表达的意思。\n不要编造看不清的内容；纯文字表情包就如实说明文字。".to_string();
        }
        "这是一张普通聊天图片，不是表情包。请用中文客观描述这张图片，保留图中可读文字，说明主体、场景和细节，不超过200字。".to_string()
    }

    async fn refresh_url(&self, a: &ImageAsset) -> Option<String> {
        if a.source_message_id == 0 {
            return None;
        }
        let msg = self.store.get_message(a.source_message_id).ok().flatten()?;
        let platform_id = msg.platform_message_id?;
        let raw = self.api.get_message(platform_id).await.ok()?;
        let urls = onebot::parse_message_image_urls(&raw);
        let url = urls.into_iter().next()?;
        let _ = self.store.set_image_source_url(&a.id, &url);
        Some(url)
    }
}

fn image_dimensions(data: &[u8]) -> Result<(u32, u32), String> {
    let reader = ImageReader::new(Cursor::new(data))
        .with_guessed_format()
        .map_err(|e| e.to_string())?;
    reader.into_dimensions().map_err(|e| e.to_string())
}

fn extension_for_mime(mime: &str) -> &'static str {
    match mime {
        "image/jpeg" => ".jpg",
        "image/png" => ".png",
        "image/gif" => ".gif",
        "image/webp" => ".webp",
        "image/bmp" => ".bmp",
        _ => ".img",
    }
}

fn detect_image_mime(data: &[u8]) -> &'static str {
    if data.starts_with(b"\x89PNG\r\n\x1a\n") {
        return "image/png";
    }
    if data.starts_with(&[0xFF, 0xD8, 0xFF]) {
        return "image/jpeg";
    }
    if data.starts_with(b"GIF87a") || data.starts_with(b"GIF89a") {
        return "image/gif";
    }
    if data.len() >= 12 && &data[0..4] == b"RIFF" && &data[8..12] == b"WEBP" {
        return "image/webp";
    }
    if data.starts_with(b"BM") {
        return "image/bmp";
    }
    "application/octet-stream"
}
