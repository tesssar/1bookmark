package web

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"testing"
)

// 失败分类与熔断的测试。不需要网络，全部用构造的输入。

func TestClassifyError(t *testing.T) {
	cases := []struct {
		name        string
		err         error
		wantNetwork bool
	}{
		{"DNS 解析失败", &net.DNSError{Err: "no such host", Name: "example.com"}, true},
		{"连接层报错", &net.OpError{Op: "dial", Err: errors.New("connection refused")}, true},
		{"请求超时", context.DeadlineExceeded, true},
		{"IO 超时", os.ErrDeadlineExceeded, true},
		{"SSRF 防护拒绝", fmt.Errorf("%w：域名 %q 只解析到内网地址", errBlocked, "192.168.5.1"), false},
		{"HTTP 404", errors.New("HTTP 404"), false},
		{"格式不认识", errors.New("无法识别图标格式"), false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := isNetworkFailure(classifyError(c.err))
			if got != c.wantNetwork {
				t.Fatalf("isNetworkFailure(%v) = %v, want %v", c.err, got, c.wantNetwork)
			}
		})
	}

	if classifyError(nil) != nil {
		t.Error("nil 错误应原样返回 nil")
	}
}

// 被 SSRF 防护拒绝的域名绝不能算网络级失败：
// 书签里碰巧有几个内网地址，不能因此把整轮抓取熔断掉。
func TestBlockedIsNotNetworkFailure(t *testing.T) {
	err := classifyError(fmt.Errorf("%w：域名 %q 只解析到内网地址", errBlocked, "192.168.5.1"))
	if isNetworkFailure(err) {
		t.Fatal("SSRF 拒绝不应算网络级失败")
	}
	// 原始错误必须还能被 errors.Is 认出来，排查问题时有用。
	if !errors.Is(err, errBlocked) {
		t.Fatal("包装后的错误应保留 errBlocked 供 errors.Is 判定")
	}
}

// 认不出来的错误一律当站点级：宁可多重试一次，也不要误触发熔断。
func TestUnknownErrorIsSiteLevel(t *testing.T) {
	if isNetworkFailure(errors.New("某种没见过的错误")) {
		t.Fatal("未分类的错误应算站点级失败")
	}
	if isNetworkFailure(nil) {
		t.Fatal("nil 不应算网络级失败")
	}
}

// 包装过的错误要能穿透：worker 拿到的往往是 fmt.Errorf 套过的。
func TestIsNetworkFailureUnwraps(t *testing.T) {
	inner := &fetchError{err: errors.New("连不上"), network: true}
	wrapped := fmt.Errorf("抓取失败: %w", inner)
	if !isNetworkFailure(wrapped) {
		t.Fatal("errors.As 应能穿透 fmt.Errorf 的包装")
	}
}

// 熔断计数：只有网络级失败才累加，且必须「一个图标都没抓到」才熔断。
func TestBreakerCounting(t *testing.T) {
	w := &faviconWorker{}

	// 站点级失败不计数 —— 书签里有几个死链不该把整轮停掉。
	for i := 0; i < 10; i++ {
		w.noteFailure(false)
	}
	if w.tripped() {
		t.Fatal("站点级失败不应触发熔断")
	}

	// 网络级失败累加到阈值才熔断。
	for i := 1; i < faviconBreakerLimit; i++ {
		w.noteFailure(true)
		if w.tripped() {
			t.Fatalf("第 %d 次网络级失败就熔断了，阈值应为 %d", i, faviconBreakerLimit)
		}
	}
	w.noteFailure(true)
	if !w.tripped() {
		t.Fatalf("连续 %d 次网络级失败应触发熔断", faviconBreakerLimit)
	}
}

// 抓到过图标就不能熔断：说明网络是通的，个别站点连不上属于正常情况。
//
// 这是并发下最容易踩的坑 —— 8 路并发时成功与失败交错到达，
// 早先按「连续失败」判定会被任何一次成功清零，熔断永远触发不了。
func TestBreakerNotTrippedWhenAnySuccess(t *testing.T) {
	w := &faviconWorker{}
	w.noteSuccess()
	for i := 0; i < faviconBreakerLimit*3; i++ {
		w.noteFailure(true)
	}
	if w.tripped() {
		t.Fatal("抓到过图标说明网络是通的，不应熔断")
	}
}

// 手动「刷新所有图标」要清掉熔断状态：用户明确要求重来，
// 说明网络环境可能已经变了（配了代理、换了网络）。
func TestBreakerReset(t *testing.T) {
	w := &faviconWorker{}
	for i := 0; i < faviconBreakerLimit; i++ {
		w.noteFailure(true)
	}
	if !w.tripped() {
		t.Fatal("应已熔断")
	}
	w.resetBreaker()
	if w.tripped() {
		t.Fatal("resetBreaker 后不应处于熔断状态")
	}

	// 清零后要重新攒满才会再熔断。
	for i := 0; i < faviconBreakerLimit-1; i++ {
		w.noteFailure(true)
	}
	if w.tripped() {
		t.Fatal("清零后需重新攒满才熔断")
	}
}

// 闸门必须能真正放行：这是 v0.0.2 图标 100% 抓不到的根因。
// 空 channel 上的接收永远不就绪，只有发送才能占住槽位。
func TestGateAdmitsRequests(t *testing.T) {
	sem := make(chan struct{}, faviconFetchers)

	for i := 0; i < faviconFetchers; i++ {
		select {
		case sem <- struct{}{}:
		default:
			t.Fatalf("第 %d 个槽位应可获取", i)
		}
	}

	// 满了之后必须阻塞 —— 证明闸门真的在限流。
	select {
	case sem <- struct{}{}:
		t.Fatal("闸门已满时不应还能获取槽位")
	default:
	}

	// 释放一个之后又能获取。
	<-sem
	select {
	case sem <- struct{}{}:
	default:
		t.Fatal("释放后应能重新获取槽位")
	}
}
