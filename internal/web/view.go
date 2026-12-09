package web

import (
	"hash/fnv"
	"net/url"
	"strconv"
	"strings"

	"github.com/tesssar/1bookmark/internal/store"
	"github.com/tesssar/1bookmark/internal/version"
)

// tileView 是图标墙上的一个格子，字段已经处理好，模板直接用。
type tileView struct {
	IsFolder bool
	UID      string
	Name     string
	URL      string
	Host     string
	Count    int    // 文件夹：子树内书签数
	Initial  string // 书签：首字母色块里的字符
	Color    int    // 书签：色块序号 0-7

	// FavURL 是书签图标的地址，后面带缓存版本号：
	// 「刷新所有图标」之后版本号会变，浏览器就不会继续用缓存里的旧图标。
	// 只有已经抓到（状态 ok）的域名才会有值；其余一律为空，
	// 模板只渲染首字符色块、不渲染 <img>，避免出现破碎的图标。
	FavURL string
	// ShowBadge 控制文件夹右上角是否显示数量角标（外观设置里可关）。
	ShowBadge bool
	// Preview 是文件夹九宫格里的格子（最多 9 个），空切片表示文件夹里没有书签。
	// 每个格子自带首字母和色号，图标拉不到时退回首字母色块，而不是留一个空洞。
	Preview []miniView
}

// miniView 是九宫格里的一个小格。
type miniView struct {
	FavURL  string
	Initial string
	Color   int
}
type crumbView struct {
	UID  string
	Name string
}

type hitView struct {
	UID      string
	Title    string
	URL      string
	Host     string
	Path     string
	Initial  string
	Color    int
	FolderID string // 所在文件夹的 uid；根层为空串
}

type presetView struct {
	Key  string
	Name string
}

// pageData 是所有页面共用的模板数据。
type pageData struct {
	Title       string
	Crumbs      []crumbView
	BackHref    string // 返回按钮的目标；为空时不显示
	ShowBack    bool
	Query       string
	Tiles       []tileView
	Hits        []hitView
	Stats       store.Stats
	Incoming    store.Stats
	BackupName  string
	PendingName string
	Skipped     int
	Message     string
	Error       string

	// 外观
	BackgroundPreset string
	HasImage         bool
	BgImageURL       string // 自定义背景图的地址（带文件名，可长期缓存）
	ToneMode         string // on-light / on-dark / on-mixed
	ToneNote         string // 设置页里对自动判断结果的说明
	Appearance       string // auto / light / dark
	FolderBadge      bool   // 文件夹是否显示数量角标
	Presets          []presetView

	// 设置页
	SkipNames  string
	LastImport string

	// 图标墙
	CurrentUID string // 当前所在文件夹的 uid；根层为空串
	AddError   string // 新增书签弹窗里的错误提示

	// 顶栏的编辑按钮（进入编辑模式）。只在图标墙上出现。
	ShowEdit bool

	// 恢复出厂设置确认页
	FaviconCount int
	BackupCount  int

	// 账户
	Login           bool   // 登录页（不显示顶栏）
	Next            string // 登录后要跳回的地址
	AccountUser     string
	PasswordUpdated string
	DefaultPassword bool // 还在用初始密码，设置页提示尽快改

	// 管理页
	Manage       bool
	ManageParent string

	// Version 是当前版本号（编译期注入，本地自编时为 "dev"），显示在页脚。
	Version string
}

func newPageData(title string) *pageData {
	return &pageData{Title: title, Presets: backgroundPresets, Version: version.Version}
}

// tilesFrom 把数据层的子项转成视图模型。
// favVer 是图标缓存的版本号；previews 是各文件夹的九宫格预览（网址与标题，可为空）。
// showBadge 控制文件夹是否显示数量角标。
// haveIcon 报告某个域名是否已经有抓好的图标（状态 ok）。
//
// 只有 haveIcon 为 true 的域名才会给 FavURL；其余的模板只画首字符色块。
// 页面因此永远不会出现「图片加载失败」的破碎图标 ——
// 图标要么在（后台已抓好），要么不在（就显示首字符）。
func tilesFrom(children []store.Child, favVer int, previews map[string][]store.PreviewLink, showBadge bool, haveIcon func(host string) bool) []tileView {
	out := make([]tileView, 0, len(children))
	for _, c := range children {
		t := tileView{
			IsFolder:  c.Kind == store.KindFolder,
			UID:       c.UID,
			Name:      c.Name,
			URL:       c.URL,
			Count:     c.Count,
			ShowBadge: showBadge,
		}
		if t.IsFolder {
			for _, p := range previews[c.UID] {
				h := hostOf(p.URL)
				if h == "" {
					continue
				}
				m := miniView{
					Initial: initialFor(p.Title, h),
					Color:   colorFor(h),
				}
				if haveIcon(h) {
					m.FavURL = faviconURL(h, favVer)
				}
				t.Preview = append(t.Preview, m)
			}
		} else {
			t.Host = hostOf(c.URL)
			t.Initial = initialFor(c.Name, t.Host)
			t.Color = colorFor(t.Host)
			if t.Host != "" && haveIcon(t.Host) {
				t.FavURL = faviconURL(t.Host, favVer)
			}
		}
		out = append(out, t)
	}
	return out
}

// faviconURL 拼出图标地址。版本号用来在「刷新所有图标」之后绕过浏览器缓存。
func faviconURL(host string, ver int) string {
	if ver <= 0 {
		ver = 1
	}
	return "/favicon/" + host + "?v=" + strconv.Itoa(ver)
}

func hitsFrom(hits []store.Hit) []hitView {
	out := make([]hitView, 0, len(hits))
	for _, h := range hits {
		host := hostOf(h.URL)
		out = append(out, hitView{
			UID:      h.UID,
			Title:    h.Title,
			URL:      h.URL,
			Host:     host,
			Path:     h.Path,
			Initial:  initialFor(h.Title, host),
			Color:    colorFor(host),
			FolderID: h.FolderUID,
		})
	}
	return out
}

func crumbsFrom(crumbs []store.Crumb) []crumbView {
	out := make([]crumbView, 0, len(crumbs))
	for _, c := range crumbs {
		out = append(out, crumbView{UID: c.UID, Name: c.Name})
	}
	return out
}

// hostOf 取网址的域名，解析失败返回空串。
func hostOf(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// initialFor 取首字母色块里的字符：优先标题，标题为空用域名。
func initialFor(title, host string) string {
	s := strings.TrimSpace(title)
	if s == "" {
		s = host
	}
	if s == "" {
		return "?"
	}
	r := []rune(s)[0]
	return strings.ToUpper(string(r))
}

// colorFor 按域名哈希出一个稳定的色块序号，同一个域名永远同色。
func colorFor(host string) int {
	if host == "" {
		return 0
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(host))
	return int(h.Sum32() % 8)
}
