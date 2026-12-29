// 1bookmark 同步扩展（Chrome 内核）· 后台 service worker
// 两个方向：
//   b2s（浏览器→服务器同步）：把浏览器书签树映射成带 ref 的 JSON，POST 到 /api/sync；
//   s2b（服务器→浏览器同步）：先上传浏览器当前书签 HTML 备份，再按 ref 差量对齐服务端树。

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

// 固定外壳根：1=收藏夹栏/书签栏、2=其他收藏夹/其他书签、3=移动收藏夹（4 兼容其他 Chromium 发行版）。
// 同步范围严格限定在 PRIMARY_SHELL_ID（"1" 收藏夹栏/书签栏）：
// 浏览器→服务器同步只采集它的子项；服务器→浏览器同步也只对齐和删除它下面的节点，
// 其余外壳（其他收藏夹、移动收藏夹等）不读、不写、不删，避免误清空用户未参与同步的书签。
// 按 id 而非标题识别，不依赖服务端可编辑的 skipNames，避免漏拆导致外壳套娃。
const ROOT_SHELL_IDS = new Set(["1", "2", "3", "4"]);
const PRIMARY_SHELL_ID = "1";

// ---------- 配置 ----------

async function getConfig() {
  // 读原始 storage 再套默认值：已显式保存的 interval=0（手动）不会被默认值盖掉。
  const raw = await chrome.storage.local.get(null);
  const cfg = Object.assign({}, DEFAULTS, raw);
  // 旧版「同步方式」迁移只做一次；此后已保存的 interval（含 0）一律原样保留。
  // 全新安装没有任何旧配置，cfg.interval 保持默认 0（手动）。
  if (!cfg.scheduleV2) {
    if (cfg.mode === "manual" || cfg.autoSync === false) cfg.interval = 0;
    await chrome.storage.local.set({ interval: cfg.interval, scheduleV2: true });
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
  const { autoBrowserName } = await chrome.storage.local.get("autoBrowserName");
  if (autoBrowserName) return autoBrowserName;
  const generated = defaultBrowserName();
  await chrome.storage.local.set({ autoBrowserName: generated });
  return generated;
}

// ---------- 书签树映射与 HTML 备份 ----------

// Edge / Chrome 的 getTree() 返回一个隐藏根节点（id=0），子项是固定外壳：
// 1=收藏夹栏、2=其他收藏夹、3=移动收藏夹。
function mapNode(node) {
  const out = {
    ref: String(node.id),
    title: node.title || "",
    url: node.url || "",
    folder: !node.url,
    children: [],
  };
  if (node.children) {
    for (const child of node.children) {
      out.children.push(mapNode(child));
    }
  }
  return out;
}

// 只采集主外壳（收藏夹栏/书签栏）里的真实书签/文件夹，其它外壳一律不参与同步。
async function collectRoots() {
  const tree = await chrome.bookmarks.getTree();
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
  const tree = await chrome.bookmarks.getTree();
  const roots = tree[0] ? tree[0].children || [] : tree;
  return bookmarksToHTML(roots);
}

// 按 ref 差量对齐：以服务端树为准，只更新/新增/删除主外壳（收藏夹栏/书签栏）内的节点，
// 固定外壳与其它外壳本身都不动。有 ref 的节点按浏览器节点 id 直接定位；
// 无 ref（网页端新增 / HTML 导入）只能新建。
// 调用方必须已经成功上传浏览器备份，否则绝不执行这里。
async function writeBackTree(nodes) {
  const tree = await chrome.bookmarks.getTree();
  const roots = tree[0] ? tree[0].children || [] : [];
  const target = roots.find((r) => String(r.id) === PRIMARY_SHELL_ID);
  if (!target) throw new Error("找不到可写回的书签根目录（收藏夹栏）");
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
          await chrome.bookmarks.update(id, n.folder ? { title } : { title, url });
          updated++;
        }
        if (cur.parentId !== parentId) {
          await chrome.bookmarks.move(id, { parentId });
        }
        managed.delete(id);
      } else {
        const info = { parentId, title };
        if (!n.folder) info.url = url;
        const node = await chrome.bookmarks.create(info);
        id = String(node.id);
        byId.set(id, { id, parentId, title, url });
        created++;
        managed.delete(id);
      }
      seq.push(id);
      if (n.folder) await applyList(n.children, id);
    }
    // 仅对顺序错位的节点调用 move，保证同层顺序与服务端一致
    const actual = (await chrome.bookmarks.getChildren(parentId)).map((c) => String(c.id));
    for (let i = 0; i < seq.length; i++) {
      if (actual[i] === seq[i]) continue;
      await chrome.bookmarks.move(seq[i], { parentId, index: i });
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
      await chrome.bookmarks.removeTree(id);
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
  const { draft } = await chrome.storage.local.get("draft");
  await chrome.storage.local.remove("token");
  if (draft && typeof draft === "object" && "token" in draft) {
    const next = Object.assign({}, draft);
    delete next.token;
    await chrome.storage.local.set({ draft: next });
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
    await chrome.storage.local.set({ [STATUS_KEY]: status });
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

  await chrome.storage.local.set({ [STATUS_KEY]: status });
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

function getAlarm(name) {
  return new Promise((resolve) => chrome.alarms.get(name, resolve));
}

async function setupAlarm() {
  const cfg = await getConfig();
  const existing = await getAlarm(ALARM_NAME);
  if (cfg.interval <= 0) {
    if (existing) await chrome.alarms.clear(ALARM_NAME);
    return;
  }
  // 间隔没变就不重建，避免后台每次唤醒都重置定时倒计时。
  if (existing && Number(existing.periodInMinutes) === cfg.interval) return;
  await chrome.alarms.clear(ALARM_NAME);
  await chrome.alarms.create(ALARM_NAME, { periodInMinutes: cfg.interval });
}

chrome.runtime.onInstalled.addListener(() => {
  setupAlarm();
});

chrome.runtime.onStartup.addListener(() => {
  setupAlarm();
});

chrome.alarms.onAlarm.addListener((alarm) => {
  if (alarm.name === ALARM_NAME) {
    runSync("alarm");
  }
});

// ---------- 给 popup 的消息 ----------

chrome.runtime.onMessage.addListener((msg, sender, sendResponse) => {
  if (msg.type === "sync-now") {
    runSync("manual").then(sendResponse);
    return true; // 异步响应
  }
  if (msg.type === "config-changed") {
    setupAlarm().then(() => sendResponse({ ok: true }));
    return true;
  }
  if (msg.type === "get-status") {
    chrome.storage.local.get(STATUS_KEY, (data) => sendResponse(data[STATUS_KEY] || null));
    return true;
  }
});
