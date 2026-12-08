# 1bookmark

Just one bookmark. No more merging and no more messing up.

自托管的轻量书签服务：不同平台、不同设备、不同浏览器打开同一个网址，看到的就是同一份书签。

- **图标墙界面**：打开就是图标网格平铺，文件夹也是图标，点进去是下一层，顶部有返回上一层和路径
- **多级文件夹**：无限级嵌套，导入时保留原有层级和原始顺序
- **搜索**：标题 + 网址，不区分大小写
- **单文件二进制**：Go + SQLite，无外部依赖，镜像只含程序，数据全在挂载卷里
- **备份**：拷走数据目录即可；覆盖导入前还会自动生成一份 Netscape HTML 备份

## 当前状态

阶段一已完成：数据层、HTML 导入导出、图标墙、搜索。

**尚未实现密码保护。** 在阶段二完成前，请勿把本服务直接暴露到公网。

## 快速开始

```bash
docker run -d --name 1bookmark \
  -p 8080:8080 \
  -v /path/to/data:/data \
  tesssar/1bookmark:latest
```

打开 `http://<主机>:8080`，进入「导入书签」上传浏览器导出的 `bookmarks.html`。

用 compose 部署见 [`deploy/compose.yaml`](deploy/compose.yaml)。

## 导入与覆盖

- 库里没有数据时，上传即导入
- 库里已有数据时，会先停在确认页，显示双方的书签数与文件夹数，并生成一份
  `bookmarks-server-YYYYMMDD-HHMMSS.html` 备份（存到数据目录 `backups/`，页面可下载）
- 备份文件确认存在后才会执行覆盖；备份失败则整个导入中止，原有数据不动
- 覆盖是软删除：旧记录保留为墓碑，便于后续同步与排查

## 数据目录

容器内固定为 `/data`，全部状态都在里面：

```
/data
├── 1bookmark.db      SQLite 数据库（含 WAL/SHM）
├── backups/          覆盖导入前生成的 HTML 备份
└── tmp/              待确认的上传文件（确认后自动清理，超过 2 小时自动清除）
```

备份只需要拷走这个目录。

## 环境变量

| 变量 | 默认值 | 说明 |
|---|---|---|
| `1BOOKMARK_ADDR` | `:8080` | 监听地址 |
| `1BOOKMARK_DATA` | `/data` | 数据目录 |

## 本地开发

本机不需要装 Go，编译验证在容器里做：

```bash
make sync     # 代码同步到构建机
make check    # 容器里跑 go vet + go build + go test
make tidy     # 容器里跑 go mod tidy，并把 go.mod/go.sum 拉回本机
```

## 路线图

| 阶段 | 内容 | 状态 |
|---|---|---|
| 一 | 数据层 + HTML 导入 + 图标墙 + 搜索 | 已完成 |
| 二 | 密码保护（bcrypt / 失败锁定 / HttpOnly+Secure 会话）+ 后台增删改 | 未开始 |
| 三 | favicon 代理与缓存（3 秒超时 / 50 MB LRU / 8 并发 / 按需触发） | 未开始 |
| 四 | Chrome 扩展双向同步 | 未开始 |

## 许可证

[MIT](LICENSE)
