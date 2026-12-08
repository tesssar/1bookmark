package web

import (
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"os"

	_ "golang.org/x/image/webp"
)

// bgTone 是背景图的明暗特征，用来决定文字该用深色还是浅色。
type bgTone struct {
	Mean float64 `json:"mean"` // 平均相对亮度 0..1
	SD   float64 `json:"sd"`   // 亮度标准差，越大说明明暗越混杂
}

// toneSamples 是抽样网格边长：24x24 = 576 个点，足够判断整体明暗。
const toneSamples = 24

// maxTonePixels 是允许解码的最大像素数。超过就放弃测量，避免大图把内存撑爆。
const maxTonePixels = 64 << 20

// presetTone 是内置渐变的明暗特征（人工标注，渐变是纯 CSS，不用测量）。
var presetTone = map[string]bgTone{
	"aurora": {Mean: 0.78, SD: 0.12},
	"dusk":   {Mean: 0.10, SD: 0.10},
	"ocean":  {Mean: 0.76, SD: 0.12},
	"forest": {Mean: 0.74, SD: 0.12},
	"mono":   {Mean: 0.80, SD: 0.06},
}

// measureTone 解码图片并在网格上抽样，算出平均相对亮度与标准差。
func measureTone(path string) (bgTone, error) {
	f, err := os.Open(path)
	if err != nil {
		return bgTone{}, err
	}
	defer f.Close()

	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		return bgTone{}, fmt.Errorf("读取图片信息: %w", err)
	}
	if int64(cfg.Width)*int64(cfg.Height) > maxTonePixels {
		return bgTone{}, fmt.Errorf("图片尺寸过大（%dx%d），跳过明暗测量", cfg.Width, cfg.Height)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return bgTone{}, err
	}

	img, _, err := image.Decode(f)
	if err != nil {
		return bgTone{}, fmt.Errorf("解码图片: %w", err)
	}

	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return bgTone{}, fmt.Errorf("图片尺寸为 0")
	}

	var sum, sumSq float64
	n := 0
	for gy := 0; gy < toneSamples; gy++ {
		for gx := 0; gx < toneSamples; gx++ {
			x := b.Min.X + (2*gx+1)*w/(2*toneSamples)
			y := b.Min.Y + (2*gy+1)*h/(2*toneSamples)
			r, g, bl, _ := img.At(x, y).RGBA()
			l := relLuminance(float64(r)/65535, float64(g)/65535, float64(bl)/65535)
			sum += l
			sumSq += l * l
			n++
		}
	}

	mean := sum / float64(n)
	sd := math.Sqrt(math.Max(0, sumSq/float64(n)-mean*mean))
	return bgTone{Mean: mean, SD: sd}, nil
}

// relLuminance 按 WCAG 公式算相对亮度，先把 sRGB 转成线性空间。
func relLuminance(r, g, b float64) float64 {
	return 0.2126*linearize(r) + 0.7152*linearize(g) + 0.0722*linearize(b)
}

func linearize(c float64) float64 {
	if c <= 0.04045 {
		return c / 12.92
	}
	return math.Pow((c+0.055)/1.055, 2.4)
}

// mode 返回 body 上的明暗类名：
//   - on-light：背景偏亮 → 深色字 + 白色光晕
//   - on-dark ：背景偏暗 → 浅色字 + 深色光晕
//   - on-mixed：明暗混杂 → 浅色字 + 更强光晕 + 压暗背景
//
// 没测量过（tone 为零值）时按 on-mixed 兜底，宁可光晕重一点也别看不清。
func (t bgTone) mode() string {
	if t.Mean == 0 && t.SD == 0 {
		return "on-mixed"
	}
	switch {
	case t.Mean >= 0.36 && t.SD <= 0.30:
		return "on-light"
	case t.Mean <= 0.26 && t.SD <= 0.30:
		return "on-dark"
	default:
		return "on-mixed"
	}
}

// toneText 把明暗判断结果写成设置页里的一句人话。
func (t bgTone) toneText() string {
	switch t.mode() {
	case "on-light":
		return "背景偏亮，已自动用深色文字。"
	case "on-dark":
		return "背景偏暗，已自动用浅色文字。"
	default:
		return "背景明暗混杂，已用浅色文字加厚阴影。"
	}
}

func parseTone(raw string) (bgTone, bool) {
	if raw == "" {
		return bgTone{}, false
	}
	var t bgTone
	if err := json.Unmarshal([]byte(raw), &t); err != nil {
		return bgTone{}, false
	}
	return t, true
}
