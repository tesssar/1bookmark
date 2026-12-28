package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tesssar/1bookmark/internal/bookmarks"
	"github.com/tesssar/1bookmark/internal/store"
)

// 设置页：导入 / 导出入口、导入选项、背景外观。

// appearanceView 是当前生效的外观：背景预设、自定义图片、明暗模式。
type appearanceView struct {
	Preset    string
	ImageName string
	HasImage  bool
	Tone      bgTone
	ToneKnown bool
	Mode      string // auto / light / dark
}

// appearance 读出当前生效的背景与明暗模式设置。
func (s *Server) appearance(ctx context.Context) appearanceView {
	a := appearanceView{Preset: defaultPreset, Mode: "auto"}

	if v, err := s.store.GetMeta(ctx, metaBgPreset); err == nil && isPreset(v) {
		a.Preset = v
	}
	if v, err := s.store.GetMeta(ctx, metaAppearance); err == nil && isAppearance(v) {
		a.Mode = v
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

// modeOf 把「用户选择的外观」和「按背景自动判断」合成最终落在 body 上的类名。
//
// 用户手动选主题时额外加 force-light / force-dark：手动选择可能和背景本身
// 的亮度相反（亮色极光背景 + 暗主题），这时光换文字颜色不够，背景也要一起压暗
// 或提亮，否则浅色字会直接落在亮背景上读不出来。
func (a appearanceView) modeOf() string {
	switch a.Mode {
	case "light": // 亮主题：不管背景什么样，都用亮底深色字那套
		return "on-light force-light"
	case "dark": // 暗主题：不管背景什么样，都用暗底浅色字那套
		return "on-dark force-dark"
	}
	return a.Tone.mode()
}

func isAppearance(v string) bool {
	return v == "auto" || v == "light" || v == "dark"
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
	data.Appearance = a.Mode
	data.FolderBadge = s.folderBadge(ctx)
	switch a.Mode {
	case "light":
		data.ToneNote = "已固定为浅色模式。"
	case "dark":
		data.ToneNote = "已固定为深色模式。"
	default:
		data.ToneNote = a.Tone.toneText()
	}
}

// folderBadge 读出「文件夹数量角标」开关。没记录过就默认打开。
func (s *Server) folderBadge(ctx context.Context) bool {
	v, err := s.store.GetMeta(ctx, metaFolderBadge)
	if err != nil {
		return true
	}
	return v != "off"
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
	data.AccountUser = s.currentUsername(ctx)
	data.DefaultPassword = IsDefaultPassword(ctx, s.store)
	if t, err := s.store.PasswordUpdatedAt(ctx); err == nil && t > 0 {
		data.PasswordUpdated = time.UnixMilli(t).Format("2006-01-02 15:04")
	}
	// 浏览器同步：全部有效令牌、刚生成的明文（只显示一次）、备份列表。
	if tokens, err := s.store.ListSyncTokens(ctx); err == nil {
		for _, t := range tokens {
			v := syncTokenView{
				Hash:    t.Hash,
				Name:    t.Name,
				Created: time.UnixMilli(t.CreatedAt).Format("2006-01-02 15:04"),
			}
			if t.LastUsedAt > 0 {
				v.LastUsed = time.UnixMilli(t.LastUsedAt).Format("2006-01-02 15:04")
			}
			data.SyncTokens = append(data.SyncTokens, v)
		}
	}
	// 令牌明文只由「生成令牌」请求通过 context 带进来，只在本次渲染显示；
	// 不再从 URL query 读取，避免明文落到历史、反代日志或 Referer。
	if plain, ok := r.Context().Value(syncTokenPlainKey{}).(string); ok {
		data.SyncTokenPlain = plain
	}
	if name, ok := r.Context().Value(syncTokenNameKey{}).(string); ok {
		data.SyncTokenName = name
	}
	for _, b := range s.syncBackups() {
		if b.Kind == "browser" {
			data.BrowserBackups = append(data.BrowserBackups, b)
		} else {
			data.ServerBackups = append(data.ServerBackups, b)
		}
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
		return "壁纸已更新。"
	case "bg-preset":
		return "背景已切换。"
	case "bg-cleared":
		return "已恢复默认背景。"
	case "import-options":
		return "导入选项已保存。"
	case "appearance":
		return "主题已保存。"
	case "badge":
		return "角标设置已保存。"
	case "reset-done":
		return "已恢复出厂设置，账户回到初始的 admin / password。"
	case "sync-token-deleted":
		return "同步令牌已删除，对应终端需要重新填入新令牌。"
	}
	return ""
}

// handleAppearance 保存外观模式：自动（按背景判断）/ 亮主题 / 暗主题。
func (s *Server) handleAppearance(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "提交失败", "请回到设置页重试。")
		return
	}
	mode := strings.TrimSpace(r.FormValue("appearance"))
	if !isAppearance(mode) {
		s.renderError(w, r, http.StatusBadRequest, "没有这个选项", "请回到设置页重新选择。")
		return
	}
	if err := s.store.SetMeta(r.Context(), metaAppearance, mode); err != nil {
		log.Printf("保存外观失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "保存失败", "服务端出了点问题，请稍后重试。")
		return
	}
	http.Redirect(w, r, "/settings?msg=appearance", http.StatusSeeOther)
}

// handleFolderBadge 保存「文件夹数量角标」开关。
func (s *Server) handleFolderBadge(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "提交失败", "请回到设置页重试。")
		return
	}
	// 复选框不勾选时表单里根本没有这个字段，所以「不在」就是关
	value := "on"
	if r.FormValue("badge") != "on" {
		value = "off"
	}
	if err := s.store.SetMeta(r.Context(), metaFolderBadge, value); err != nil {
		log.Printf("保存角标开关失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "保存失败", "服务端出了点问题，请稍后再试。")
		return
	}
	http.Redirect(w, r, "/settings?msg=badge", http.StatusSeeOther)
}

// handleImportOptions 保存「导入时忽略的顶层文件夹」名单。
func (s *Server) handleImportOptions(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "提交失败", "请回到设置页重试。")
		return
	}
	names := splitNames(r.FormValue("skip_names"))
	value := strings.Join(names, ",")
	if err := s.store.SetMeta(r.Context(), metaSkipNames, value); err != nil {
		log.Printf("保存导入选项失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "保存失败", "服务端出了点问题，请稍后重试。")
		return
	}
	http.Redirect(w, r, "/settings?msg=import-options", http.StatusSeeOther)
}

// exportTree 取出整棵书签树，并按「导入时忽略的顶层文件夹」名单把外壳恢复回去。
// 导入剥掉一层、导出包回一层，往返一致，导出文件再导入不会越导越少一层。
func (s *Server) exportTree(ctx context.Context) (*store.TreeNode, error) {
	tree, err := s.store.ExportTree(ctx)
	if err != nil {
		return nil, err
	}
	if names := s.skipNames(ctx); len(names) > 0 {
		bookmarks.WrapTopLevel(tree, names[0])
	}
	return tree, nil
}

// handleExport 把当前全部书签导出成 Netscape HTML 供下载（不落盘）。
func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	tree, err := s.exportTree(r.Context())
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

	r.Body = http.MaxBytesReader(w, r.Body, maxImageBytes+(1<<20))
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

	raw, err := readLimited(file, maxImageBytes)
	if errors.Is(err, errUploadTooLarge) {
		s.renderError(w, r, http.StatusBadRequest, "图片太大",
			"背景图上限 12 MB，请压缩后再上传。")
		return
	}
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
