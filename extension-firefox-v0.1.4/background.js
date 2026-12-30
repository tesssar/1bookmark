// 1bookmark 同步扩展（Firefox）· 后台 event page
// 两个方向：
//   b2s（浏览器→服务器同步）：把 Firefox 书签树映射成带 ref 的 JSON，POST 到 /api/sync；
//   s2b（服务器→浏览器同步）：先上传浏览器当前书签 HTML 备份，再按 ref 差量对齐服务端树。
// 与 Chrome 内核版共用同一套服务端协议。

const ALARM_NAME = "1bookmark-sync";
const DEFAULT_INTERVAL = 0; // 分钟，0 = 手动（初始默认）
const DEFAULTS = {
  serverUrl: "",
  token: "",
  interval: DEFAULT_INTERVAL,
  direction: "b2s",
  browserName: "",
};
const VALID_INTERVALS = new Set([0, 15, 30, 60, 180, 720, 1440]);
const STATUS_KEY = "lastSync";

// Firefox bookmarks.getTree() 的根节点 id=root________，其固定外壳是：
// menu________=书签菜单、toolbar_____=书签工具栏、unfiled_____=其他书签、mobile______=移动书签。
// 按 id 而不是按标题识别，中文/英文界面行为一致。同步范围严格限定在
// PRIMARY_SHELL_ID（toolbar_____ 书签工具栏，与 Edge/Chrome 的「收藏夹栏」对应）：
// 其它外壳（书签菜单、其他书签、移动书签）不读、不写、不删，避免误清空。
const ROOT_SHELL_IDS = new Set(["menu________", "toolbar_____", "unfiled_____", "mobile______"]);
const PRIMARY_SHELL_ID = "toolbar_____";

// ---------- 配置 ----------

async function getConfig() {
  // 读原始 storage 再套默认值：已显式保存的 interval=0（手动）不会被默认值盖掉。
  const raw = await browser.storage.local.get(null);
  const cfg = Object.assign({}, DEFAULTS, raw);
  // 旧版「同步方式」迁移只做一次；此后已保存的 interval（含 0）一律原样保留。
  // 全新安装没有任何旧配置，cfg.interval 保持默认 0（手动）。
  if (!cfg.scheduleV2) {
    if (cfg.mode === "manual" || cfg.autoSync === false) cfg.interval = 0;
    await browser.storage.local.set({ interval: cfg.interval, scheduleV2: true });
  }
  const parsed = Number(cfg.interval);
  cfg.interval = VALID_INTERVALS.has(parsed) ? parsed : DEFAULT_INTERVAL;
  if (cfg.direction !== "s2b") cfg.direction = "b2s";
  return cfg;
}

// 浏览器标识：留空自动生成「浏览器-系统」短标签并固化，浏览器升级不会改名字；
// 弹窗填了自定义名称就覆盖它。
function defaultBrowserName() {
  const ua = navigator.userAgent || "";
  let browserName = "Browser";
  if (/Edg\//.test(ua)) browserName = "Edge";
  else if (/Firefox\//.test(ua)) browserName = "Firefox";
  else if (/Chrome\//.test(ua)) browserName = "Chrome";
  else if (/Safari\//.test(ua)) browserName = "Safari";

  let os = "Other";
  if (/Windows/.test(ua)) os = "Win";
  else if (/Android/.test(ua)) os = "And";
  else if (/iPhone|iPad|iPod/.test(ua)) os = "iOS";
  else if (/Mac OS X|Macintosh/.test(ua)) os = "Mac";
  else if (/Linux/.test(ua)) os = "Lin";
  return (browserName + "-" + os).slice(0, 16);
}

async function ensureBrowserName(configured) {
  const explicit = String(configured || "").trim().slice(0, 16);
  if (explicit) return explicit;
  const { autoBrowserName } = await browser.storage.local.get("autoBrowserName");
  if (autoBrowserName) return autoBrowserName;
  const generated = defaultBrowserName();
  await browser.storage.local.set({ autoBrowserName: generated });
  return generated;
}

// ---------- 书签树映射与 HTML 备份 ----------

// Firefox 的 BookmarkTreeNode 带 type 字段，分隔符既没有 url 也没有 children，
// 不能当成空文件夹推上去；Chrome 内核版没有这个类型，这里显式过滤。
function mapNode(node) {
  if (node.type === "separator") return null;
  const out = {
    ref: String(node.id),
    title: node.title || "",
    url: node.url || "",
    folder: !node.url,
    children: [],
  };
  for (const child of node.children || []) {
    const mapped = mapNode(child);
    if (mapped) out.children.push(mapped);
  }
  return out;
}

// 只采集主外壳（书签工具栏）里的真实书签/文件夹，其它外壳一律不参与同步。
async function collectRoots() {
  const tree = await browser.bookmarks.getTree();
  const roots = tree[0] ? tree[0].children || [] : tree;
  const bar = roots.find((r) => String(r.id) === PRIMARY_SHELL_ID);
  const result = [];
  for (const item of bar ? bar.children || [] : []) {
    const mapped = mapNode(item);
    if (mapped) result.push(mapped);
  }
  return result;
}

function escapeHTML(s) {
  return String(s == null ? "" : s)
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;");
}

function bookmarksToHTML(nodes) {
  let out = '<!DOCTYPE NETSCAPE-Bookmark-file-1>\n' +
    '<META HTTP-EQUIV="Content-Type" CONTENT="text/html; charset=UTF-8">\n' +
    '<TITLE>Bookmarks</TITLE>\n<H1>Bookmarks</H1>\n<DL><p>\n';
  function walk(list, indent) {
    for (const n of list || []) {
      if (n.type === "separator") {
        out += indent + '<HR>\n';
        continue;
      }
      if (n.url) {
        out += indent + '<DT><A HREF="' + escapeHTML(n.url) + '">' + escapeHTML(n.title) + '</A>\n';
      } else {
        out += indent + '<DT><H3>' + escapeHTML(n.title) + '</H3>\n' + indent + '<DL><p>\n';
        walk(n.children, indent + "    ");
        out += indent + '</DL><p>\n';
      }
    }
  }
  walk(nodes, "    ");
  return out + '</DL><p>\n';
}

async function exportBrowserHTML() {
  const tree = await browser.bookmarks.getTree();
  const roots = tree[0] ? tree[0].children || [] : tree;
  return bookmarksToHTML(roots);
}

// 按 ref 差量对齐：以服务端树为准，只更新/新增/删除主外壳（书签工具栏）内的节点，
// 固定外壳与其它外壳本身都不动。有 ref 的节点按浏览器节点 id 直接定位；
// 无 ref（网页端新增 / HTML 导入）只能新建。
// 调用方必须已经成功上传浏览器备份，否则绝不执行这里。
async function writeBackTree(nodes) {
  const tree = await browser.bookmarks.getTree();
  const roots = tree[0] ? tree[0].children || [] : [];
  const target = roots.find((r) => String(r.id) === PRIMARY_SHELL_ID);
  if (!target) throw new Error("找不到可写回的书签根目录（书签工具栏）");
  const targetId = String(target.id);

  // 现状索引 + 受管理节点集合（仅主外壳下的后代，即删除阶段的候选）
  const byId = new Map();
  const managed = new Set();
  function indexNode(node, parentId) {
    const id = String(node.id);
    byId.set(id, { id, parentId: parentId || "", title: node.title || "", url: node.url || "" });
    managed.add(id);
    for (const c of node.children || []) indexNode(c, id);
  }
  for (const child of target.children || []) indexNode(child, targetId);

  let created = 0, updated = 0;
  const used = new Set();

  async function applyList(list, parentId) {
    const seq = [];
    for (const n of list || []) {
      const ref = n.ref ? String(n.ref) : "";
      if (!n.folder && !n.url) continue;
      const title = n.folder ? (n.title || "未命名文件夹") : (n.title || n.url || "未命名书签");
      const url = n.folder ? "" : (n.url || "");
      let id = "";

      if (ref && !ROOT_SHELL_IDS.has(ref) && byId.has(ref) && !used.has(ref)) {
        id = ref;
        used.add(id);
        const cur = byId.get(id);
        if (cur.title !== title || (!n.folder && cur.url !== url)) {
          await browser.bookmarks.update(id, n.folder ? { title } : { title, url });
          updated++;
        }
        if (cur.parentId !== parentId) {
          await browser.bookmarks.move(id, { parentId });
        }
        managed.delete(id);
      } else {
        const info = { parentId, title };
        if (!n.folder) info.url = url;
        const node = await browser.bookmarks.create(info);
        id = String(node.id);
        byId.set(id, { id, parentId, title, url });
        created++;
        managed.delete(id);
      }
      seq.push(id);
      if (n.folder) await applyList(n.children, id);
    }
    // 仅对顺序错位的节点调用 move，保证同层顺序与服务端一致
    const actual = (await browser.bookmarks.getChildren(parentId)).map((c) => String(c.id));
    for (let i = 0; i < seq.length; i++) {
      if (actual[i] === seq[i]) continue;
      await browser.bookmarks.move(seq[i], { parentId, index: i });
      const from = actual.indexOf(seq[i]);
      if (from >= 0) actual.splice(from, 1);
      actual.splice(i, 0, seq[i]);
    }
  }
  await applyList(nodes, targetId);

  // 删除服务端树里不存在的节点：自底向上，避免级联删导致重复计数
  function depthOf(id) {
    let d = 0, cur = byId.get(id);
    while (cur && cur.parentId && cur.parentId !== targetId) {
      d++;
      cur = byId.get(cur.parentId);
    }
    return d;
  }
  const toDelete = Array.from(managed).sort((a, b) => depthOf(b) - depthOf(a));
  let deleted = 0;
  for (const id of toDelete) {
    if (!byId.has(id)) continue;
    try {
      await browser.bookmarks.removeTree(id);
      deleted++;
    } catch (e) {
      // 祖先级联删掉的，忽略
    }
    byId.delete(id);
  }
  return { created, updated, deleted };
}

// ---------- 同步执行 ----------

// 令牌被服务端撤销或重置后，本地那份副本（正式配置 + 草稿）都失效了。
// 不清掉的话弹窗重开还会把旧令牌填回去，看起来像"没清空"。
async function clearExpiredToken() {
  const { draft } = await browser.storage.local.get("draft");
  await browser.storage.local.remove("token");
  if (draft && typeof draft === "object" && "token" in draft) {
    const next = Object.assign({}, draft);
    delete next.token;
    await browser.storage.local.set({ draft: next });
  }
}

async function handleErrorResponse(resp, at, reason, direction) {
  if (resp.status === 401) {
    await clearExpiredToken();
    return {
      ok: false, at, direction, reason, tokenExpired: true,
      error: "同步令牌已失效（服务端已撤销或重置），请在设置页重新生成并填入新令牌",
    };
  }
  const text = await resp.text().catch(() => "");
  return {
    ok: false, at, direction, reason,
    error: "HTTP " + resp.status + (text ? " " + text.slice(0, 120) : ""),
  };
}

let syncing = false;

async function runSync(reason) {
  if (syncing) return { ok: false, skipped: "busy" };
  const cfg = await getConfig();
  const startedAt = Date.now();
  const tag = reason || "manual";
  if (!cfg.serverUrl || !cfg.token) {
    const status = {
      ok: false, at: startedAt, direction: cfg.direction, reason: tag,
      error: "未配置服务地址或令牌（请在弹窗填好并点保存设置）",
    };
    await browser.storage.local.set({ [STATUS_KEY]: status });
    return status;
  }

  syncing = true;
  let status;
  try {
    const browserName = await ensureBrowserName(cfg.browserName);
    status = cfg.direction === "s2b"
      ? await runSyncToBrowser(cfg, browserName, startedAt, tag)
      : await runSyncToServer(cfg, browserName, startedAt, tag);
  } catch (err) {
    status = {
      ok: false, at: startedAt, direction: cfg.direction, reason: tag,
      error: String(err && err.message ? err.message : err),
    };
  } finally {
    syncing = false;
  }

  await browser.storage.local.set({ [STATUS_KEY]: status });
  return status;
}

async function runSyncToServer(cfg, browserName, at, reason) {
  const roots = await collectRoots();
  const endpoint = cfg.serverUrl.replace(/\/+$/, "") + "/api/sync";
  const resp = await fetch(endpoint, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Authorization: "Bearer " + cfg.token,
    },
    body: JSON.stringify({ roots, device: browserName }),
  });
  if (!resp.ok) return await handleErrorResponse(resp, at, reason, "b2s");
  const data = await resp.json();
  return {
    ok: true, at, direction: "b2s", reason,
    created: data.created || 0,
    updated: data.updated || 0,
    deleted: data.deleted || 0,
    backup: data.backup || "",
  };
}

async function runSyncToBrowser(cfg, browserName, at, reason) {
  const base = cfg.serverUrl.replace(/\/+$/, "");
  const pull = await fetch(base + "/api/sync", {
    headers: { Authorization: "Bearer " + cfg.token },
  });
  if (!pull.ok) return await handleErrorResponse(pull, at, reason, "s2b");
  const data = await pull.json();

  // 备份必须先落盘成功；上传失败就中止，绝不碰浏览器书签。
  const html = await exportBrowserHTML();
  const backupResp = await fetch(base + "/api/sync/browser-backup", {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Authorization: "Bearer " + cfg.token,
    },
    body: JSON.stringify({ device: browserName, html }),
  });
  if (!backupResp.ok) return await handleErrorResponse(backupResp, at, reason, "s2b");
  const backupData = await backupResp.json();

  const res = await writeBackTree(data.tree || []);
  return {
    ok: true, at, direction: "s2b", reason,
    created: res.created,
    updated: res.updated,
    deleted: res.deleted,
    backup: backupData.backup || "",
  };
}

// ---------- 定时 ----------

async function setupAlarm() {
  const cfg = await getConfig();
  const existing = await browser.alarms.get(ALARM_NAME);
  if (cfg.interval <= 0) {
    if (existing) await browser.alarms.clear(ALARM_NAME);
    return;
  }
  // 间隔没变就不重建，避免后台每次唤醒都重置定时倒计时。
  if (existing && Number(existing.periodInMinutes) === cfg.interval) return;
  await browser.alarms.clear(ALARM_NAME);
  await browser.alarms.create(ALARM_NAME, { periodInMinutes: cfg.interval });
}

browser.runtime.onInstalled.addListener(() => {
  setupAlarm();
});

browser.runtime.onStartup.addListener(() => {
  setupAlarm();
});

browser.alarms.onAlarm.addListener((alarm) => {
  if (alarm.name === ALARM_NAME) {
    runSync("alarm");
  }
});

// ---------- 给 popup 的消息 ----------

// Firefox 的 runtime.onMessage 监听器支持直接返回 Promise 作为异步响应。
browser.runtime.onMessage.addListener(async (msg) => {
  if (msg.type === "sync-now") {
    return await runSync("manual");
  }
  if (msg.type === "config-changed") {
    await setupAlarm();
    return { ok: true };
  }
  if (msg.type === "get-status") {
    const data = await browser.storage.local.get(STATUS_KEY);
    return data[STATUS_KEY] || null;
  }
});
