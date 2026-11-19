package wechat

import "testing"

func TestFilterMarkdown(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "strip CJK italic and bold-italic",
			in:   "这是 *斜体中文* 和 _下划线中文_ 以及 ***粗斜体中文***",
			want: "这是 斜体中文 和 下划线中文 以及 **粗斜体中文**",
		},
		{
			name: "preserve non-CJK italic and bold",
			in:   "Keep *italic* and _under_ and **粗体** and ***bolditalic***",
			want: "Keep *italic* and _under_ and **粗体** and ***bolditalic***",
		},
		{
			name: "strip H5 and H6 but keep H1-H4",
			in:   "# H1\n#### H4\n##### 五级标题\n###### 六级标题",
			want: "# H1\n#### H4\n五级标题\n六级标题",
		},
		{
			name: "remove markdown images",
			in:   "Before ![alt text](https://example.com/a.png) after",
			want: "Before  after",
		},
		{
			name: "preserve code fences and inline code",
			in:   "Use `*中文*` inline\n```go\n// *中文* ##### heading ![a](b)\n```\nDone",
			want: "Use `*中文*` inline\n```go\n// *中文* ##### heading ![a](b)\n```\nDone",
		},
		{
			name: "preserve horizontal rules",
			in:   "Top\n---\n***\n___\nBottom",
			want: "Top\n---\n***\n___\nBottom",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := FilterMarkdown(tc.in); got != tc.want {
				t.Fatalf("FilterMarkdown:\ngot:  %q\nwant: %q", got, tc.want)
			}
		})
	}
}
