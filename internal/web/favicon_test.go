package web

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

// 图标挑选与尺寸判断的测试。不需要网络，全部用构造的输入。

func pngOf(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 200, G: 100, B: 50, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func TestBigEnough(t *testing.T) {
	cases := []struct {
		name string
		w, h int
		ext  string
		want bool
	}{
		{"16x16 太小", 16, 16, ".png", false},
		{"32x32 太小", 32, 32, ".png", false},
		{"48x48 太小", 48, 48, ".png", false},
		{"64x64 够用", 64, 64, ".png", true},
		{"180x180 够用", 180, 180, ".png", true},
		{"宽高不等", 64, 32, ".png", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := bigEnough(pngOf(c.w, c.h), c.ext); got != c.want {
				t.Fatalf("bigEnough(%dx%d) = %v, want %v", c.w, c.h, got, c.want)
			}
		})
	}

	// SVG 没有固定像素，永远放行
	if !bigEnough([]byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`), ".svg") {
		t.Fatal("SVG 应始终放行")
	}

	// 认不出尺寸的位图一律不要 —— 之前这里放行，导致 16×16 的糊图标一路畅通
	if bigEnough([]byte("not an image at all"), ".png") {
		t.Error("无法解析的位图不应放行")
	}
}

// icoOf 构造一个声明了若干帧的 ICO 文件头（不含实际图像数据，足够解析尺寸）。
func icoOf(sizes ...int) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0, 0})              // 保留
	buf.Write([]byte{1, 0})              // 类型：图标
	buf.Write([]byte{byte(len(sizes)), 0}) // 帧数
	for _, s := range sizes {
		b := byte(s)
		if s >= 256 {
			b = 0 // ICO 用 0 表示 256
		}
		buf.Write([]byte{b, b, 0, 0})       // 宽、高、调色板数、保留
		buf.Write([]byte{1, 0, 32, 0})      // 平面数、位深
		buf.Write([]byte{0, 0, 0, 0})       // 数据长度
		buf.Write([]byte{0, 0, 0, 0})       // 数据偏移
	}
	return buf.Bytes()
}

func TestIcoSize(t *testing.T) {
	cases := []struct {
		name  string
		data  []byte
		want  int
		wantOK bool
	}{
		{"单帧 16", icoOf(16), 16, true},
		{"多帧取最大", icoOf(16, 32, 48), 48, true},
		{"256 用 0 表示", icoOf(16, 256), 256, true},
		{"空文件", nil, 0, false},
		{"不是 ICO", []byte("PNG fake data here"), 0, false},
		{"帧数与数据不符", icoOf(16, 32)[:20], 0, false}, // 声明 2 帧但目录项被截断
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w, h, ok := icoSize(c.data)
			if ok != c.wantOK {
				t.Fatalf("icoSize ok = %v, want %v", ok, c.wantOK)
			}
			if ok && (w != c.want || h != c.want) {
				t.Errorf("icoSize = %dx%d, want %d", w, h, c.want)
			}
		})
	}

	// .ico 必须真的走尺寸把关，不能像以前那样因为「解析失败」而放行
	if bigEnough(icoOf(16, 32), ".ico") {
		t.Error("16/32 的 ICO 不应通过 bigEnough")
	}
	if !bigEnough(icoOf(16, 180), ".ico") {
		t.Error("含 180 帧的 ICO 应通过 bigEnough")
	}
}

func TestParseLargestSize(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"32x32", 32},
		{"16x16 32x32 64x64", 64},
		{"any", 0}, // any 只说明「任意尺寸」，不等于真的大
		{"", 0},
		{"garbage", 0},
		{"192x192", 192},
		{"any 64x64", 64},
	}
	for _, c := range cases {
		if got := parseLargestSize(c.in); got != c.want {
			t.Errorf("parseLargestSize(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestIconScore(t *testing.T) {
	if iconScore("mask-icon", "", "") != 0 {
		t.Error("mask-icon 是单色 SVG，不适合铺满，应被排除")
	}
	// 百度那种 rel="icon" ... mask 的写法同样要排除
	if iconScore("icon mask", "any", "") != 0 {
		t.Error("带 mask 的 icon 应被排除")
	}
	if iconScore("icon", "", "") == 0 {
		t.Error("普通 icon 应被接受")
	}

	// apple-touch-icon 应高于一切；SVG 矢量放大不糊，排在位图之前
	apple := iconScore("apple-touch-icon", "", "")
	plain := iconScore("icon", "", "")
	svg := iconScore("icon", "", "image/svg+xml")
	big := iconScore("icon", "192x192", "")

	if !(apple > svg && svg > big && big > plain) {
		t.Errorf("优先级应满足 apple-touch-icon > svg > 大尺寸 icon > 普通 icon，实际 %d %d %d %d",
			apple, svg, big, plain)
	}

	// 声明了 sizes 的 apple-touch-icon 更优先
	if iconScore("apple-touch-icon", "180x180", "") <= apple {
		t.Error("带 sizes 的 apple-touch-icon 应比不带 sizes 的更优先")
	}
}

func TestFindIconLinksOrderAndResolve(t *testing.T) {
	page := []byte(`<html><head>
		<link rel="icon" href="/favicon.ico">
		<link rel="icon" type="image/png" sizes="192x192" href="/big.png">
		<link rel="apple-touch-icon" href="/apple.png">
		<link rel="mask-icon" href="/mask.svg">
		<link rel="icon" href="data:image/png;base64,AAAA">
	</head><body></body></html>`)

	got := findIconLinks(page, "https://example.com/")
	if len(got) == 0 {
		t.Fatal("应找到候选图标")
	}

	// apple-touch-icon 必须排第一
	if got[0] != "https://example.com/apple.png" {
		t.Errorf("第一位应是 apple-touch-icon，实际 %q（全部：%v）", got[0], got)
	}
	// 声明了 192x192 的应排在普通 favicon.ico 前面
	var bigIdx, icoIdx = -1, -1
	for i, u := range got {
		if u == "https://example.com/big.png" {
			bigIdx = i
		}
		if u == "https://example.com/favicon.ico" {
			icoIdx = i
		}
	}
	if bigIdx == -1 || icoIdx == -1 || bigIdx > icoIdx {
		t.Errorf("192x192 应排在 favicon.ico 之前（big=%d ico=%d，全部：%v）", bigIdx, icoIdx, got)
	}

	// mask-icon 与 data: 都不应出现
	for _, u := range got {
		if u == "https://example.com/mask.svg" {
			t.Error("mask-icon 不应入选")
		}
		if len(u) > 5 && u[:5] == "data:" {
			t.Error("data: 地址不应入选")
		}
	}
}

func TestFindIconLinksRelativeAndEmpty(t *testing.T) {
	if got := findIconLinks([]byte(`<html><head></head></html>`), "https://example.com/"); len(got) != 0 {
		t.Errorf("没有 icon 链接时应返回空，实际 %v", got)
	}
	if got := findIconLinks([]byte(`not html at all`), "https://example.com/"); len(got) != 0 {
		t.Errorf("解析失败时应返回空，实际 %v", got)
	}

	// 相对路径要按 base 解析
	page := []byte(`<html><head><link rel="apple-touch-icon" href="assets/icon.png"></head></html>`)
	got := findIconLinks(page, "https://example.com/app/page/")
	if len(got) != 1 || got[0] != "https://example.com/app/page/assets/icon.png" {
		t.Errorf("相对地址解析不对：%v", got)
	}
}
