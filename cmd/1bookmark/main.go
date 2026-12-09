// 1bookmark — 自托管书签服务。
//
// 入口只负责装配：读配置、打开数据库、注册路由、启动 HTTP 服务。
// 业务逻辑分别在 internal/store（数据层）、internal/bookmarks（Netscape HTML 导入导出）、
// internal/web（服务端模板渲染与路由）。
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
	_ "time/tzdata" // 镜像里没有 tzdata，内嵌一份，保证时区能解析

	"github.com/tesssar/1bookmark/internal/store"
	"github.com/tesssar/1bookmark/internal/version"
	"github.com/tesssar/1bookmark/internal/web"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("1bookmark ")
	log.Printf("版本 %s", version.Version)

	if err := run(); err != nil {
		log.Printf("退出: %v", err)
		os.Exit(1)
	}
}

func run() error {
	addr := env("1BOOKMARK_ADDR", ":18081")
	dataDir := env("1BOOKMARK_DATA", "/data")

	// 备份文件名与页面上的时间都用本地时区。容器里 TZ 常常是空的，默认按上海时间。
	if loc, err := time.LoadLocation(env("TZ", "Asia/Shanghai")); err == nil {
		time.Local = loc
	} else {
		log.Printf("时区 %q 解析失败，沿用系统默认: %v", env("TZ", "Asia/Shanghai"), err)
	}

	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return fmt.Errorf("创建数据目录 %s: %w", dataDir, err)
	}

	st, err := store.Open(filepath.Join(dataDir, "1bookmark.db"))
	if err != nil {
		return err
	}
	defer st.Close()

	// 首次启动：建默认账户 admin / password，并在日志里提醒尽快改密码。
	created, err := web.EnsureAccount(context.Background(), st)
	if err != nil {
		return err
	}
	if created {
		log.Print("已创建默认账户 admin / password —— 请登录后立刻在设置页修改密码")
	}

	handler, err := web.New(st, dataDir)
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("监听 %s，数据目录 %s", addr, dataDir)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	select {
	case err := <-errCh:
		return fmt.Errorf("HTTP 服务: %w", err)
	case <-sigCh:
		log.Print("收到退出信号，正在关闭")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		return fmt.Errorf("关闭 HTTP 服务: %w", err)
	}
	return nil
}

// env 读取环境变量，为空时返回默认值。
func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
