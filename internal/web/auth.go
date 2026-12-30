package web

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/tesssar/1bookmark/internal/store"
)

// 登录保护：默认账户、登录页、会话 Cookie、改账户。
//
// 用户名与密码都存在数据库里（早期版本用户名是代码里的常量 admin）。

const (
	sessionCookie = "1bookmark_session"
	sessionTTL    = 30 * 24 * time.Hour

	maxLoginFails = 5
	lockDuration  = 15 * time.Minute

	bcryptCost = 12

	// 默认账户：首次启动时自动创建。
	defaultUser     = "admin"
	defaultPassword = "password"

	minPasswordLen = 8
	maxPasswordLen = 128

	minUsernameLen = 2
	maxUsernameLen = 32
)

// usernameRe 限定用户名的字符范围：字母、数字、下划线、连字符、点。
// 不允许空格与控制字符，避免登录时首尾空白造成「明明输对了却登不上」。
var usernameRe = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

// cleanUsername 校验用户名。返回可直接入库的形式。
func cleanUsername(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	n := len([]rune(name))
	if n < minUsernameLen {
		return "", userError("用户名至少 2 个字符。")
	}
	if n > maxUsernameLen {
		return "", userError("用户名最多 32 个字符。")
	}
	if !usernameRe.MatchString(name) {
		return "", userError("用户名只能用字母、数字、下划线、连字符和点。")
	}
	return name, nil
}

// EnsureAccount 保证库里有一个账户；没有就用默认的 admin / password 建一个。
// 返回是否新建。
func EnsureAccount(ctx context.Context, st *store.Store) (bool, error) {
	has, err := st.HasAccount(ctx)
	if err != nil {
		return false, err
	}
	if has {
		return false, nil
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(defaultPassword), bcryptCost)
	if err != nil {
		return false, err
	}
	if err := st.SetCredentials(ctx, defaultUser, string(hash)); err != nil {
		return false, err
	}
	return true, nil
}

// IsDefaultPassword 报告当前密码是否还是初始的 password（设置页据此提示尽快修改）。
func IsDefaultPassword(ctx context.Context, st *store.Store) bool {
	h, err := st.PasswordHash(ctx)
	if err != nil {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(h), []byte(defaultPassword)) == nil
}

// ResetAccountToDefault 把账户恢复成刚装好的样子：用户名回到 admin，
// 密码回到默认的 password。恢复出厂设置时调用。
func ResetAccountToDefault(ctx context.Context, st *store.Store) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(defaultPassword), bcryptCost)
	if err != nil {
		return err
	}
	return st.SetCredentials(ctx, defaultUser, string(hash))
}

// currentUsername 读出当前用户名；读不到时退回默认值，不让页面因此报错。
func (s *Server) currentUsername(ctx context.Context) string {
	u, err := s.store.Username(ctx)
	if err != nil || u == "" {
		return defaultUser
	}
	return u
}

// ---------- 鉴权 ----------

// publicPath 列出不需要登录就能访问的路径：登录页本身、静态资源、背景图（登录页要用）。
func publicPath(p string) bool {
	switch {
	case p == "/login":
		return true
	case strings.HasPrefix(p, "/static/"):
		return true
	case strings.HasPrefix(p, "/background/"):
		return true
	case p == "/api/sync", p == "/api/sync/browser-backup":
		// 浏览器扩展同步用 Bearer 令牌自认证，不走网页 session（见 sync.go）。
		return true
	}
	return false
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 页面里可能出现一次性令牌（生成同步令牌时），禁止把完整 URL 放进 Referer。
	w.Header().Set("Referrer-Policy", "no-referrer")
	if !publicPath(r.URL.Path) {
		token := sessionToken(r)
		ok, err := s.store.SessionValid(r.Context(), token)
		if err != nil {
			log.Printf("校验会话失败: %v", err)
			http.Error(w, "服务端出了点问题", http.StatusInternalServerError)
			return
		}
		if !ok {
			dest := "/login"
			if r.Method == http.MethodGet && r.URL.Path != "/" {
				dest += "?next=" + url.QueryEscape(r.URL.RequestURI())
			}
			http.Redirect(w, r, dest, http.StatusSeeOther)
			return
		}
	}
	s.mux.ServeHTTP(w, r)
}

func sessionToken(r *http.Request) string {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return ""
	}
	return c.Value
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, token string, expires int64) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		Expires:  time.UnixMilli(expires),
		MaxAge:   int(sessionTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		// 只有真的走 HTTPS 才加 Secure，否则本地 http 访问会登不上
		Secure: isHTTPS(r),
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPS(r),
	})
}

func isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	// 反向代理终止 TLS 时，标准做法是看这个头
	return strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// clientIP 取对端 IP（不含端口）。
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// safeNext 只接受站内路径，避免登录后被重定向到外部站点。
func safeNext(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
		return "/"
	}
	if u, err := url.Parse(raw); err != nil || u.Host != "" || u.Scheme != "" {
		return "/"
	}
	return raw
}

// ---------- 登录 ----------

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	data := newPageData("登录")
	data.Login = true
	data.Next = safeNext(r.URL.Query().Get("next"))
	data.Error = loginErrorText(r.URL.Query().Get("err"))
	s.render(w, http.StatusOK, "login.html", data)
}

func loginErrorText(code string) string {
	switch code {
	case "bad":
		return "用户名或密码不对。"
	case "empty":
		return "请填写用户名和密码。"
	case "locked":
		return "失败次数太多，请稍后再试。"
	case "expired":
		return "登录状态已过期，请重新登录。"
	}
	return ""
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "提交失败", "请回到登录页重试。")
		return
	}
	user := strings.TrimSpace(r.FormValue("username"))
	pass := r.FormValue("password")
	next := safeNext(r.FormValue("next"))

	back := func(code string) {
		dest := "/login?err=" + code
		if next != "/" {
			dest += "&next=" + url.QueryEscape(next)
		}
		http.Redirect(w, r, dest, http.StatusSeeOther)
	}

	if user == "" || pass == "" {
		back("empty")
		return
	}

	ip := clientIP(r)
	now := time.Now().UnixMilli()
	locked, until, err := s.store.LoginLock(ctx, ip, now)
	if err != nil {
		log.Printf("查询登录锁定失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "登录失败", "服务端出了点问题，请稍后重试。")
		return
	}
	if locked {
		log.Printf("登录被拒：%s 处于锁定期，解锁时间 %s", ip, time.UnixMilli(until).Format("15:04:05"))
		back("locked")
		return
	}

	ok, err := s.checkCredentials(ctx, user, pass)
	if err != nil {
		log.Printf("校验密码失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "登录失败", "服务端出了点问题，请稍后重试。")
		return
	}
	if !ok {
		count, lockedUntil, err := s.store.RecordLoginFailure(ctx, ip, now, maxLoginFails, lockDuration)
		if err != nil {
			log.Printf("记录登录失败出错: %v", err)
		}
		if lockedUntil > 0 {
			log.Printf("登录失败：%s 连续 %d 次失败，已锁定到 %s", ip, count, time.UnixMilli(lockedUntil).Format("15:04:05"))
			back("locked")
			return
		}
		back("bad")
		return
	}

	if err := s.store.ClearLoginFailures(ctx, ip); err != nil {
		log.Printf("清除失败计数出错: %v", err)
	}
	token, exp, err := s.store.CreateSession(ctx, sessionTTL)
	if err != nil {
		log.Printf("创建会话失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "登录失败", "服务端出了点问题，请稍后重试。")
		return
	}
	s.setSessionCookie(w, r, token, exp)
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// checkCredentials 校验用户名与密码。
// 用户名不匹配时也照样跑一次 bcrypt，避免通过响应时间猜出用户名是否存在。
func (s *Server) checkCredentials(ctx context.Context, user, pass string) (bool, error) {
	hash, err := s.store.PasswordHash(ctx)
	if errors.Is(err, store.ErrNoAccount) {
		bcrypt.CompareHashAndPassword([]byte("$2a$12$invalidinvalidinvalidinvalidinvalidinvalidinvalidinvalidin"), []byte(pass))
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// 先比密码再比用户名：密码不对时两者都要跑完 bcrypt，
	// 只有密码对、用户名不对时才多一次字符串比较。
	match := bcrypt.CompareHashAndPassword([]byte(hash), []byte(pass)) == nil
	if !match {
		return false, nil
	}
	name, err := s.store.Username(ctx)
	if err != nil {
		return false, err
	}
	return user == name, nil
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeleteSession(r.Context(), sessionToken(r)); err != nil {
		log.Printf("注销会话失败: %v", err)
	}
	s.clearSessionCookie(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---------- 改账户（用户名与密码） ----------

func (s *Server) handleAccountPassword(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "提交失败", "请回到设置页重试。")
		return
	}
	cur := r.FormValue("current_password")
	next := r.FormValue("new_password")
	confirm := r.FormValue("confirm_password")
	newName := strings.TrimSpace(r.FormValue("username"))

	fail := func(msg string) {
		http.Redirect(w, r, "/settings?msg="+url.QueryEscape(msg), http.StatusSeeOther)
	}

	if cur == "" {
		fail("请填写当前密码。")
		return
	}

	// 表单里只读展示的「当前用户名」一并提交，防止多标签页下账户名已改过还继续写入。
	// 留空则跳过，兼容旧页面与直接调用。
	if current := strings.TrimSpace(r.FormValue("current_username")); current != "" {
		actual, err := s.store.Username(ctx)
		if err != nil || current != actual {
			fail("当前用户名已变化，请刷新页面后重试。")
			return
		}
	}

	// 用户名留空表示不改；填了就必须合法
	if newName != "" {
		cleaned, err := cleanUsername(newName)
		if err != nil {
			fail(err.Error())
			return
		}
		newName = cleaned
	} else {
		newName, _ = s.store.Username(ctx)
	}

	// 密码三项都留空 = 只改用户名
	changingPassword := next != "" || confirm != ""
	if changingPassword {
		if next == "" || confirm == "" {
			fail("改密码要把新密码和确认都填上。")
			return
		}
		if len([]rune(next)) < minPasswordLen {
			fail("新密码至少 8 位。")
			return
		}
		if len([]rune(next)) > maxPasswordLen {
			fail("新密码太长了。")
			return
		}
		if next != confirm {
			fail("两次输入的新密码不一致。")
			return
		}
		if next == cur {
			fail("新密码不能和现在的一样。")
			return
		}
	}

	hash, err := s.store.PasswordHash(ctx)
	if err != nil {
		log.Printf("读取密码哈希失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "修改失败", "服务端出了点问题，请稍后再试。")
		return
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(cur)) != nil {
		fail("当前密码不对。")
		return
	}

	if !changingPassword {
		if err := s.store.SetUsername(ctx, newName); err != nil {
			log.Printf("写入用户名失败: %v", err)
			s.renderError(w, r, http.StatusInternalServerError, "修改失败", "服务端出了点问题，请稍后再试。")
			return
		}
		http.Redirect(w, r, "/settings?msg="+url.QueryEscape("用户名已修改为 "+newName+"。"), http.StatusSeeOther)
		return
	}

	newHash, err := bcrypt.GenerateFromPassword([]byte(next), bcryptCost)
	if err != nil {
		log.Printf("生成密码哈希失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "修改失败", "服务端出了点问题，请稍后再试。")
		return
	}
	if err := s.store.SetCredentials(ctx, newName, string(newHash)); err != nil {
		log.Printf("写入账户失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "修改失败", "服务端出了点问题，请稍后再试。")
		return
	}

	// 其它设备全部失效，只给当前设备换一个新会话
	if err := s.store.DeleteAllSessions(ctx); err != nil {
		log.Printf("清空会话失败: %v", err)
	}
	token, exp, err := s.store.CreateSession(ctx, sessionTTL)
	if err != nil {
		log.Printf("创建会话失败: %v", err)
		s.clearSessionCookie(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.setSessionCookie(w, r, token, exp)
	http.Redirect(w, r, "/settings?msg="+url.QueryEscape("账户已修改，其它设备需要重新登录。"), http.StatusSeeOther)
}
