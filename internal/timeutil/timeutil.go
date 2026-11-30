// Package timeutil provides the time formatting shared by model prompts.
package timeutil

import "time"

const layout = "2006-01-02 15:04:05"

var beijing = time.FixedZone("CST", 8*60*60)

// FormatMS renders a Unix-millisecond timestamp in Beijing time (UTC+8).
func FormatMS(ms int64) string {
	return time.UnixMilli(ms).In(beijing).Format(layout)
}
