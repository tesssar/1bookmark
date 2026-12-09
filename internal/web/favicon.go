package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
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
	faviconTimeout   = 3 * time.Second // 单个站点总预算
	faviconMaxBytes  = 512 << 10       // 单个图标上限 512 KB
	faviconMaxRedirs = 3
	faviconCacheMax  = 50 << 20 // 缓存总量上限 50 MB，超了就按 LRU 淘汰
	faviconFetchers  = 8        // 同时最多 8 个站点在拉取
	faviconMissTTL   = 7 * 24 * time.Hour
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

// tryFetch 先试 /favicon.ico，再解析首页里的 <link rel="icon">。
func (f *faviconFetcher) tryFetch(ctx context.Context, host string) ([]byte, string, error) {
	base := "https://" + host + "/"
	if data, ctype, err := f.fetchOne(ctx, base+"favicon.ico"); err == nil && len(data) > 0 {
		return data, ctype, nil
	}

	// 站点可能把图标放在别处，解析首页找 <link rel="icon">。
	page, ctype, err := f.fetchOne(ctx, base)
	if err != nil {
		// 退一步试 http
		page, ctype, err = f.fetchOne(ctx, "http://"+host+"/")
		if err != nil {
			return nil, "", err
		}
	}
	if !strings.Contains(ctype, "html") {
		return nil, "", errors.New("首页不是 HTML")
	}

	iconURL := findIconLink(page, base)
	if iconURL == "" {
		return nil, "", errors.New("首页里没有 icon 链接")
	}
	return f.fetchOne(ctx, iconURL)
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

// findIconLink 从 HTML 里找 <link rel="icon"> / "shortcut icon" / "apple-touch-icon"。
func findIconLink(page []byte, base string) string {
	doc, err := html.Parse(strings.NewReader(string(page)))
	if err != nil {
		return ""
	}
	var best string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "link" {
			var rel, href string
			for _, a := range n.Attr {
				switch strings.ToLower(a.Key) {
				case "rel":
					rel = strings.ToLower(a.Val)
				case "href":
					href = strings.TrimSpace(a.Val)
				}
			}
			if href != "" && (strings.Contains(rel, "icon")) {
				// 优先 apple-touch-icon（分辨率高），其次普通 icon
				if best == "" || strings.Contains(rel, "apple-touch-icon") {
					best = href
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	if best == "" {
		return ""
	}

	u, err := url.Parse(best)
	if err != nil {
		return ""
	}
	baseURL, err := url.Parse(base)
	if err != nil {
		return ""
	}
	resolved := baseURL.ResolveReference(u)
	// 相对地址解析后必须还是 http/https，data: 之类直接放弃。
	if resolved.Scheme != "http" && resolved.Scheme != "https" {
		return ""
	}
	return resolved.String()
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
