//! 重复时间规则：解析工具参数、计算下一次执行时间、渲染为人类可读说明。

use crate::model::ScheduledTask;
use crate::util::{duration_label, format_ms_in, parse_clock, parse_delay_ms};
use chrono::{DateTime, Datelike, Days, Duration, NaiveDate, NaiveDateTime, TimeZone};
use chrono_tz::Tz;

pub const KIND_ONCE: &str = "once";
pub const KIND_DAILY: &str = "daily";
pub const KIND_WEEKLY: &str = "weekly";
pub const KIND_INTERVAL: &str = "interval";

const WEEKDAY_NAMES: [&str; 7] = ["一", "二", "三", "四", "五", "六", "日"];

#[derive(Clone, Debug)]
pub struct Rule {
    pub kind: String,
    pub time_of_day: String,
    pub weekdays: Vec<i64>,
    pub once_at: Option<DateTime<Tz>>,
    pub every: Option<Duration>,
    pub loc: Tz,
}

fn local_dt(naive: NaiveDateTime, loc: Tz) -> Option<DateTime<Tz>> {
    match loc.from_local_datetime(&naive) {
        chrono::LocalResult::Single(dt) => Some(dt),
        chrono::LocalResult::Ambiguous(a, _) => Some(a),
        chrono::LocalResult::None => None,
    }
}

/// 校验并规范化一条重复规则。
pub fn parse_rule(
    kind: &str,
    time_of_day: &str,
    weekdays: &[String],
    at: &str,
    every: &str,
    loc: Tz,
) -> Result<Rule, String> {
    let kind = kind.trim().to_lowercase();
    let mut rule = Rule {
        kind: kind.clone(),
        time_of_day: String::new(),
        weekdays: Vec::new(),
        once_at: None,
        every: None,
        loc,
    };
    match kind.as_str() {
        KIND_ONCE => {
            let raw = at.trim();
            if raw.is_empty() {
                return Err("repeat=once 时必须提供 at（YYYY-MM-DD HH:MM）".to_string());
            }
            let parsed =
                parse_clock_datetime(raw, loc).map_err(|e| format!("at 格式错误：{}", e))?;
            rule.once_at = Some(parsed);
        }
        KIND_DAILY | KIND_WEEKLY => {
            let (h, m) = parse_clock(time_of_day)?;
            rule.time_of_day = format!("{:02}:{:02}", h, m);
            if kind == KIND_WEEKLY {
                rule.weekdays = parse_weekdays(weekdays)?;
            }
        }
        KIND_INTERVAL => {
            let raw = every.trim();
            if raw.is_empty() {
                return Err("repeat=interval 时必须提供 every（如 3h、30m）".to_string());
            }
            let d = parse_delay_ms(raw).map_err(|e| format!("every 格式错误：{}", e))?;
            if d <= 0 {
                return Err("every 必须大于 0".to_string());
            }
            rule.every = Some(Duration::milliseconds(d));
        }
        _ => {
            return Err(format!(
                "repeat 必须是 once、daily、weekly 或 interval，收到 {:?}",
                kind
            ))
        }
    }
    Ok(rule)
}

impl Rule {
    /// 返回严格晚于 `after` 的首次执行时间。
    pub fn next(&self, after: DateTime<Tz>) -> Result<DateTime<Tz>, String> {
        let after = after.with_timezone(&self.loc);
        match self.kind.as_str() {
            KIND_ONCE => self
                .once_at
                .map(|t| t.with_timezone(&self.loc))
                .ok_or_else(|| "一次性任务缺少执行时间".to_string()),
            KIND_DAILY => {
                let (h, m) = parse_clock(&self.time_of_day)?;
                let date = after.date_naive();
                let naive = date
                    .and_hms_opt(h, m, 0)
                    .ok_or_else(|| "无效的时间".to_string())?;
                let mut candidate =
                    local_dt(naive, self.loc).ok_or_else(|| "无法解析本地时间".to_string())?;
                if candidate <= after {
                    let d = date
                        .checked_add_days(Days::new(1))
                        .ok_or_else(|| "日期溢出".to_string())?;
                    let naive = d
                        .and_hms_opt(h, m, 0)
                        .ok_or_else(|| "无效的时间".to_string())?;
                    candidate =
                        local_dt(naive, self.loc).ok_or_else(|| "无法解析本地时间".to_string())?;
                }
                Ok(candidate)
            }
            KIND_WEEKLY => {
                if self.weekdays.is_empty() {
                    return Err("每周任务缺少星期".to_string());
                }
                let (h, m) = parse_clock(&self.time_of_day)?;
                for offset in 0..=7u64 {
                    let date = after
                        .date_naive()
                        .checked_add_days(Days::new(offset))
                        .ok_or_else(|| "日期溢出".to_string())?;
                    let iso = date.weekday().num_days_from_monday() as i64 + 1;
                    if !self.weekdays.contains(&iso) {
                        continue;
                    }
                    let naive = date
                        .and_hms_opt(h, m, 0)
                        .ok_or_else(|| "无效的时间".to_string())?;
                    let candidate =
                        local_dt(naive, self.loc).ok_or_else(|| "无法解析本地时间".to_string())?;
                    if candidate > after {
                        return Ok(candidate);
                    }
                }
                Err("每周任务找不到下一次执行时间".to_string())
            }
            KIND_INTERVAL => {
                let every = self.every.ok_or_else(|| "间隔任务缺少间隔".to_string())?;
                after
                    .checked_add_signed(every)
                    .ok_or_else(|| "计算下一次执行时间溢出".to_string())
            }
            other => Err(format!("未知重复规则 {:?}", other)),
        }
    }
}

fn parse_clock_datetime(raw: &str, loc: Tz) -> Result<DateTime<Tz>, String> {
    let raw = raw.trim();
    let naive = raw
        .parse::<NaiveDateTime>()
        .ok()
        .or_else(|| chrono::NaiveDateTime::parse_from_str(raw, "%Y-%m-%d %H:%M").ok())
        .or_else(|| chrono::NaiveDateTime::parse_from_str(raw, "%Y-%m-%dT%H:%M").ok())
        .or_else(|| chrono::NaiveDateTime::parse_from_str(raw, "%Y-%m-%d %H:%M:%S").ok())
        .or_else(|| chrono::NaiveDateTime::parse_from_str(raw, "%Y-%m-%dT%H:%M:%S").ok())
        .or_else(|| chrono::NaiveDateTime::parse_from_str(raw, "%Y/%m/%d %H:%M").ok())
        .or_else(|| {
            NaiveDate::parse_from_str(raw, "%Y-%m-%d")
                .ok()
                .and_then(|d| d.and_hms_opt(0, 0, 0))
        });
    let naive = naive.ok_or_else(|| "想要 YYYY-MM-DD HH:MM".to_string())?;
    local_dt(naive, loc).ok_or_else(|| "无法解析本地时间".to_string())
}

/// 渲染一条存储的定时任务。
pub fn describe_task(t: &ScheduledTask, loc: Tz) -> String {
    let state = if t.enabled { "启用" } else { "暂停" };
    let next = if !t.enabled || t.next_run_at <= 0 {
        "—".to_string()
    } else {
        format_ms_in(t.next_run_at, &loc)
    };
    format!(
        "[{}] {}；下次：{}；汇报：{}",
        state,
        describe_fields(
            t.kind.as_str(),
            &t.time_of_day,
            &t.weekdays,
            t.once_at,
            t.interval_seconds,
            loc
        ),
        next,
        describe_report_delay(t.report_delay_seconds)
    )
}

/// 解释汇报偏移：正数从计划执行时间起算，而非任务完成时间。
pub fn describe_report_delay(seconds: i64) -> String {
    if seconds <= 0 {
        return "任务完成后立即".to_string();
    }
    format!(
        "计划执行后 {}（超时则完成后立即）",
        duration_label(Duration::seconds(seconds))
    )
}

fn describe_fields(
    kind: &str,
    time_of_day: &str,
    weekdays: &[i64],
    once_at: i64,
    interval_seconds: i64,
    loc: Tz,
) -> String {
    match kind {
        KIND_ONCE => {
            if once_at <= 0 {
                "一次".to_string()
            } else {
                format!("一次（{}）", format_ms_in(once_at, &loc))
            }
        }
        KIND_DAILY => format!("每天 {}", time_of_day),
        KIND_WEEKLY => {
            let names: Vec<&str> = weekdays
                .iter()
                .filter(|d| (1..=7).contains(*d))
                .map(|d| WEEKDAY_NAMES[(*d - 1) as usize])
                .collect();
            if names.is_empty() {
                format!("每周 {}", time_of_day)
            } else {
                format!("每周{} {}", names.join("、"), time_of_day)
            }
        }
        KIND_INTERVAL => {
            if interval_seconds <= 0 {
                "按固定间隔".to_string()
            } else {
                format!("每 {}", duration_label(Duration::seconds(interval_seconds)))
            }
        }
        other => other.to_string(),
    }
}

/// 接受英文名、中文名或 ISO 数字 1..7。
pub fn parse_weekdays(values: &[String]) -> Result<Vec<i64>, String> {
    let mut out = Vec::new();
    for raw in values {
        let d = parse_weekday(raw)?;
        if !out.contains(&d) {
            out.push(d);
        }
    }
    if out.is_empty() {
        return Err("repeat=weekly 时必须提供 weekdays（如 [\"mon\",\"wed\"]）".to_string());
    }
    out.sort_unstable();
    Ok(out)
}

fn parse_weekday(raw: &str) -> Result<i64, String> {
    let mut s = raw.trim().to_lowercase();
    s = s
        .trim_matches(|c: char| " .,，、;；".contains(c))
        .to_string();
    match s.as_str() {
        "monday" => return Ok(1),
        "tuesday" => return Ok(2),
        "wednesday" => return Ok(3),
        "thursday" => return Ok(4),
        "friday" => return Ok(5),
        "saturday" => return Ok(6),
        "sunday" => return Ok(7),
        _ => {}
    }
    for prefix in ["星期", "礼拜", "周"] {
        if let Some(rest) = s.strip_prefix(prefix) {
            s = rest.to_string();
            break;
        }
    }
    if let Some(rest) = s.strip_suffix("day") {
        s = rest.to_string();
    }
    match s.as_str() {
        "mon" | "m" | "一" | "1" => Ok(1),
        "tue" | "tues" | "tu" | "二" | "2" => Ok(2),
        "wed" | "w" | "三" | "3" => Ok(3),
        "thu" | "thur" | "thurs" | "th" | "四" | "4" => Ok(4),
        "fri" | "f" | "五" | "5" => Ok(5),
        "sat" | "sa" | "六" | "6" => Ok(6),
        "sun" | "su" | "日" | "天" | "7" => Ok(7),
        _ => Err(format!("无效的星期 {:?}（可用 mon..sun 或 1..7）", raw)),
    }
}

/// 格式化 Unix 毫秒时间戳到指定时区；非正值显示占位符。
pub fn format_ms(ms: i64, loc: Tz) -> String {
    format_ms_in(ms, &loc)
}
