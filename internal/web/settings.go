package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tesssar/1bookmark/internal/bookmarks"
)

// 设置页：导入 / 导出入口、导入选项、背景外观。

// appearanceView 是当前生效的外观：背景预设、自定义图片、文字明暗。
type appearanceView struct {
	Preset     string
	ImageName  string
	HasImage   bool
	Tone       bgTone
	ToneKnown  bool
	TextChoice string // auto / dark / light
}

// appearance 读出当前生效的背景与文字明暗设置。
func (s *Server) appearance(ctx context.Context) appearanceView {
	a := appearanceView{Preset: defaultPreset, TextChoice: "auto"}

	if v, err := s.store.GetMeta(ctx, metaBgPreset); err == nil && isPreset(v) {
		a.Preset = v
	}
	if v, err := s.store.GetMeta(ctx, metaTextMode); err == nil && isTextChoice(v) {
		a.TextChoice = v
	}

	if name, err := s.store.GetMeta(ctx, metaBgImage); err == nil && name != "" && bgNameRe.MatchString(name) {
		if _, statErr := os.Stat(filepath.Join(s.bgDir, name)); statErr == nil {
			a.ImageName = name
			a.HasImage = true
		}
	}

	if a.HasImage {
		if raw, err := s.store.GetMeta(ctx, metaBgTone); err == nil {
			a.Tone, a.ToneKnown = parseTone(raw)
		}
	} else {
		a.Tone = presetTone[a.Preset]
		a.ToneKnown = true
	}
	return a
}

// modeOf 把「用户选择」和「自动判断」合成最终落在 body 上的类名。
func (a appearanceView) modeOf() string {
	switch a.TextChoice {
	case "dark": // 用户强制深色字 → 走亮背景那套配色
		return "on-light"
	case "light": // 用户强制浅色字 → 走暗背景那套配色
		return "on-dark"
	}
	return a.Tone.mode()
}

func isTextChoice(v string) bool {
	return v == "auto" || v == "dark" || v == "light"
}

// skipNames 读出导入时要忽略的顶层文件夹名单。
func (s *Server) skipNames(ctx context.Context) []string {
	v, err := s.store.GetMeta(ctx, metaSkipNames)
	if err != nil {
		v = defaultSkipNames
	}
	return splitNames(v)
}

// splitNames 把逗号、顿号、换行分隔的名单拆成干净的字符串切片。
func splitNames(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		switch r {
		case ',', '，', '、', ';', '；', '\n', '\r', '\t':
			return true
		}
		return false
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f != "" && utf8.RuneCountInString(f) <= 60 {
			out = append(out, f)
		}
		if len(out) >= 20 {
			break
		}
	}
	return out
}

// fillAppearance 把当前外观填进页面数据。
func (s *Server) fillAppearance(ctx context.Context, data *pageData) {
	a := s.appearance(ctx)
	data.BackgroundPreset = a.Preset
	data.HasImage = a.HasImage
	if a.HasImage {
		data.BgImageURL = "/background/" + a.ImageName
	}
	data.ToneMode = a.modeOf()
	data.TextChoice = a.TextChoice
	switch a.TextChoice {
	case "dark":
		data.ToneNote = "已手动指定为深色文字。"
	case "light":
		data.ToneNote = "已手动指定为浅色文字。"
	default:
		data.ToneNote = a.Tone.toneText()
	}
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	data := newPageData("设置")
	data.ShowBack = true // 左上角给一个返回，回到图标墙
	data.BackHref = "/"

	st, err := s.store.CountAll(ctx)
	if err != nil {
		log.Printf("统计数据失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "读取失败", "服务端出了点问题，请稍后重试。")
		return
	}
	data.Stats = st

	if v, err := s.store.GetMeta(ctx, metaSkipNames); err == nil {
		data.SkipNames = v
	} else {
		data.SkipNames = defaultSkipNames
	}

	data.LastImport = s.lastImportText(ctx)
	data.AccountUser = defaultUser
	data.DefaultPassword = IsDefaultPassword(ctx, s.store)
	if t, err := s.store.PasswordUpdatedAt(ctx); err == nil && t > 0 {
		data.PasswordUpdated = time.UnixMilli(t).Format("2006-01-02 15:04")
	}
	s.fillAppearance(ctx, data)
	data.Message = messageText(r.URL.Query().Get("msg"))
	s.render(w, http.StatusOK, "settings.html", data)
}

// lastImportText 把上次导入记录拼成一句人话。
func (s *Server) lastImportText(ctx context.Context) string {
	raw, err := s.store.GetMeta(ctx, metaLastImport)
	if err != nil || raw == "" {
		return ""
	}
	var info importInfo
	if err := json.Unmarshal([]byte(raw), &info); err != nil {
		return ""
	}
	text := fmt.Sprintf("%s 导入了 %d 个文件夹、%d 条书签",
		time.UnixMilli(info.At).Format("2006-01-02 15:04"), info.Folders, info.Links)
	if info.Skipped > 0 {
		text += fmt.Sprintf("，拆掉了 %d 个顶层外壳文件夹", info.Skipped)
	}
	return text
}

// messageText 把重定向带回来的状态码换成提示文案。
// 已知状态码用固定文案；改密码这类需要带具体原因的操作，直接透传原文（模板会自动转义）。
func messageText(code string) string {
	if code == "" {
		return ""
	}
	if txt := flashText(code); txt != "" {
		return txt
	}
	if utf8.RuneCountInString(code) > 60 {
		return "操作未完成，请重试。"
	}
	return code
}

// flashText 把重定向带回来的状态码换成提示文案。
func flashText(code string) string {
	switch code {
	case "bg-uploaded":
		return "背景图已更新。"
	case "bg-preset":
		return "背景已切换。"
	case "bg-cleared":
		return "已恢复默认背景。"
	case "import-options":
		return "导入选项已保存。"
	case "text-mode":
		return "文字颜色已保存。"
	}
	return ""
}

// handleTextMode 保存文字明暗：自动（按背景判断）/ 强制深色 / 强制浅色。
func (s *Server) handleTextMode(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "提交失败", "请回到设置页重试。")
		return
	}
	choice := strings.TrimSpace(r.FormValue("text_mode"))
	if !isTextChoice(choice) {
		s.renderError(w, r, http.StatusBadRequest, "没有这个选项", "请回到设置页重新选择。")
		return
	}
	if err := s.store.SetMeta(r.Context(), metaTextMode, choice); err != nil {
		log.Printf("保存文字颜色失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "保存失败", "服务端出了点问题，请稍后重试。")
		return
	}
	http.Redirect(w, r, "/settings?msg=text-mode", http.StatusSeeOther)
}

// handleImportOptions 保存「导入时忽略的顶层文件夹」名单。
func (s *Server) handleImportOptions(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "提交失败", "请回到设置页重试。")
		return
	}
	names := splitNames(r.FormValue("skip_names"))
	value := strings.Join(names, ", ")
	if err := s.store.SetMeta(r.Context(), metaSkipNames, value); err != nil {
		log.Printf("保存导入选项失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "保存失败", "服务端出了点问题，请稍后重试。")
		return
	}
	http.Redirect(w, r, "/settings?msg=import-options", http.StatusSeeOther)
}

// handleExport 把当前全部书签导出成 Netscape HTML 供下载（不落盘）。
func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	tree, err := s.store.ExportTree(r.Context())
	if err != nil {
		log.Printf("导出失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "导出失败", "服务端出了点问题，请稍后重试。")
		return
	}
	var buf bytes.Buffer
	if err := bookmarks.Write(&buf, tree); err != nil {
		log.Printf("导出失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "导出失败", "服务端出了点问题，请稍后重试。")
		return
	}
	name := "1bookmarks-export-" + stamp() + ".html"
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Content-Length", fmt.Sprint(buf.Len()))
	if _, err := w.Write(buf.Bytes()); err != nil {
		log.Printf("写出导出内容失败: %v", err)
	}
}

// ---------- 背景 ----------

// sniffImage 按文件头判断图片类型，只认 PNG / JPEG / GIF / WebP。
func sniffImage(b []byte) (ext string, ok bool) {
	switch {
	case len(b) >= 8 && bytes.Equal(b[:8], []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}):
		return "png", true
	case len(b) >= 3 && b[0] == 0xff && b[1] == 0xd8 && b[2] == 0xff:
		return "jpg", true
	case len(b) >= 6 && (bytes.HasPrefix(b, []byte("GIF87a")) || bytes.HasPrefix(b, []byte("GIF89a"))):
		return "gif", true
	case len(b) >= 12 && bytes.HasPrefix(b, []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WEBP")):
		return "webp", true
	}
	return "", false
}

func (s *Server) handleBackgroundUpload(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	r.Body = http.MaxBytesReader(w, r.Body, maxImageBytes+1<<20)
	if err := r.ParseMultipartForm(4 << 20); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "上传失败", "图片太大或格式不对，上限 12 MB。")
		return
	}
	file, _, err := r.FormFile("image")
	if err != nil {
		s.renderError(w, r, http.StatusBadRequest, "没有选择图片", "请选择一张 PNG、JPG、WebP 或 GIF 图片。")
		return
	}
	defer file.Close()

	raw, err := io.ReadAll(io.LimitReader(file, maxImageBytes))
	if err != nil {
		s.renderError(w, r, http.StatusBadRequest, "读取图片失败", "请重新上传一次。")
		return
	}
	ext, ok := sniffImage(raw)
	if !ok {
		s.renderError(w, r, http.StatusBadRequest, "这不是支持的图片",
			"只接受 PNG、JPG、WebP、GIF，文件头校验没通过。")
		return
	}

	if err := os.MkdirAll(s.bgDir, 0o750); err != nil {
		log.Printf("创建背景目录失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "保存失败", "数据目录不可写，请检查挂载权限。")
		return
	}
	name := uniqueName(s.bgDir, "bg-"+stamp(), "."+ext)
	path := filepath.Join(s.bgDir, name)
	if err := os.WriteFile(path, raw, 0o640); err != nil {
		log.Printf("写入背景图失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "保存失败", "数据目录不可写，请检查挂载权限。")
		return
	}

	// 测量明暗，写不进也没关系：模式会兜底成 on-mixed，文字照样看得清。
	toneRaw := ""
	if tone, terr := measureTone(path); terr != nil {
		log.Printf("测量背景明暗失败: %v", terr)
	} else if b, merr := json.Marshal(tone); merr == nil {
		toneRaw = string(b)
	}
	if err := s.store.SetMeta(ctx, metaBgTone, toneRaw); err != nil {
		log.Printf("记录背景明暗失败: %v", err)
	}

	old, _ := s.store.GetMeta(ctx, metaBgImage)
	if err := s.store.SetMeta(ctx, metaBgImage, name); err != nil {
		log.Printf("记录背景图失败: %v", err)
		_ = os.Remove(filepath.Join(s.bgDir, name))
		s.renderError(w, r, http.StatusInternalServerError, "保存失败", "服务端出了点问题，请稍后重试。")
		return
	}
	if old != "" && old != name && bgNameRe.MatchString(old) {
		if err := os.Remove(filepath.Join(s.bgDir, old)); err != nil && !os.IsNotExist(err) {
			log.Printf("清理旧背景图失败: %v", err)
		}
	}
	http.Redirect(w, r, "/settings?msg=bg-uploaded", http.StatusSeeOther)
}

func (s *Server) handleBackgroundPreset(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	preset := strings.TrimSpace(r.FormValue("preset"))
	if !isPreset(preset) {
		s.renderError(w, r, http.StatusBadRequest, "没有这个背景", "请回到设置页重新选择。")
		return
	}
	if err := s.store.SetMeta(ctx, metaBgPreset, preset); err != nil {
		log.Printf("保存背景预设失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "保存失败", "服务端出了点问题，请稍后重试。")
		return
	}
	// 选预设等于放弃自定义图片
	s.dropBackgroundImage(ctx)
	http.Redirect(w, r, "/settings?msg=bg-preset", http.StatusSeeOther)
}

func (s *Server) handleBackgroundClear(w http.ResponseWriter, r *http.Request) {
	s.dropBackgroundImage(r.Context())
	http.Redirect(w, r, "/settings?msg=bg-cleared", http.StatusSeeOther)
}

func (s *Server) dropBackgroundImage(ctx context.Context) {
	old, err := s.store.GetMeta(ctx, metaBgImage)
	if err == nil && old != "" && bgNameRe.MatchString(old) {
		if err := os.Remove(filepath.Join(s.bgDir, old)); err != nil && !os.IsNotExist(err) {
			log.Printf("清理背景图失败: %v", err)
		}
	}
	if err := s.store.SetMeta(ctx, metaBgImage, ""); err != nil {
		log.Printf("清空背景图记录失败: %v", err)
	}
}

// handleBackgroundImage 输出背景图。
//
// 地址里带文件名，而文件名每次上传都不同，所以可以放心用 immutable 强缓存：
// 浏览器只下载一次，之后进任何页面、任何文件夹都直接走本地缓存，不会重新刷新。
func (s *Server) handleBackgroundImage(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !bgNameRe.MatchString(name) {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(s.bgDir, name)
	info, err := os.Stat(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("ETag", fmt.Sprintf(`"%s-%d"`, name, info.Size()))
	http.ServeFile(w, r, path)
}
