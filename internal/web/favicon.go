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

	// 一次抓取最多试 2 次，每次之间隔 3 秒。
	//
	// 用户的要求是：导入/新增书签后先显示首字符图标，后台拉一次高清图标，
	// 成功就固化进数据不再刷新，失败就永久保留首字符图标。
	//
	// 重试只对「站点级失败」做（HTTP 404、格式不认识、尺寸不够）——
	// 这类失败隔几秒再问一次，站点可能就给了。
	// 「网络级失败」（DNS 解析不了、连不上、TLS 握手超时）不重试：
	// 那是这台机器没有外网或者需要代理，隔 3 秒再试结果不会变，
	// 白白把连接和 CPU 烧一遍。
	//
	// 注意「间隔 3 秒」是同一个域名两次尝试之间的间隔，不在单次抓取内部 ——
	// 详见 favicon_worker.go 里的说明。
	faviconMaxAttempts = 2
	faviconRetryDelay  = 3 * time.Second
	faviconBatchSize   = 32           // 一轮最多领多少个域名
	faviconAttemptBudget = 30 * time.Second // 单次尝试的总预算（排队 + 网络请求）

	// faviconBreakerLimit 是熔断阈值：连续这么多个域名都出现网络级失败，
	// 就判定这台机器根本没有外网（或需要代理），本轮立刻收工。
	//
	// 剩下的域名保持 pending 不动 —— 它们既不算成功也不算判死，
	// 等网络恢复后手动点一次「刷新所有图标」就能补上。
	// 熔断只在本进程内生效，手动刷新会把它清零。
	faviconBreakerLimit = 5

	// faviconMinSize 是能接受的最小图标边长。
	// 图标位在手机上约 62px、桌面约 64px，低于这个数铺满后肉眼可见的糊。
	faviconMinSize = 64
)

// errBlocked 表示请求被 SSRF 防护主动拒绝（目标只解析到内网地址）。
//
// 这类失败是确定性的：再试一百次也还是会被拒。所以它既不重试，
// 也不算「网络不通」—— 不能因为书签里有几个内网地址就把熔断器触发掉。
var errBlocked = errors.New("目标地址被安全策略拒绝")

// fetchError 给一次抓取失败打上分类标签，worker 靠它决定重试还是熔断。
type fetchError struct {
	err error
	// network 为 true 表示「网络级失败」：DNS 解析不了、连接被拒、
	// TLS 握手超时、请求超时 —— 这台机器可能根本没有外网。
	// 为 false 表示「站点级失败」：网络是通的，只是站点没给可用图标
	// （HTTP 非 200、格式不认识、尺寸不够、或者被 SSRF 防护拒绝）。
	network bool
}

func (e *fetchError) Error() string { return e.err.Error() }
func (e *fetchError) Unwrap() error { return e.err }

// isNetworkFailure 判断一个错误是否属于网络级失败。
// 认不出来的错误一律当站点级处理 —— 宁可多重试一次，也不要误触发熔断。
func isNetworkFailure(err error) bool {
	var fe *fetchError
	if errors.As(err, &fe) {
		return fe.network
	}
	return false
}

// classifyError 把底层错误归类成网络级或站点级。
//
// 判据是「有没有真的连上站点」：DNS 报错、连接层报错、超时都算网络级；
// 拿到了 HTTP 响应（哪怕是 404）就算站点级。
func classifyError(err error) error {
	if err == nil {
		return nil
	}
	// SSRF 防护拒绝是确定性失败，不是网络不通。
	if errors.Is(err, errBlocked) {
		return &fetchError{err: err}
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return &fetchError{err: err, network: true}
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return &fetchError{err: err, network: true}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return &fetchError{err: err, network: true}
	}
	return &fetchError{err: err}
}

// hostRe 只放行形如 example.com 或 a.b.example.co.uk 的域名，
// 不接受 IP 字面量、端口、路径、用户名 —— 后面这些都会让 SSRF 防护变复杂。
var hostRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// faviconFetcher 负责按需拉取与缓存。
type faviconFetcher struct {
	dir    string
	store  *store.Store
	client *http.Client
	sem    chan struct{} // 并发闸门
}

func newFaviconFetcher(st *store.Store, dataDir string) *faviconFetcher {
	f := &faviconFetcher{
		dir:   filepath.Join(dataDir, "favicons"),
		store: st,
		sem:   make(chan struct{}, faviconFetchers),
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
			return nil, fmt.Errorf("%w：域名 %q 只解析到内网地址", errBlocked, host)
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
//
// 关键：**这个接口绝不等网络**。命中磁盘缓存就直接给文件；
// 没命中就立刻回 404，浏览器那边显示首字符图标（模板里用 CSS 兜底，不显示破图），
// 后台 worker 会自己去抓。
//
// 抓取成功后再打开页面，图标就在了 —— 页面不会等网络，也不会显示破碎的图标。
func (s *Server) handleFavicon(w http.ResponseWriter, r *http.Request) {
	host := strings.ToLower(strings.TrimSpace(r.PathValue("host")))
	if len(host) > 253 || !hostRe.MatchString(host) {
		http.NotFound(w, r)
		return
	}

	rec, known, err := s.favicons.cached(r.Context(), host)
	if err != nil {
		log.Printf("读 favicon[%s] 缓存失败: %v", host, err)
	}
	if !known || rec.Status != "ok" {
		// 没抓到过（pending）或已判死（failed）：都不给图。
		// 必须是 no-store —— 否则这个 404 会被浏览器按启发式规则缓存住，
		// 以后真抓到了也永远显示不出来。
		w.Header().Set("Cache-Control", "no-store")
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

	// 重新排队所有域名：状态回到 pending，后台 worker 重新抓一遍。
	if err := s.store.QueueFavicons(ctx, hosts); err != nil {
		log.Printf("重新排队 favicon 失败: %v", err)
	}
	// 用户明确要求重来一次，说明网络环境可能已经变了（配了代理、换了网络），
	// 上次「本机没外网」的判定不该继续沿用。
	s.faviconWorker.resetBreaker()
	s.faviconWorker.wake()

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

// cached 只查库，绝不发网络请求。第二个返回值表示「这个域名有没有记录」。
func (f *faviconFetcher) cached(ctx context.Context, host string) (store.Favicon, bool, error) {
	rec, ok, err := f.store.FaviconStatus(ctx, host)
	if err != nil || !ok {
		return store.Favicon{}, false, err
	}
	_ = f.store.TouchFavicon(ctx, host)
	return rec, true, nil
}

// fetchWithRetry 已移除：重试的编排搬到后台 worker 那边去了。
//
// 之前把「多次尝试 × 3 秒间隔」塞在一次函数调用里，结果是：
// 一个域名的总预算被前面的域名排队吃掉，真正落到它头上的往往只有一次尝试；
// 更糟的是中途一超时就直接返回，失败记录从没落盘，状态永远卡在 pending ——
// 下一轮又被重新挑中，于是每个打不通的站点被无限重试。
//
// 现在改成：worker 每次对每个域名只试一次，两次尝试之间隔 3 秒，
// 全部试完后一次性结算（见 store.SettleFavicon）。

// fetchOnce 抓一次图标。
//
// 只负责「这一次尝试」：抓到了返回文件名与大小，没抓到返回分类好的错误。
// 写库由 worker 结算（见 store.SettleFavicon）——
// 这里不碰数据库，免得中途失败就把状态提前定死。
//
// 重试与熔断的编排在 worker 那边（见 favicon_worker.go）：
// 之所以不塞进这里，是因为重试必须跟着同一个域名走，中间还得等 3 秒 ——
// 把等待放在函数内部会让调用方的批次全部卡住。

// fetchOnce 抓一次图标。
//
// 只负责「这一次尝试」：抓到了返回文件名与大小，没抓到返回错误。
// 写库由 worker 结算（见 store.SettleFavicon）——
// 这里不碰数据库，免得中途失败就把状态提前定死。
//
// 「最多 2 次、每次隔 3 秒」的编排在 worker 那边（见 favicon_worker.go）：
// 之所以不塞进这里，是因为重试必须跟着同一个域名走，中间还得等 3 秒 ——
// 把等待放在函数内部会让调用方的批次全部卡住。
func (f *faviconFetcher) fetchOnce(ctx context.Context, host string) (string, int64, error) {
	start := time.Now()

	// 并发闸门：同时最多 faviconFetchers 个站点在拉取。
	//
	// 槽位是「往 channel 里放一个值」占住、「取出一个值」释放。
	//
	// 这一行曾经写成 `case <-f.sem:`（从 channel 里取），而 f.sem 建好之后
	// 从来没有任何地方往里放值 —— fetchBatch 用的是它自己新建的局部 sem。
	// 结果是每一次抓取都永久卡在等闸门上，直到 6 秒超时走 ctx.Done() 分支，
	// 成功率恒等于 0：线上 22 个域名全部 failed、favicons 目录一个文件都没有，
	// 就是这么来的。空 channel 上的接收永远不会就绪，方向必须是发送。
	//
	// defer 释放必须写在 select 之后，不能塞进 case 分支里 ——
	// defer 属于整个函数，不属于分支。写在分支里的后果是：
	// 走 ctx.Done() 那条路（没拿到闸门）的 goroutine 照样会执行 `<-f.sem`，
	// 等于从 channel 里"偷"走一个正被别人占着的槽位。等真正的持有者要释放时，
	// channel 已经空了，它的 `<-f.sem` 就永久阻塞 ——
	// 闸门会一个一个地被偷光，最后所有抓取都卡在等闸门上，整批超时。
	select {
	case f.sem <- struct{}{}:
	case <-ctx.Done():
		return "", 0, ctx.Err()
	}
	defer func() { <-f.sem }()
	semWait := time.Since(start)

	ctx, cancel := context.WithTimeout(ctx, faviconTimeout)
	defer cancel()

	data, ctype, err := f.tryFetch(ctx, host)
	if err != nil {
		// 失败时带上分段耗时：等闸门多久、真正抓了多久。
		// 两者一比就能看出是排队排的还是站点慢。
		log.Printf("favicon[%s] 抓取失败（等闸门 %s，抓取 %s）: %v",
			host, semWait.Round(time.Millisecond), time.Since(start).Round(time.Millisecond), err)
		return "", 0, err
	}

	ext := extForType(ctype, data)
	if ext == "" {
		return "", 0, &fetchError{err: errors.New("无法识别图标格式")}
	}
	if err := os.MkdirAll(f.dir, 0o750); err != nil {
		return "", 0, &fetchError{err: fmt.Errorf("创建 favicon 目录: %w", err)}
	}
	name := host + ext
	path := filepath.Join(f.dir, name)
	if err := os.WriteFile(path, data, 0o640); err != nil {
		return "", 0, &fetchError{err: fmt.Errorf("写入 favicon 文件: %w", err)}
	}

	// 写完顺手做一次淘汰，别让缓存无限增长。
	if victims, err := f.store.EvictFavicons(ctx, faviconCacheMax); err == nil {
		for _, v := range victims {
			if faviconNameRe.MatchString(v.File) {
				_ = os.Remove(filepath.Join(f.dir, v.File))
			}
		}
	}
	return name, int64(len(data)), nil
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
// 所以首页、apple-touch-icon、favicon.ico 三路并行发起；
// 首页声明的候选图标也并行 —— 知乎这类站点首页里声明了 4 个图标，
// 串行试下来在 8 路并发的负载下会把 6 秒总预算吃光，
// 实测就是这样退化成「站点没有可用的图标」。并行后总耗时取决于最慢的那一个，
// 而不是所有候选之和。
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

	// 首页里声明的图标：按打分从高到低排好，并行全发出去，
	// 回来后从高分往低分挑第一个够大的。
	//
	// 用主 ctx 而非 pageCtx —— pageCtx 的 2.5 秒预算已被首页本身吃掉大半，
	// 复用它会让高清图标永远因为「预算耗尽」拿不到。
	page := <-pageCh
	if page.err == nil && strings.Contains(page.ctype, "html") {
		if data, ctype, ok := f.fetchBestCandidate(ctx, findIconLinks(page.data, base)); ok {
			return data, ctype, nil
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

	// 三路都失败了。分类规则：只要有任意一路是站点级失败（拿到了 HTTP 响应，
	// 只是内容不可用），就说明网络是通的，整体算站点级 —— 值得重试。
	// 只有三路全是网络级失败，才认定这台机器连不上外网。
	if !isNetworkFailure(page.err) || !isNetworkFailure(touch.err) || !isNetworkFailure(ico.err) {
		return nil, "", &fetchError{err: fmt.Errorf("站点没有可用的图标（首页：%v）", page.err)}
	}
	return nil, "", &fetchError{
		err:     fmt.Errorf("首页与 favicon.ico 都取不到（首页错误：%w）", page.err),
		network: true,
	}
}

// fetchBestCandidate 并行试一组候选图标地址（已按优先级从高到低排好），
// 返回其中第一个「够大且格式认识」的。
//
// 并行发起、全部等完再挑：候选之间没有依赖关系，串行只会把总预算拉长。
// 挑的时候严格按传入顺序，保证高分候选优先 —— 顺序是「分辨率从高到低」，
// 不是「谁先回来用谁」。
func (f *faviconFetcher) fetchBestCandidate(ctx context.Context, urls []string) ([]byte, string, bool) {
	if len(urls) == 0 {
		return nil, "", false
	}

	type outcome struct {
		data  []byte
		ctype string
		ok    bool
	}
	results := make([]outcome, len(urls))
	done := make(chan int, len(urls))

	for i, u := range urls {
		go func(i int, u string) {
			data, ctype, err := f.fetchOne(ctx, u)
			if err != nil || len(data) == 0 {
				done <- i
				return
			}
			ext := extForType(ctype, data)
			results[i] = outcome{data: data, ctype: ctype, ok: ext != "" && bigEnough(data, ext)}
			done <- i
		}(i, u)
	}

	// 必须等全部候选都结束才能挑：提前返回会让还在跑的 goroutine
	// 继续占用连接，而且它们写 results[i] 时没人读，等于白跑。
	for range urls {
		<-done
	}
	for i := range results {
		if results[i].ok {
			return results[i].data, results[i].ctype, true
		}
	}
	return nil, "", false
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
//
// 返回的错误已经分好类（见 classifyError）：连不上是网络级，
// 拿到响应但不可用是站点级。worker 靠这个区分决定重试还是熔断。
func (f *faviconFetcher) fetchOne(ctx context.Context, rawURL string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", &fetchError{err: err}
	}
	req.Header.Set("User-Agent", "1bookmark-favicon/1.0")
	req.Header.Set("Accept", "image/*,text/html;q=0.8")

	resp, err := f.client.Do(req)
	if err != nil {
		// 走不到响应：DNS、连接、TLS、超时都在这里，全算网络级。
		return nil, "", classifyError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// 拿到了响应 —— 网络是通的，只是这个地址没有图标。站点级。
		return nil, "", &fetchError{err: fmt.Errorf("HTTP %d", resp.StatusCode)}
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, faviconMaxBytes+1))
	if err != nil {
		return nil, "", classifyError(err)
	}
	if len(data) > faviconMaxBytes {
		return nil, "", &fetchError{err: fmt.Errorf("图标超过 %d 字节", faviconMaxBytes)}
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
