// Package version 只放一个版本号字符串，供启动日志与页脚显示。
//
// 值在编译期由链接器注入：
//
//	go build -ldflags "-X github.com/tesssar/1bookmark/internal/version.Version=v0.0.1" ./cmd/1bookmark
//
// 没注入时保持 "dev"，本地自编的二进制会显示这个值，
// 一眼就能分清「正式镜像」和「自己编的」。
package version

// Version 是当前版本号，例如 "v0.0.1"。
var Version = "dev"
