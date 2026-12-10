package web

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/tesssar/1bookmark/internal/store"
)

// 书签管理界面：多选、重命名、改网址、新建、排序、移动、删除。
// 页面由服务端渲染，交互用 static/manage.js（原生 JavaScript，无框架）。

// userError 是可以直接展示给用户的输入错误。
type userError string

func (e userError) Error() string { return string(e) }

const (
	maxNameRunes = 120
	maxURLRunes  = 2000
	maxBatch     = 500
)

// uidRe 只放行 UUID 形态的标识。表单里的 parent 字段会拼进跳转地址，
// 必须先过这一关，否则 "//evil.com" 这种值能把用户带走。
var uidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// safeUID 校验 uid，非法就当空串处理。
func safeUID(raw string) string {
	s := strings.TrimSpace(raw)
	if uidRe.MatchString(s) {
		return s
	}
	return ""
}

// wallHref 把「所在层级」换算成图标墙的地址。
func wallHref(parent string) string {
	if uid := safeUID(parent); uid != "" {
		return "/f/" + uid
	}
	return "/"
}

// cleanName 校验名称：去掉首尾空白，不能为空，不能含控制字符，长度有上限。
func cleanName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", userError("名称不能为空。")
	}
	if utf8.RuneCountInString(name) > maxNameRunes {
		return "", userError("名称太长了，最多 120 个字符。")
	}
	// 非法 UTF-8 一律拒绝：GBK 之类的字节流存进库里会变成乱码，
	// 而且之后每次读出来都要再判一次，不如在入口就挡住。
	if !utf8.ValidString(name) {
		return "", userError("名称里有无法识别的字符。")
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", userError("名称里不能有换行或控制字符。")
		}
	}
	return name, nil
}

// cleanURL 校验网址：必须是 http/https，避免 javascript: 之类的危险协议进到页面上。
func cleanURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", userError("网址不能为空。")
	}
	if utf8.RuneCountInString(raw) > maxURLRunes {
		return "", userError("网址太长了。")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", userError("这个网址格式不对。")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", userError("网址必须以 http:// 或 https:// 开头。")
	}
	if u.Host == "" {
		return "", userError("这个网址缺少域名。")
	}
	return raw, nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		log.Printf("写出 JSON 失败: %v", err)
	}
}

func writeOK(w http.ResponseWriter) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func writeFail(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"ok": false, "error": msg})
}

func (s *Server) handleManageRoot(w http.ResponseWriter, r *http.Request) {
	s.renderManage(w, r, "")
}

func (s *Server) handleManageFolder(w http.ResponseWriter, r *http.Request) {
	s.renderManage(w, r, r.PathValue("uid"))
}

func (s *Server) renderManage(w http.ResponseWriter, r *http.Request, uid string) {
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

	data := newPageData("管理书签")
	data.Manage = true
	data.ManageParent = uid
	data.CurrentUID = uid
	// 返回键：在管理树里往上退一层；已经在管理树根层就退回图标墙。
	//
	// 之前根层的 BackHref 指向 /manage（它自己），点下去等于原地刷新，
	// 看上去就是「编辑模式左上角的返回键没生效」。
	data.BackHref = "/"
	data.ShowBack = true
	if len(crumbs) > 0 {
		data.Title = "管理 · " + crumbs[len(crumbs)-1].Name
		if len(crumbs) >= 2 {
			data.BackHref = "/manage/f/" + crumbs[len(crumbs)-2].UID
		} else {
			data.BackHref = "/manage"
		}
	}
	data.Crumbs = crumbsFrom(crumbs)
	previews := s.folderPreviews(ctx, uid)
	data.Tiles = tilesFrom(children, s.faviconVersion(ctx), previews, s.folderBadge(ctx),
		s.haveIcons(ctx, wallHosts(children, previews)))

	// 进入编辑模式：给整棵树拍一份快照，「取消」时用它把改动撤销回进入前的状态。
	s.ensureEditSnapshot(r)

	s.render(w, http.StatusOK, "manage.html", data)
}

// ensureEditSnapshot 保证当前会话有一份「进入编辑模式之前」的整树快照。
//
// 快照按会话令牌存：服务重启不会丢；同一会话里进出编辑模式复用同一份，
// 这样「取消」撤销的就是这一轮编辑的全部改动。
//
// 只有「从图标墙点编辑按钮进来」才会重拍快照（见 handleManageEdit）——
// 管理页自身刷新（改完一条书签后页面会整页重载）不能重拍，
// 否则撤销就只剩最后一次操作之前那点改动。
func (s *Server) ensureEditSnapshot(r *http.Request) {
	ctx := r.Context()
	token := sessionToken(r)
	if token == "" {
		return
	}

	_, _, ok, err := s.store.LoadEditSnapshot(ctx, token)
	if err != nil {
		log.Printf("读取编辑快照失败: %v", err)
		return
	}
	if ok {
		return
	}
	s.snapshotEditTree(ctx, token)
}

// snapshotEditTree 给整棵树拍一份快照并存下来。
func (s *Server) snapshotEditTree(ctx context.Context, token string) {
	tree, err := s.store.ExportSnapshot(ctx)
	if err != nil {
		log.Printf("导出编辑快照失败: %v", err)
		return
	}
	payload, err := store.MarshalSnapshot(tree)
	if err != nil {
		log.Printf("序列化编辑快照失败: %v", err)
		return
	}
	if err := s.store.SaveEditSnapshot(ctx, token, payload); err != nil {
		log.Printf("写入编辑快照失败: %v", err)
	}
}

// handleManageEdit 从图标墙进入编辑模式。
//
// 走 POST 而不是 GET，是为了让「进入编辑模式」这件事有明确的边界：
// 进入时重拍一份快照，这一轮里的所有改动都能被「取消」一次性撤销。
// 管理页自己的刷新不带这个动作，快照原样留着。
func (s *Server) handleManageEdit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "请求格式不对。", "请回到图标墙重新操作。")
		return
	}

	parent := safeUID(r.FormValue("parent"))
	token := sessionToken(r)
	if token != "" {
		s.snapshotEditTree(ctx, token)
	}

	target := "/manage"
	if parent != "" {
		target = "/manage/f/" + parent
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// handleManageDone 结束编辑：保留这一轮的改动，丢掉快照，回到图标墙。
func (s *Server) handleManageDone(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.store.DeleteEditSnapshot(ctx, sessionToken(r)); err != nil {
		log.Printf("删除编辑快照失败: %v", err)
	}
	http.Redirect(w, r, wallHref(r.FormValue("parent")), http.StatusSeeOther)
}

// handleManageCancel 取消编辑：把整棵树恢复到进入编辑模式之前的状态。
//
// 语义与 iOS 的 Cancel 一致 —— 撤销本次进入编辑模式后的所有改动
// （新建 / 改名 / 移动 / 删除 / 排序），而不是只撤掉最后一次操作。
func (s *Server) handleManageCancel(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	token := sessionToken(r)

	payload, _, ok, err := s.store.LoadEditSnapshot(ctx, token)
	if err != nil {
		log.Printf("读取编辑快照失败: %v", err)
		s.renderError(w, r, http.StatusInternalServerError, "取消失败", "读取撤销记录失败，请稍后重试。")
		return
	}
	if ok {
		tree, err := store.UnmarshalSnapshot(payload)
		if err != nil {
			log.Printf("解析编辑快照失败: %v", err)
			s.renderError(w, r, http.StatusInternalServerError, "取消失败", "撤销记录已损坏，请稍后重试。")
			return
		}
		if err := s.store.RestoreSnapshot(ctx, tree); err != nil {
			log.Printf("恢复编辑快照失败: %v", err)
			s.renderError(w, r, http.StatusInternalServerError, "取消失败", "恢复书签失败，请稍后重试。")
			return
		}
	}
	if err := s.store.DeleteEditSnapshot(ctx, token); err != nil {
		log.Printf("删除编辑快照失败: %v", err)
	}
	http.Redirect(w, r, wallHref(r.FormValue("parent")), http.StatusSeeOther)
}

// handleManageAction 是管理界面的唯一写入口，按 op 分发。
func (s *Server) handleManageAction(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeFail(w, http.StatusBadRequest, "请求格式不对。")
		return
	}
	ctx := r.Context()
	op := r.FormValue("op")
	uids := r.Form["uid"]
	if len(uids) > maxBatch {
		writeFail(w, http.StatusBadRequest, "一次最多操作 500 项。")
		return
	}

	var err error
	switch op {
	case "rename":
		var name string
		if name, err = cleanName(r.FormValue("name")); err == nil {
			err = s.store.Rename(ctx, r.FormValue("uid"), name)
		}
	case "update":
		var name, link string
		if name, err = cleanName(r.FormValue("name")); err == nil {
			if link, err = cleanURL(r.FormValue("url")); err == nil {
				err = s.store.UpdateLink(ctx, r.FormValue("uid"), name, link)
				if err == nil {
					// 改了网址等于换了个站点，新域名同样要排队抓一次图标。
					// 域名没变的话 QueueFavicons 不会动已有的 ok / failed 记录。
					s.queueFavicons(uniqueHosts([]string{link}))
				}
			}
		}
	case "create":
		err = s.createNode(ctx, r)
	case "delete":
		if len(uids) == 0 {
			err = userError("没有选中任何项目。")
		} else {
			_, err = s.store.Delete(ctx, uids)
		}
	case "order":
		if len(uids) == 0 {
			err = userError("没有可排序的项目。")
		} else {
			err = s.store.Reorder(ctx, r.FormValue("parent"), uids)
		}
	case "move":
		if len(uids) == 0 {
			err = userError("没有选中任何项目。")
		} else {
			err = s.store.Move(ctx, uids, r.FormValue("target"))
		}
	default:
		writeFail(w, http.StatusBadRequest, "不认识的操作。")
		return
	}

	if err != nil {
		var ue userError
		switch {
		case errors.As(err, &ue):
			writeFail(w, http.StatusBadRequest, ue.Error())
		case errors.Is(err, store.ErrNotFound):
			writeFail(w, http.StatusNotFound, "找不到这个项目，它可能已经被删掉了。")
		case errors.Is(err, store.ErrOrderMismatch):
			writeFail(w, http.StatusBadRequest, "这一层的内容变了，请刷新页面后重试。")
		case errors.Is(err, store.ErrInvalidMove):
			writeFail(w, http.StatusBadRequest, "不能把文件夹移到它自己或它的子层里。")
		default:
			log.Printf("管理操作 %s 失败: %v", op, err)
			writeFail(w, http.StatusInternalServerError, "操作失败，请稍后重试。")
		}
		return
	}
	writeOK(w)
}

func (s *Server) createNode(ctx context.Context, r *http.Request) error {
	kind := r.FormValue("kind")
	parent := r.FormValue("parent")
	name, err := cleanName(r.FormValue("name"))
	if err != nil {
		return err
	}
	switch kind {
	case "folder":
		_, err = s.store.CreateFolder(ctx, parent, name)
		return err
	case "link":
		link, err := cleanURL(r.FormValue("url"))
		if err != nil {
			return err
		}
		if _, err = s.store.CreateLink(ctx, parent, name, link); err != nil {
			return err
		}
		// 管理页新建的书签同样要排队抓图标。
		// 之前只有图标墙的「新增书签」（handleQuickAdd）排了队，
		// 管理页这条路漏了 —— 表现为「在编辑界面新建的书签永远只有首字符色块」。
		s.queueFavicons(uniqueHosts([]string{link}))
		return nil
	}
	return userError("只能新建文件夹或书签。")
}

// handleManageTargets 返回「移动到」可选的目标文件夹（排除选中项自己的子树）。
func (s *Server) handleManageTargets(w http.ResponseWriter, r *http.Request) {
	var exclude []string
	if raw := strings.TrimSpace(r.URL.Query().Get("exclude")); raw != "" {
		for _, u := range strings.Split(raw, ",") {
			if u = strings.TrimSpace(u); u != "" {
				exclude = append(exclude, u)
			}
		}
	}
	opts, err := s.store.FolderOptions(r.Context(), exclude)
	if err != nil {
		log.Printf("读取目标文件夹失败: %v", err)
		writeFail(w, http.StatusInternalServerError, "读取文件夹列表失败。")
		return
	}
	out := make([]map[string]string, 0, len(opts)+1)
	out = append(out, map[string]string{"uid": "", "path": rootName + "（根层）"})
	for _, o := range opts {
		out = append(out, map[string]string{"uid": o.UID, "path": o.Path})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "targets": out})
}
