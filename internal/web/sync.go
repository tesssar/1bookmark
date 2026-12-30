package web

import (
	"bytes"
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
	"unicode"
	"unicode/utf8"

	"github.com/dustin/go-humanize"

	"github.com/tesssar/1bookmark/internal/bookmarks"
	"github.com/tesssar/1bookmark/internal/store"
)

// 本文件实现浏览器扩展 ↔ 服务的两个单向同步 HTTP 端点，以及设置页里的令牌与备份管理。
//
// 两个方向各有自己的「变更前」备份：
//   - 浏览器→服务器同步：服务端在写库前导出整树，落一份服务器备份；
//   - 服务器→浏览器同步：扩展在写回浏览器前导出当前书签，上传为浏览器备份。
// 备份按方向分别滚存，互不冲掉。

const (
	syncBackupKeep = 5
	syncTimeLayout = "2006-0102-1504"
	maxTokenName   = 32
)

var (
	// 服务器备份：浏览器→服务器同步覆盖服务端前生成，出现在「服务器备份」栏。
	serverBackupRe = regexp.MustCompile(`^1bookmark-server-(\d{4}-\d{4}-\d{4})\(from-([A-Za-z0-9_-]{1,16})\)(-\d+)?\.html$`)
	// 浏览器备份：服务器→浏览器同步写回浏览器前生成，出现在「浏览器备份」栏。
	browserBackupRe = regexp.MustCompile(`^1bookmark-([A-Za-z0-9_-]{1,16})-(\d{4}-\d{4}-\d{4})\(from-server\)(-\d+)?\.html$`)
	// 手动导入备份：覆盖导入前生成的整树快照，归入「服务器备份」栏，来源标为「手动导入」。
	manualBackupRe = regexp.MustCompile(`^1bookmarks-(\d{8}-\d{4}(\d{2})?)(-\d+)?\.html$`)
	browserCleanRe = regexp.MustCompile(`[^A-Za-z0-9_-]+`)
	tokenHashRe     = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// syncTokenPlainKey / syncTokenNameKey 在「生成令牌」POST 与设置页渲染之间
// 一次性传递明文令牌与名称。只在当前请求的 context 里存活：
// 不进 URL、浏览器历史、反代日志或 Referer。
type syncTokenPlainKey struct{}
type syncTokenNameKey struct{}

// syncTokenView 是设置页里展示的一把令牌（只含哈希，绝不含明文）。
type syncTokenView struct {
	Hash     string
	Name     string
	Created  string
	LastUsed string // 空串表示尚未使用
}

// backupView 是设置页里一条可下载的备份。
type backupView struct {
	Name    string
	Size    string
	Time    string
	Device  string // 浏览器标识
	Kind    string // server = 服务器备份，browser = 浏览器备份
	Links   int    // 备份里的书签条数（不含文件夹）
	Folders int    // 备份里的文件夹数
}

// syncRequest 是 POST /api/sync 的请求体。
type syncRequest struct {
	Roots  []*store.SyncNode `json:"roots"`
	Device string            `json:"device,omitempty"`
}

// syncPullNode 是 GET /api/sync 返回的一个树节点。
// Ref 是浏览器书签节点 id（source_ref），供扩展按 id 差量写回；
// 网页端新增或 HTML 导入的节点没有来源 id，Ref 为空。
type syncPullNode struct {
	Ref      string          `json:"ref,omitempty"`
	Title    string          `json:"title"`
	URL      string          `json:"url,omitempty"`
	Folder   bool            `json:"folder"`
	Children []*syncPullNode `json:"children,omitempty"`
}

// syncPullResponse 是 GET /api/sync 的响应体，供扩展按 ref 差量对齐浏览器书签。
type syncPullResponse struct {
	OK   bool            `json:"ok"`
	Tree []*syncPullNode `json:"tree"`
}

// browserBackupRequest 是 POST /api/sync/browser-backup 的请求体。
type browserBackupRequest struct {
	Device string `json:"device,omitempty"`
	HTML   string `json:"html"`
}

// syncResponse 是浏览器→服务器同步成功后的响应体。
type syncResponse struct {
	OK      bool   `json:"ok"`
	Created int    `json:"created"`
	Updated int    `json:"updated"`
	Deleted int    `json:"deleted"`
	Backup  string `json:"backup,omitempty"`
}

// browserBackupResponse 是浏览器备份上传成功后的响应体。
type browserBackupResponse struct {
	OK      bool   `json:"ok"`
	Backup  string `json:"backup"`
	Links   int    `json:"links"`
	Folders int    `json:"folders"`
}

// verifySyncToken 统一校验 Bearer 同步令牌（不是网页 session）。
func (s *Server) verifySyncToken(w http.ResponseWriter, r *http.Request) (string, bool) {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		writeSyncError(w, http.StatusUnauthorized, "missing token")
		return "", false
	}
	plain := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	ok, err := s.store.VerifySyncToken(r.Context(), plain)
	if err != nil {
		log.Printf("校验同步令牌失败: %v", err)
		writeSyncError(w, http.StatusInternalServerError, "server error")
		return "", false
	}
	if !ok {
		writeSyncError(w, http.StatusUnauthorized, "invalid token")
		return "", false
	}
	return plain, true
}

// handleSync 按方法分派：GET 拉取服务端树（服务器→浏览器同步），POST 接收浏览器树（浏览器→服务器同步）。
// 认证走 Bearer 同步令牌，所以这个路径在 publicPath 里放行，由本文件自己校验。
// CORS 只回显浏览器扩展的 origin，避免任意网页带着偷来的令牌调用。
func (s *Server) handleSync(w http.ResponseWriter, r *http.Request) {
	setSyncCORS(w, r)

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.handleSyncPull(w, r)
	case http.MethodPost:
		s.handleSyncPush(w, r)
	default:
		writeSyncError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleSyncPull 返回服务端整棵书签树，供服务器→浏览器同步按 ref 差量写回浏览器。
// 每个节点带上 source_ref，扩展据此定位对应浏览器节点只更新有差异的部分；
// 这里不套 skipNames 外壳：扩展会把根层内容直接挂到浏览器的固定外壳下，
// 下一轮浏览器→服务器同步推送再拆掉外壳，来回布局保持一致。
func (s *Server) handleSyncPull(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.verifySyncToken(w, r); !ok {
		return
	}
	tree, err := s.store.ExportTree(r.Context())
	if err != nil {
		log.Printf("导出同步树失败: %v", err)
		writeSyncError(w, http.StatusInternalServerError, "export failed")
		return
	}
	var roots []*syncPullNode
	for _, c := range tree.Children {
		roots = append(roots, toSyncPullNode(c))
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(syncPullResponse{OK: true, Tree: roots})
}

func toSyncPullNode(n *store.TreeNode) *syncPullNode {
	if n == nil {
		return nil
	}
	out := &syncPullNode{Ref: n.SourceRef, Title: n.Name, URL: n.URL, Folder: n.IsFolder}
	for _, c := range n.Children {
		if child := toSyncPullNode(c); child != nil {
			out.Children = append(out.Children, child)
		}
	}
	return out
}

// handleSyncPush 处理扩展推送的书签树（浏览器→服务器同步）。
func (s *Server) handleSyncPush(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.verifySyncToken(w, r); !ok {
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
		var buf bytes.Buffer
		if err := bookmarks.Write(&buf, preTree); err == nil {
			name, err := s.writeSyncBackup(r.Context(), buf.Bytes(), "server", req.Device)
			if err != nil {
				// 同步已经成功，备份失败不该让整个请求失败，只记日志。
				log.Printf("同步后写服务器备份失败: %v", err)
			} else {
				resp.Backup = name
			}
		} else {
			log.Printf("序列化服务器备份失败: %v", err)
		}
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleBrowserBackup 接收扩展在写回浏览器前导出的 Netscape HTML，
// 作为「浏览器变更前」的还原点。备份落盘成功后扩展才会开始写回。
func (s *Server) handleBrowserBackup(w http.ResponseWriter, r *http.Request) {
	setSyncCORS(w, r)

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		writeSyncError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if _, ok := s.verifySyncToken(w, r); !ok {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxImportBytes+(1<<20))
	var req browserBackupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeSyncError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if len(req.HTML) > maxImportBytes {
		writeSyncError(w, http.StatusBadRequest, "html too large")
		return
	}
	tree, err := bookmarks.Parse(strings.NewReader(req.HTML))
	if err != nil {
		writeSyncError(w, http.StatusBadRequest, "invalid bookmark html")
		return
	}
	st := countTree(tree)

	name, err := s.writeSyncBackup(r.Context(), []byte(req.HTML), "browser", req.Device)
	if err != nil {
		log.Printf("写浏览器备份失败: %v", err)
		writeSyncError(w, http.StatusInternalServerError, "backup failed")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(browserBackupResponse{
		OK: true, Backup: name, Links: st.Links, Folders: st.Folders,
	})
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
	h.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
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

// cleanBrowserName 把扩展上报的浏览器名收敛成安全、简短的文件名片段。
// 只允许 ASCII 字母、数字、下划线和连字符，最多 16 字符；空或全非法时兜底 unknown。
// "server" 是服务端专用标识，也退回 unknown，避免与服务器备份混淆。
func cleanBrowserName(raw string) string {
	name := browserCleanRe.ReplaceAllString(strings.TrimSpace(raw), "-")
	name = strings.Trim(name, "-_")
	if len(name) > 16 {
		name = name[:16]
	}
	if name == "" || name == "server" {
		return "unknown"
	}
	return name
}

// writeSyncBackup 把给定的 Netscape HTML 写成一份带方向与浏览器标识的同步备份，
// 并按方向滚动保留最近 syncBackupKeep 份。文件名精确到分：
//   - 服务器备份（浏览器→服务器）：1bookmark-server-YYYY-MMDD-HHMM(from-<浏览器>).html
//   - 浏览器备份（服务器→浏览器）：1bookmark-<浏览器>-YYYY-MMDD-HHMM(from-server).html
func (s *Server) writeSyncBackup(ctx context.Context, data []byte, kind, browserName string) (string, error) {
	if err := os.MkdirAll(s.backupDir, 0o750); err != nil {
		return "", fmt.Errorf("创建备份目录: %w", err)
	}
	clean := cleanBrowserName(browserName)
	stamp := time.Now().Format(syncTimeLayout)
	base := "1bookmark-server-" + stamp + "(from-" + clean + ")"
	if kind == "browser" {
		base = "1bookmark-" + clean + "-" + stamp + "(from-server)"
	}
	name := uniqueName(s.backupDir, base, ".html")
	path := filepath.Join(s.backupDir, name)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return "", fmt.Errorf("创建备份文件: %w", err)
	}
	if _, err := f.Write(data); err != nil {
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

// backupFile 是备份目录里的一个同步备份条目。
type backupFile struct {
	name   string
	mod    time.Time
	at     time.Time // 从文件名解析出的分钟时间，用于展示与滚动排序
	kind   string    // server / browser
	device string
}

// parseSyncBackupName 从文件名解析出方向、来源标识与时间戳。
// 手动导入备份（1bookmarks-...）归入服务器备份，来源标为「手动导入」。
// 旧格式（1bookmark-sync-...-秒级）不识别，不在设置页展示也不可下载。
func parseSyncBackupName(name string) (kind, device, stamp string, ok bool) {
	if m := serverBackupRe.FindStringSubmatch(name); m != nil {
		return "server", m[2], m[1], true
	}
	if m := browserBackupRe.FindStringSubmatch(name); m != nil {
		return "browser", m[1], m[2], true
	}
	if m := manualBackupRe.FindStringSubmatch(name); m != nil {
		return "server", "手动导入", m[1], true
	}
	return "", "", "", false
}

// listSyncBackupFiles 列出所有新格式同步备份，按 server/browser 分类。
func (s *Server) listSyncBackupFiles() ([]backupFile, error) {
	entries, err := os.ReadDir(s.backupDir)
	if err != nil {
		return nil, err
	}
	var out []backupFile
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		kind, device, stamp, ok := parseSyncBackupName(name)
		if !ok {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		at, err := time.Parse(syncTimeLayout, stamp)
		if err != nil {
			at, err = time.Parse("20060102-1504", stamp)
		}
		if err != nil {
			at, err = time.Parse("20060102-150405", stamp)
		}
		if err != nil {
			at = info.ModTime()
		}
		out = append(out, backupFile{name: name, mod: info.ModTime(), at: at, kind: kind, device: device})
	}
	return out, nil
}

// pruneSyncBackups 按方向各自只保留最近 syncBackupKeep 份（按文件名时间，同分钟按落盘时间）。
func (s *Server) pruneSyncBackups() error {
	files, err := s.listSyncBackupFiles()
	if err != nil {
		return err
	}
	groups := map[string][]backupFile{"server": nil, "browser": nil}
	for _, f := range files {
		groups[f.kind] = append(groups[f.kind], f)
	}
	for _, list := range groups {
		if len(list) <= syncBackupKeep {
			continue
		}
		sort.Slice(list, func(i, j int) bool {
			if !list[i].at.Equal(list[j].at) {
				return list[i].at.Before(list[j].at)
			}
			if !list[i].mod.Equal(list[j].mod) {
				return list[i].mod.Before(list[j].mod)
			}
			return list[i].name < list[j].name
		})
		for _, f := range list[:len(list)-syncBackupKeep] {
			if err := os.Remove(filepath.Join(s.backupDir, f.name)); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("删除旧备份 %s: %w", f.name, err)
			}
		}
	}
	return nil
}

// syncBackups 列出当前所有的同步备份（新的在前），供设置页展示下载。
func (s *Server) syncBackups() []backupView {
	files, err := s.listSyncBackupFiles()
	if err != nil {
		return nil
	}
	sort.Slice(files, func(i, j int) bool {
		if !files[i].at.Equal(files[j].at) {
			return files[i].at.After(files[j].at)
		}
		if !files[i].mod.Equal(files[j].mod) {
			return files[i].mod.After(files[j].mod)
		}
		return files[i].name > files[j].name
	})
	out := make([]backupView, 0, len(files))
	for _, f := range files {
		path := filepath.Join(s.backupDir, f.name)
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		view := backupView{
			Name:   f.name,
			Size:   humanize.Bytes(uint64(info.Size())),
			Time:   f.at.Format("2006-01-02 15:04"),
			Device: f.device,
			Kind:   f.kind,
		}
		// 备份是 Netscape HTML，解析出树后数一下书签与文件夹数。
		// 解析失败不隐藏这条备份——仍可下载，只是计数显示 0。
		if raw, err := os.ReadFile(path); err == nil {
			if tree, err := bookmarks.Parse(bytes.NewReader(raw)); err == nil {
				st := countTree(tree)
				view.Links, view.Folders = st.Links, st.Folders
			}
		}
		out = append(out, view)
	}
	return out
}

// ---------- 设置页：令牌管理 ----------

// cleanTokenName 校验令牌名称：去掉首尾空白，1-32 个字符，不含控制字符。
func cleanTokenName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(name)
	if n < 1 {
		return "", userError("请给令牌起个名字。")
	}
	if n > maxTokenName {
		return "", userError("令牌名字最多 32 个字符。")
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", userError("令牌名字不能包含控制字符。")
		}
	}
	return name, nil
}

func (s *Server) handleSyncTokenCreate(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "提交失败", "请回到设置页重试。")
		return
	}
	name, err := cleanTokenName(r.FormValue("name"))
	if err != nil {
		http.Redirect(w, r, "/settings?msg="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	plain, err := s.store.CreateSyncToken(r.Context(), name)
	if errors.Is(err, store.ErrSyncTokenNameExists) {
		http.Redirect(w, r, "/settings?msg="+url.QueryEscape("这个名字已经被用过，请换一个。"), http.StatusSeeOther)
		return
	}
	if err != nil {
		log.Printf("生成同步令牌失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "生成失败", "服务端出了点问题，请稍后重试。")
		return
	}
	// 明文只显示一次：放在本次请求的 context 里直接渲染设置页，
	// 不写进重定向 URL，避免进浏览器历史、反代日志或 Referer。
	ctx := context.WithValue(r.Context(), syncTokenPlainKey{}, plain)
	ctx = context.WithValue(ctx, syncTokenNameKey{}, name)
	r = r.WithContext(ctx)
	w.Header().Set("Cache-Control", "no-store")
	s.handleSettings(w, r)
}

func (s *Server) handleSyncTokenDelete(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "提交失败", "请回到设置页重试。")
		return
	}
	hash := strings.TrimSpace(r.FormValue("hash"))
	if !tokenHashRe.MatchString(hash) {
		http.Redirect(w, r, "/settings?msg="+url.QueryEscape("删除信息无效，请重试。"), http.StatusSeeOther)
		return
	}
	err := s.store.DeleteSyncToken(r.Context(), hash)
	if errors.Is(err, store.ErrSyncTokenNotFound) {
		http.Redirect(w, r, "/settings?msg="+url.QueryEscape("这把令牌已经不存在了。"), http.StatusSeeOther)
		return
	}
	if err != nil {
		log.Printf("删除同步令牌失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "删除失败", "服务端出了点问题，请稍后重试。")
		return
	}
	http.Redirect(w, r, "/settings?msg=sync-token-deleted", http.StatusSeeOther)
}
