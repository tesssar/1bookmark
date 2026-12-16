package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/tesssar/1bookmark/internal/store"
)

// newTestServer 造一个使用临时数据目录、已登录的服务实例。
func newTestServer(t *testing.T) (*Server, *store.Store, string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "1bookmark.db"))
	if err != nil {
		t.Fatalf("打开数据库: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	if _, err := EnsureAccount(ctx, st); err != nil {
		t.Fatalf("初始化账户: %v", err)
	}
	srv, err := New(st, dir)
	if err != nil {
		t.Fatalf("构造服务: %v", err)
	}
	token, _, err := st.CreateSession(ctx, sessionTTL)
	if err != nil {
		t.Fatalf("创建会话: %v", err)
	}
	return srv, st, token
}

// 改了用户名之后，恢复出厂设置仍然应该能用当前密码确认。
// 之前的实现固定拿 defaultUser 去比对用户名，改名后密码永远"不对"。
func TestResetAfterUsernameChange(t *testing.T) {
	ctx := context.Background()
	srv, st, token := newTestServer(t)

	const (
		newUser = "tesssar"
		newPass = "correct-horse-battery"
	)
	hash, err := bcrypt.GenerateFromPassword([]byte(newPass), bcryptCost)
	if err != nil {
		t.Fatalf("生成密码哈希: %v", err)
	}
	if err := st.SetCredentials(ctx, newUser, string(hash)); err != nil {
		t.Fatalf("写入新账户: %v", err)
	}

	// 确认页应当显示当前用户名，而不是默认的 admin。
	pageReq := httptest.NewRequest(http.MethodGet, "/settings/reset", nil)
	pageReq.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
	pageRec := httptest.NewRecorder()
	srv.ServeHTTP(pageRec, pageReq)
	pageBody, _ := io.ReadAll(pageRec.Body)
	if !strings.Contains(string(pageBody), newUser) {
		t.Fatalf("重置页没有显示当前用户名 %q", newUser)
	}

	form := url.Values{"password": {newPass}}
	req := httptest.NewRequest(http.MethodPost, "/settings/reset", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("状态码 = %d, 想要 %d", rec.Code, http.StatusSeeOther)
	}
	if loc := rec.Header().Get("Location"); loc != "/settings?msg=reset-done" {
		t.Fatalf("跳转到 %q，说明密码校验被拒", loc)
	}

	user, err := st.Username(ctx)
	if err != nil {
		t.Fatalf("读取用户名: %v", err)
	}
	if user != defaultUser {
		t.Fatalf("重置后用户名 = %q, 想要 %q", user, defaultUser)
	}
	if !IsDefaultPassword(ctx, st) {
		t.Fatal("重置后密码不是默认密码")
	}
}
