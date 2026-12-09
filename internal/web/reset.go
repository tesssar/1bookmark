package web

import (
	"context"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/tesssar/1bookmark/internal/store"
)

// 恢复出厂设置。

// handleResetPage 显示确认页。这里不放直接执行的按钮，
// 破坏性操作必须先让用户看清会失去什么、再要求输入当前密码。
func (s *Server) handleResetPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	data := newPageData("恢复出厂设置")
	data.ShowBack = true
	data.BackHref = "/settings"

	st, err := s.store.CountAll(ctx)
	if err != nil {
		log.Printf("统计数据失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "读取失败", "服务端出了点问题，请稍后重试。")
		return
	}
	data.Stats = st

	if icons, err := s.store.ListFavicons(ctx); err == nil {
		data.FaviconCount = len(icons)
	}
	if entries, err := os.ReadDir(s.backupDir); err == nil {
		data.BackupCount = len(entries)
	}
	data.AccountUser = defaultUser
	if r.URL.Query().Get("err") == "bad" {
		data.Error = "密码不对，本次没有执行任何清空操作。"
	}
	s.fillAppearance(ctx, data)
	s.render(w, http.StatusOK, "reset.html", data)
}

// handleReset 执行出厂重置。要求输入当前密码，避免误触或他人顺手点掉。
func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "提交失败", "请回到设置页重试。")
		return
	}

	password := r.FormValue("password")
	if !s.checkPassword(ctx, password) {
		http.Redirect(w, r, "/settings/reset?err=bad", http.StatusSeeOther)
		return
	}

	// 先记下磁盘上要清的目录内容，ResetAll 会清掉索引，索引没了就找不到文件了。
	favicons, _ := s.store.ListFavicons(ctx)

	if err := s.store.ResetAll(ctx); err != nil {
		log.Printf("恢复出厂设置失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "重置失败", "服务端出了点问题，请稍后重试。")
		return
	}

	// 磁盘上的派生文件跟着清：背景图、favicon、备份、暂存上传。
	s.dropBackgroundImage(ctx)
	for _, f := range favicons {
		if faviconNameRe.MatchString(f.File) {
			if err := os.Remove(filepath.Join(s.favicons.dir, f.File)); err != nil && !os.IsNotExist(err) {
				log.Printf("清理 favicon 文件失败: %v", err)
			}
		}
	}
	s.clearDir(s.backupDir)
	s.clearDir(s.pendingDir)

	// 账户也回到初始状态：用户名固定是 admin，密码恢复成默认的 password。
	// 其它设备的登录状态全部作废，只给当前这台设备换一个新会话，
	// 免得用户做完这一步反而被锁在门外。
	if err := ResetAccountToDefault(ctx, s.store); err != nil {
		log.Printf("重置账户失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "重置账户失败",
			"书签已经清空，但账户没能恢复成初始密码，请稍后再试。")
		return
	}
	if err := s.store.DeleteAllSessions(ctx); err != nil {
		log.Printf("清空会话失败: %v", err)
	}
	if err := s.store.ClearLoginFailures(ctx, clientIP(r)); err != nil {
		log.Printf("清除登录失败记录失败: %v", err)
	}
	token, exp, err := s.store.CreateSession(ctx, sessionTTL)
	if err != nil {
		log.Printf("创建会话失败: %v", err)
		s.clearSessionCookie(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.setSessionCookie(w, r, token, exp)

	http.Redirect(w, r, "/settings?msg=reset-done", http.StatusSeeOther)
}

// clearDir 清空一个目录里的全部文件，目录本身保留。
func (s *Server) clearDir(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil && !os.IsNotExist(err) {
			log.Printf("清理 %s 失败: %v", dir, err)
		}
	}
}

// ---------- 每层末尾的「新增书签」 ----------

// handleQuickAdd 在指定文件夹（或根层）末尾新建一条书签，然后跳回那一层。
func (s *Server) handleQuickAdd(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "提交失败", "请重试一次。")
		return
	}

	parent := strings.TrimSpace(r.FormValue("parent"))
	title := strings.TrimSpace(r.FormValue("title"))
	rawURL := strings.TrimSpace(r.FormValue("url"))

	// 网址没写协议就补 https://，符合用户在地址栏直接粘贴的习惯。
	// 但要先拦掉「带了协议、却不是 http(s)」的输入：javascript:alert(1) 这类
	// 不含 "://"，直接拼会变成 https://javascript:alert(1) 这种点不开的畸形地址。
	if rawURL != "" && !strings.Contains(rawURL, "://") {
		if i := strings.Index(rawURL, ":"); i > 0 && !strings.Contains(rawURL[:i], "/") {
			s.renderError(w, r, http.StatusBadRequest, "网址不对",
				"只支持 http:// 和 https:// 开头的网址。")
			return
		}
		rawURL = "https://" + rawURL
	}
	if rawURL == "" || !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		s.renderError(w, r, http.StatusBadRequest, "网址不对", "请填写以 http:// 或 https:// 开头的网址。")
		return
	}
	if len(title) > 300 || len(rawURL) > 2000 {
		s.renderError(w, r, http.StatusBadRequest, "内容太长", "标题最多 300 字，网址最多 2000 字。")
		return
	}
	if title == "" {
		title = rawURL
	}

	if _, err := s.store.CreateLink(ctx, parent, title, rawURL); err != nil {
		if err == store.ErrNotFound {
			s.renderError(w, r, http.StatusNotFound, "找不到这个文件夹", "它可能已被删除，请回到图标墙重新操作。")
			return
		}
		log.Printf("新建书签失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "新建失败", "服务端出了点问题，请稍后重试。")
		return
	}

	target := "/"
	if parent != "" {
		target = "/f/" + parent
	}

	// 新增书签后立刻排队抓图标：页面先显示首字符图标，
	// 后台最多试 3 次（每次隔 3 秒），成功就固化，失败就永久保留首字符。
	s.queueFavicons(uniqueHosts([]string{rawURL}))

	http.Redirect(w, r, target, http.StatusSeeOther)
}

// checkPassword 校验当前账户密码，供破坏性操作二次确认用。
func (s *Server) checkPassword(ctx context.Context, password string) bool {
	ok, err := s.checkCredentials(ctx, defaultUser, password)
	if err != nil {
		log.Printf("校验密码出错: %v", err)
		return false
	}
	return ok
}
