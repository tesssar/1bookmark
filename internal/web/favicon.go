package web

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"

	"github.com/tesssar/1bookmark/internal/store"
)

// favicon 代理与缓存（阶段三）。
//
// 图标墙上的书签图标改由服务端代取：浏览器只请求 /favicon/<host>，
// 由服务端去目标站点要图标，存进数据目录 favicons/，之后直接走磁盘。
//
// 为什么不让浏览器直连：目标站点看不到用户的真实 IP，书签墙也不会把访问意图
// 泄露给几十个第三方站点；断网时图标照样显示。
//
// 安全要点：书签 URL 完全由用户导入决定，可以是 http://192.168.5.1/ 这类内网地址。
// 服务端代取等于让攻击者能借这台机器探测内网，所以这里必须做 SSRF 防护：
// 只允许 http/https、DNS 解析后拒绝一切私有地址、连接前再校验一次实际 IP（防 DNS 重绑定）、
// 限制重定向次数与响应体大小。

const (
	faviconTimeout     = 6 * time.Second // 单个站点总预算
	faviconPageTimeout = 2500 * time.Millisecond // 解析首页的子预算，剩下的留给兜底
	faviconMaxBytes    = 512 << 10              // 单个图标上限 512 KB
	faviconMaxRedirs   = 3
	faviconCacheMax    = 50 << 20 // 缓存总量上限 50 MB，超了就按 LRU 淘汰
	faviconFetchers    = 8        // 同时最多 8 个站点在拉取
	faviconMissTTL     = 7 * 24 * time.Hour

	// faviconMinSize 是能接受的最小图标边长。
	// 图标位在手机上约 62px、桌面约 64px，低于这个数铺满后肉眼可见的糊。
	faviconMinSize = 64
)

// hostRe 只放行形如 example.com 或 a.b.example.co.uk 的域名，
// 不接受 IP 字面量、端口、路径、用户名 —— 后面这些都会让 SSRF 防护变复杂。
var hostRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// faviconFetcher 负责按需拉取与缓存。
type faviconFetcher struct {
	dir     string
	store   *store.Store
	client  *http.Client
	sem     chan struct{} // 并发闸门
	mu      sync.Mutex
	flight  map[string]*faviconCall // 同一域名同时只有一个请求在飞
	nowFunc func() time.Time
}

type faviconCall struct {
	done chan struct{}
	rec  store.Favicon
	err  error
}

func newFaviconFetcher(st *store.Store, dataDir string) *faviconFetcher {
	f := &faviconFetcher{
		dir:     filepath.Join(dataDir, "favicons"),
		store:   st,
		sem:     make(chan struct{}, faviconFetchers),
		flight:  make(map[string]*faviconCall),
		nowFunc: time.Now,
	}

	dialer := &net.Dialer{Timeout: faviconTimeout, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		// 关键：连接前校验实际要连的 IP，防止 DNS 先返回公网地址过校验、
		// 真正连接时又换成内网地址的重绑定攻击。
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("解析地址 %q: %w", addr, err)
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, fmt.Errorf("解析域名 %q: %w", host, err)
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("域名 %q 没有解析结果", host)
			}
			// 逐个尝试，只要有一个地址是安全的就连；全是内网就整体拒绝。
			for _, ip := range ips {
				if !isPublicIP(ip.IP) {
					continue
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
			}
			return nil, fmt.Errorf("域名 %q 只解析到内网地址，已拒绝", host)
		},
		MaxIdleConns:          faviconFetchers,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   faviconTimeout,
		ResponseHeaderTimeout: faviconTimeout,
		DisableCompression:    false,
	}

	f.client = &http.Client{
		Transport: transport,
		Timeout:   faviconTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= faviconMaxRedirs {
				return fmt.Errorf("重定向超过 %d 次", faviconMaxRedirs)
			}
			// 重定向目标同样要过 scheme 校验；IP 校验由 DialContext 负责。
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("重定向到不支持的协议 %q", req.URL.Scheme)
			}
			return nil
		},
	}
	return f
}

// isPublicIP 判断一个 IP 是否可以安全地由服务端去连接。
// 私有段、回环、链路本地（含云元数据 169.254.169.254）、多播、未指定地址一律拒绝。
func isPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	// 100.64.0.0/10（CGNAT）与 192.0.0.0/24 等特殊用途地址
	if v4 := ip.To4(); v4 != nil {
		switch {
		case v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127: // CGNAT
			return false
		case v4[0] == 192 && v4[1] == 0 && v4[2] == 0:
			return false
		case v4[0] == 198 && (v4[1] == 18 || v4[1] == 19): // 基准测试
			return false
		case v4[0] >= 240: // 保留段
			return false
		}
	}
	return true
}

// handleFavicon 输出某个域名的图标。
// 缓存命中直接读磁盘；未命中时按需拉取，拉不到就返回 404，
// 浏览器会回退到首字母色块（模板里的 img onerror）。
func (s *Server) handleFavicon(w http.ResponseWriter, r *http.Request) {
	host := strings.ToLower(strings.TrimSpace(r.PathValue("host")))
	if len(host) > 253 || !hostRe.MatchString(host) {
		http.NotFound(w, r)
		return
	}

	rec, err := s.favicons.get(r.Context(), host)
	if err != nil {
		log.Printf("取 favicon[%s] 失败: %v", host, err)
		http.NotFound(w, r)
		return
	}
	if rec.Status != "ok" {
		http.NotFound(w, r)
		return
	}

	path := filepath.Join(s.favicons.dir, rec.File)
	// 文件名由服务端生成，再校验一次，防止索引被改写后读到目录外的文件。
	if !faviconNameRe.MatchString(rec.File) {
		http.NotFound(w, r)
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=604800, stale-while-revalidate=86400")
	w.Header().Set("ETag", fmt.Sprintf(`"%s-%d"`, rec.File, info.Size()))
	http.ServeFile(w, r, path)
}

var faviconNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,252}\.(png|ico|jpg|jpeg|gif|svg|webp)$`)

// handleFaviconRefresh 是管理页「刷新所有图标」的后端：
// 清空图标缓存并把版本号加一，然后后台把全部书签的图标重新抓一遍。
//
// 平时每个域名只在第一次用到时抓一次，之后一直走磁盘缓存；
// 这个按钮的意义是「站点换了图标 / 之前没抓到」时手动整体更新一次。
func (s *Server) handleFaviconRefresh(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	urls, err := s.store.AllLinkURLs(ctx)
	if err != nil {
		log.Printf("列出书签网址失败: %v", err)
		writeFail(w, http.StatusInternalServerError, "读取书签失败，请稍后重试。")
		return
	}
	hosts := uniqueHosts(urls)

	recs, err := s.store.ClearFavicons(ctx)
	if err != nil {
		log.Printf("清空图标缓存失败: %v", err)
		writeFail(w, http.StatusInternalServerError, "清空图标缓存失败，请稍后重试。")
		return
	}
	for _, f := range recs {
		if faviconNameRe.MatchString(f.File) {
			if err := os.Remove(filepath.Join(s.favicons.dir, f.File)); err != nil && !os.IsNotExist(err) {
				log.Printf("删除旧图标文件失败: %v", err)
			}
		}
	}

	// 版本号加一：页面上的图标地址随之变化，浏览器不会继续用缓存里的旧图标。
	if err := s.store.SetMeta(ctx, metaFaviconVer, strconv.Itoa(s.faviconVersion(ctx)+1)); err != nil {
		log.Printf("更新图标版本号失败: %v", err)
	}

	go s.prefetchFavicons(hosts)

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(hosts)})
}

// uniqueHosts 把网址列表去重成域名列表，只留 /favicon 能处理的域名。
func uniqueHosts(urls []string) []string {
	seen := make(map[string]bool, len(urls))
	out := make([]string, 0, len(urls))
	for _, u := range urls {
		host := strings.ToLower(hostOf(u))
		if host == "" || len(host) > 253 || !hostRe.MatchString(host) || seen[host] {
			continue
		}
		seen[host] = true
		out = append(out, host)
	}
	return out
}

// prefetchFavicons 后台把清单里的域名重新抓一遍。
// 并发由两处闸门控制：这里一道，fetcher 内部还有一道，不会把出口打满。
func (s *Server) prefetchFavicons(hosts []string) {
	sem := make(chan struct{}, faviconFetchers)
	var wg sync.WaitGroup
	for _, h := range hosts {
		wg.Add(1)
		sem <- struct{}{}
		go func(host string) {
			defer wg.Done()
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(context.Background(), faviconTimeout)
			defer cancel()
			if _, err := s.favicons.get(ctx, host); err != nil {
				log.Printf("重新抓取 favicon[%s] 失败: %v", host, err)
			}
		}(h)
	}
	wg.Wait()
	log.Printf("刷新图标完成，共 %d 个域名", len(hosts))
}

// get 取缓存，未命中就拉取。同一域名并发只发一个请求。
func (f *faviconFetcher) get(ctx context.Context, host string) (store.Favicon, error) {
	if rec, ok, err := f.store.FaviconStatus(ctx, host); err != nil {
		return store.Favicon{}, err
	} else if ok {
		// miss / error 记录过期后重新试一次，别让一个临时故障被永久记住。
		fresh := rec.Status == "ok" ||
			f.nowFunc().Sub(time.UnixMilli(rec.FetchedAt)) < faviconMissTTL
		if fresh {
			_ = f.store.TouchFavicon(ctx, host)
			return rec, nil
		}
	}

	// 单飞：同一个域名的并发请求合并成一次网络请求。
	f.mu.Lock()
	if call, ok := f.flight[host]; ok {
		f.mu.Unlock()
		select {
		case <-call.done:
			return call.rec, call.err
		case <-ctx.Done():
			return store.Favicon{}, ctx.Err()
		}
	}
	call := &faviconCall{done: make(chan struct{})}
	f.flight[host] = call
	f.mu.Unlock()

	rec, err := f.fetch(ctx, host)

	f.mu.Lock()
	call.rec, call.err = rec, err
	delete(f.flight, host)
	f.mu.Unlock()
	close(call.done)

	return rec, err
}

// fetch 真正去目标站点要图标。
func (f *faviconFetcher) fetch(ctx context.Context, host string) (store.Favicon, error) {
	// 并发闸门：同时最多 faviconFetchers 个站点在拉取。
	select {
	case f.sem <- struct{}{}:
		defer func() { <-f.sem }()
	case <-ctx.Done():
		return store.Favicon{}, ctx.Err()
	}

	ctx, cancel := context.WithTimeout(ctx, faviconTimeout)
	defer cancel()

	rec := store.Favicon{Host: host, Status: "miss"}

	data, ctype, err := f.tryFetch(ctx, host)
	if err != nil || len(data) == 0 {
		if err != nil {
			log.Printf("拉取 favicon[%s] 失败: %v", host, err)
			rec.Status = "error"
		}
		// 取不到也要记一笔，避免每次打开页面都重试。
		_ = f.store.SaveFavicon(ctx, rec)
		return rec, nil
	}

	ext := extForType(ctype, data)
	if ext == "" {
		rec.Status = "error"
		_ = f.store.SaveFavicon(ctx, rec)
		return rec, nil
	}
	if err := os.MkdirAll(f.dir, 0o750); err != nil {
		return store.Favicon{}, fmt.Errorf("创建 favicon 目录: %w", err)
	}
	name := host + ext
	path := filepath.Join(f.dir, name)
	if err := os.WriteFile(path, data, 0o640); err != nil {
		return store.Favicon{}, fmt.Errorf("写入 favicon 文件: %w", err)
	}

	rec.File = name
	rec.Bytes = int64(len(data))
	rec.Status = "ok"
	if err := f.store.SaveFavicon(ctx, rec); err != nil {
		return rec, err
	}

	// 写完顺手做一次淘汰，别让缓存无限增长。
	if victims, err := f.store.EvictFavicons(ctx, faviconCacheMax); err == nil {
		for _, v := range victims {
			if faviconNameRe.MatchString(v.File) {
				_ = os.Remove(filepath.Join(f.dir, v.File))
			}
		}
	}
	return rec, nil
}

// tryFetch 优先拿高分辨率图标，拿不到就退回 /favicon.ico。
//
// 候选按「分辨率从高到低」排：
//  1. 首页 HTML 里声明的图标（apple-touch-icon 180×180、带 sizes 的大图标、SVG）
//  2. 固定路径 /apple-touch-icon.png —— 很多站点（apple.com 就是典型）首页里
//     根本没有任何 icon 声明，但这个路径照样有 180×180 的图标
//  3. /favicon.ico 兜底，通常只有 16×16 或 32×32
//
// 之前只做 1 和 3，于是 apple.com 这类站点永远拿不到高清图标。
//
// 首页 HTML 往往又大又慢，串行试下来会把整个时间预算吃光，连兜底都没机会。
// 所以首页与固定路径并行发起，各自限时；总耗时不超过最慢的那一个子预算。
func (f *faviconFetcher) tryFetch(ctx context.Context, host string) ([]byte, string, error) {
	base := "https://" + host + "/"

	type result struct {
		data  []byte
		ctype string
		err   error
	}
	icoCh := make(chan result, 1)
	pageCh := make(chan result, 1)
	touchCh := make(chan result, 1)

	// 兜底图标先发出去，一直在路上
	go func() {
		d, ct, err := f.fetchOne(ctx, base+"favicon.ico")
		icoCh <- result{d, ct, err}
	}()

	// 固定路径的 apple-touch-icon：不经 HTML，直接要
	go func() {
		d, ct, err := f.fetchOne(ctx, base+"apple-touch-icon.png")
		touchCh <- result{d, ct, err}
	}()

	// 首页单独限时
	pageCtx, cancel := context.WithTimeout(ctx, faviconPageTimeout)
	defer cancel()
	go func() {
		p, ct, err := f.fetchOne(pageCtx, base)
		pageCh <- result{p, ct, err}
	}()

	// 首页里声明的图标：按打分从高到低试，最多试 faviconMaxCandidates 个
	page := <-pageCh
	if page.err == nil && strings.Contains(page.ctype, "html") {
		for _, iconURL := range findIconLinks(page.data, base) {
			if data, ctype, err := f.fetchOne(pageCtx, iconURL); err == nil && len(data) > 0 {
				if ext := extForType(ctype, data); ext != "" && bigEnough(data, ext) {
					return data, ctype, nil
				}
			}
		}
	}

	// 固定路径的 apple-touch-icon（不要求 homepage 成功）
	touch := <-touchCh
	if touch.err == nil && len(touch.data) > 0 {
		if ext := extForType(touch.ctype, touch.data); ext != "" && bigEnough(touch.data, ext) {
			return touch.data, touch.ctype, nil
		}
	}

	// 都拿不到够大的，用兜底。这一步不要求分辨率 —— 有个低分辨率的也比没有强。
	ico := <-icoCh
	if ico.err == nil && len(ico.data) > 0 {
		return ico.data, ico.ctype, nil
	}
	if page.err != nil {
		return nil, "", fmt.Errorf("首页与 favicon.ico 都取不到（首页错误：%w）", page.err)
	}
	return nil, "", errors.New("站点没有可用的图标")
}

// bigEnough 判断图标实际像素是否够用。SVG 没有固定像素，永远放行。
// 低于 faviconMinSize 的图标铺满后一片模糊，宁可继续找下一个候选。
//
// .ico 必须单独解析：Go 标准库不认 ICO 格式，image.DecodeConfig 直接报错。
// 之前这里把「解析失败」当成放行，于是 16×16 的 .ico 一路畅通，
// 高分辨率的 apple-touch-icon 根本没机会被试到。
func bigEnough(data []byte, ext string) bool {
	if ext == ".svg" {
		return true
	}
	w, h, ok := imageSize(data)
	if !ok {
		return false // 认不出尺寸的位图一律不要，免得又混进一个糊的
	}
	return w >= faviconMinSize && h >= faviconMinSize
}

// imageSize 读出图标的实际像素尺寸。PNG/JPEG/GIF/WebP 交给标准库，
// ICO 自己解析文件头（见 icoSize）。
func imageSize(data []byte) (int, int, bool) {
	if w, h, ok := icoSize(data); ok {
		return w, h, true
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, false
	}
	return cfg.Width, cfg.Height, true
}

// icoSize 解析 ICO 文件头，取出里面最大那帧的边长。
//
// ICO 结构：6 字节文件头（保留 2 + 类型 2 + 帧数 2），之后每帧一个 16 字节目录项：
// 宽(1) 高(1) 调色板数(1) 保留(1) 平面数(2) 位深(2) 数据长度(4) 数据偏移(4)。
// 宽高为 0 表示 256 —— 这是 ICO 的约定，1 字节放不下 256。
func icoSize(data []byte) (int, int, bool) {
	if len(data) < 6 || data[0] != 0 || data[1] != 0 {
		return 0, 0, false
	}
	typ := binary.LittleEndian.Uint16(data[2:4])
	if typ != 1 && typ != 2 { // 1 = 图标，2 = 光标
		return 0, 0, false
	}
	count := int(binary.LittleEndian.Uint16(data[4:6]))
	if count == 0 || len(data) < 6+16*count {
		return 0, 0, false
	}

	best := 0
	for i := 0; i < count; i++ {
		entry := data[6+16*i:]
		w, h := int(entry[0]), int(entry[1])
		if w == 0 {
			w = 256
		}
		if h == 0 {
			h = 256
		}
		if w > best {
			best = w
		}
		if h > best {
			best = h
		}
	}
	return best, best, true
}

// findIconLinks 从 HTML 里挑出图标地址，按「分辨率从高到低」排好返回。
//
// 优先级：apple-touch-icon（iOS 主屏用，180×180 且通常不透明，最适合铺满）>
// 带 sizes 的大尺寸 icon > 声明了 type 的 svg > 普通 icon。
func findIconLinks(page []byte, base string) []string {
	doc, err := html.Parse(strings.NewReader(string(page)))
	if err != nil {
		return nil
	}

	type candidate struct {
		href  string
		score int
	}
	var found []candidate

	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "link" {
			var rel, href, sizes, typ string
			for _, a := range n.Attr {
				switch strings.ToLower(a.Key) {
				case "rel":
					rel = strings.ToLower(a.Val)
				case "href":
					href = strings.TrimSpace(a.Val)
				case "sizes":
					sizes = strings.ToLower(strings.TrimSpace(a.Val))
				case "type":
					typ = strings.ToLower(strings.TrimSpace(a.Val))
				}
			}
			if href != "" && strings.Contains(rel, "icon") {
				score := iconScore(rel, sizes, typ)
				if score > 0 {
					found = append(found, candidate{href: href, score: score})
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)

	baseURL, err := url.Parse(base)
	if err != nil {
		return nil
	}

	sort.SliceStable(found, func(i, j int) bool {
		return found[i].score > found[j].score
	})

	out := make([]string, 0, len(found))
	for _, c := range found {
		u, err := url.Parse(c.href)
		if err != nil {
			continue
		}
		resolved := baseURL.ResolveReference(u)
		// 相对地址解析后必须还是 http/https，data: 之类直接放弃。
		if resolved.Scheme != "http" && resolved.Scheme != "https" {
			continue
		}
		out = append(out, resolved.String())
		if len(out) >= 4 { // 最多试 4 个，别为了一个图标打太多请求
			break
		}
	}
	return out
}

// iconScore 给一个 <link rel=...> 打分，分数越高越优先。0 表示不要。
func iconScore(rel, sizes, typ string) int {
	// 掩码图标（Safari pinned tab 用的单色 SVG）不适合铺满，直接排除。
	// 要同时认 rel="mask-icon" 和百度的 rel="icon" ... mask 两种写法。
	if strings.Contains(rel, "mask-icon") || strings.Contains(rel, "mask") {
		return 0
	}

	size := parseLargestSize(sizes)

	switch {
	case strings.Contains(rel, "apple-touch-icon"):
		// iOS 主屏图标：通常 180×180、不透明，最适合铺满整个图标位
		if size > 0 {
			return 1000 + size
		}
		return 900
	case strings.Contains(typ, "svg"):
		// 矢量图标，放大不糊
		return 800
	case size > 0:
		return 500 + size
	default:
		return 100
	}
}

// parseLargestSize 从 sizes="32x32 64x64" 里取最大的那个边长。
//
// sizes="any" 只说明「任意尺寸」，不等于真的很大 —— 它常见于 SVG 和
// 声明了 mask 的图标。给 any 记 512 会让一个实际只有 16px 的图标排在
// apple-touch-icon 前面，所以这里按 0 处理，交给后面的类型判断。
func parseLargestSize(sizes string) int {
	best := 0
	for _, part := range strings.Fields(sizes) {
		part = strings.ToLower(part)
		if part == "any" {
			continue
		}
		sep := strings.Index(part, "x")
		if sep <= 0 {
			continue
		}
		n, err := strconv.Atoi(part[:sep])
		if err == nil && n > best {
			best = n
		}
	}
	return best
}

// fetchOne 取一个地址的内容，超过 faviconMaxBytes 就截断丢弃。
func (f *faviconFetcher) fetchOne(ctx context.Context, rawURL string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "1bookmark-favicon/1.0")
	req.Header.Set("Accept", "image/*,text/html;q=0.8")

	resp, err := f.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, faviconMaxBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > faviconMaxBytes {
		return nil, "", fmt.Errorf("图标超过 %d 字节", faviconMaxBytes)
	}
	return data, resp.Header.Get("Content-Type"), nil
}

// extForType 按 Content-Type 与文件头决定扩展名，不认识的一律放弃。
func extForType(ctype string, data []byte) string {
	ctype = strings.ToLower(strings.TrimSpace(strings.Split(ctype, ";")[0]))
	switch ctype {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/svg+xml":
		return ".svg"
	case "image/x-icon", "image/vnd.microsoft.icon":
		return ".ico"
	}
	// 有些站点给的是 application/octet-stream，退回文件头判断。
	if len(data) >= 8 && string(data[1:4]) == "PNG" {
		return ".png"
	}
	if len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 {
		return ".jpg"
	}
	if len(data) >= 4 && (string(data[:4]) == "GIF8") {
		return ".gif"
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return ".webp"
	}
	if len(data) >= 4 && string(data[:4]) == "\x00\x00\x01\x00" {
		return ".ico"
	}
	if strings.HasPrefix(strings.TrimSpace(string(data[:min(len(data), 200)])), "<svg") ||
		strings.Contains(string(data[:min(len(data), 200)]), "<svg") {
		return ".svg"
	}
	return ""
}
