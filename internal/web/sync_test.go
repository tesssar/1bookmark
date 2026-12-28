package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tesssar/1bookmark/internal/store"
)

func syncBody(t *testing.T, roots []*store.SyncNode) []byte {
	t.Helper()
	b, err := json.Marshal(syncRequest{Roots: roots})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func postSync(srv *Server, body []byte, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "chrome-extension://test-extension-id")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestSyncRequiresToken(t *testing.T) {
	srv, _, _ := newTestServer(t)
	body := syncBody(t, []*store.SyncNode{{Ref: "l1", Title: "A", URL: "https://a.example"}})

	rec := postSync(srv, body, "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无令牌状态 = %d, 期望 401", rec.Code)
	}
	// 已设置令牌但传错
	ctx := context.Background()
	_, _ = srv.store.CreateSyncToken(ctx)
	rec = postSync(srv, body, "wrong")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("错误令牌状态 = %d, 期望 401", rec.Code)
	}
}

func TestSyncEndpointRoundTrip(t *testing.T) {
	ctx := context.Background()
	srv, st, _ := newTestServer(t)
	token, err := st.CreateSyncToken(ctx)
	if err != nil {
		t.Fatalf("建令牌: %v", err)
	}
	roots := []*store.SyncNode{
		{Ref: "f1", Title: "工具", Folder: true, Children: []*store.SyncNode{
			{Ref: "l1", Title: "GitHub", URL: "https://github.com"},
		}},
	}

	rec := postSync(srv, syncBody(t, roots), token)
	if rec.Code != http.StatusOK {
		t.Fatalf("同步状态 = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "chrome-extension://test-extension-id" {
		t.Fatalf("CORS 来源 = %q, 期望回显扩展 origin", got)
	}
	if got := rec.Header().Get("Vary"); !strings.Contains(got, "Origin") {
		t.Fatalf("Vary 头 = %q, 期望包含 Origin", got)
	}
	var resp syncResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应: %v", err)
	}
	if !resp.OK || resp.Created != 2 {
		t.Fatalf("响应 = %+v, 期望 OK 且 Created=2", resp)
	}
	if resp.Backup == "" {
		t.Fatal("首次同步有变更，应生成备份")
	}
	if _, err := os.Stat(filepath.Join(srv.backupDir, resp.Backup)); err != nil {
		t.Fatalf("备份文件不存在: %v", err)
	}

	// 二次同步相同内容：无变更，不应再生成备份。
	rec = postSync(srv, syncBody(t, roots), token)
	var resp2 syncResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp2)
	if resp2.Created != 0 || resp2.Updated != 0 || resp2.Deleted != 0 || resp2.Backup != "" {
		t.Fatalf("二次同步响应 = %+v, 期望无变更无备份", resp2)
	}
}

func TestSyncTokenNotInURL(t *testing.T) {
	srv, _, token := newTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/settings/sync-token", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态 = %d, 期望 200 直接渲染", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Fatalf("不应重定向，实际 Location = %q", loc)
	}
	if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("Referrer-Policy = %q", got)
	}
	if !strings.Contains(rec.Body.String(), `class="sync-token"`) {
		t.Fatal("响应里没有令牌显示框")
	}
}

func TestSyncCORSRejectsWebOrigin(t *testing.T) {
	srv, _, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodOptions, "/api/sync", nil)
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("普通网页 origin 不应拿到 CORS 头，实际 %q", got)
	}
}

func TestSyncPreflight(t *testing.T) {
	srv, _, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodOptions, "/api/sync", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("预检状态 = %d, 期望 204", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Headers"); !strings.Contains(got, "Authorization") {
		t.Fatalf("预检未放行 Authorization 头: %q", got)
	}
}

func TestSyncBackupRolling(t *testing.T) {
	ctx := context.Background()
	srv, st, _ := newTestServer(t)
	token, _ := st.CreateSyncToken(ctx)

	// 连续 7 次「有变更」的同步，每次改标题，应该滚动留下 5 份备份。
	for i := 0; i < 7; i++ {
		roots := []*store.SyncNode{{Ref: "l1", Title: "标题" + string(rune('A'+i)), URL: "https://a.example"}}
		rec := postSync(srv, syncBody(t, roots), token)
		if rec.Code != http.StatusOK {
			t.Fatalf("第 %d 次同步状态 = %d", i, rec.Code)
		}
	}
	backups := srv.syncBackups()
	if len(backups) != 5 {
		t.Fatalf("备份数 = %d, 期望 5", len(backups))
	}
}

func TestSyncBackupLinkCount(t *testing.T) {
	srv, _, _ := newTestServer(t)
	// 手工写一份含 3 条书签的 Netscape 备份，验证条数解析。
	name := "1bookmark-sync-server-Edge-Mac-20261222-120000.html"
	html := `<!DOCTYPE NETSCAPE-Bookmark-file-1>
<META HTTP-EQUIV="Content-Type" CONTENT="text/html; charset=UTF-8">
<TITLE>Bookmarks</TITLE><H1>Bookmarks</H1>
<DL><p>
<DT><A HREF="https://a.example">A</A>
<DT><A HREF="https://b.example">B</A>
<DT><H3>文件夹</H3><DL><p>
<DT><A HREF="https://c.example">C</A>
</DL><p>
</DL><p>`
	if err := os.MkdirAll(srv.backupDir, 0o750); err != nil {
		t.Fatalf("建备份目录: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srv.backupDir, name), []byte(html), 0o640); err != nil {
		t.Fatalf("写备份: %v", err)
	}
	backups := srv.syncBackups()
	if len(backups) != 1 || backups[0].Links != 3 {
		t.Fatalf("备份列表 = %+v, 期望 1 份且 3 条书签", backups)
	}
}

func TestCleanBrowserName(t *testing.T) {
	cases := map[string]string{
		"Edge-Mac":          "Edge-Mac",
		" 工作本 FF ":          "FF",
		"a/b\\c:d":          "a-b-c-d",
		"":                  "unknown",
		"---":               "unknown",
		"VeryLongDeviceName": "VeryLongDevi",
	}
	for raw, want := range cases {
		if got := cleanBrowserName(raw); got != want {
			t.Errorf("cleanBrowserName(%q) = %q, 期望 %q", raw, got, want)
		}
	}
}

func getSync(srv *Server, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/sync", nil)
	req.Header.Set("Origin", "chrome-extension://test-extension-id")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestSyncPull(t *testing.T) {
	ctx := context.Background()
	srv, st, _ := newTestServer(t)
	token, _ := st.CreateSyncToken(ctx)

	if rec := getSync(srv, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("无令牌拉取状态 = %d, 期望 401", rec.Code)
	}
	roots := []*store.SyncNode{
		{Ref: "f1", Title: "工具", Folder: true, Children: []*store.SyncNode{
			{Ref: "l1", Title: "GitHub", URL: "https://github.com"},
		}},
		{Ref: "l2", Title: "示例", URL: "https://example.com"},
	}
	if rec := postSync(srv, syncBody(t, roots), token); rec.Code != http.StatusOK {
		t.Fatalf("推送状态 = %d", rec.Code)
	}
	rec := getSync(srv, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("拉取状态 = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "chrome-extension://test-extension-id" {
		t.Fatalf("CORS 来源 = %q", got)
	}
	var pull syncPullResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &pull); err != nil {
		t.Fatalf("解析拉取响应: %v", err)
	}
	if !pull.OK || len(pull.Tree) != 2 {
		t.Fatalf("拉取响应 = %+v, 期望 2 个根层节点", pull)
	}
	if !pull.Tree[0].Folder || pull.Tree[0].Title != "工具" || pull.Tree[0].Ref != "f1" ||
		len(pull.Tree[0].Children) != 1 || pull.Tree[0].Children[0].Title != "GitHub" ||
		pull.Tree[0].Children[0].Ref != "l1" || pull.Tree[1].URL != "https://example.com" ||
		pull.Tree[1].Ref != "l2" {
		t.Fatalf("拉取树结构或 ref 不对: %+v", pull.Tree)
	}
}

func postBrowserBackup(srv *Server, body []byte, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/sync/browser-backup", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "moz-extension://test-extension-id")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestBrowserBackupEndpoint(t *testing.T) {
	ctx := context.Background()
	srv, st, _ := newTestServer(t)
	token, _ := st.CreateSyncToken(ctx)

	html := `<!DOCTYPE NETSCAPE-Bookmark-file-1>
<META HTTP-EQUIV="Content-Type" CONTENT="text/html; charset=UTF-8">
<TITLE>Bookmarks</TITLE><H1>Bookmarks</H1>
<DL><p>
<DT><A HREF="https://a.example">A</A>
<DT><H3>文件夹</H3><DL><p>
<DT><A HREF="https://b.example">B</A>
</DL><p>
</DL><p>`
	body, _ := json.Marshal(browserBackupRequest{Device: "Firefox-Mac", HTML: html})

	if rec := postBrowserBackup(srv, body, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("无令牌上传状态 = %d, 期望 401", rec.Code)
	}
	rec := postBrowserBackup(srv, body, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("上传状态 = %d, body=%s", rec.Code, rec.Body.String())
	}
	var resp browserBackupResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应: %v", err)
	}
	if !resp.OK || resp.Links != 2 || resp.Folders != 1 ||
		!strings.HasPrefix(resp.Backup, "1bookmark-sync-browser-Firefox-Mac-") {
		t.Fatalf("响应 = %+v", resp)
	}
	if _, err := os.Stat(filepath.Join(srv.backupDir, resp.Backup)); err != nil {
		t.Fatalf("浏览器备份文件不存在: %v", err)
	}
	views := srv.syncBackups()
	if len(views) != 1 || views[0].Kind != "browser" || views[0].Device != "Firefox-Mac" ||
		views[0].Links != 2 || views[0].Folders != 1 {
		t.Fatalf("备份列表 = %+v", views)
	}
	// 非法 HTML 必须拒绝，避免写进垃圾备份
	bad, _ := json.Marshal(browserBackupRequest{Device: "Edge-Mac", HTML: "<html>not bookmarks</html>"})
	if rec := postBrowserBackup(srv, bad, token); rec.Code != http.StatusBadRequest {
		t.Fatalf("非法 HTML 状态 = %d, 期望 400", rec.Code)
	}
}

func TestSyncBackupsSeparateRolling(t *testing.T) {
	ctx := context.Background()
	srv, st, _ := newTestServer(t)
	token, _ := st.CreateSyncToken(ctx)
	html := `<!DOCTYPE NETSCAPE-Bookmark-file-1>
<META HTTP-EQUIV="Content-Type" CONTENT="text/html; charset=UTF-8">
<TITLE>Bookmarks</TITLE><H1>Bookmarks</H1><DL><p>
<DT><A HREF="https://a.example">A</A>
</DL><p>`
	body, _ := json.Marshal(browserBackupRequest{Device: "Edge-Mac", HTML: html})

	// 交替写 7 次服务器备份与 7 次浏览器备份，两栏各自应留下 5 份。
	for i := 0; i < 7; i++ {
		roots := []*store.SyncNode{{Ref: "l1", Title: "标题" + string(rune('A'+i)), URL: "https://a.example"}}
		if rec := postSync(srv, syncBody(t, roots), token); rec.Code != http.StatusOK {
			t.Fatalf("第 %d 次同步状态 = %d", i, rec.Code)
		}
		if rec := postBrowserBackup(srv, body, token); rec.Code != http.StatusOK {
			t.Fatalf("第 %d 次浏览器备份状态 = %d", i, rec.Code)
		}
	}
	srvN, brN := 0, 0
	for _, b := range srv.syncBackups() {
		if b.Kind == "browser" {
			brN++
		} else {
			srvN++
		}
	}
	if srvN != 5 || brN != 5 {
		t.Fatalf("服务器备份 = %d, 浏览器备份 = %d, 期望各 5", srvN, brN)
	}
}

func TestSyncTokenRevokedByReset(t *testing.T) {
	ctx := context.Background()
	_, st, _ := newTestServer(t)
	token, _ := st.CreateSyncToken(ctx)

	// 恢复出厂设置应撤销令牌。
	if err := st.ResetAll(ctx); err != nil {
		t.Fatalf("ResetAll: %v", err)
	}
	ok, err := st.VerifySyncToken(ctx, token)
	if err != nil || ok {
		t.Fatalf("重置后令牌仍有效 = %v, %v", ok, err)
	}
}
