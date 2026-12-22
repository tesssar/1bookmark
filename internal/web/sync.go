package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/dustin/go-humanize"

	"github.com/tesssar/1bookmark/internal/bookmarks"
	"github.com/tesssar/1bookmark/internal/store"
)

// 本文件实现扩展 → 服务的同步 HTTP 端点，以及设置页里的令牌与备份管理。

const (
	// 同步生成的备份保留 5 份，命名带秒级时间戳，和手动导入备份区分开。
	syncBackupKeep  = 5
	syncBackupBase  = "1bookmarks-sync-"
	syncBackupRegex = `^1bookmarks-sync-\d{8}-\d{6}(-\d+)?\.html$`
)

var syncBackupRe = regexp.MustCompile(syncBackupRegex)

// syncTokenPlainKey 在「生成令牌」POST 与设置页渲染之间一次性传递明文令牌。
// 只在当前请求的 context 里存活：不进 URL、浏览器历史、反代日志或 Referer。
type syncTokenPlainKey struct{}

// backupView 是设置页里一条可下载的备份。
type backupView struct {
	Name  string
	Size  string
	Time  string
	Links int // 备份里的书签条数（不含文件夹）
}

// syncRequest 是 POST /api/sync 的请求体。
type syncRequest struct {
	Roots []*store.SyncNode `json:"roots"`
}

// syncResponse 是同步成功后的响应体。
type syncResponse struct {
	OK      bool   `json:"ok"`
	Created int    `json:"created"`
	Updated int    `json:"updated"`
	Deleted int    `json:"deleted"`
	Backup  string `json:"backup,omitempty"`
}

// handleSync 处理扩展推送的书签树。
// 认证走 Bearer 同步令牌（不是网页 session），所以这个路径在 publicPath 里放行，
// 由本函数自己校验。CORS 只回显浏览器扩展的 origin，避免任意网页带着偷来的令牌调用。
func (s *Server) handleSync(w http.ResponseWriter, r *http.Request) {
	setSyncCORS(w, r)

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		writeSyncError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	// Bearer 令牌校验。
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		writeSyncError(w, http.StatusUnauthorized, "missing token")
		return
	}
	plain := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	ok, err := s.store.VerifySyncToken(r.Context(), plain)
	if err != nil {
		log.Printf("校验同步令牌失败: %v", err)
		writeSyncError(w, http.StatusInternalServerError, "server error")
		return
	}
	if !ok {
		writeSyncError(w, http.StatusUnauthorized, "invalid token")
		return
	}

	// 读请求体（上限 32 MB，与导入一致）。
	r.Body = http.MaxBytesReader(w, r.Body, maxImportBytes+(1<<20))
	var req syncRequest
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&req); err != nil {
		writeSyncError(w, http.StatusBadRequest, "invalid json")
		return
	}

	// 同步前先读一份当前树到内存：只有确实发生变更时才把它写成备份，
	// 且备份的是「变更前」的状态——万一同步推错了，还能从备份还原。
	preTree, err := s.exportTree(r.Context())
	if err != nil {
		log.Printf("同步前导出备份树失败: %v", err)
		writeSyncError(w, http.StatusInternalServerError, "backup failed")
		return
	}

	st, err := s.store.SyncTree(r.Context(), req.Roots, s.skipNames(r.Context()))
	if err != nil {
		if errors.Is(err, store.ErrEmptySyncTree) {
			writeSyncError(w, http.StatusBadRequest, "empty tree")
			return
		}
		log.Printf("同步写库失败: %v", err)
		writeSyncError(w, http.StatusInternalServerError, "sync failed")
		return
	}

	resp := syncResponse{OK: true, Created: st.Created, Updated: st.Updated, Deleted: st.Deleted}
	if st.Changed {
		name, err := s.writeSyncBackup(r.Context(), preTree)
		if err != nil {
			// 同步已经成功，备份失败不该让整个请求失败，只记日志。
			log.Printf("同步后写备份失败: %v", err)
		} else {
			resp.Backup = name
		}
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(resp)
}

// setSyncCORS 只回显浏览器扩展的 origin（chrome-extension:// / moz-extension://）。
// 扩展跨域 fetch 不需要 cookie，所以无需 Allow-Credentials；非扩展来源不给 CORS 头，
// 浏览器会拦截响应，即使令牌泄露也难以从普通网页发起同步。
func setSyncCORS(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	origin := r.Header.Get("Origin")
	if origin != "" && extensionOrigin(origin) {
		h.Set("Access-Control-Allow-Origin", origin)
		h.Add("Vary", "Origin")
	}
	h.Set("Access-Control-Allow-Methods", "POST, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
	h.Set("Access-Control-Max-Age", "600")
}

func extensionOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	switch u.Scheme {
	case "chrome-extension", "moz-extension", "ms-browser-extension":
		return true
	}
	return false
}

func writeSyncError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": msg})
}

// writeSyncBackup 把给定的树写成一份同步备份，并滚动保留最近 5 份。
func (s *Server) writeSyncBackup(ctx context.Context, tree *store.TreeNode) (string, error) {
	if err := os.MkdirAll(s.backupDir, 0o750); err != nil {
		return "", fmt.Errorf("创建备份目录: %w", err)
	}
	name := uniqueName(s.backupDir, syncBackupBase+time.Now().Format("20060102-150405"), ".html")
	path := filepath.Join(s.backupDir, name)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return "", fmt.Errorf("创建备份文件: %w", err)
	}
	if err := bookmarks.Write(f, tree); err != nil {
		f.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("写出备份: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("落盘备份: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("关闭备份: %w", err)
	}
	if err := s.pruneSyncBackups(); err != nil {
		log.Printf("滚动清理同步备份失败: %v", err)
	}
	return name, nil
}

// pruneSyncBackups 只保留最近 syncBackupKeep 份同步备份，更旧的删掉（按文件名排序即按时间）。
func (s *Server) pruneSyncBackups() error {
	entries, err := os.ReadDir(s.backupDir)
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && syncBackupRe.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	if len(names) <= syncBackupKeep {
		return nil
	}
	sort.Strings(names) // 时间戳前缀，字典序即时间序
	for _, name := range names[:len(names)-syncBackupKeep] {
		if err := os.Remove(filepath.Join(s.backupDir, name)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("删除旧备份 %s: %w", name, err)
		}
	}
	return nil
}

// syncBackups 列出当前所有的同步备份（新的在前），供设置页展示下载。
func (s *Server) syncBackups() []backupView {
	entries, err := os.ReadDir(s.backupDir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && syncBackupRe.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	out := make([]backupView, 0, len(names))
	for _, name := range names {
		path := filepath.Join(s.backupDir, name)
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		view := backupView{
			Name: name,
			Size: humanize.Bytes(uint64(info.Size())),
			Time: time.UnixMilli(info.ModTime().UnixMilli()).Format("2006-01-02 15:04"),
		}
		// 备份是 Netscape HTML，解析出树后数一下书签条数。
		// 解析失败不隐藏这条备份——仍可下载，只是条数显示 0。
		if f, err := os.Open(path); err == nil {
			if tree, err := bookmarks.Parse(f); err == nil {
				view.Links = countTree(tree).Links
			}
			f.Close()
		}
		out = append(out, view)
	}
	return out
}

// ---------- 设置页：令牌管理 ----------

func (s *Server) handleSyncTokenCreate(w http.ResponseWriter, r *http.Request) {
	plain, err := s.store.CreateSyncToken(r.Context())
	if err != nil {
		log.Printf("生成同步令牌失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "生成失败", "服务端出了点问题，请稍后重试。")
		return
	}
	// 明文只显示一次：放在本次请求的 context 里直接渲染设置页，
	// 不写进重定向 URL，避免进浏览器历史、反代日志、Referer 或分享链接。
	r = r.WithContext(context.WithValue(r.Context(), syncTokenPlainKey{}, plain))
	w.Header().Set("Cache-Control", "no-store")
	s.handleSettings(w, r)
}

func (s *Server) handleSyncTokenRevoke(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeleteSyncToken(r.Context()); err != nil {
		log.Printf("撤销同步令牌失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "撤销失败", "服务端出了点问题，请稍后重试。")
		return
	}
	http.Redirect(w, r, "/settings?msg=sync-token-revoked", http.StatusSeeOther)
}
