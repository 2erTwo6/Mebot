//! send_file 的交付通道选择与上传超时预算。

use std::path::Path;
use std::time::Duration;

/// 视频消息通道的硬上限：超过即走文件通道。
pub(super) const MAX_VIDEO_MESSAGE_BYTES: i64 = 100 << 20;
const DELIVERY_BASE_TIMEOUT_SECS: i64 = 5 * 60;
const DELIVERY_MAX_TIMEOUT_SECS: i64 = 60 * 60;
const DELIVERY_MIN_RATE: i64 = 2 << 20;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum DeliveryChannel {
    File,
    Image,
    Video,
}

/// 按扩展名映射通道；未知扩展名回退到文件通道。
pub(super) fn classify_delivery(path: &str) -> DeliveryChannel {
    let ext = Path::new(path)
        .extension()
        .and_then(|e| e.to_str())
        .map(|e| e.to_lowercase())
        .unwrap_or_default();
    match ext.as_str() {
        "png" | "jpg" | "jpeg" | "gif" | "webp" | "bmp" => DeliveryChannel::Image,
        "mp4" | "m4v" | "mov" => DeliveryChannel::Video,
        _ => DeliveryChannel::File,
    }
}

/// 应用交付规则：强制文件优先；超过 100MB 的视频强制文件；其余按类型。
pub(super) fn choose_delivery(path: &str, size: i64, force_file: bool) -> DeliveryChannel {
    if force_file {
        return DeliveryChannel::File;
    }
    let kind = classify_delivery(path);
    if kind == DeliveryChannel::Video && size > MAX_VIDEO_MESSAGE_BYTES {
        return DeliveryChannel::File;
    }
    kind
}

/// 按文件大小放宽上传超时，上限一小时。
pub(super) fn delivery_timeout(size: i64) -> Duration {
    let size = size.max(0);
    let secs =
        (DELIVERY_BASE_TIMEOUT_SECS + size / DELIVERY_MIN_RATE).min(DELIVERY_MAX_TIMEOUT_SECS);
    Duration::from_secs(secs as u64)
}

/// 仅用于 send_file 交付的复制。
pub(super) fn copy_file(src: &Path, dst: &Path) -> std::io::Result<()> {
    std::fs::copy(src, dst)?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn classifies_and_chooses_delivery_channels() {
        assert_eq!(classify_delivery("a/b/photo.PNG"), DeliveryChannel::Image);
        assert_eq!(classify_delivery("clip.mov"), DeliveryChannel::Video);
        assert_eq!(classify_delivery("doc.pdf"), DeliveryChannel::File);
        assert_eq!(classify_delivery("noext"), DeliveryChannel::File);
        assert_eq!(
            choose_delivery("pic.jpg", 10, false),
            DeliveryChannel::Image
        );
        assert_eq!(choose_delivery("pic.jpg", 10, true), DeliveryChannel::File);
        assert_eq!(
            choose_delivery("clip.mp4", MAX_VIDEO_MESSAGE_BYTES, false),
            DeliveryChannel::Video
        );
        assert_eq!(
            choose_delivery("clip.mp4", MAX_VIDEO_MESSAGE_BYTES + 1, false),
            DeliveryChannel::File
        );
        assert_eq!(
            choose_delivery("clip.mp4", MAX_VIDEO_MESSAGE_BYTES + 1, true),
            DeliveryChannel::File
        );
    }

    #[test]
    fn delivery_timeout_scales_with_size_and_is_capped() {
        assert_eq!(delivery_timeout(0), Duration::from_secs(300));
        assert_eq!(delivery_timeout(2 << 20), Duration::from_secs(301));
        assert_eq!(delivery_timeout(-5), Duration::from_secs(300));
        let huge = delivery_timeout(1 << 40);
        assert_eq!(huge, Duration::from_secs(3600));
    }
}
