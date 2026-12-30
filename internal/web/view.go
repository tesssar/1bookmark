package web

import (
	"hash/fnv"
	"net"
	"net/url"
	"strings"
	"unicode"

	"golang.org/x/net/publicsuffix"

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

	// ShowBadge 控制文件夹右上角是否显示数量角标（外观设置里可关）。
	ShowBadge bool
	// Preview 是文件夹九宫格里的格子（最多 9 个），空切片表示文件夹里没有书签。
	// 每个格子显示对应书签的首字母色块。
	Preview []miniView
}

// miniView 是九宫格里的一个小格。
type miniView struct {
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

// folderOptionView 是「保存到 / 移动到」下拉里的一项，Path 带完整层级。
type folderOptionView struct {
	UID  string
	Path string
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
	CurrentUID string             // 当前所在文件夹的 uid；根层为空串
	AddError   string             // 新增书签弹窗里的错误提示
	AddFolders []folderOptionView // 「保存到」下拉的可选位置（根层 + 全部文件夹）
	AddParent  string             // 下拉默认选中的当前层 uid

	// 顶栏的编辑按钮（进入编辑模式）。只在图标墙上出现。
	ShowEdit bool

	// 浏览器同步
	SyncTokens     []syncTokenView
	SyncTokenPlain string // 刚生成时显示一次的令牌明文
	SyncTokenName  string // 刚生成的令牌名称
	ServerBackups  []backupView
	BrowserBackups []backupView

	// 恢复出厂设置确认页
	BackupCount int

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
// showBadge 控制文件夹是否显示数量角标。
func tilesFrom(children []store.Child, previews map[string][]store.PreviewLink, showBadge bool) []tileView {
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
				m := miniView{
					Initial: initialFor(p.Title, hostOf(p.URL)),
					Color:   colorFor(hostOf(p.URL)),
				}
				t.Preview = append(t.Preview, m)
			}
		} else {
			t.Host = hostOf(c.URL)
			t.Initial = initialFor(c.Name, t.Host)
			t.Color = colorFor(t.Host)
		}
		out = append(out, t)
	}
	return out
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

// initialFor 取首字母色块里的字符：优先标题，标题里没有可用字符时退到站点主域名。
//
// 两类输入要特别处理：
//   - 新增书签时标题留空会用网址当标题，这时必须按网址的域名取字母，
//     否则所有站点都会显示同一个 H；
//   - 标题以「《、🎉 之类开头时跳过标点与符号，取第一个文字或数字。
func initialFor(title, host string) string {
	t := strings.TrimSpace(title)
	if u, err := url.Parse(t); err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https") {
		host = u.Hostname()
		t = ""
	}
	if s := firstLetter(t); s != "" {
		return s
	}
	if s := firstLetter(siteDomain(host)); s != "" {
		return s
	}
	return "?"
}

// firstLetter 返回字符串里第一个文字或数字，跳过空白、标点、符号和 emoji。
func firstLetter(s string) string {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return strings.ToUpper(string(r))
		}
	}
	return ""
}

// siteDomain 取站点主域名：www.apple.com 与 m.apple.com 都归到 apple.com。
// IP、localhost 这类没有可注册域名的地址原样返回。
func siteDomain(host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	h = strings.TrimSuffix(h, ".")
	if h == "" {
		return ""
	}
	if net.ParseIP(h) != nil {
		return h
	}
	if d, err := publicsuffix.EffectiveTLDPlusOne(h); err == nil {
		return d
	}
	return strings.TrimPrefix(h, "www.")
}

// colorFor 按站点主域名哈希出一个稳定的色块序号，同一个站点永远同色。
func colorFor(host string) int {
	h := siteDomain(host)
	if h == "" {
		return 0
	}
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(h))
	return int(hash.Sum32() % 8)
}
