package schedule

import (
	"strings"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/model"
)

func testLoc(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load location: %v", err)
	}
	return loc
}

func at(loc *time.Location, year int, month time.Month, day, hour, minute int) time.Time {
	return time.Date(year, month, day, hour, minute, 0, 0, loc)
}

func TestDailyNext(t *testing.T) {
	loc := testLoc(t)
	rule, err := ParseRule(KindDaily, "05:00", nil, "", "", loc)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		after time.Time
		want  time.Time
	}{
		{at(loc, 2026, 11, 28, 4, 0), at(loc, 2026, 11, 28, 5, 0)},
		{at(loc, 2026, 11, 28, 5, 0), at(loc, 2026, 11, 29, 5, 0)},
		{at(loc, 2026, 11, 28, 6, 0), at(loc, 2026, 11, 29, 5, 0)},
	}
	for _, c := range cases {
		got, err := rule.Next(c.after)
		if err != nil {
			t.Fatal(err)
		}
		if !got.Equal(c.want) {
			t.Fatalf("next(%s) = %s, want %s", c.after, got, c.want)
		}
	}
}

func TestWeeklyNext(t *testing.T) {
	loc := testLoc(t)
	rule, err := ParseRule(KindWeekly, "05:00", []string{"mon", "wed"}, "", "", loc)
	if err != nil {
		t.Fatal(err)
	}
	// 2026-11-30 is Monday, 2026-12-02 is Wednesday.
	cases := []struct {
		after time.Time
		want  time.Time
	}{
		{at(loc, 2026, 11, 30, 4, 0), at(loc, 2026, 11, 30, 5, 0)},
		{at(loc, 2026, 11, 30, 5, 0), at(loc, 2026, 12, 2, 5, 0)},
		{at(loc, 2026, 12, 4, 12, 0), at(loc, 2026, 12, 7, 5, 0)},
	}
	for _, c := range cases {
		got, err := rule.Next(c.after)
		if err != nil {
			t.Fatal(err)
		}
		if !got.Equal(c.want) {
			t.Fatalf("next(%s) = %s, want %s", c.after, got, c.want)
		}
	}
}

func TestOnceAndInterval(t *testing.T) {
	loc := testLoc(t)
	once, err := ParseRule(KindOnce, "", nil, "2026-12-01 05:00", "", loc)
	if err != nil {
		t.Fatal(err)
	}
	got, err := once.Next(at(loc, 2026, 11, 28, 12, 0))
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(at(loc, 2026, 12, 1, 5, 0)) {
		t.Fatalf("once next = %s", got)
	}

	interval, err := ParseRule(KindInterval, "", nil, "", "3h", loc)
	if err != nil {
		t.Fatal(err)
	}
	got, err = interval.Next(at(loc, 2026, 11, 28, 5, 0))
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(at(loc, 2026, 11, 28, 8, 0)) {
		t.Fatalf("interval next = %s", got)
	}
}

func TestParseRuleValidation(t *testing.T) {
	loc := testLoc(t)
	cases := []struct {
		name string
		fn   func() error
	}{
		{"missing once at", func() error { _, err := ParseRule(KindOnce, "", nil, "", "", loc); return err }},
		{"bad clock", func() error { _, err := ParseRule(KindDaily, "25:00", nil, "", "", loc); return err }},
		{"weekly without weekdays", func() error { _, err := ParseRule(KindWeekly, "05:00", nil, "", "", loc); return err }},
		{"interval without every", func() error { _, err := ParseRule(KindInterval, "", nil, "", "", loc); return err }},
		{"unknown kind", func() error { _, err := ParseRule("yearly", "", nil, "", "", loc); return err }},
	}
	for _, c := range cases {
		if err := c.fn(); err == nil {
			t.Fatalf("%s: expected error", c.name)
		}
	}
}

func TestParseDelay(t *testing.T) {
	cases := map[string]time.Duration{
		"3h":    3 * time.Hour,
		"30m":   30 * time.Minute,
		"1h30m": 90 * time.Minute,
		"2天":    48 * time.Hour,
		"90分钟":  90 * time.Minute,
		"3小时":   3 * time.Hour,
		"0":     0,
		"none":  0,
	}
	for raw, want := range cases {
		got, err := ParseDelay(raw)
		if err != nil {
			t.Fatalf("ParseDelay(%q): %v", raw, err)
		}
		if got != want {
			t.Fatalf("ParseDelay(%q) = %s, want %s", raw, got, want)
		}
	}
	if _, err := ParseDelay("tomorrow"); err == nil {
		t.Fatal("expected error for invalid delay")
	}
}

func TestDescribeTask(t *testing.T) {
	loc := testLoc(t)
	st := &model.ScheduledTask{
		Kind:               KindDaily,
		TimeOfDay:          "05:00",
		ReportDelaySeconds: 3 * 3600,
		Enabled:            true,
		NextRunAt:          at(loc, 2026, 11, 29, 5, 0).UnixMilli(),
	}
	got := DescribeTask(st, loc)
	for _, want := range []string{"[启用]", "每天 05:00", "下次：2026-11-29 05:00", "计划执行后 3小时"} {
		if !strings.Contains(got, want) {
			t.Fatalf("described %q, missing %q", got, want)
		}
	}

	weekly := &model.ScheduledTask{Kind: KindWeekly, TimeOfDay: "05:00", Weekdays: []int{1, 3}, Enabled: false}
	if got := DescribeTask(weekly, loc); !strings.Contains(got, "每周一、三 05:00") || !strings.Contains(got, "[暂停]") {
		t.Fatalf("weekly description = %q", got)
	}
}
