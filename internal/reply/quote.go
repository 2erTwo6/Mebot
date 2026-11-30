package reply

import (
	"regexp"
	"strconv"
	"strings"
)

// quotePrefixPattern matches the quote marker the group model is instructed
// to put at the beginning of a reply. Both ASCII and full-width colons are
// accepted. The marker is removed before the text is sent.
var quotePrefixPattern = regexp.MustCompile(`^\s*\[引用(?:消息)?\s*[:：]\s*(-?[0-9]+)\]\s*`)

// parseQuotePrefix extracts a leading "[引用:消息ID]" marker from model
// output. A marker in the middle of the reply is left untouched.
func parseQuotePrefix(text string) (string, int64) {
	match := quotePrefixPattern.FindStringSubmatchIndex(text)
	if match == nil {
		return text, 0
	}
	id, err := strconv.ParseInt(text[match[2]:match[3]], 10, 64)
	if err != nil || id == 0 {
		return text, 0
	}
	return strings.TrimSpace(text[match[1]:]), id
}
