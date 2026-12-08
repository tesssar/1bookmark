// Package web 是 HTTP 层：路由、服务端模板渲染、导入导出入口。
// 不使用任何前端框架，也不使用 JavaScript。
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
	maxImportBytes  = 32 << 20 // 上传文件上限 32 MB
	pendingMaxAge   = 2 * time.Hour
	backupNameRegex = `^bookmarks-server-\d{8}-\d{6}\.html$`
	pendingRegex    = `^import-\d{8}-\d{6}\.html$`
)

var (
	backupNameRe  = regexp.MustCompile(backupNameRegex)
	pendingNameRe = regexp.MustCompile(pendingRegex)
)

// Server 是 HTTP 服务。
type Server struct {
	store      *store.Store
	tmpl       *template.Template
	backupDir  string
	pendingDir string
	mux        *http.ServeMux
}

// New 构造服务。dataDir 是挂载的数据目录，备份与暂存文件都落在它下面。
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
		mux:        http.NewServeMux(),
	}

	s.mux.HandleFunc("GET /{$}", s.handleRoot)
	s.mux.HandleFunc("GET /f/{uid}", s.handleFolder)
	s.mux.HandleFunc("GET /search", s.handleSearch)
	s.mux.HandleFunc("GET /import", s.handleImportForm)
	s.mux.HandleFunc("POST /import", s.handleImportUpload)
	s.mux.HandleFunc("POST /import/confirm", s.handleImportConfirm)
	s.mux.HandleFunc("GET /backup/{name}", s.handleBackupDownload)
	s.mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))

	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// ---------- 页面渲染 ----------

func (s *Server) render(w http.ResponseWriter, status int, name string, data *pageData) {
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

	data := newPageData("个人收藏")
	if len(crumbs) > 0 {
		data.Title = crumbs[len(crumbs)-1].Name
		data.ShowBack = true
		if len(crumbs) >= 2 {
			data.ParentUID = crumbs[len(crumbs)-2].UID
		}
	}
	data.Crumbs = crumbsFrom(crumbs)
	data.Tiles = tilesFrom(children)
	s.render(w, http.StatusOK, "wall.html", data)
}

// ---------- 搜索 ----------

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	data := newPageData("搜索")
	data.Query = q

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

// ---------- 导入 ----------

type importInfo struct {
	Source  string `json:"source"`
	At      int64  `json:"at"`
	Links   int    `json:"links"`
	Folders int    `json:"folders"`
}

func (s *Server) handleImportForm(w http.ResponseWriter, r *http.Request) {
	data := newPageData("导入书签")
	st, err := s.store.CountAll(r.Context())
	if err != nil {
		log.Printf("统计数据失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "读取失败", "服务端出了点问题，请稍后重试。")
		return
	}
	data.Stats = st
	s.render(w, http.StatusOK, "import.html", data)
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

	tree, err := bookmarks.Parse(bytes.NewReader(raw))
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
		s.applyImport(w, r, tree)
		return
	}

	// 已有数据：先备份，备份不成功绝不往下走
	ts := time.Now().Format("20060102-150405")
	backupName := "bookmarks-server-" + ts + ".html"
	if err := s.writeBackup(ctx, backupName); err != nil {
		log.Printf("生成备份失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "备份失败，已中止导入",
			"为避免覆盖后无法恢复，本次导入没有执行。请检查数据目录是否可写后重试。")
		return
	}

	pendingName := "import-" + ts + ".html"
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
	s.render(w, http.StatusOK, "confirm.html", data)
}

func (s *Server) handleImportConfirm(w http.ResponseWriter, r *http.Request) {
	backupName := r.FormValue("backup")
	pendingName := r.FormValue("pending")
	if !backupNameRe.MatchString(backupName) || !pendingNameRe.MatchString(pendingName) {
		s.renderError(w, r, http.StatusBadRequest, "确认信息无效", "请重新上传书签文件。")
		return
	}

	// 覆盖前再确认一次：备份和待导入文件都必须还在
	backupPath := filepath.Join(s.backupDir, backupName)
	if _, err := os.Stat(backupPath); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "备份文件不见了", "为安全起见本次覆盖没有执行，请重新上传。")
		return
	}
	pendingPath := filepath.Join(s.pendingDir, pendingName)
	raw, err := os.ReadFile(pendingPath)
	if err != nil {
		s.renderError(w, r, http.StatusBadRequest, "待导入文件已失效", "请重新上传书签文件。")
		return
	}

	tree, err := bookmarks.Parse(bytes.NewReader(raw))
	if err != nil {
		s.renderError(w, r, http.StatusBadRequest, "这不是书签导出文件", "请重新上传。")
		return
	}

	s.applyImport(w, r, tree)

	if err := os.Remove(pendingPath); err != nil && !os.IsNotExist(err) {
		log.Printf("清理暂存文件失败: %v", err)
	}
}

// applyImport 执行整库替换并记录导入信息，然后跳回首页。
func (s *Server) applyImport(w http.ResponseWriter, r *http.Request, tree *store.TreeNode) {
	ctx := r.Context()
	st, err := s.store.ReplaceAll(ctx, tree)
	if err != nil {
		log.Printf("导入失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "导入失败", "写入数据库时出错，原有数据未被改动。")
		return
	}

	info, err := json.Marshal(importInfo{
		Source:  "html-import",
		At:      time.Now().UnixMilli(),
		Links:   st.Links,
		Folders: st.Folders,
	})
	if err == nil {
		if err := s.store.SetMeta(ctx, "last_import", string(info)); err != nil {
			log.Printf("写入导入记录失败: %v", err)
		}
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// writeBackup 把当前书签树导出成 Netscape HTML 落到备份目录。
func (s *Server) writeBackup(ctx context.Context, name string) error {
	tree, err := s.store.ExportTree(ctx)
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
