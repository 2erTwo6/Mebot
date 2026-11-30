package reply

import (
	"regexp"
	"strconv"
	"unicode/utf8"

	"github.com/2erTwo6/mebot/internal/onebot"
)

// mentionPattern matches the QQ-number mention syntax the group model is
// instructed to emit, for example "@1755223698". QQ numbers are currently
// 5-12 digits; the first digit is never zero.
var mentionPattern = regexp.MustCompile(`@([1-9][0-9]{4,11})`)

// parseMentionSegments turns literal "@QQ" sequences in model output into
// real OneBot at segments. Everything else is preserved as text.
func parseMentionSegments(text string) []onebot.Segment {
	if text == "" {
		return nil
	}
	matches := mentionPattern.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return []onebot.Segment{onebot.Text(text)}
	}

	segments := make([]onebot.Segment, 0, len(matches)*2+1)
	last := 0
	for _, match := range matches {
		start, end := match[0], match[1]
		// Do not turn e-mail addresses or similar word-adjacent text such as
		// "name@12345" into mentions. Chinese text immediately before an @ is
		// still allowed.
		if start > 0 {
			prev, _ := utf8.DecodeLastRuneInString(text[:start])
			if prev < utf8.RuneSelf && (isASCIILetterOrDigit(prev) || prev == '_' || prev == '@') {
				continue
			}
		}
		qq, err := strconv.ParseInt(text[match[2]:match[3]], 10, 64)
		if err != nil || qq <= 0 {
			continue
		}
		if start > last {
			segments = append(segments, onebot.Text(text[last:start]))
		}
		segments = append(segments, onebot.At(qq))
		last = end
	}
	if last == 0 {
		return []onebot.Segment{onebot.Text(text)}
	}
	if last < len(text) {
		segments = append(segments, onebot.Text(text[last:]))
	}
	return segments
}

func isASCIILetterOrDigit(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}
