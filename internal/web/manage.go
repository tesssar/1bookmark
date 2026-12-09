package web

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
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

// cleanName 校验名称：去掉首尾空白，不能为空，不能含控制字符，长度有上限。
func cleanName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", userError("名称不能为空。")
	}
	if utf8.RuneCountInString(name) > maxNameRunes {
		return "", userError("名称太长了，最多 120 个字符。")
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
	data.BackHref = "/manage"
	data.ShowBack = true
	if len(crumbs) > 0 {
		data.Title = "管理 · " + crumbs[len(crumbs)-1].Name
		if len(crumbs) >= 2 {
			data.BackHref = "/manage/f/" + crumbs[len(crumbs)-2].UID
		}
	}
	data.Crumbs = crumbsFrom(crumbs)
	data.Tiles = tilesFrom(children, s.faviconVersion(ctx), s.folderPreviews(ctx, uid), s.folderBadge(ctx))
	s.render(w, http.StatusOK, "manage.html", data)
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
		_, err = s.store.CreateLink(ctx, parent, name, link)
		return err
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
