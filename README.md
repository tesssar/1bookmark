# 1bookmark

<p align="center">
  <img src="assets/logo-with-text.jpg" alt="1bookmark" width="480">
</p>

[简体中文](README.md) | [English](README.en.md)

[![License](https://img.shields.io/github/license/tesssar/1bookmark)](LICENSE)
[![Docker Hub](https://img.shields.io/docker/v/tesssar/1bookmark?label=docker%20hub)](https://hub.docker.com/r/tesssar/1bookmark)
[![Build](https://img.shields.io/github/actions/workflow/status/tesssar/1bookmark/build-and-push.yml?branch=main&label=build)](.github/workflows/build-and-push.yml)

Just one bookmark. No more merging and no more messing up.

自托管的轻量书签服务：不同平台、不同设备、不同浏览器打开同一个网址，看到的就是同一份书签。

- **图标墙界面**：打开就是图标网格平铺，书签用首字母色块（不请求任何外部站点图标），文件夹也是图标，点进去是下一层，顶部有返回和路径
- **多级文件夹**：无限级嵌套，导入时保留原有层级和原始顺序
- **搜索**：标题 + 网址，不区分大小写，结果带所在路径
- **设置页**：导入、导出、背景外观、导入选项、账户密码、浏览器同步都收在一处
- **书签管理**：勾选后重命名、改网址、排序（拖拽或上移下移）、新建、移动、删除
- **浏览器同步**：配一个 Chrome 内核或 Firefox 扩展，把浏览器书签单向推到服务（定时或手动），浏览器是唯一真相源
- **密码保护**：整套服务都在登录后面，bcrypt 哈希、HttpOnly 会话、失败锁定；同步接口另用独立 Bearer 令牌
- **界面外观**：液态玻璃风格材质，文字明暗按背景自动判断，深浅背景都看得清
- **单文件二进制**：Go + SQLite，无外部依赖，镜像只含程序，数据全在挂载卷里
- **备份**：拷走数据目录即可；覆盖导入前还会自动生成一份 Netscape HTML 备份

## 目录

- [界面预览](#界面预览)
- [快速开始](#快速开始)
- [页面](#页面)
- [账户与登录](#账户与登录)
- [导入与覆盖](#导入与覆盖)
- [浏览器同步（浏览器扩展）](#浏览器同步浏览器扩展)
- [外观](#外观)
- [数据目录](#数据目录)
- [环境变量](#环境变量)
- [开发与构建](#开发与构建)
- [许可证](#许可证)

## 界面预览

**主界面 · 图标墙**

![主界面](assets/screenshot-home.png)

**文件夹内页**

![文件夹内页](assets/screenshot-folder.png)

**管理/编辑界面**

![管理界面](assets/screenshot-edit.png)

**设置页**

![设置页](assets/screenshot-settings.png)

**手机端适配**

![手机端](assets/screenshot-mobile.jpg)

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

> 服务默认走 HTTP，默认账户与同步令牌均为明文传输。部署到公网时建议放在 HTTPS 反向代理后面，或仅在可信内网使用。

## 页面

| 路径 | 作用 |
|---|---|
| `/` | 根层图标墙 |
| `/f/<uid>` | 某一层图标墙 |
| `/search`、`/search/live` | 搜索标题与网址（整页 / 实时结果） |
| `/settings` | 设置：导入和导出、外观、导入选项、账户、浏览器同步、恢复出厂设置 |
| `/manage`、`/manage/f/<uid>` | 书签管理界面 |
| `/login`、`/logout` | 登录与登出 |

页面以服务端渲染为主，只有 4 个原生 JavaScript 文件做渐进增强（`manage.js` 管理界面、`add.js` 快速添加弹窗、`search.js` 实时搜索、`file.js` 文件选择标签）——无框架、无构建步骤。

## 账户与登录

- 首次启动时自动创建默认账户 `admin` / `password`，启动日志里会提醒改密码
- 密码用 bcrypt（cost 12）哈希后存库，明文不落盘、不进日志
- 会话是 256 位随机 token，存 HttpOnly + SameSite=Lax cookie，有效期 30 天；
  通过 HTTPS 访问时自动加 `Secure`
- 同一 IP 连续登录失败 5 次锁定 15 分钟，登录成功后计数清零
- 修改密码会清掉该账户的全部会话，其它设备需要重新登录
- 设置页在仍然使用初始密码时会显示警告
- 全站响应带 `Referrer-Policy: no-referrer`，避免地址与令牌经 Referer 外泄

公开路径仅有 `/login`、`/static/`、`/background/` 与 `/api/sync`（后者走独立的 Bearer 同步令牌认证，不使用网页会话）；
其余路径都会先跳到 `/login?next=…`，登录后自动跳回原地址。

## 导入与覆盖

- 库里没有数据时，上传即导入
- 库里已有数据时，会先停在确认页，显示双方的书签数与文件夹数，并生成一份
  `1bookmarks-YYYYMMDD-HHMM.html` 备份（存到数据目录 `backups/`，并归入设置页「历史备份 → 服务器备份」，来源标为「手动导入」）
- 备份文件确认存在后才会执行覆盖；备份失败则整个导入中止，原有数据不动
- 覆盖是软删除：旧记录保留为墓碑，便于后续同步与排查
- **忽略顶层文件夹**：设置页可配置一份名单（默认「收藏夹栏,其他收藏夹,其它收藏夹,个人收藏,书签栏,书签菜单,其他书签,移动设备上的书签,书签工具栏」），
  导入和同步时顶层命中名单的文件夹会被拆掉，里面的内容直接放到根层。
  Edge 导出的文件最外层就套了一层「收藏夹栏」，末尾还常带一层「其他收藏夹」；Firefox 的顶层固定外壳是
  「书签菜单 / 书签工具栏 / 其他书签 / 移动设备上的书签」。
  分隔符支持英文逗号、中文逗号、顿号、分号与换行，最多 20 项、单项不超过 60 字符
- 导出（「设置 → 导入和导出 → 导出书签」）直接把当前全部书签下载成 Netscape HTML，不落盘；
  导出时会按忽略名单的第一项复原一层外壳文件夹，保证导出再导入时层级一致

## 浏览器同步（浏览器扩展）

可选的浏览器扩展有两套，思路与功能完全一致，可在扩展弹窗里选择**同步方向**：

- **浏览器→服务器同步**：把浏览器书签推到这里，按节点 id 对齐，服务端是接收方；服务端 `uid` 保持稳定。
- **服务器→浏览器同步**：拉取服务端整树（含 `source_ref`），先上传一份浏览器当前书签的 HTML 备份，再按节点 id 差量对齐：
  已有节点更新、缺失节点新建、服务端没有的节点删除，以服务端为准。同步严格限定在主工具栏（Edge/Chrome「收藏夹栏」、Firefox「书签工具栏」），
  其它固定外壳（「其他收藏夹 / 其他书签」「书签菜单」「移动书签」等）不采集、不写回、不删除。

- Chrome 内核扩展：`extension-chrome-v0.1.5/` 目录（Manifest V3）
- Firefox 扩展：`extension-firefox-v0.1.5/` 目录（Manifest V3，Firefox 128+）

1. 在「设置 → 浏览器同步」里给每个终端起个名字（最多 32 个字符，不重名），再点「生成同步令牌」（明文只显示一次，立刻复制到对应终端的扩展里）。
   系统支持**同时管理多把命名令牌**，各终端独立使用；在「已有令牌」列表里可以单独删除某一把，只影响对应终端，其余终端继续同步。升级前的旧令牌会自动命名为「默认令牌」，无需重新配置。
2. 按浏览器安装：
   - **Chrome / Edge 等**：打开 `chrome://extensions`，开启开发者模式，点「加载已解压的扩展程序」，选 `extension-chrome-v0.1.5/` 目录。
   - **Firefox（日常使用，推荐）**：从 GitHub Release 下载经 Mozilla 签名的 `extension-firefox-v0.1.5-signed.xpi`，打开 `about:addons` → 右上角齿轮 →「从文件安装附加组件」选中它。**正式版 / Beta 版 Firefox 均可直接安装**，无需关闭签名校验。
   - **Firefox（自行改包调试）**：若改动了扩展代码或配置（如换服务地址）后自行打包，签名会失效，正式版会拒装；此时须在 **Firefox ESR / Developer Edition / Nightly** 把 `about:config` 的 `xpinstall.signatures.required` 设为 `false`（ESR 可在配置目录写 `user.js` 固化，且 `user.js` 优先级高于 `about:config`，日后恢复校验须改/删该文件），再把自打 ZIP 改名为 `.xpi` 从文件安装。日常使用请装上面的签名包，不要关校验。
   - **Firefox（仅本地调试）**：`about:debugging#/runtime/this-firefox` →「临时加载附加组件」，选 `extension-firefox-v0.1.5/manifest.json`。**临时加载在 Firefox 重启后必然失效**，和签名校验开关无关，不要用它做日常安装。
   扩展图标用的就是本项目的 logo。每次发版在 GitHub Release 附上 `extension-chrome-v0.1.5.zip`、`extension-firefox-v0.1.5.zip`，配置 AMO 凭据时额外附上经 Mozilla 签名的 `extension-firefox-v0.1.5-signed.xpi`（不再附未签名 `.xpi`）。Firefox 扩展 ID 固定在 manifest 的 `browser_specific_settings.gecko.id`（`1bookmark-sync@tesssar.local`），安装新版同 ID 的 `.xpi` 即覆盖升级；若之前是临时加载的，请先移除再装 `.xpi`。

   > **自动签名凭据**：在仓库 `Settings → Secrets and variables → Actions` 配置 `AMO_JWT_ISSUER` 与 `AMO_JWT_SECRET`（从 addons.mozilla.org 开发者中心的 Manage API Keys 生成，需先开启 2FA 并接受分发协议）。打 `v*` 标签时 CI 会自动以 unlisted 方式提交签名并附到 Release；未配置则跳过签名、只发 zip 包，不影响发版。签名包与 AMO 账号绑定，同一扩展 ID 与版本号只能提交一次，重签必须递增版本号；签名包可在任意 Firefox 上安装，不限于本账号。
3. 点扩展图标，第一项「为此浏览器起个名字」（可选）：用于区分历史备份来源，限 16 个字母、数字、下划线或短横线；
   留空自动生成 `Edge-Mac` / `Firefox-Mac` 这类短标签并固化，浏览器升级也不会改名字。
   然后填服务地址（如 `http://192.168.1.1:18081`，不带末尾 `/`）和令牌，再选：
   - **同步方向**：「浏览器→服务器同步」或「服务器→浏览器同步」。
   - **同步时间**：初始默认「手动」，也可选 15 分钟到 24 小时的定时档位；保存后固化（包括手动），重新打开弹窗或重启浏览器都不会回弹到默认档位。
4. 点「保存设置」后即可点「立即同步」；选了定时档位则按间隔自动同步，同步状态里会标注「定时」或「手动」。

两个方向各自在改动前留一份 HTML 备份：浏览器→服务器同步是服务端改动前快照，服务器→浏览器同步是浏览器改动前快照（上传成功才开始写回）。
文件名精确到分钟，并用 `(from-…)` 写明同步方向与目标：
- 服务器备份：`1bookmark-server-2026-1228-1400(from-Firefox-Mac).html`，表示 2026-1228-1400 从 Firefox-Mac 上传书签到服务器前，服务器端的快照；手动导入覆盖前的 `1bookmarks-YYYYMMDD-HHMM.html` 也归入这一栏，来源显示「手动导入」；
- 浏览器备份：`1bookmark-Edge-Mac-2026-1228-1400(from-server).html`，表示 2026-1228-1400 从服务器下载并覆盖 Edge-Mac 前，浏览器Edge-Mac端的快照。

同一分钟重复生成会在 `.html` 前追加 `-2`、`-3`。旧版 `1bookmark-sync-*` 秒级备份不再展示也不提供下载，磁盘上的旧文件不会自动删除。
两栏各滚动保留最近 5 份，在设置页「历史备份」里下载（显示文件名、设备、时间、大小、书签条数与文件夹数）。
令牌和网页登录密码相互独立，删除某把令牌只影响对应终端的同步，不影响登录。

> **注意**：多把令牌只隔离凭据，不解决多端同时双向同步互相覆盖的问题；
> 同一时间仍应确认哪一侧是权威源，必要时先从「历史备份」下载还原。

安全细节：令牌由服务端一次性渲染，不经过 URL query；扩展权限采用 `optional_host_permissions`，
保存配置时只申请当前服务地址一个 origin，公网 HTTP 地址会提示明文传输风险；
同步遇到 401（令牌被撤销或服务端恢复出厂设置）时，扩展会自动清掉本地令牌与草稿并提示重新生成。

> 改过扩展代码后：Chrome 内核在 `chrome://extensions` 点一次「重新加载」；Firefox 临时加载的在 `about:debugging` 点「重新加载」，从 `.xpi` 安装的需重新打包并用「从文件安装附加组件」覆盖安装（ID 不变即升级）。

## 外观

设置页「外观」可以在 5 套内置渐变背景（暮色、极光、海面、林间、雾灰）里切换，
也可以上传自定义背景图（PNG / JPG / WebP / GIF，按文件头校验，上限 12 MB）。
背景图存在数据目录 `background/`，换图或恢复默认时旧图自动删除。

- **文字明暗自动判断**：服务端会解码背景图算平均亮度与对比度，亮背景用深色字加白色光晕，
  暗背景用浅色字加深色光晕，明暗混杂的照片用浅色字加厚光晕并压暗背景。
  设置页可以手动指定「深色文字 / 浅色文字」覆盖自动判断。
- **背景图只下载一次**：图片地址带文件名，响应头是 `immutable` 强缓存，
  页面 `<head>` 里同时做了 `preload`，进任何页面或文件夹都不会重新刷新。

## 数据目录

容器内固定为 `/data`，全部状态都在里面：

```text
/data
├── 1bookmark.db      SQLite 数据库（含 WAL/SHM）
├── backups/          覆盖导入与同步前生成的 HTML 备份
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

## 开发与构建

- `Makefile` 提供 `check`、`tidy`、`sync`、`image` 命令，在 NAS 容器的 Go 工具链里编译与验证（可用 `NAS` / `NAS_DIR` 覆盖目标）；`sync` 使用 `rsync`。
- `scripts/sync.sh` 是 Windows 主机的免 rsync 替代方案：通过 `tar` over SSH 打包同步（`sh scripts/sync.sh`，可选 `NAS` / `NAS_DIR`）。
- `.github/workflows/build-and-push.yml` 用纯 Go 交叉编译产出 `linux/amd64` + `linux/arm64` 镜像（无需 QEMU）。推 `main` 只发布 commit SHA 标签；打 `v*` 标签会更新 `latest`、SHA 标签与同名版本标签，并把版本号注入二进制。版本历史见 [CHANGELOG.md](CHANGELOG.md)。
- 版本号与 git 标签、镜像标签一一对应；本仓库跨设备接力开发，一切以 git 上的最新 `main` 为准。

## 许可证

[MIT](LICENSE)
