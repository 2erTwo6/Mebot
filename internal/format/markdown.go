// Package format renders model output for QQ without changing what is stored
// for the model itself.
package format

import (
	"regexp"
	"strings"
)

var (
	reImage    = regexp.MustCompile(`!\[([^\]]*)\]\(([^)\s]+)\)`)
	reLink     = regexp.MustCompile(`\[([^\]]+)\]\(([^)\s]+)\)`)
	reBoldStar = regexp.MustCompile(`\*\*([^*\n]+)\*\*`)
	reBoldUnd  = regexp.MustCompile(`__([^_\n]+)__`)
	reStrike   = regexp.MustCompile(`~~([^~\n]+)~~`)
	reCode     = regexp.MustCompile("`([^`\n]+)`")
	reItalic   = regexp.MustCompile(`\*([^*\n]+)\*`)
	reEmUnd    = regexp.MustCompile(`(^|[^\w])_([^_\n]+)_([^\w]|$)`)
	reHTML     = regexp.MustCompile(`<[^>\n]+>`)
	reEscape   = regexp.MustCompile(`\\([\\` + "`" + `*_{}\[\]()#+\-.!>~|])`)
	reHeading  = regexp.MustCompile(`^\s*#{1,6}\s+`)
	reQuote    = regexp.MustCompile(`^\s*(>\s?)+`)
	reList     = regexp.MustCompile(`^(\s*)([-*+]|\d+[.)])\s+`)
	reRule     = regexp.MustCompile(`^\s*(?:-\s*){3,}$|^\s*(?:\*\s*){3,}$|^\s*(?:_\s*){3,}$`)
	reTableSep = regexp.MustCompile(`^\s*\|?[\s:|-]*-[\s:|-]*\|?\s*$`)
	reSpaces   = regexp.MustCompile(`[ \t]{2,}`)
	reBlanks   = regexp.MustCompile(`\n{3,}`)
)

// StripMarkdown removes common Markdown decoration for display in QQ. Code
// block contents are kept verbatim; only the fence lines are dropped.
func StripMarkdown(s string) string {
	if strings.TrimSpace(s) == "" {
		return s
	}
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	inFence := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence {
			out = append(out, line)
			continue
		}
		if reRule.MatchString(line) {
			continue
		}
		if reTableSep.MatchString(line) && strings.ContainsAny(line, "-|: ") {
			continue
		}
		line = reHeading.ReplaceAllString(line, "")
		line = reQuote.ReplaceAllString(line, "")
		line = reList.ReplaceAllString(line, "$1")
		if strings.Contains(line, "|") {
			line = strings.ReplaceAll(line, "|", " ")
			line = reSpaces.ReplaceAllString(line, " ")
			line = strings.TrimSpace(line)
		}
		line = strings.TrimRight(inline(line), " \t")
		out = append(out, line)
	}
	text := strings.Join(out, "\n")
	text = reBlanks.ReplaceAllString(text, "\n\n")
	return strings.TrimSpace(text)
}

func inline(line string) string {
	line = reImage.ReplaceAllString(line, "$1")
	line = reLink.ReplaceAllString(line, "$1 ($2)")
	line = reCode.ReplaceAllString(line, "$1")
	line = reBoldStar.ReplaceAllString(line, "$1")
	line = reBoldUnd.ReplaceAllString(line, "$1")
	line = reStrike.ReplaceAllString(line, "$1")
	line = reItalic.ReplaceAllString(line, "$1")
	line = reEmUnd.ReplaceAllString(line, "$1$2$3")
	line = reHTML.ReplaceAllString(line, "")
	line = reEscape.ReplaceAllString(line, "$1")
	return line
}
