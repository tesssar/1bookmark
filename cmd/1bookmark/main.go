// 1bookmark — 自托管书签服务。
//
// 入口只负责装配：读配置、打开数据库、注册路由、启动 HTTP 服务。
// 业务逻辑分别在 internal/store（数据层）、internal/bookmarks（Netscape HTML 导入导出）、
// internal/web（服务端模板渲染与路由）。
package main

import (
	"log"
	"os"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("1bookmark ")

	if err := run(); err != nil {
		log.Printf("启动失败: %v", err)
		os.Exit(1)
	}
}

// run 将在后续步骤接入配置、数据库与路由。
func run() error {
	log.Print("骨架已就绪，尚未接入业务逻辑")
	return nil
}
