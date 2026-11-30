package reply

import (
	"testing"

	"github.com/2erTwo6/mebot/internal/onebot"
)

func TestParseMentionSegments(t *testing.T) {
	tests := []struct {
		name string
		text string
		want []onebot.Segment
	}{
		{
			name: "no mention",
			text: "普通消息",
			want: []onebot.Segment{onebot.Text("普通消息")},
		},
		{
			name: "single mention",
			text: "@1755223698 你好",
			want: []onebot.Segment{onebot.At(1755223698), onebot.Text(" 你好")},
		},
		{
			name: "mention after Chinese text",
			text: "你好@10001，你看下",
			want: []onebot.Segment{onebot.Text("你好"), onebot.At(10001), onebot.Text("，你看下")},
		},
		{
			name: "multiple mentions",
			text: "@10001 @10002 请确认",
			want: []onebot.Segment{onebot.At(10001), onebot.Text(" "), onebot.At(10002), onebot.Text(" 请确认")},
		},
		{
			name: "email is not a mention",
			text: "name@12345 是邮箱片段",
			want: []onebot.Segment{onebot.Text("name@12345 是邮箱片段")},
		},
		{
			name: "too short is not a mention",
			text: "@1234 你好",
			want: []onebot.Segment{onebot.Text("@1234 你好")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseMentionSegments(tt.text)
			if len(got) != len(tt.want) {
				t.Fatalf("segments = %#v, want %#v", got, tt.want)
			}
			for i := range got {
				if got[i].Type != tt.want[i].Type {
					t.Fatalf("segment %d type = %q, want %q", i, got[i].Type, tt.want[i].Type)
				}
				for k, v := range tt.want[i].Data {
					if got[i].Data[k] != v {
						t.Fatalf("segment %d data[%q] = %#v, want %#v", i, k, got[i].Data[k], v)
					}
				}
			}
		})
	}
}
