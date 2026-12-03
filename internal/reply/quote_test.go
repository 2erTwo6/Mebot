package reply

import "testing"

func TestParseQuotePrefix(t *testing.T) {
	tests := []struct {
		name     string
		text     string
		wantText string
		wantID   int64
	}{
		{
			name:     "leading quote",
			text:     "[引用:123456] 你说得对",
			wantText: "你说得对",
			wantID:   123456,
		},
		{
			name:     "whitespace and full width colon",
			text:     "  \n[引用：10001]\n你好",
			wantText: "你好",
			wantID:   10001,
		},
		{
			name:     "quote message wording",
			text:     "[引用消息:42] 收到",
			wantText: "收到",
			wantID:   42,
		},
		{
			name:     "negative platform id",
			text:     "[引用:-12345] 好的",
			wantText: "好的",
			wantID:   -12345,
		},
		{
			name:     "marker in the middle stays text",
			text:     "我说 [引用:123] 这句",
			wantText: "我说 [引用:123] 这句",
			wantID:   0,
		},
		{
			name:     "no marker",
			text:     "普通消息",
			wantText: "普通消息",
			wantID:   0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotText, gotID := parseQuotePrefix(tt.text)
			if gotText != tt.wantText || gotID != tt.wantID {
				t.Fatalf("parseQuotePrefix(%q) = (%q, %d), want (%q, %d)",
					tt.text, gotText, gotID, tt.wantText, tt.wantID)
			}
		})
	}
}

func TestParseMetadataPrefix(t *testing.T) {
	gotText, gotID := parseMetadataPrefix("  [消息ID:1512018442]\n正文")
	if gotText != "正文" || gotID != 1512018442 {
		t.Fatalf("parseMetadataPrefix = (%q, %d)", gotText, gotID)
	}
	gotText, gotID = parseMetadataPrefix("正文 [消息ID:1]")
	if gotText != "正文 [消息ID:1]" || gotID != 0 {
		t.Fatalf("mid-text metadata should stay: (%q, %d)", gotText, gotID)
	}
}
