//! 私聊收到的文件在入库前下载到本地。

use super::*;
use std::path::{Path, PathBuf};
use tokio::io::AsyncWriteExt;
use uuid::Uuid;

impl App {
    /// 在入库前下载私聊文件，让 agent 看到真实本地路径；群文件只保留占位文本。
    pub(super) async fn download_incoming_files(&self, p: &mut Parsed) {
        let refs = p.files.clone();
        for r in refs {
            if r.part_index >= p.parts.len() {
                continue;
            }
            let part = &mut p.parts[r.part_index];
            if r.url.is_empty() {
                part.text = model::UNAVAILABLE_PLACEHOLDER.to_string();
                continue;
            }
            if r.size > self.cfg.agent.max_download_bytes {
                part.text = model::UNAVAILABLE_PLACEHOLDER.to_string();
                continue;
            }
            let dir = self
                .cfg
                .data_dir
                .join("files")
                .join(Uuid::new_v4().to_string());
            match download_to(&dir, &r.name, &r.url, self.cfg.agent.max_download_bytes).await {
                Ok((path, size)) => {
                    let path_str = path.to_string_lossy().to_string();
                    part.file_path = path_str.clone();
                    part.file_size = size;
                    part.text = format!("[文件: {}，本地路径: {}]", r.name, path_str);
                }
                Err(e) => {
                    warn!(name = %r.name, error = %e, "download incoming file");
                    part.text = model::UNAVAILABLE_PLACEHOLDER.to_string();
                }
            }
        }
    }
}

async fn download_to(
    dir: &Path,
    name: &str,
    url: &str,
    max_bytes: i64,
) -> std::result::Result<(PathBuf, i64), String> {
    let cleaned = name.trim().replace('\\', "/");
    let base = Path::new(&cleaned)
        .file_name()
        .and_then(|n| n.to_str())
        .unwrap_or("");
    let name = if base.is_empty() || base == "." || base == "/" {
        "file"
    } else {
        base
    };
    std::fs::create_dir_all(dir).map_err(|e| e.to_string())?;
    let client = reqwest::Client::builder()
        .timeout(Duration::from_secs(60))
        .build()
        .map_err(|e| e.to_string())?;
    let resp = client.get(url).send().await.map_err(|e| e.to_string())?;
    let status = resp.status();
    if !status.is_success() {
        return Err(format!(
            "http {} {}",
            status.as_u16(),
            status.canonical_reason().unwrap_or("")
        ));
    }
    let dest = dir.join(name);
    let mut file = tokio::fs::File::create(&dest)
        .await
        .map_err(|e| e.to_string())?;
    let mut total: i64 = 0;
    let mut stream = resp.bytes_stream();
    use futures_util::StreamExt;
    while let Some(chunk) = stream.next().await {
        let chunk = chunk.map_err(|e| e.to_string())?;
        total += chunk.len() as i64;
        if total > max_bytes {
            drop(file);
            let _ = tokio::fs::remove_file(&dest).await;
            return Err(format!("file larger than {} bytes", max_bytes));
        }
        file.write_all(&chunk).await.map_err(|e| e.to_string())?;
    }
    file.flush().await.map_err(|e| e.to_string())?;
    drop(file);
    Ok((dest, total))
}
