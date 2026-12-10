# 1bookmark

Just one bookmark. No more merging and no more messing up.

自托管的轻量书签服务：不同平台、不同设备、不同浏览器打开同一个网址，看到的就是同一份书签。

- **图标墙界面**：打开就是图标网格平铺，文件夹也是图标，点进去是下一层，顶部有返回和路径
- **多级文件夹**：无限级嵌套，导入时保留原有层级和原始顺序
- **搜索**：标题 + 网址，不区分大小写，结果带所在路径
- **设置页**：导入、导出、背景外观、导入选项、账户密码都收在一处
- **书签管理**：勾选后重命名、改网址、排序（拖拽或上移下移）、新建、移动、删除
- **密码保护**：整套服务都在登录后面，bcrypt 哈希、HttpOnly 会话、失败锁定
- **液态玻璃界面**：iOS 26 风格材质，文字明暗按背景自动判断，深浅背景都看得清
- **单文件二进制**：Go + SQLite，无外部依赖，镜像只含程序，数据全在挂载卷里
- **备份**：拷走数据目录即可；覆盖导入前还会自动生成一份 Netscape HTML 备份

## 当前状态

阶段一、阶段二已完成：数据层、HTML 导入导出、图标墙、搜索、设置页、书签管理、密码保护。

阶段三已完成：favicon 代理与缓存（SSRF 防护 / 6 秒超时 / 50 MB LRU / 8 并发 / 只在首次抓取 / 境外站自动熔断）。
Chrome 扩展双向同步尚未实现。

## 快速开始

```bash
docker run -d --name 1bookmark \
  -p 18081:18081 \
  -v /path/to/data:/data \
  tesssar/1bookmark:latest
```

打开 `http://<主机>:18081`，用默认账户 `admin` / `password` 登录，
**第一件事就是到「设置 → 账户」把密码改掉**，然后再导入浏览器导出的 `bookmarks.html`。

镜像同时提供 `linux/amd64` 与 `linux/arm64`，`docker pull` 会自动按本机架构挑选，
x86 服务器、树莓派、Apple Silicon 都能直接跑。

也可以用 compose 部署，把下面内容存为 `compose.yaml`：

```yaml
services:
  1bookmark:
    image: tesssar/1bookmark:latest
    container_name: 1bookmark
    restart: unless-stopped
    ports:
      - "${PORT:-18081}:18081"
    volumes:
      - "${DATA_DIR:-./data}:/data"
    environment:
      - 1BOOKMARK_ADDR=:18081
      - 1BOOKMARK_DATA=/data
      - TZ=Asia/Shanghai
    logging:
      driver: json-file
      options:
        max-size: "10m"
        max-file: "3"
```

部署前先用 `docker ps` 确认 `${PORT:-18081}` 没被占用，被占用就换个端口；数据全部落在 `${DATA_DIR:-./data}` 里，备份只需要拷走它：

```bash
DATA_DIR=/vol1/1000/configs/1bookmark/data PORT=18081 docker compose up -d
```

## 版本

当前版本 **v0.0.2**。镜像标签与 git 标签一一对应：

| 标签 | 说明 |
|---|---|
| `tesssar/1bookmark:v0.0.2` | 指定版本，行为固定，推荐生产环境用 |
| `tesssar/1bookmark:latest` | 最新**正式版**，只在打版本标签时更新 |
| `tesssar/1bookmark:<commit sha>` | 某一次提交对应的构建（含 main 上的中间提交） |

页脚会显示当前版本号。发布新版本：改完代码后 `git tag v0.0.3 && git push origin v0.0.3`，
CI 会自动构建双架构镜像并推上同名标签，程序本身不用改任何文件
（版本号是编译期从标签注入的）；只需要顺手把本节的版本号文字更新一下，
并在 [`CHANGELOG.md`](CHANGELOG.md) 里记一笔。

## 页面

| 路径 | 作用 |
|---|---|
| `/` | 根层图标墙 |
| `/f/<uid>` | 某一层图标墙 |
| `/search?q=` | 搜索标题与网址 |
| `/settings` | 设置：导入、导出、背景、导入选项、账户 |
| `/manage`、`/manage/f/<uid>` | 书签管理界面 |
| `/login`、`/logout` | 登录与登出 |

除管理界面用了 `static/manage.js`（原生 JavaScript，无框架、无构建）外，其余页面都是纯服务端渲染。

## 账户与登录

- 首次启动时自动创建默认账户 `admin` / `password`，启动日志里会提醒改密码
- 密码用 bcrypt（cost 12）哈希后存库，明文不落盘、不进日志
- 会话是 256 位随机 token，存 HttpOnly + SameSite=Lax cookie，有效期 30 天；
  通过 HTTPS 访问时自动加 `Secure`
- 同一 IP 连续登录失败 5 次锁定 15 分钟，登录成功后计数清零
- 修改密码会清掉该账户的全部会话，其它设备需要重新登录
- 设置页在仍然使用初始密码时会显示警告

静态资源（`/static/`、背景图）不需要登录，否则登录页自己都渲染不出来。
除此之外的所有路径都会先跳到 `/login?next=…`，登录后自动跳回原地址。

## 导入与覆盖

- 库里没有数据时，上传即导入
- 库里已有数据时，会先停在确认页，显示双方的书签数与文件夹数，并生成一份
  `1bookmarks-YYYYMMDD-HHMM.html` 备份（存到数据目录 `backups/`，页面可下载）
- 备份文件确认存在后才会执行覆盖；备份失败则整个导入中止，原有数据不动
- 覆盖是软删除：旧记录保留为墓碑，便于后续同步与排查
- **忽略外壳层**：设置页可以配置一份名单（默认「收藏夹栏」），导入时顶层命中这份名单的
  文件夹会被拆掉，里面的内容直接放到根层。Edge 导出的文件最外层就套了一层「收藏夹栏」

导出（设置 → 导出书签）直接把当前全部书签下载成 Netscape HTML，不落盘。

## 外观

设置页可以在 5 套内置渐变背景里切换，也可以上传自定义背景图（PNG / JPG / WebP / GIF，
按文件头校验，上限 12 MB）。背景图存在数据目录 `background/`，换图或恢复默认时旧图自动删除。

- **文字明暗自动判断**：服务端会解码背景图算平均亮度与对比度，亮背景用深色字加白色光晕，
  暗背景用浅色字加深色光晕，明暗混杂的照片用浅色字加厚光晕并压暗背景。
  设置页可以手动指定「深色文字 / 浅色文字」覆盖自动判断。
- **背景图只下载一次**：图片地址带文件名，响应头是 `immutable` 强缓存，
  页面 `<head>` 里同时做了 `preload`，进任何页面或文件夹都不会重新刷新。

## 数据目录

容器内固定为 `/data`，全部状态都在里面：

```
/data
├── 1bookmark.db      SQLite 数据库（含 WAL/SHM）
├── backups/          覆盖导入前生成的 HTML 备份
├── background/       自定义背景图
└── tmp/              待确认的上传文件（确认后自动清理，超过 2 小时自动清除）
```

备份只需要拷走这个目录。

## 环境变量

| 变量 | 默认值 | 说明 |
|---|---|---|
| `1BOOKMARK_ADDR` | `:18081` | 监听地址 |
| `1BOOKMARK_DATA` | `/data` | 数据目录 |
| `TZ` | `Asia/Shanghai` | 时区，影响备份文件名与页面上的时间 |

## 许可证

[MIT](LICENSE)
