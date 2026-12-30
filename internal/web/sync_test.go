package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	_, _ = srv.store.CreateSyncToken(ctx, "测试终端")
	rec = postSync(srv, body, "wrong")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("错误令牌状态 = %d, 期望 401", rec.Code)
	}
}

func TestSyncEndpointRoundTrip(t *testing.T) {
	ctx := context.Background()
	srv, st, _ := newTestServer(t)
	token, err := st.CreateSyncToken(ctx, "测试终端")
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
	body := strings.NewReader(url.Values{"name": {"Edge-Mac"}}.Encode())
	req := httptest.NewRequest(http.MethodPost, "/settings/sync-token", body)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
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
	if !strings.Contains(rec.Body.String(), "Edge-Mac") {
		t.Fatal("响应里没有显示令牌名称")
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
	token, _ := st.CreateSyncToken(ctx, "测试终端")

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
	name := "1bookmark-server-2026-1228-1400(from-Edge-Mac).html"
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
		"VeryLongDeviceName": "VeryLongDeviceNa",
		"server":             "unknown",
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
	token, _ := st.CreateSyncToken(ctx, "测试终端")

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
	token, _ := st.CreateSyncToken(ctx, "测试终端")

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
		!strings.HasPrefix(resp.Backup, "1bookmark-Firefox-Mac-") ||
		!strings.HasSuffix(resp.Backup, "(from-server).html") {
		t.Fatalf("响应 = %+v", resp)
	}
	if _, _, _, ok := parseSyncBackupName(resp.Backup); !ok {
		t.Fatalf("备份文件名不符合新规则: %q", resp.Backup)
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
	token, _ := st.CreateSyncToken(ctx, "测试终端")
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
	token, _ := st.CreateSyncToken(ctx, "测试终端")

	// 恢复出厂设置应撤销令牌。
	if err := st.ResetAll(ctx); err != nil {
		t.Fatalf("ResetAll: %v", err)
	}
	ok, err := st.VerifySyncToken(ctx, token)
	if err != nil || ok {
		t.Fatalf("重置后令牌仍有效 = %v, %v", ok, err)
	}
}

func tokenHashForTest(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}

func postSettingsForm(srv *Server, session string, path string, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: session})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestSyncTokenMultiTerminalManage(t *testing.T) {
	ctx := context.Background()
	srv, st, session := newTestServer(t)
	t1, err := st.CreateSyncToken(ctx, "Edge-Mac")
	if err != nil {
		t.Fatalf("生成 Edge-Mac 令牌: %v", err)
	}
	t2, err := st.CreateSyncToken(ctx, "Firefox-Mac")
	if err != nil {
		t.Fatalf("生成 Firefox-Mac 令牌: %v", err)
	}
	if rec := getSync(srv, t1); rec.Code != http.StatusOK {
		t.Fatalf("第一把令牌应有效, 状态 = %d", rec.Code)
	}
	if rec := getSync(srv, t2); rec.Code != http.StatusOK {
		t.Fatalf("第二把令牌应有效, 状态 = %d", rec.Code)
	}

	// 设置页列出两把令牌及各自的删除标识。
	req := httptest.NewRequest(http.MethodGet, "/settings", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: session})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	page := rec.Body.String()
	for _, want := range []string{"Edge-Mac", "Firefox-Mac", tokenHashForTest(t1), tokenHashForTest(t2)} {
		if !strings.Contains(page, want) {
			t.Fatalf("设置页缺少 %q", want)
		}
	}

	// 删除第一把：只影响第一把。
	rec = postSettingsForm(srv, session, "/settings/sync-token/delete", url.Values{"hash": {tokenHashForTest(t1)}})
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "sync-token-deleted") {
		t.Fatalf("删除状态 = %d, Location = %q", rec.Code, rec.Header().Get("Location"))
	}
	if rec := getSync(srv, t1); rec.Code != http.StatusUnauthorized {
		t.Fatalf("已删令牌应返回 401, 实际 = %d", rec.Code)
	}
	if rec := getSync(srv, t2); rec.Code != http.StatusOK {
		t.Fatalf("另一把令牌应仍有效, 实际 = %d", rec.Code)
	}

	// 重复删除、空名字、重名都要被挡住。
	rec = postSettingsForm(srv, session, "/settings/sync-token/delete", url.Values{"hash": {tokenHashForTest(t1)}})
	if !strings.Contains(rec.Header().Get("Location"), url.QueryEscape("这把令牌已经不存在了")) {
		t.Fatalf("重复删除提示不对: %q", rec.Header().Get("Location"))
	}
	rec = postSettingsForm(srv, session, "/settings/sync-token", url.Values{"name": {"  "}})
	if !strings.Contains(rec.Header().Get("Location"), url.QueryEscape("请给令牌起个名字")) {
		t.Fatalf("空名称提示不对: %q", rec.Header().Get("Location"))
	}
	rec = postSettingsForm(srv, session, "/settings/sync-token", url.Values{"name": {"Firefox-Mac"}})
	if !strings.Contains(rec.Header().Get("Location"), url.QueryEscape("这个名字已经被用过")) {
		t.Fatalf("重名提示不对: %q", rec.Header().Get("Location"))
	}
}

func TestSyncBackupNamingAndOldFormatRejected(t *testing.T) {
	// 用户指定的两种命名示例。
	kind, device, stamp, ok := parseSyncBackupName("1bookmark-Edge-Mac-2026-1228-1400(from-server).html")
	if !ok || kind != "browser" || device != "Edge-Mac" || stamp != "2026-1228-1400" {
		t.Fatalf("浏览器备份解析 = %q %q %q %v", kind, device, stamp, ok)
	}
	kind, device, stamp, ok = parseSyncBackupName("1bookmark-server-2026-1228-1400(from-Firefox-Mac).html")
	if !ok || kind != "server" || device != "Firefox-Mac" || stamp != "2026-1228-1400" {
		t.Fatalf("服务器备份解析 = %q %q %q %v", kind, device, stamp, ok)
	}
	if _, _, _, ok := parseSyncBackupName("1bookmark-server-2026-1228-1400(from-Firefox-Mac)-2.html"); !ok {
		t.Fatal("同分钟冲突后缀 -2 应可解析")
	}
	old := "1bookmark-sync-server-Edge-Mac-20261228-140000.html"
	if _, _, _, ok := parseSyncBackupName(old); ok {
		t.Fatal("旧格式不应被识别")
	}
	if backupNameRe.MatchString(old) {
		t.Fatal("旧格式不应允许下载")
	}

	ctx := context.Background()
	srv, st, session := newTestServer(t)
	token, _ := st.CreateSyncToken(ctx, "Firefox-Mac")
	roots := []*store.SyncNode{{Ref: "l1", Title: "A", URL: "https://a.example"}}
	body, _ := json.Marshal(syncRequest{Roots: roots, Device: "Firefox-Mac"})
	rec := postSync(srv, body, token)
	var resp syncResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if kind, device, stamp, ok := parseSyncBackupName(resp.Backup); !ok || kind != "server" ||
		device != "Firefox-Mac" || !strings.HasPrefix(stamp, "2026-") {
		t.Fatalf("服务器备份文件名不符规则: %q", resp.Backup)
	}
	if !backupNameRe.MatchString(resp.Backup) {
		t.Fatalf("新备份应允许下载: %q", resp.Backup)
	}

	// 目录里放一份旧格式文件：不显示、不允许下载，但磁盘文件不被动。
	if err := os.MkdirAll(srv.backupDir, 0o750); err != nil {
		t.Fatalf("建备份目录: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srv.backupDir, old), []byte("<html></html>"), 0o640); err != nil {
		t.Fatalf("写旧备份: %v", err)
	}
	for _, b := range srv.syncBackups() {
		if b.Name == old {
			t.Fatal("旧格式备份不应出现在设置页")
		}
	}
	dl := httptest.NewRequest(http.MethodGet, "/backup/"+old, nil)
	dl.AddCookie(&http.Cookie{Name: sessionCookie, Value: session})
	dlRec := httptest.NewRecorder()
	srv.ServeHTTP(dlRec, dl)
	if dlRec.Code != http.StatusNotFound {
		t.Fatalf("旧格式下载状态 = %d, 期望 404", dlRec.Code)
	}
	if _, err := os.Stat(filepath.Join(srv.backupDir, old)); err != nil {
		t.Fatal("旧格式磁盘文件不应被自动删除")
	}
}

func TestManualImportBackupInServerBackups(t *testing.T) {
	manual := "1bookmarks-20261230-1400.html"
	manual2 := "1bookmarks-20261230-1400-2.html"
	for _, name := range []string{manual, manual2} {
		kind, device, stamp, ok := parseSyncBackupName(name)
		if !ok || kind != "server" || device != "手动导入" || stamp != "20261230-1400" {
			t.Fatalf("手动导入备份解析 %q = %q %q %q %v", name, kind, device, stamp, ok)
		}
		if !backupNameRe.MatchString(name) {
			t.Fatalf("手动导入备份应允许下载: %q", name)
		}
	}

	srv, _, session := newTestServer(t)
	if err := os.MkdirAll(srv.backupDir, 0o750); err != nil {
		t.Fatalf("建备份目录: %v", err)
	}
	html := "<!DOCTYPE NETSCAPE-Bookmark-file-1><DL><p><DT><A HREF=\"https://example.com\">Example</A></DL><p>"
	if err := os.WriteFile(filepath.Join(srv.backupDir, manual), []byte(html), 0o640); err != nil {
		t.Fatalf("写手动导入备份: %v", err)
	}
	found := false
	for _, b := range srv.syncBackups() {
		if b.Name == manual {
			found = true
			if b.Kind != "server" || b.Device != "手动导入" || b.Links != 1 {
				t.Fatalf("备份视图不符: %+v", b)
			}
		}
	}
	if !found {
		t.Fatal("手动导入备份未出现在服务器备份列表")
	}

	dl := httptest.NewRequest(http.MethodGet, "/backup/"+manual, nil)
	dl.AddCookie(&http.Cookie{Name: sessionCookie, Value: session})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, dl)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Example") {
		t.Fatalf("手动导入备份下载失败: %d", rec.Code)
	}
}
