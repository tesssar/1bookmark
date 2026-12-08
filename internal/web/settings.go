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

// appearance 读出当前生效的背景：预设名 + 是否用了自定义图片。
func (s *Server) appearance(ctx context.Context) (string, bool) {
	preset := defaultPreset
	if v, err := s.store.GetMeta(ctx, metaBgPreset); err == nil && isPreset(v) {
		preset = v
	}
	name, err := s.store.GetMeta(ctx, metaBgImage)
	hasImage := false
	if err == nil && name != "" && bgNameRe.MatchString(name) {
		if _, statErr := os.Stat(filepath.Join(s.bgDir, name)); statErr == nil {
			hasImage = true
		}
	}
	return preset, hasImage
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

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	data := newPageData("设置")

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
	data.BackgroundPreset, data.HasImage = s.appearance(ctx)
	data.Message = flashText(r.URL.Query().Get("msg"))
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
	}
	return ""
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
	if err := os.WriteFile(filepath.Join(s.bgDir, name), raw, 0o640); err != nil {
		log.Printf("写入背景图失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "保存失败", "数据目录不可写，请检查挂载权限。")
		return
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

// handleBackgroundCurrent 输出当前自定义背景图。地址固定，模板里不用拼文件名。
func (s *Server) handleBackgroundCurrent(w http.ResponseWriter, r *http.Request) {
	name, err := s.store.GetMeta(r.Context(), metaBgImage)
	if err != nil || name == "" || !bgNameRe.MatchString(name) {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(s.bgDir, name)
	if _, err := os.Stat(path); err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	http.ServeFile(w, r, path)
}
