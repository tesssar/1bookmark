# 1bookmark

<p align="center">
  <img src="assets/logo-with-text.jpg" alt="1bookmark" width="480">
</p>

[English](README.en.md) | [简体中文](README.md)

[![License](https://img.shields.io/github/license/tesssar/1bookmark)](LICENSE)
[![Docker Hub](https://img.shields.io/docker/v/tesssar/1bookmark?label=docker%20hub)](https://hub.docker.com/r/tesssar/1bookmark)
[![Build](https://img.shields.io/github/actions/workflow/status/tesssar/1bookmark/build-and-push.yml?branch=main&label=build)](.github/workflows/build-and-push.yml)

Just one bookmark. No more merging and no more messing up.

A self-hosted lightweight bookmark service: open the same URL on any platform, device or browser and you get the same bookmarks.

> This is a companion English document. The application UI is Chinese, so all on-screen labels, menu names, settings and screenshot captions are quoted verbatim in Chinese (`「…」`) to match what you actually see. For the primary documentation, see [README.md](README.md).

## Contents

- [Screenshots](#screenshots)
- [Quick Start](#quick-start)
- [Pages](#pages)
- [Accounts and Login](#accounts-and-login)
- [Import and Overwrite](#import-and-overwrite)
- [Browser Sync (Browser Extensions)](#browser-sync-browser-extensions)
- [Appearance](#appearance)
- [Data Directory](#data-directory)
- [Environment Variables](#environment-variables)
- [Development and Build](#development-and-build)
- [License](#license)

## Screenshots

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

## Quick Start

```bash
docker run -d --name 1bookmark \
  -p 18081:18081 \
  -v /path/to/data:/data \
  tesssar/1bookmark:latest
```

Open `http://<host>:18081` and sign in with the default account `admin` / `password`.
**First change the password under `「设置 → 账户」`**, then import the `bookmarks.html` exported from your browser.

The image provides both `linux/amd64` and `linux/arm64`; `docker pull` picks the right architecture automatically, so x86 servers, Raspberry Pi and Apple Silicon all work out of the box.

Alternatively, save the following as `compose.yaml`:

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

> The service speaks plain HTTP by default, so the initial credentials and sync token travel in cleartext. Put it behind an HTTPS reverse proxy on the public internet, or restrict it to a trusted LAN.

## Pages

| Path | Purpose |
| --- | --- |
| `/` | Root icon wall (「图标墙」) |
| `/f/<uid>` | Icon wall for a folder |
| `/search`, `/search/live` | Search titles and URLs (full page / live results) |
| `/settings` | Settings: `「导入和导出」`, `「外观」`, `「导入选项」`, `「账户」`, `「浏览器同步」`, `「恢复出厂设置」` |
| `/manage`, `/manage/f/<uid>` | Bookmark management view (「管理界面」) |
| `/login`, `/logout` | Sign in and out |

Pages are server-rendered, with four vanilla JavaScript files for progressive enhancement (`manage.js` for management, `add.js` for the quick-add dialog, `search.js` for live search, `file.js` for file-picker labels) — no framework and no build step.

Key features shown on screen:

- **「图标墙」**: a grid of tiles on the home page. Bookmarks use colored initial badges (no requests to external icon sites); folders are tiles too, with back navigation and a path bar on top.
- **「书签管理」**: select items to rename, edit URLs, reorder (drag-and-drop or move up/down), create, move and delete.
- **「搜索」**: case-insensitive title and URL matching, with each result's path.
- **「外观」**: liquid-glass style materials with automatic text contrast against the background.
- **Single binary**: Go + SQLite with no external dependencies; the image contains only the program and all state lives in the mounted volume.

## Accounts and Login

- On first start, a default `admin` / `password` account is created and a reminder to change it is logged.
- Passwords are stored as bcrypt hashes (cost 12); plaintext is never persisted or logged.
- Sessions use 256-bit random tokens stored in HttpOnly + SameSite=Lax cookies with a 30-day lifetime; `Secure` is added automatically over HTTPS.
- Five consecutive failed logins from the same IP lock that IP for 15 minutes; a successful login resets the counter.
- Changing the password invalidates all sessions for that account, so other devices must sign in again.
- The settings page shows a warning while the initial password is still in use.
- All responses set `Referrer-Policy: no-referrer` so URLs and tokens are not leaked via Referer.

Public paths are only `/login`, `/static/`, `/background/` and `/api/sync` (the last one uses its own Bearer sync token rather than the web session). Every other path redirects to `/login?next=…` and returns to the original URL after sign-in.

## Import and Overwrite

- Empty database: uploading a Netscape HTML file imports it directly.
- Non-empty database: a confirmation page shows both bookmark and folder counts and generates a backup named `1bookmarks-YYYYMMDD-HHMM.html` in the data directory's `backups/` (downloadable, and listed under `「历史备份 → 服务器备份」` with source `手动导入`).
- Overwrite proceeds only after the backup is confirmed on disk; if backup creation fails, the import is aborted and existing data is untouched.
- Overwrite uses soft deletion: old rows remain as tombstones for later sync and troubleshooting.
- **`「忽略顶层文件夹」`**: configurable on the settings page (default `收藏夹栏,其他收藏夹,其它收藏夹,个人收藏,书签栏,书签菜单,其他书签,移动设备上的书签,书签工具栏`). Top-level folders whose names match the list are unwrapped on import and sync, so their contents move to the root. Edge exports wrap bookmarks in `「收藏夹栏」` and often end with `「其他收藏夹」`; Firefox uses `「书签菜单」`, `「书签工具栏」`, `「其他书签」` and `「移动设备上的书签」` as fixed root folders. Separators accept English/Chinese commas, enumeration commas (`、`), semicolons and newlines; up to 20 entries, each at most 60 characters.
- Export (`「设置 → 导入和导出 → 导出书签」`) downloads the current tree as Netscape HTML without writing to disk. It re-wraps the tree in the **first name** from the ignore list so an export/import round-trip keeps the same hierarchy.

## Browser Sync (Browser Extensions)

Two optional extensions share the same design and behavior, with a selectable **sync direction**:

- **Browser → Server sync**: push browser bookmarks to the service, aligned by browser bookmark node ID while keeping server `uid` values stable.
- **Server → Browser sync**: pull the server tree (including `source_ref`), upload an HTML backup of the current browser bookmarks first, then align the browser tree by node ID: update existing nodes, create missing ones, and delete nodes absent from the server — the server wins. Sync is strictly scoped to the primary toolbar (Bookmarks Bar in Edge/Chrome, Bookmarks Toolbar in Firefox); other fixed shells (Other Bookmarks, Bookmarks Menu, Mobile Bookmarks) are never read, written, or deleted.

- Chromium-based browsers: `extension-chrome-v0.1.5/` (Manifest V3)
- Firefox 128+: `extension-firefox-v0.1.5/` (Manifest V3, using non-persistent background scripts and `browser.*` Promise APIs)

1. Under `「设置 → 浏览器同步」`, give each terminal a unique name (up to 32 characters) and click `「生成同步令牌」` (shown in plaintext once — copy it into that terminal's extension immediately). **Multiple named tokens can coexist**; each terminal uses its own, and `「已有令牌」` lets you delete a single token without affecting the others. Tokens created before this upgrade are migrated as `默认令牌` with no reconfiguration needed.
2. Install for your browser:
   - **Chrome / Edge and other Chromium browsers**: open `chrome://extensions`, enable Developer mode, click `「加载已解压的扩展程序」`, and select the `extension-chrome-v0.1.5/` directory.
   - **Firefox (persistent install, recommended)**: download the Mozilla-signed `extension-firefox-v0.1.5-signed.xpi` from the GitHub Release, then open `about:addons` → gear menu → `「从文件安装附加组件」` and pick it. **Release and Beta Firefox install it directly**, with no need to disable signature checks.
   - **Firefox (custom unsigned rebuilds)**: if you edit the extension code or configuration (e.g. the service URL) and repackage it yourself, the Mozilla signature becomes invalid and release Firefox rejects it. Use **Firefox ESR / Developer Edition / Nightly** with `xpinstall.signatures.required = false` in `about:config` (on ESR you can pin it in `user.js`; `user.js` overrides `about:config`, so remove or edit it to re-enable signature checks), then rename your self-built ZIP to `.xpi` and install it from file. For daily use install the signed package above instead.
   - **Firefox (local debugging only)**: `about:debugging#/runtime/this-firefox` → `「临时加载附加组件」` → select `extension-firefox-v0.1.5/manifest.json`. **Temporary loads always disappear on Firefox restart**, regardless of the signature preference — do not use them for daily use.
   The extension icon uses the project logo. Each release attaches `extension-chrome-v0.1.5.zip` and `extension-firefox-v0.1.5.zip`, plus the Mozilla-signed `extension-firefox-v0.1.5-signed.xpi` when AMO credentials are configured (no unsigned `.xpi`). The Firefox extension ID is pinned in `browser_specific_settings.gecko.id` (`1bookmark-sync@tesssar.local`), so installing a newer `.xpi` with the same ID upgrades in place; remove any temporary load first.

   > **Automatic signing credentials**: add `AMO_JWT_ISSUER` and `AMO_JWT_SECRET` under repository `Settings → Secrets and variables → Actions` (generate them from Manage API Keys in the AMO Developer Hub; 2FA and accepting the distribution agreement are required). On a `v*` tag CI signs the Firefox package via the unlisted channel and attaches it to the Release; without these secrets signing is skipped and only ZIP packages are published. The signing credentials belong to your AMO account — the same extension ID and version can only be submitted once, so re-signing requires bumping the version. The signed `.xpi` is installable by anyone, not restricted to your account.
3. Click the extension icon. The first field is `「为此浏览器起个名字」` (optional): up to 16 ASCII letters/digits/`_`/`-` used to label backups. Leave blank to auto-generate and persist a short tag like `Edge-Mac` / `Firefox-Mac`. Then enter the service URL (e.g. `http://192.168.1.1:18081`, no trailing `/`) and the token, and choose:
   - **Sync direction**: `「浏览器→服务器同步」` or `「服务器→浏览器同步」`.
   - **Schedule**: defaults to `「手动」` (manual); you can also pick an interval from 15 minutes to 24 hours. The saved choice is persisted — including manual — and will not fall back to a default when reopening the popup or restarting the browser.
4. Click `「保存设置」`, then `「立即同步」`; if a schedule is selected, sync also runs automatically on that interval, and the status labels each run as `「定时」` or `「手动」`.

Each direction takes a pre-change HTML backup: Browser → Server sync exports the server tree before writing to the database; Server → Browser sync has the extension upload the browser tree before aligning it (write-back only starts after the backup upload succeeds). Filenames are precise to the minute and spell out both target and source via `(from-…)`:
- Server backup: `1bookmark-server-2026-1228-1400(from-Firefox-Mac).html` — snapshot of the server before Firefox-Mac uploaded its bookmarks at 2026-1228-1400. Pre-import `1bookmarks-YYYYMMDD-HHMM.html` snapshots also appear in this column, labeled `手动导入`.
- Browser backup: `1bookmark-Edge-Mac-2026-1228-1400(from-server).html` — snapshot of the Edge-Mac browser before the server downloaded and replaced its bookmarks at 2026-1228-1400.

Repeated backups within the same minute get `-2`, `-3` before `.html`. Legacy `1bookmark-sync-*` second-precision backups are neither listed nor downloadable; old files on disk are not deleted automatically. Each side keeps the 5 most recent backups under `「历史备份」` (showing filename, device, time, size, bookmark count and folder count). Sync tokens are independent of the web login password; deleting one token only affects its terminal, not login.

> **Note**: multiple tokens isolate credentials only — they do not prevent concurrent two-way syncs from overwriting each other. Decide which side is authoritative first and restore from `「历史备份」` if needed.

Security details: the token is rendered server-side once and never passed in a URL query; the extension requests `optional_host_permissions` and asks only for the origin of your configured service address when saving, warning if the URL is a public HTTP address; on a 401 (token revoked or factory reset), the extension clears its local token and draft and prompts you to regenerate.

> After editing extension code, click `「重新加载」` on `chrome://extensions` (Chromium) or `about:debugging` (Firefox temporary load); for an `.xpi`-installed Firefox extension, repackage and install over it (`「从文件安装附加组件」`) — the fixed ID makes it an upgrade.

## Appearance

Under `「外观」` you can pick from 5 built-in gradient presets — `暮色`, `极光`, `海面`, `林间`, `雾灰` — or upload a custom image (PNG / JPG / WebP / GIF, validated by file header, max 12 MB). Custom images live in the data directory's `background/`; old images are removed when switching or resetting.

- **Automatic text contrast**: the server decodes the background to compute average brightness and contrast — light backgrounds get dark text with a white halo, dark backgrounds get light text with a dark halo, and mixed photos get light text with a stronger halo and a dimmed background. The settings page can override this with `「深色文字 / 浅色文字」`.
- **Download once**: background URLs include the file name with `immutable` cache headers and are `<head>`-preloaded, so navigating pages or folders does not re-fetch them.

## Data Directory

Inside the container this is always `/data`, holding all state:

```text
/data
├── 1bookmark.db      SQLite database (plus WAL/SHM)
├── backups/          HTML backups generated before overwriting imports and on sync
├── background/       Custom background images
└── tmp/              Pending uploads awaiting confirmation (auto-cleaned after 2 hours)
```

Back up by copying this directory.

## Environment Variables

| Variable | Default | Description |
| --- | --- | --- |
| `1BOOKMARK_ADDR` | `:18081` | Listen address |
| `1BOOKMARK_DATA` | `/data` | Data directory |
| `TZ` | `Asia/Shanghai` | Time zone for backup filenames and displayed times |

## Development and Build

- `Makefile` targets (`check`, `tidy`, `sync`, `image`) run the Go toolchain inside a container on the NAS host (set `NAS` / `NAS_DIR` as needed); `sync` uses `rsync`.
- `scripts/sync.sh` is the rsync-free alternative for Windows hosts: it packages the repository with `tar` over SSH (`sh scripts/sync.sh`, optional `NAS` / `NAS_DIR`).
- `.github/workflows/build-and-push.yml` builds `linux/amd64` + `linux/arm64` images via pure Go cross-compilation (no QEMU). Pushing `main` publishes a commit-SHA tag only; tagging `v*` updates `latest`, the SHA tag and the version tag, and injects the version into the binary. Release history is in [CHANGELOG.md](CHANGELOG.md).
- Version numbers correspond one-to-one with git tags and image tags. Development is handed off across machines, so the latest `main` on git is always the source of truth.

## License

[MIT](LICENSE)
