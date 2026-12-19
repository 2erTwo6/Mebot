//! 跨模块共享的小工具：时间、时长、字符串截断等。

use chrono::{DateTime, FixedOffset, TimeZone, Utc};

/// 当前 Unix 毫秒时间戳。
pub fn now_ms() -> i64 {
    Utc::now().timestamp_millis()
}

/// 北京时区（UTC+8）。提示词中的时间固定按北京时间显示。
pub fn beijing() -> FixedOffset {
    FixedOffset::east_opt(8 * 3600).expect("valid fixed offset")
}

/// 把 Unix 毫秒时间戳格式化为北京时间 `YYYY-MM-DD HH:MM:SS`。
pub fn format_ms(ms: i64) -> String {
    match Utc.timestamp_millis_opt(ms).single() {
        Some(dt) => dt
            .with_timezone(&beijing())
            .format("%Y-%m-%d %H:%M:%S")
            .to_string(),
        None => String::new(),
    }
}

/// 在指定时区格式化 Unix 毫秒时间戳为 `YYYY-MM-DD HH:MM`。
pub fn format_ms_in<Tz: TimeZone>(ms: i64, tz: &Tz) -> String
where
    Tz::Offset: std::fmt::Display,
{
    if ms <= 0 {
        return "—".to_string();
    }
    match Utc.timestamp_millis_opt(ms).single() {
        Some(dt) => dt.with_timezone(tz).format("%Y-%m-%d %H:%M").to_string(),
        None => "—".to_string(),
    }
}

/// 把 Unix 毫秒时间戳转换成时区内的 DateTime。
pub fn datetime_in<Tz: TimeZone>(ms: i64, tz: &Tz) -> Option<DateTime<Tz>>
where
    Tz::Offset: std::fmt::Display,
{
    Utc.timestamp_millis_opt(ms)
        .single()
        .map(|dt| dt.with_timezone(tz))
}

/// 按 Unicode 字符数取短 id（UUID 前 8 位）。
pub fn short_id(id: &str) -> String {
    id.chars().take(8).collect()
}

/// 字节为单位的人类可读大小。
pub fn human_size(n: i64) -> String {
    const UNIT: i64 = 1024;
    if n < UNIT {
        return format!("{} B", n);
    }
    let mut div = UNIT;
    let mut exp = 0usize;
    let mut v = n / UNIT;
    while v >= UNIT {
        v /= UNIT;
        div *= UNIT;
        exp += 1;
    }
    let units = ['K', 'M', 'G', 'T', 'P', 'E'];
    let unit = units.get(exp).copied().unwrap_or('E');
    format!("{:.1} {}B", n as f64 / div as f64, unit)
}

/// 安全按字节截断到 n 字节并追加省略号，优先保证 UTF-8 边界。
pub fn truncate(s: &str, n: usize) -> String {
    if n == 0 || s.len() <= n {
        return s.to_string();
    }
    let mut cut = n;
    while cut > 0 && !s.is_char_boundary(cut) {
        cut -= 1;
    }
    format!("{}...", &s[..cut])
}

/// 截断用于日志的字符串（只保证不破坏 UTF-8）。
pub fn truncate_log(s: &str, n: usize) -> String {
    truncate(s.trim(), n)
}

/// 把带单位的时长字符串（如 `8s`、`1h30m`、`500ms`）解析成毫秒。
///
/// `none` / `off` / `unlimited` 映射为 -1（表示关闭或无上限）。空串映射为 0。
pub fn parse_duration_ms(raw: &str) -> Result<i64, String> {
    let raw = raw.trim();
    if raw.is_empty() {
        return Ok(0);
    }
    match raw.to_ascii_lowercase().as_str() {
        "none" | "off" | "unlimited" => return Ok(-1),
        _ => {}
    }
    let bytes = raw.as_bytes();
    let mut i = 0usize;
    let mut sign = 1.0f64;
    if i < bytes.len() && (bytes[i] == b'+' || bytes[i] == b'-') {
        if bytes[i] == b'-' {
            sign = -1.0;
        }
        i += 1;
    }
    if i == bytes.len() {
        return Err(format!("invalid duration {:?}", raw));
    }
    let mut total_ms = 0.0f64;
    let mut any = false;
    while i < bytes.len() {
        let start = i;
        while i < bytes.len() && (bytes[i].is_ascii_digit() || bytes[i] == b'.') {
            i += 1;
        }
        if start == i {
            return Err(format!("invalid duration {:?}", raw));
        }
        let num: f64 = raw[start..i]
            .parse()
            .map_err(|_| format!("invalid duration {:?}", raw))?;
        let unit_start = i;
        while i < bytes.len() && !bytes[i].is_ascii_digit() && bytes[i] != b'.' {
            i += 1;
        }
        let unit = &raw[unit_start..i];
        let factor_ms = match unit {
            "ns" => 1e-6,
            "us" | "µs" | "μs" => 1e-3,
            "ms" => 1.0,
            "s" => 1000.0,
            "m" => 60_000.0,
            "h" => 3_600_000.0,
            _ => return Err(format!("invalid duration {:?}", raw)),
        };
        total_ms += num * factor_ms;
        any = true;
    }
    if !any {
        return Err(format!("invalid duration {:?}", raw));
    }
    Ok((sign * total_ms) as i64)
}

/// 解析 `3h`、`30m`、`1h30m`、`2天`、`90分钟` 等延迟描述，返回毫秒。
pub fn parse_delay_ms(raw: &str) -> Result<i64, String> {
    let mut s = raw.trim().to_lowercase();
    if s.is_empty() || s == "0" || s == "none" || s == "off" || s == "无" {
        return Ok(0);
    }
    s = s
        .replace("小时", "h")
        .replace("分钟", "m")
        .replace("秒", "s")
        .replace('个', "")
        .replace("hours", "h")
        .replace("hour", "h")
        .replace("minutes", "m")
        .replace("minute", "m")
        .replace("mins", "m")
        .replace("min", "m")
        .replace("seconds", "s")
        .replace("second", "s")
        .replace("secs", "s")
        .replace("sec", "s")
        .replace(' ', "");
    if let Some(v) = s.strip_suffix('天').or_else(|| s.strip_suffix('d')) {
        let days: f64 = v
            .trim()
            .parse()
            .map_err(|_| format!("无效的时长 {:?}", raw))?;
        if days < 0.0 || !days.is_finite() {
            return Err(format!("无效的时长 {:?}", raw));
        }
        return Ok((days * 86_400_000.0) as i64);
    }
    let d = parse_duration_ms(&s)
        .map_err(|_| format!("无效的时长 {:?}（示例：3h、30m、1h30m）", raw))?;
    if d < 0 {
        return Err("时长不能为负".to_string());
    }
    Ok(d)
}

/// 中文时长描述，例如 `1天2小时3分钟`；只有在前面的单位都为零时才输出秒。
pub fn duration_label(d: chrono::Duration) -> String {
    let mut ms = d.num_milliseconds();
    if ms <= 0 {
        return "0".to_string();
    }
    let day = 86_400_000i64;
    let hour = 3_600_000i64;
    let minute = 60_000i64;
    let second = 1_000i64;
    let days = ms / day;
    ms %= day;
    let hours = ms / hour;
    ms %= hour;
    let minutes = ms / minute;
    ms %= minute;
    let seconds = ms / second;
    let mut b = String::new();
    if days > 0 {
        b.push_str(&format!("{}天", days));
    }
    if hours > 0 {
        b.push_str(&format!("{}小时", hours));
    }
    if minutes > 0 {
        b.push_str(&format!("{}分钟", minutes));
    }
    if seconds > 0 && b.is_empty() {
        b.push_str(&format!("{}秒", seconds));
    }
    if b.is_empty() {
        "0".to_string()
    } else {
        b
    }
}

/// 解析并规范化 `HH:MM`。
pub fn parse_clock(raw: &str) -> Result<(u32, u32), String> {
    let parts: Vec<&str> = raw.trim().split(':').collect();
    if parts.len() != 2 {
        return Err(format!("time 格式错误 {:?}（想要 HH:MM）", raw));
    }
    let h: i64 = parts[0]
        .trim()
        .parse()
        .map_err(|_| format!("time 格式错误 {:?}（想要 HH:MM）", raw))?;
    let m: i64 = parts[1]
        .trim()
        .parse()
        .map_err(|_| format!("time 格式错误 {:?}（想要 HH:MM）", raw))?;
    if !(0..=23).contains(&h) || !(0..=59).contains(&m) {
        return Err(format!("time 超出范围 {:?}", raw));
    }
    Ok((h as u32, m as u32))
}

/// 去掉首尾空白（保留内部空白）。
pub fn trimmed(s: &str) -> String {
    s.trim().to_string()
}
