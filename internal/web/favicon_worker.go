package web

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/tesssar/1bookmark/internal/store"
)

// favicon 后台 worker：把 pending 的域名抓成 ok 或 failed。
//
// 用户要求的刷新规则：
//
//	首次导入或添加书签 → 页面先显示首字符图标
//	                    → 后台开始拉取高清图标
//	                    → 成功就固化进数据（ok），之后永不刷新
//	                    → 失败就判死（failed），保留首字符图标，之后永不刷新
//	只有管理页手动点「刷新所有图标」才重新来过
//
// 所以这个 worker 是唯一会发起 favicon 网络请求的地方。页面渲染完全不等它，
// 也不靠前端反复重试图片地址 —— 页面只负责显示当前状态（图标或首字符），
// 图标抓到了之后刷新页面就能看到。
//
// worker 由一个 goroutine 驱动：领一批 pending 域名去抓，抓完再领下一批，
// **库里没有 pending 了就退出，不做定时轮询**。
// 这一点是用户明确要求的：「每次用户开启本服务只读存好的，不再刷新获取」——
// 如果进程一启动就自动续抓上次没抓完的域名，等于每次重启都偷偷刷一轮图标。
// 唤醒点只有三个：导入书签、新增书签、管理页手动「刷新所有图标」。

// faviconWorker 是后台图标刷新器。
type faviconWorker struct {
	store *store.Store
	fetch *faviconFetcher

	mu      sync.Mutex
	running bool // 当前是否有一轮抓取在跑
	dirty   bool // 跑的过程中又来了新任务，等这轮结束再接着跑

	// 熔断计数：本轮累计的网络级失败数与成功数。
	//
	// 判据是「一个图标都没抓到，且已经连续失败够多次」—— 只有这时才认定
	// 这台机器根本没有外网。不看「连续失败」：8 路并发下成功与失败是交错到达的，
	// 用「连续」会被任何一次成功清零，熔断永远不会触发。
	//
	// 只要抓到过哪怕一个图标，就说明网络是通的，个别站点连不上属于正常情况，
	// 不该把整轮停掉 —— 境外站失败一次就判死，不重试，开销已经压住了。
	//
	// 熔断后剩余域名保持 pending：既不判死也不重抓，
	// 等网络恢复后手动点一次「刷新所有图标」就能补上。
	netFails  int
	successes int
}

// newFaviconWorker 构造 worker。
func newFaviconWorker(st *store.Store, f *faviconFetcher) *faviconWorker {
	return &faviconWorker{
		store: st,
		fetch: f,
	}
}

// wake 叫醒 worker 立刻跑一轮。没有在跑就起一个 goroutine。
//
// 触发点：导入书签后、新增书签后、管理页手动刷新图标后。
func (w *faviconWorker) wake() {
	w.mu.Lock()
	if w.running {
		// 已经在跑了：记一笔，等它这一轮结束时再接着跑一轮。
		// 不能在这里直接返回不管 —— 新任务可能是刚好排在
		// 「这一轮判定没事干」和「真正退出」之间进来的。
		w.dirty = true
		w.mu.Unlock()
		return
	}
	w.running = true
	w.netFails = 0
	w.successes = 0
	w.mu.Unlock()

	go w.loop()
}

// resetBreaker 清零熔断计数。
//
// 两个入口会调它：wake 每次开跑前、以及「刷新所有图标」。
// 用户明确要求重来一次，说明网络环境可能已经变了（配了代理、换了网络），
// 上次「本机没外网」的判定不该继续沿用。
func (w *faviconWorker) resetBreaker() {
	w.mu.Lock()
	w.netFails = 0
	w.successes = 0
	w.mu.Unlock()
}

// loop 是 worker 主循环：领一批 pending 域名去抓，抓完再领下一批，
// 直到库里的 pending 抓干净为止。
//
// 编排方式是「一个域名一个 goroutine，内部连试 2 次」：
//
//	一个域名 → 试一次 → 不成，等 3 秒 → 再试一次
//	          → 成功就固化（ok），两次都失败就判死（failed）
//
// 为什么不是「一轮领一批、每轮每个域名只试一次」：那样同一个域名的两次尝试
// 会被摊到两个大轮次里去，两次尝试之间隔的是整个批次的时间（几十秒），
// 而不是用户要的 3 秒。
//
// 没有活干的时候直接收工退出，不守着轮询 —— 进程启动因此不会触发任何抓取，
// 页面只读已经存好的图标。
func (w *faviconWorker) loop() {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		hosts, err := w.store.ClaimPendingFavicons(ctx, faviconBatchSize)
		cancel()
		if err != nil {
			log.Printf("领取待抓 favicon 失败: %v", err)
			w.stop()
			return
		}
		if len(hosts) == 0 {
			// 没有待抓的了。收工前确认一下期间有没有新任务进来：
			// 有就接着跑一轮，别漏掉刚新增的书签。
			w.mu.Lock()
			if w.dirty {
				w.dirty = false
				w.mu.Unlock()
				continue
			}
			w.running = false
			w.mu.Unlock()
			return
		}

		w.fetchBatch(hosts)

		// 熔断了就别再领下一批：剩下的域名保持 pending，等手动刷新。
		w.mu.Lock()
		netFails, successes := w.netFails, w.successes
		w.mu.Unlock()
		if successes == 0 && netFails >= faviconBreakerLimit {
			log.Printf("favicon 抓取已熔断：一个图标都没抓到且已失败 %d 次，本机可能没有外网或需要代理；剩余域名保持待抓，可稍后在管理页手动刷新", netFails)
			w.stop()
			return
		}
	}
}

// stop 释放「运行中」这个状态。
func (w *faviconWorker) stop() {
	w.mu.Lock()
	w.running = false
	w.dirty = false
	w.mu.Unlock()
}

// tripped 报告熔断是否已经触发。
//
// 条件是「一个图标都没抓到」且「网络级失败已攒够阈值」。
// 抓到过图标就说明网络是通的，个别站点连不上属于正常情况，不该停掉整轮。
func (w *faviconWorker) tripped() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.successes == 0 && w.netFails >= faviconBreakerLimit
}

// noteFailure 记一次网络级失败。
//
// 只有网络级失败才计数：站点级失败（404、格式不对）说明网络是通的，
// 把它算进熔断会让「书签里碰巧有几个死链」误把整轮抓取停掉。
func (w *faviconWorker) noteFailure(network bool) {
	if !network {
		return
	}
	w.mu.Lock()
	w.netFails++
	w.mu.Unlock()
}

// noteSuccess 记一次成功。
//
// 成功只用来证明「网络是通的」，不清零失败计数 ——
// 并发下成功与失败交错到达，清零会让熔断永远触发不了。
func (w *faviconWorker) noteSuccess() {
	w.mu.Lock()
	w.successes++
	w.mu.Unlock()
}

// fetchBatch 抓一批域名。
//
// 有界派发：同时最多 faviconFetchers 个域名在飞，每派下一个之前先查熔断。
//
// 为什么不能一次性把整批 goroutine 全起出来：它们会全部堵在 fetchOnce 的闸门上，
// 熔断触发时这一批早已全部派发出去 —— 实测 8 个纯境外域名一批，
// 熔断在第 5 次失败后触发，但剩下 3 个照样被抓了一遍，熔断等于白设。
// 有界派发才能让熔断真正掐掉后续开销。
func (w *faviconWorker) fetchBatch(hosts []string) {
	var wg sync.WaitGroup
	inflight := make(chan struct{}, faviconFetchers)

	for i, h := range hosts {
		// 熔断后不再派发：本批剩下的域名保持 pending，
		// 既没被结算也没被抓，下次手动刷新时还在。
		if w.tripped() {
			log.Printf("熔断触发，跳过本批剩余 %d 个域名（保持待抓）", len(hosts)-i)
			break
		}
		inflight <- struct{}{} // 等一个在飞名额
		if w.tripped() {
			<-inflight
			log.Printf("熔断触发，跳过本批剩余 %d 个域名（保持待抓）", len(hosts)-i)
			break
		}
		wg.Add(1)
		go func(host string) {
			defer wg.Done()
			defer func() { <-inflight }()
			w.fetchHost(host)
		}(h)
	}
	wg.Wait()
}

// fetchHost 抓一个域名的图标：站点级失败最多试 faviconMaxAttempts 次，
// 每次之间隔 3 秒；网络级失败只试一次，不重试。
//
// 无论成败，最后都要结算并落库。失败也必须落库 ——
// 否则状态卡在 pending，下一轮又被挑中，永远停不下来；
// 而且这正是「失败就不再刷新」这个语义能成立的前提。
func (w *faviconWorker) fetchHost(host string) {
	for attempt := 1; attempt <= faviconMaxAttempts; attempt++ {
		// 一次尝试的独立预算：排队等闸门的时间算在内，网络请求最多 6 秒。
		ctx, cancel := context.WithTimeout(context.Background(), faviconAttemptBudget)
		name, size, err := w.fetch.fetchOnce(ctx, host)
		cancel()

		if err == nil {
			// 成功：只记实际试了几次（第一次就中就是 1）。
			w.noteSuccess()
			w.settle(host, attempt, true, name, size)
			log.Printf("favicon[%s] 抓取成功", host)
			return
		}

		network := isNetworkFailure(err)
		log.Printf("抓取 favicon[%s] 第 %d/%d 次失败（网络级=%v）: %v",
			host, attempt, faviconMaxAttempts, network, err)

		// 网络级失败不重试：这台机器连不上外网，隔 3 秒再试结果不会变，
		// 白白把连接和 CPU 烧一遍。直接判死并计入熔断。
		if network {
			w.noteFailure(true)
			w.settle(host, attempt, false, "", 0)
			return
		}

		if attempt == faviconMaxAttempts {
			break
		}
		// 两次尝试之间隔 3 秒，让站点有机会恢复。
		time.Sleep(faviconRetryDelay)
	}

	// 试完了还是不行：判死，永久保留首字符图标，不再重试。
	w.settle(host, faviconMaxAttempts, false, "", 0)
}

// settle 把抓取结果写回库里。
//
// 用脱离抓取 context 的新 context：抓取失败时原 ctx 基本已经超时，
// 拿它去写库会被立刻取消，失败记录就永远存不下来。
func (w *faviconWorker) settle(host string, attempts int, ok bool, file string, size int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.store.SettleFavicon(ctx, host, attempts, ok, file, size); err != nil {
		log.Printf("结算 favicon[%s] 失败: %v", host, err)
	}
}

// queueFavicons 把域名登记为 pending 并叫醒 worker。
//
// 新增书签、导入书签时调用。已存在的 ok / failed 记录不会被覆盖 ——
// 那意味着图标已经固化，或者已经判死，都不该被重新排队。
func (s *Server) queueFavicons(hosts []string) {
	if len(hosts) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.store.QueueFavicons(ctx, hosts); err != nil {
		log.Printf("排队 favicon 失败: %v", err)
		return
	}
	s.faviconWorker.wake()
}
