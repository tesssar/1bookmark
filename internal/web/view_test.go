package web

import (
	"testing"

	"github.com/tesssar/1bookmark/internal/store"
)

func TestInitialFor(t *testing.T) {
	cases := []struct {
		name  string
		title string
		host  string
		want  string
	}{
		{"普通标题取首字母", "GitHub", "github.com", "G"},
		{"空标题退到域名", "", "www.apple.com", "A"},
		{"网址当标题按域名取字母", "https://www.apple.com", "www.apple.com", "A"},
		{"网址当标题且没传 host", "https://github.com/tesssar/1bookmark", "", "G"},
		{"跳过标点", "「少数派」", "sspai.com", "少"},
		{"跳过 emoji", "🎉 Party", "example.com", "P"},
		{"纯空白退到域名", "   ", "m.zhihu.com", "Z"},
		{"中文标题取首字", "知乎", "www.zhihu.com", "知"},
		{"数字开头", "1Password", "1password.com", "1"},
		{"标题与域名都没有", "", "", "?"},
		{"IP 地址取数字", "https://127.0.0.1:8080/", "", "1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := initialFor(c.title, c.host); got != c.want {
				t.Fatalf("initialFor(%q, %q) = %q, 想要 %q", c.title, c.host, got, c.want)
			}
		})
	}
}

func TestSiteDomain(t *testing.T) {
	cases := map[string]string{
		"www.apple.com":   "apple.com",
		"m.zhihu.com":     "zhihu.com",
		"zhihu.com":       "zhihu.com",
		"WWW.GITHUB.COM.": "github.com",
		"127.0.0.1":       "127.0.0.1",
		"localhost":       "localhost",
		"":                "",
	}
	for in, want := range cases {
		if got := siteDomain(in); got != want {
			t.Fatalf("siteDomain(%q) = %q, 想要 %q", in, got, want)
		}
	}
}

func TestColorForUsesSiteDomain(t *testing.T) {
	if a, b := colorFor("www.apple.com"), colorFor("apple.com"); a != b {
		t.Fatalf("www 与主域颜色不一致: %d != %d", a, b)
	}
	if a, b := colorFor("m.zhihu.com"), colorFor("zhihu.com"); a != b {
		t.Fatalf("m 子域与主域颜色不一致: %d != %d", a, b)
	}
	for _, host := range []string{"github.com", "apple.com", "zhihu.com", ""} {
		if c := colorFor(host); c < 0 || c > 7 {
			t.Fatalf("colorFor(%q) = %d, 超出 0-7", host, c)
		}
	}
}

func TestTilesFromLetters(t *testing.T) {
	children := []store.Child{
		{Kind: store.KindLink, UID: "u1", Name: "https://www.apple.com", URL: "https://www.apple.com"},
		{Kind: store.KindFolder, UID: "f1", Name: "工作", Count: 2},
	}
	previews := map[string][]store.PreviewLink{
		"f1": {
			{URL: "https://m.zhihu.com/", Title: ""},
			{URL: "https://github.com/", Title: "GitHub"},
		},
	}

	got := tilesFrom(children, previews, true)
	if len(got) != 2 {
		t.Fatalf("tilesFrom 返回 %d 项, 想要 2", len(got))
	}
	if got[0].Initial != "A" {
		t.Fatalf("网址当标题的首字母 = %q, 想要 A", got[0].Initial)
	}
	if len(got[1].Preview) != 2 {
		t.Fatalf("文件夹预览格数 = %d, 想要 2", len(got[1].Preview))
	}
	if got[1].Preview[0].Initial != "Z" {
		t.Fatalf("预览首字母 = %q, 想要 Z", got[1].Preview[0].Initial)
	}
	if got[1].Preview[1].Initial != "G" {
		t.Fatalf("预览首字母 = %q, 想要 G", got[1].Preview[1].Initial)
	}
}

func TestHitsFromLetters(t *testing.T) {
	got := hitsFrom([]store.Hit{
		{UID: "u1", Title: "https://www.bilibili.com", URL: "https://www.bilibili.com", Path: "影视"},
	})
	if len(got) != 1 || got[0].Initial != "B" {
		t.Fatalf("搜索结果首字母 = %+v, 想要 B", got)
	}
}
