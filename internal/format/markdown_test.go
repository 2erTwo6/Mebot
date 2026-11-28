package format

import "testing"

func TestStripMarkdown(t *testing.T) {
	cases := []struct{ in, want string }{
		{"# 标题\n**加粗** 和 *斜体* 和 `code`", "标题\n加粗 和 斜体 和 code"},
		{"- 第一项\n- 第二项", "第一项\n第二项"},
		{"1. 甲\n2. 乙", "甲\n乙"},
		{"> 引用\n> 第二行", "引用\n第二行"},
		{"[文档](https://a.b)", "文档 (https://a.b)"},
		{"![图](https://a.b/c.png)", "图"},
		{"foo_bar_baz", "foo_bar_baz"},
		{"| a | b |\n|---|---|\n| 1 | 2 |", "a b\n1 2"},
		{"```go\nfmt.Println(\"**x**\")\n```", "fmt.Println(\"**x**\")"},
		{"~~删除~~ 和 **粗**", "删除 和 粗"},
		{"---", ""},
	}
	for _, c := range cases {
		if got := StripMarkdown(c.in); got != c.want {
			t.Fatalf("StripMarkdown(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
