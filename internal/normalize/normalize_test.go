package normalize

import (
	"reflect"
	"strings"
	"testing"
)

// TestNormalizeText 验证 NFKC、繁简转换、去空白、小写化和符号保留的组合效果
func TestNormalizeText(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"繁简与大小写", "  ＡＢＣ 開心  ", "abc 开心"},
		{"保留颜文字和标点", "  \\_(ツ)_/  ", "\\_(ツ)_/"},
		{"保留 emoji", "  😂 好耶  ", "😂 好耶"},
		{"合并兼容字符", "ＡＢＣ１２３", "abc123"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := NormalizeText(tc.in); got != tc.want {
				t.Fatalf("NormalizeText(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestNormalizeList 验证列表元素去空、规范化后去重且保留首次出现顺序
func TestNormalizeList(t *testing.T) {
	t.Parallel()
	got := NormalizeList([]string{" 开心 ", "開心", "", "Emoji 😂", "emoji 😂", "  "})
	want := []string{"开心", "emoji 😂"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("NormalizeList = %#v, want %#v", got, want)
	}
	if empty := NormalizeList(nil); empty == nil || len(empty) != 0 {
		t.Fatalf("NormalizeList(nil) 应返回非 nil 空列表，得到 %#v", empty)
	}
	if joined := JoinList([]string{"疲惫", "无奈", "疲惫"}); joined != "疲惫 | 无奈" {
		t.Fatalf("JoinList = %q", joined)
	}
}

// TestNormalizeTag 验证中文、英文和中英混排标签的规范化以及空格和标点限制
func TestNormalizeTag(t *testing.T) {
	t.Parallel()
	valid := map[string]string{
		" 疲憊 ":       "疲惫",
		"Happy Face": "happy face",
		"AI":         "ai",
		"3D":         "3d",
		"中二":         "中二",
		"DVD碟盒":      "dvd碟盒",
		"开心 happy":   "开心 happy",
		"3D眼镜":       "3d眼镜",
		"DVD 碟盒":     "dvd 碟盒",
	}
	for input, want := range valid {
		got, ok := NormalizeTag(input)
		if !ok || got != want {
			t.Errorf("NormalizeTag(%q) = %q, %v，期望 %q, true", input, got, ok, want)
		}
	}
	invalid := []string{"", "  ", "Happy  Face", "a-b", "开心！", "emoji😂", "开心，happy", "开心\thappy", strings.Repeat("长", 21)}
	for _, input := range invalid {
		if got, ok := NormalizeTag(input); ok {
			t.Errorf("NormalizeTag(%q) = %q，期望被拒绝", input, got)
		}
	}
}
