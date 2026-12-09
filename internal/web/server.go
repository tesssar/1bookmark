// Package web 是 HTTP 层：路由、服务端模板渲染、设置页、导入导出入口。
// 页面渲染不依赖任何前端框架；只有书签管理界面用了一点原生 JavaScript。
package web

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tesssar/1bookmark/internal/bookmarks"
	"github.com/tesssar/1bookmark/internal/store"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

const (
	maxImportBytes = 32 << 20 // 上传书签文件上限 32 MB
	maxImageBytes  = 12 << 20 // 背景图上限 12 MB
	pendingMaxAge  = 2 * time.Hour

	// 文件名一律由服务端生成，下载与确认时用白名单正则校验，不接受用户传入的路径。
	backupNameRegex = `^1bookmarks-\d{8}-\d{4}(-\d+)?\.html$`
	pendingRegex    = `^import-\d{8}-\d{4}(-\d+)?\.html$`
	bgNameRegex     = `^bg-\d{8}-\d{4}(-\d+)?\.(png|jpg|webp|gif)$`

	// meta 键
	metaSkipNames  = "import_skip_names"
	metaBgPreset   = "background_preset"
	metaBgImage    = "background_image"
	metaBgTone     = "background_tone"
	metaAppearance = "appearance_mode"
	metaFolderBadge = "folder_badge"
	metaLastImport = "last_import"
	// metaFaviconVer 是图标缓存的版本号：每次「刷新所有图标」加一，
	// 图标地址带上它，浏览器就不会继续用缓存里的旧图标。
	metaFaviconVer = "favicon_version"

	defaultSkipNames = "收藏夹栏, 个人收藏, 书签栏"
	defaultPreset    = "dusk"

	// rootName 是左上角根层级的名字。
	rootName = "1bookmark"
)

var (
	backupNameRe  = regexp.MustCompile(backupNameRegex)
	pendingNameRe = regexp.MustCompile(pendingRegex)
	bgNameRe      = regexp.MustCompile(bgNameRegex)
)

// backgroundPresets 是内置的渐变背景，纯 CSS 实现，不需要任何图片素材。
var backgroundPresets = []presetView{
	{Key: "dusk", Name: "暮色"},
	{Key: "aurora", Name: "极光"},
	{Key: "ocean", Name: "海面"},
	{Key: "forest", Name: "林间"},
	{Key: "mono", Name: "雾灰"},
}

func isPreset(key string) bool {
	for _, p := range backgroundPresets {
		if p.Key == key {
			return true
		}
	}
	return false
}

// Server 是 HTTP 服务。
type Server struct {
	store        *store.Store
	tmpl         *template.Template
	backupDir    string
	pendingDir   string
	bgDir        string
	favicons     *faviconFetcher
	faviconWorker *faviconWorker
	mux          *http.ServeMux
}

// New 构造服务。dataDir 是挂载的数据目录，备份、暂存文件与背景图都落在它下面。
func New(st *store.Store, dataDir string) (*Server, error) {
	tmpl, err := template.ParseFS(templateFS, "templates/*.html")
	if err != nil {
		return nil, fmt.Errorf("解析模板: %w", err)
	}
	static, err := fs.Sub(staticFS, "static")
	if err != nil {
		return nil, fmt.Errorf("加载静态资源: %w", err)
	}

	s := &Server{
		store:      st,
		tmpl:       tmpl,
		backupDir:  filepath.Join(dataDir, "backups"),
		pendingDir: filepath.Join(dataDir, "tmp"),
		bgDir:      filepath.Join(dataDir, "background"),
		favicons:   newFaviconFetcher(st, dataDir),
		mux:        http.NewServeMux(),
	}
	s.faviconWorker = newFaviconWorker(st, s.favicons)

	s.mux.HandleFunc("GET /{$}", s.handleRoot)
	s.mux.HandleFunc("GET /f/{uid}", s.handleFolder)
	s.mux.HandleFunc("GET /search", s.handleSearch)
	s.mux.HandleFunc("GET /search/live", s.handleSearchLive)
	s.mux.HandleFunc("POST /add", s.handleQuickAdd)

	s.mux.HandleFunc("GET /login", s.handleLoginPage)
	s.mux.HandleFunc("POST /login", s.handleLogin)
	s.mux.HandleFunc("POST /logout", s.handleLogout)

	s.mux.HandleFunc("GET /settings", s.handleSettings)
	s.mux.HandleFunc("POST /settings/import-options", s.handleImportOptions)
	s.mux.HandleFunc("POST /settings/background", s.handleBackgroundUpload)
	s.mux.HandleFunc("POST /settings/background/preset", s.handleBackgroundPreset)
	s.mux.HandleFunc("POST /settings/background/clear", s.handleBackgroundClear)
	s.mux.HandleFunc("POST /settings/appearance", s.handleAppearance)
	s.mux.HandleFunc("POST /settings/folder-badge", s.handleFolderBadge)
	s.mux.HandleFunc("POST /settings/account", s.handleAccountPassword)
	s.mux.HandleFunc("GET /settings/reset", s.handleResetPage)
	s.mux.HandleFunc("POST /settings/reset", s.handleReset)
	s.mux.HandleFunc("GET /background/{name}", s.handleBackgroundImage)
	s.mux.HandleFunc("GET /favicon/{host}", s.handleFavicon)

	s.mux.HandleFunc("GET /import", s.handleImportRedirect)
	s.mux.HandleFunc("POST /import", s.handleImportUpload)
	s.mux.HandleFunc("POST /import/confirm", s.handleImportConfirm)
	s.mux.HandleFunc("GET /export", s.handleExport)
	s.mux.HandleFunc("GET /backup/{name}", s.handleBackupDownload)

	s.mux.HandleFunc("GET /manage", s.handleManageRoot)
	s.mux.HandleFunc("GET /manage/f/{uid}", s.handleManageFolder)
	s.mux.HandleFunc("POST /manage/edit", s.handleManageEdit)
	s.mux.HandleFunc("POST /manage/action", s.handleManageAction)
	s.mux.HandleFunc("POST /manage/done", s.handleManageDone)
	s.mux.HandleFunc("POST /manage/cancel", s.handleManageCancel)
	s.mux.HandleFunc("POST /manage/favicons/refresh", s.handleFaviconRefresh)
	s.mux.HandleFunc("GET /manage/targets", s.handleManageTargets)

	// 静态资源：必须每次向服务端确认是否更新，不能让浏览器一直用缓存里的旧版本。
	// 之前用 http.FileServerFS 的默认行为，手机上装过一次就把 app.css 一直缓存着，
	// 新版界面改完在手机上完全看不到变化。
	// no-cache 不是「不缓存」：浏览器仍会缓存，但每次都会带 If-None-Match 问一次，
	// 文件没变返回 304（不传正文），变了立刻拿到新的。
	staticFS := http.StripPrefix("/static/", http.FileServerFS(static))
	s.mux.Handle("GET /static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache, must-revalidate")
		staticFS.ServeHTTP(w, r)
	}))

	return s, nil
}

// ServeHTTP 在 auth.go 里：先过登录校验，再交给路由。

// ---------- 页面渲染 ----------

func (s *Server) render(w http.ResponseWriter, status int, name string, data *pageData) {
	if data.BackgroundPreset == "" {
		s.fillAppearance(context.Background(), data)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := s.tmpl.ExecuteTemplate(w, name, data); err != nil {
		// 响应头已发出，只能记日志
		log.Printf("渲染模板 %s 失败: %v", name, err)
	}
}

func (s *Server) renderError(w http.ResponseWriter, r *http.Request, status int, title, detail string) {
	data := newPageData(title)
	data.Error = detail
	s.render(w, status, "error.html", data)
}

// ---------- 图标墙 ----------

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	s.renderWall(w, r, "")
}

func (s *Server) handleFolder(w http.ResponseWriter, r *http.Request) {
	s.renderWall(w, r, r.PathValue("uid"))
}

func (s *Server) renderWall(w http.ResponseWriter, r *http.Request, uid string) {
	ctx := r.Context()

	children, err := s.store.Children(ctx, uid)
	if errors.Is(err, store.ErrNotFound) {
		s.renderError(w, r, http.StatusNotFound, "找不到这个文件夹", "它可能已被删除，或者链接不完整。")
		return
	}
	if err != nil {
		log.Printf("列出子项失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "读取书签失败", "服务端出了点问题，请稍后重试。")
		return
	}

	crumbs, err := s.store.Breadcrumb(ctx, uid)
	if err != nil {
		log.Printf("查询面包屑失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "读取书签失败", "服务端出了点问题，请稍后重试。")
		return
	}

	data := newPageData(rootName)
	if len(crumbs) > 0 {
		data.Title = crumbs[len(crumbs)-1].Name
		data.ShowBack = true
		data.BackHref = "/"
		if len(crumbs) >= 2 {
			data.BackHref = "/f/" + crumbs[len(crumbs)-2].UID
		}
	}
	data.Crumbs = crumbsFrom(crumbs)
	previews := s.folderPreviews(ctx, uid)
	data.Tiles = tilesFrom(children, s.faviconVersion(ctx), previews, s.folderBadge(ctx),
		s.haveIcons(ctx, wallHosts(children, previews)))
	data.CurrentUID = uid

	// 顶栏右上角齿轮左边放一个「编辑」按钮：进入当前层级的编辑模式。
	// 管理入口原来在页脚，现在页脚只留品牌与版本号，入口挪到这里。
	data.ShowEdit = true

	s.render(w, http.StatusOK, "wall.html", data)
}

// wallHosts 收集这一层渲染时会用到的所有域名（书签 + 九宫格预览里的）。
func wallHosts(children []store.Child, previews map[string][]store.PreviewLink) []string {
	var urls []string
	for _, c := range children {
		if c.Kind == store.KindFolder {
			for _, p := range previews[c.UID] {
				urls = append(urls, p.URL)
			}
			continue
		}
		urls = append(urls, c.URL)
	}
	return uniqueHosts(urls)
}

// faviconVersion 读出图标缓存的版本号（没有记录时按 1 算）。
func (s *Server) faviconVersion(ctx context.Context) int {
	raw, err := s.store.GetMeta(ctx, metaFaviconVer)
	if err != nil {
		return 1
	}
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v < 1 {
		return 1
	}
	return v
}

// folderPreviews 取当前层各文件夹的九宫格预览；拿不到就返回空表，
// 文件夹图标退回成普通的玻璃文件夹，不影响页面。
func (s *Server) folderPreviews(ctx context.Context, uid string) map[string][]store.PreviewLink {
	previews, err := s.store.FolderPreviews(ctx, uid, 9)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.Printf("读取文件夹预览失败: %v", err)
		}
		return nil
	}
	return previews
}

// haveIcons 返回一个判定函数：某个域名是否已经抓到图标（状态 ok）。
//
// 页面渲染前先把这层涉及的域名一次性查出来缓存好，
// 模板里就不会出现 <img> 指向一个还不存在的图标 —— 也就没有破碎图标。
func (s *Server) haveIcons(ctx context.Context, hosts []string) func(string) bool {
	set := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		rec, ok, err := s.store.FaviconStatus(ctx, h)
		if err != nil {
			continue
		}
		if ok && rec.Status == "ok" {
			set[h] = true
		}
	}
	return func(h string) bool { return set[h] }
}

// ---------- 搜索 ----------

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	data := newPageData("搜索")
	data.Query = q
	data.ShowBack = true // 搜索结果页左上角给一个返回，回到图标墙
	data.BackHref = "/"

	if q != "" {
		hits, err := s.store.Search(r.Context(), q, 200)
		if err != nil {
			log.Printf("搜索失败: %v", err)
			s.renderError(w, r, http.StatusInternalServerError, "搜索失败", "服务端出了点问题，请稍后重试。")
			return
		}
		data.Hits = hitsFrom(hits)
	}
	s.render(w, http.StatusOK, "search.html", data)
}

// handleSearchLive 给搜索框的实时筛选用：只返回结果列表片段，不带整页外壳。
// 结果上限收得更紧（实时面板高度有限，太多反而没法看）。
func (s *Server) handleSearchLive(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		return
	}

	hits, err := s.store.Search(r.Context(), q, 12)
	if err != nil {
		log.Printf("实时搜索失败: %v", err)
		http.Error(w, "搜索失败", http.StatusInternalServerError)
		return
	}

	data := newPageData("搜索")
	data.Query = q
	data.Hits = hitsFrom(hits)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := s.tmpl.ExecuteTemplate(w, "search_live.html", data); err != nil {
		log.Printf("渲染实时搜索结果失败: %v", err)
	}
}

// ---------- 导入 ----------

type importInfo struct {
	Source  string `json:"source"`
	At      int64  `json:"at"`
	Links   int    `json:"links"`
	Folders int    `json:"folders"`
	Skipped int    `json:"skipped"`
}

// stamp 生成文件名里的时间戳：本地时区的 YYYYMMDD-HHMM。
func stamp() string { return time.Now().Format("20060102-1504") }

// uniqueName 保证同一分钟内的重复操作不会覆盖已有文件。
func uniqueName(dir, base, ext string) string {
	name := base + ext
	for i := 2; i < 200; i++ {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			return name
		}
		name = fmt.Sprintf("%s-%d%s", base, i, ext)
	}
	return name
}

func (s *Server) handleImportRedirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/settings", http.StatusFound)
}

func (s *Server) handleImportUpload(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	r.Body = http.MaxBytesReader(w, r.Body, maxImportBytes+1<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "上传失败", "文件太大或格式不对，单个文件上限 32 MB。")
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		s.renderError(w, r, http.StatusBadRequest, "没有选择文件", "请选择浏览器导出的书签 HTML 文件。")
		return
	}
	defer file.Close()

	raw, err := io.ReadAll(io.LimitReader(file, maxImportBytes))
	if err != nil {
		s.renderError(w, r, http.StatusBadRequest, "读取上传文件失败", "请重新上传一次。")
		return
	}

	tree, skipped, err := s.parseBookmarks(ctx, raw)
	if err != nil {
		s.renderError(w, r, http.StatusBadRequest, "这不是书签导出文件",
			"请在浏览器里用「导出书签」生成 HTML 文件后再上传。")
		return
	}
	incoming := countTree(tree)

	existing, err := s.store.CountAll(ctx)
	if err != nil {
		log.Printf("统计数据失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "读取失败", "服务端出了点问题，请稍后重试。")
		return
	}

	// 空库：直接导入，不需要确认
	if existing.Folders == 0 && existing.Links == 0 {
		s.applyImport(w, r, tree, skipped)
		return
	}

	// 已有数据：先备份，备份不成功绝不往下走
	if err := os.MkdirAll(s.backupDir, 0o750); err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "备份失败，已中止导入",
			"为避免覆盖后无法恢复，本次导入没有执行。请检查数据目录是否可写后重试。")
		return
	}
	backupName := uniqueName(s.backupDir, "1bookmarks-"+stamp(), ".html")
	if err := s.writeBackup(ctx, backupName); err != nil {
		log.Printf("生成备份失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "备份失败，已中止导入",
			"为避免覆盖后无法恢复，本次导入没有执行。请检查数据目录是否可写后重试。")
		return
	}

	pendingName := uniqueName(s.pendingDir, "import-"+stamp(), ".html")
	if err := s.writePending(pendingName, raw); err != nil {
		log.Printf("暂存上传文件失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "暂存失败，已中止导入",
			"备份已生成，但上传的文件没能保存，本次导入没有执行。请重试。")
		return
	}
	s.cleanupPending()

	data := newPageData("确认覆盖")
	data.Stats = existing
	data.Incoming = incoming
	data.BackupName = backupName
	data.PendingName = pendingName
	data.Skipped = skipped
	s.render(w, http.StatusOK, "confirm.html", data)
}

func (s *Server) handleImportConfirm(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	backupName := r.FormValue("backup")
	pendingName := r.FormValue("pending")
	if !backupNameRe.MatchString(backupName) || !pendingNameRe.MatchString(pendingName) {
		s.renderError(w, r, http.StatusBadRequest, "确认信息无效", "请回到设置页重新上传书签文件。")
		return
	}

	// 覆盖前再确认一次：备份和待导入文件都必须还在
	if _, err := os.Stat(filepath.Join(s.backupDir, backupName)); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "备份文件不见了", "为安全起见本次覆盖没有执行，请重新上传。")
		return
	}
	pendingPath := filepath.Join(s.pendingDir, pendingName)
	raw, err := os.ReadFile(pendingPath)
	if err != nil {
		s.renderError(w, r, http.StatusBadRequest, "待导入文件已失效", "请回到设置页重新上传书签文件。")
		return
	}

	tree, skipped, err := s.parseBookmarks(ctx, raw)
	if err != nil {
		s.renderError(w, r, http.StatusBadRequest, "这不是书签导出文件", "请重新上传。")
		return
	}

	s.applyImport(w, r, tree, skipped)

	if err := os.Remove(pendingPath); err != nil && !os.IsNotExist(err) {
		log.Printf("清理暂存文件失败: %v", err)
	}
}

// parseBookmarks 解析上传的文件，并按设置剥掉顶层外壳文件夹。
func (s *Server) parseBookmarks(ctx context.Context, raw []byte) (*store.TreeNode, int, error) {
	tree, err := bookmarks.Parse(bytes.NewReader(raw))
	if err != nil {
		return nil, 0, err
	}
	skipped := bookmarks.SkipTopLevel(tree, s.skipNames(ctx))
	return tree, skipped, nil
}

// applyImport 执行整库替换并记录导入信息，然后跳回首页。
func (s *Server) applyImport(w http.ResponseWriter, r *http.Request, tree *store.TreeNode, skipped int) {
	ctx := r.Context()
	st, err := s.store.ReplaceAll(ctx, tree)
	if err != nil {
		log.Printf("导入失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "导入失败", "写入数据库时出错，原有数据未被改动。")
		return
	}

	// 导入完成后排队抓图标：页面先显示首字符图标，
	// 后台最多试 3 次（每次隔 3 秒），成功就固化，失败就永久保留首字符。
	s.queueFavicons(treeHosts(tree))

	info, err := json.Marshal(importInfo{
		Source:  "html-import",
		At:      time.Now().UnixMilli(),
		Links:   st.Links,
		Folders: st.Folders,
		Skipped: skipped,
	})
	if err == nil {
		if err := s.store.SetMeta(ctx, metaLastImport, string(info)); err != nil {
			log.Printf("写入导入记录失败: %v", err)
		}
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// writeBackup 把当前书签树导出成 Netscape HTML 落到备份目录。
func (s *Server) writeBackup(ctx context.Context, name string) error {
	tree, err := s.exportTree(ctx)
	if err != nil {
		return fmt.Errorf("导出书签树: %w", err)
	}
	if err := os.MkdirAll(s.backupDir, 0o750); err != nil {
		return fmt.Errorf("创建备份目录: %w", err)
	}
	path := filepath.Join(s.backupDir, name)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o640)
	if err != nil {
		return fmt.Errorf("创建备份文件: %w", err)
	}
	defer f.Close()

	if err := bookmarks.Write(f, tree); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("落盘备份文件: %w", err)
	}
	return nil
}

// writePending 把上传的原始文件暂存，供确认页使用。
func (s *Server) writePending(name string, raw []byte) error {
	if err := os.MkdirAll(s.pendingDir, 0o750); err != nil {
		return fmt.Errorf("创建暂存目录: %w", err)
	}
	return os.WriteFile(filepath.Join(s.pendingDir, name), raw, 0o640)
}

// cleanupPending 清掉超过 pendingMaxAge 的暂存文件。
func (s *Server) cleanupPending() {
	entries, err := os.ReadDir(s.pendingDir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-pendingMaxAge)
	for _, e := range entries {
		if e.IsDir() || !pendingNameRe.MatchString(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(s.pendingDir, e.Name())); err != nil {
			log.Printf("清理过期暂存文件失败: %v", err)
		}
	}
}

func (s *Server) handleBackupDownload(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !backupNameRe.MatchString(name) {
		s.renderError(w, r, http.StatusNotFound, "备份不存在", "链接不完整或已失效。")
		return
	}
	path := filepath.Join(s.backupDir, name)
	if _, err := os.Stat(path); err != nil {
		s.renderError(w, r, http.StatusNotFound, "备份不存在", "文件可能已被清理。")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	http.ServeFile(w, r, path)
}

// countTree 统计内存树里的文件夹与书签数。
func countTree(root *store.TreeNode) store.Stats {
	var st store.Stats
	var walk func(nodes []*store.TreeNode)
	walk = func(nodes []*store.TreeNode) {
		for _, n := range nodes {
			if n == nil {
				continue
			}
			if n.IsFolder {
				st.Folders++
				walk(n.Children)
				continue
			}
			if n.URL != "" {
				st.Links++
			}
		}
	}
	if root != nil {
		walk(root.Children)
	}
	return st
}

// treeHosts 从内存树里收集所有书签的域名（去重），用于排队抓图标。
func treeHosts(root *store.TreeNode) []string {
	var urls []string
	var walk func(nodes []*store.TreeNode)
	walk = func(nodes []*store.TreeNode) {
		for _, n := range nodes {
			if n == nil {
				continue
			}
			if n.IsFolder {
				walk(n.Children)
				continue
			}
			if n.URL != "" {
				urls = append(urls, n.URL)
			}
		}
	}
	if root != nil {
		walk(root.Children)
	}
	return uniqueHosts(urls)
}
