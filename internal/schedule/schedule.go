// Package schedule implements Mebot's recurring time rules: parsing the
// frontdesk's schedule arguments, computing the next run, and rendering rules
// for humans. It has no dependency on SQLite, OneBot or the LLM client, so the
// same rules are used by the scheduler, the tool layer and the docs.
package schedule

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/2erTwo6/mebot/internal/model"
)

// Supported recurrence kinds.
const (
	KindOnce     = "once"
	KindDaily    = "daily"
	KindWeekly   = "weekly"
	KindInterval = "interval"
)

var weekdayNames = [...]string{"一", "二", "三", "四", "五", "六", "日"}

// Rule is a parsed recurrence rule. Loc is the timezone wall-clock times are
// interpreted in; Mebot uses the configured timezone (Asia/Shanghai by
// default).
type Rule struct {
	Kind      string
	TimeOfDay string // "HH:MM" for daily and weekly
	Weekdays  []int  // 1=Monday ... 7=Sunday, for weekly
	OnceAt    time.Time
	Every     time.Duration
	Loc       *time.Location
}

// ParseRule validates tool arguments and returns a normalized recurrence.
func ParseRule(kind, timeOfDay string, weekdays []string, at, every string, loc *time.Location) (Rule, error) {
	loc = NormalizeLocation(loc)
	rule := Rule{Kind: strings.ToLower(strings.TrimSpace(kind)), Loc: loc}
	switch rule.Kind {
	case KindOnce:
		raw := strings.TrimSpace(at)
		if raw == "" {
			return Rule{}, fmt.Errorf("repeat=once 时必须提供 at（YYYY-MM-DD HH:MM）")
		}
		parsed, err := parseClockDateTime(raw, loc)
		if err != nil {
			return Rule{}, fmt.Errorf("at 格式错误：%w", err)
		}
		rule.OnceAt = parsed
	case KindDaily, KindWeekly:
		clock, err := normalizeClock(timeOfDay)
		if err != nil {
			return Rule{}, err
		}
		rule.TimeOfDay = clock
		if rule.Kind == KindWeekly {
			days, err := ParseWeekdays(weekdays)
			if err != nil {
				return Rule{}, err
			}
			rule.Weekdays = days
		}
	case KindInterval:
		raw := strings.TrimSpace(every)
		if raw == "" {
			return Rule{}, fmt.Errorf("repeat=interval 时必须提供 every（如 3h、30m）")
		}
		d, err := ParseDelay(raw)
		if err != nil {
			return Rule{}, fmt.Errorf("every 格式错误：%w", err)
		}
		if d <= 0 {
			return Rule{}, fmt.Errorf("every 必须大于 0")
		}
		rule.Every = d
	default:
		return Rule{}, fmt.Errorf("repeat 必须是 once、daily、weekly 或 interval，收到 %q", kind)
	}
	return rule, nil
}

// Next returns the first occurrence strictly after after.
func (r Rule) Next(after time.Time) (time.Time, error) {
	loc := NormalizeLocation(r.Loc)
	after = after.In(loc)
	switch r.Kind {
	case KindOnce:
		if r.OnceAt.IsZero() {
			return time.Time{}, fmt.Errorf("一次性任务缺少执行时间")
		}
		return r.OnceAt.In(loc), nil
	case KindDaily:
		h, m, err := splitClock(r.TimeOfDay)
		if err != nil {
			return time.Time{}, err
		}
		candidate := time.Date(after.Year(), after.Month(), after.Day(), h, m, 0, 0, loc)
		if !candidate.After(after) {
			candidate = candidate.AddDate(0, 0, 1)
		}
		return candidate, nil
	case KindWeekly:
		if len(r.Weekdays) == 0 {
			return time.Time{}, fmt.Errorf("每周任务缺少星期")
		}
		h, m, err := splitClock(r.TimeOfDay)
		if err != nil {
			return time.Time{}, err
		}
		allowed := make(map[int]bool, len(r.Weekdays))
		for _, d := range r.Weekdays {
			allowed[d] = true
		}
		for offset := 0; offset <= 7; offset++ {
			day := after.AddDate(0, 0, offset)
			if !allowed[isoWeekday(day)] {
				continue
			}
			candidate := time.Date(day.Year(), day.Month(), day.Day(), h, m, 0, 0, loc)
			if candidate.After(after) {
				return candidate, nil
			}
		}
		return time.Time{}, fmt.Errorf("每周任务找不到下一次执行时间")
	case KindInterval:
		if r.Every <= 0 {
			return time.Time{}, fmt.Errorf("间隔任务缺少间隔")
		}
		return after.Add(r.Every), nil
	default:
		return time.Time{}, fmt.Errorf("未知重复规则 %q", r.Kind)
	}
}

// DescribeTask renders one stored schedule for tool results and /schedules.
func DescribeTask(t *model.ScheduledTask, loc *time.Location) string {
	loc = NormalizeLocation(loc)
	state := "启用"
	next := "—"
	if !t.Enabled {
		state = "暂停"
	} else if t.NextRunAt > 0 {
		next = FormatMS(t.NextRunAt, loc)
	}
	return fmt.Sprintf("[%s] %s；下次：%s；汇报：%s",
		state, describeFields(t.Kind, t.TimeOfDay, t.Weekdays, t.OnceAt, t.IntervalSeconds, loc),
		next, DescribeReportDelay(t.ReportDelaySeconds))
}

// DescribeReportDelay explains the reporting offset. A positive offset is
// measured from the planned start time, not from task completion.
func DescribeReportDelay(seconds int64) string {
	if seconds <= 0 {
		return "任务完成后立即"
	}
	return "计划执行后 " + durationLabel(time.Duration(seconds)*time.Second) + "（超时则完成后立即）"
}

func describeFields(kind, timeOfDay string, weekdays []int, onceAt, intervalSeconds int64, loc *time.Location) string {
	switch kind {
	case KindOnce:
		if onceAt <= 0 {
			return "一次"
		}
		return "一次（" + FormatMS(onceAt, loc) + "）"
	case KindDaily:
		return "每天 " + timeOfDay
	case KindWeekly:
		names := make([]string, 0, len(weekdays))
		for _, d := range weekdays {
			if d >= 1 && d <= 7 {
				names = append(names, weekdayNames[d-1])
			}
		}
		if len(names) == 0 {
			return "每周 " + timeOfDay
		}
		return "每周" + strings.Join(names, "、") + " " + timeOfDay
	case KindInterval:
		if intervalSeconds <= 0 {
			return "按固定间隔"
		}
		return "每 " + durationLabel(time.Duration(intervalSeconds)*time.Second)
	default:
		return kind
	}
}

// ParseWeekdays accepts English names, Chinese names or ISO numbers 1..7.
func ParseWeekdays(values []string) ([]int, error) {
	seen := make(map[int]bool, len(values))
	var out []int
	for _, raw := range values {
		d, err := parseWeekday(raw)
		if err != nil {
			return nil, err
		}
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("repeat=weekly 时必须提供 weekdays（如 [\"mon\",\"wed\"]）")
	}
	sort.Ints(out)
	return out, nil
}

func parseWeekday(raw string) (int, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.Trim(s, " .,，、;；")
	switch s {
	case "monday":
		return 1, nil
	case "tuesday":
		return 2, nil
	case "wednesday":
		return 3, nil
	case "thursday":
		return 4, nil
	case "friday":
		return 5, nil
	case "saturday":
		return 6, nil
	case "sunday":
		return 7, nil
	}
	s = strings.TrimPrefix(s, "星期")
	s = strings.TrimPrefix(s, "礼拜")
	s = strings.TrimPrefix(s, "周")
	s = strings.TrimSuffix(s, "day")
	switch s {
	case "mon", "m", "一", "1":
		return 1, nil
	case "tue", "tues", "tu", "二", "2":
		return 2, nil
	case "wed", "w", "三", "3":
		return 3, nil
	case "thu", "thur", "thurs", "th", "四", "4":
		return 4, nil
	case "fri", "f", "五", "5":
		return 5, nil
	case "sat", "sa", "六", "6":
		return 6, nil
	case "sun", "su", "日", "天", "7":
		return 7, nil
	default:
		return 0, fmt.Errorf("无效的星期 %q（可用 mon..sun 或 1..7）", raw)
	}
}

// ParseDelay parses a duration such as "3h", "30m", "1h30m", "2天" or "90分钟".
func ParseDelay(raw string) (time.Duration, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || s == "0" || s == "none" || s == "off" || s == "无" {
		return 0, nil
	}
	s = strings.ReplaceAll(s, "小时", "h")
	s = strings.ReplaceAll(s, "分钟", "m")
	s = strings.ReplaceAll(s, "秒", "s")
	s = strings.ReplaceAll(s, "个", "")
	s = strings.ReplaceAll(s, "hours", "h")
	s = strings.ReplaceAll(s, "hour", "h")
	s = strings.ReplaceAll(s, "minutes", "m")
	s = strings.ReplaceAll(s, "minute", "m")
	s = strings.ReplaceAll(s, "mins", "m")
	s = strings.ReplaceAll(s, "min", "m")
	s = strings.ReplaceAll(s, "seconds", "s")
	s = strings.ReplaceAll(s, "second", "s")
	s = strings.ReplaceAll(s, "secs", "s")
	s = strings.ReplaceAll(s, "sec", "s")
	s = strings.ReplaceAll(s, " ", "")
	if strings.HasSuffix(s, "天") || strings.HasSuffix(s, "d") {
		value := strings.TrimSuffix(strings.TrimSuffix(s, "天"), "d")
		days, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || days < 0 {
			return 0, fmt.Errorf("无效的时长 %q", raw)
		}
		return time.Duration(days * float64(24*time.Hour)), nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("无效的时长 %q（示例：3h、30m、1h30m）", raw)
	}
	if d < 0 {
		return 0, fmt.Errorf("时长不能为负")
	}
	return d, nil
}

func parseClockDateTime(raw string, loc *time.Location) (time.Time, error) {
	for _, layout := range []string{
		"2006-01-02 15:04",
		"2006-01-02T15:04",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"2006/01/02 15:04",
		"2006-01-02",
	} {
		if t, err := time.ParseInLocation(layout, raw, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("想要 YYYY-MM-DD HH:MM")
}

func normalizeClock(raw string) (string, error) {
	h, m, err := splitClock(raw)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%02d:%02d", h, m), nil
}

func splitClock(raw string) (int, int, error) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("time 格式错误 %q（想要 HH:MM）", raw)
	}
	h, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil {
		return 0, 0, fmt.Errorf("time 格式错误 %q（想要 HH:MM）", raw)
	}
	m, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil {
		return 0, 0, fmt.Errorf("time 格式错误 %q（想要 HH:MM）", raw)
	}
	if h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, fmt.Errorf("time 超出范围 %q", raw)
	}
	return h, m, nil
}

func isoWeekday(t time.Time) int {
	d := int(t.Weekday())
	if d == 0 {
		return 7
	}
	return d
}

func durationLabel(d time.Duration) string {
	if d <= 0 {
		return "0"
	}
	days := d / (24 * time.Hour)
	d -= days * 24 * time.Hour
	hours := d / time.Hour
	d -= hours * time.Hour
	minutes := d / time.Minute
	d -= minutes * time.Minute
	seconds := d / time.Second
	var b strings.Builder
	if days > 0 {
		fmt.Fprintf(&b, "%d天", days)
	}
	if hours > 0 {
		fmt.Fprintf(&b, "%d小时", hours)
	}
	if minutes > 0 {
		fmt.Fprintf(&b, "%d分钟", minutes)
	}
	if seconds > 0 && b.Len() == 0 {
		fmt.Fprintf(&b, "%d秒", seconds)
	}
	if b.Len() == 0 {
		return "0"
	}
	return b.String()
}

// NormalizeLocation returns loc or a safe fallback.
func NormalizeLocation(loc *time.Location) *time.Location {
	if loc != nil {
		return loc
	}
	if shanghai, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return shanghai
	}
	return time.Local
}

// FormatMS renders a Unix-millisecond timestamp in loc.
func FormatMS(ms int64, loc *time.Location) string {
	if ms <= 0 {
		return "—"
	}
	return time.UnixMilli(ms).In(NormalizeLocation(loc)).Format("2006-01-02 15:04")
}
