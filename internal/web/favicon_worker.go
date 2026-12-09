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
//	                    → 后台开始刷新，最多 3 次，每次隔 3 秒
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
	w.mu.Unlock()

	go w.loop()
}

// loop 是 worker 主循环：领一批 pending 域名去抓，抓完再领下一批，
// 直到库里的 pending 抓干净为止。
//
// 编排方式是「一个域名一个 goroutine，内部连试 3 次」：
//
//	一个域名 → 试一次 → 不成，等 3 秒 → 再试一次 → 再等 3 秒 → 最后一次
//	          → 成功就固化（ok），三次都失败就判死（failed）
//
// 为什么不是「一轮领一批、每轮每个域名只试一次」：那样同一个域名的三次尝试
// 会被摊到三个大轮次里去，两次尝试之间隔的是整个批次的时间（几十秒），
// 而不是用户要的 3 秒。
//
// 尝试次数记在库里，所以进程重启不会把计数清零：失败是永久的，
// 不是「这次没赶上」。
//
// 没有活干的时候直接收工退出，不守着轮询 —— 进程启动因此不会触发任何抓取，
// 页面只读已经存好的图标。
func (w *faviconWorker) loop() {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		hosts, err := w.store.ClaimPendingFavicons(ctx, faviconBatchSize, faviconMaxAttempts)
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
	}
}

// stop 释放「运行中」这个状态。
func (w *faviconWorker) stop() {
	w.mu.Lock()
	w.running = false
	w.dirty = false
	w.mu.Unlock()
}

// fetchBatch 抓一批域名。
//
// 并发由 faviconFetchers 闸门控制（8 个）。每个域名用独立的 goroutine，
// 互不影响：一个域名卡住不会把整批拖死。
func (w *faviconWorker) fetchBatch(hosts []string) {
	sem := make(chan struct{}, faviconFetchers)
	var wg sync.WaitGroup

	for _, h := range hosts {
		wg.Add(1)
		sem <- struct{}{}
		go func(host string) {
			defer wg.Done()
			// 释放写在函数体里，不塞进 select 分支 —— 理由同 favicon.go 里那次修复。
			defer func() { <-sem }()
			w.fetchHost(host)
		}(h)
	}
	wg.Wait()
}

// fetchHost 抓一个域名的图标：最多试 faviconMaxAttempts 次，每次之间隔 3 秒。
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
			w.settle(host, attempt, true, name, size)
			log.Printf("favicon[%s] 抓取成功", host)
			return
		}
		log.Printf("抓取 favicon[%s] 第 %d/%d 次失败: %v", host, attempt, faviconMaxAttempts, err)

		if attempt == faviconMaxAttempts {
			break
		}
		// 两次尝试之间隔 3 秒，让站点或网络有机会恢复。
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
	if err := w.store.FinishFaviconAttempt(ctx, host, attempts, ok, file, size); err != nil {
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
