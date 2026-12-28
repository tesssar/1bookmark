// 1bookmark 同步扩展（Firefox）· 后台 event page
// 职责：把 Firefox 书签树读出来，映射成带 ref 的 JSON，POST 到服务端 /api/sync。
// 单向：只从浏览器推到服务端，不回写浏览器。与 extension/ 的 Chrome 内核版共用协议。

const ALARM_NAME = "1bookmark-sync";
const DEFAULT_INTERVAL = 60; // 分钟
const DEFAULTS = {
  serverUrl: "",
  token: "",
  interval: DEFAULT_INTERVAL,
  autoSync: true,
};
const STATUS_KEY = "lastSync";

// Firefox bookmarks.getTree() 的根节点 id=0，其固定外壳是：
// 1=书签菜单、2=书签工具栏、3=其他书签、4=移动书签。
// 按 id 而不是按标题识别，中文/英文界面行为一致；拆掉外壳后子项提升到顶层，
// 由服务端按 skipNames 名单决定拆不拆——与 HTML 导入完全同一套规则。
const ROOT_SHELL_IDS = new Set(["1", "2", "3", "4"]);

// ---------- 配置 ----------

async function getConfig() {
  return await browser.storage.local.get(DEFAULTS);
}

// ---------- 书签树映射 ----------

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

async function collectRoots() {
  const tree = await browser.bookmarks.getTree();
  const result = [];
  for (const root of tree) {
    for (const child of root.children || []) {
      if (ROOT_SHELL_IDS.has(String(child.id))) {
        for (const item of child.children || []) {
          const mapped = mapNode(item);
          if (mapped) result.push(mapped);
        }
      } else {
        const mapped = mapNode(child);
        if (mapped) result.push(mapped);
      }
    }
  }
  return result;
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

let syncing = false;

async function runSync(reason) {
  if (syncing) return { ok: false, skipped: "busy" };
  const cfg = await getConfig();
  const startedAt = Date.now();
  if (!cfg.serverUrl || !cfg.token) {
    // 配置缺失也要写状态，否则 popup 只会看到「尚未同步」，无法定位。
    const status = {
      ok: false,
      at: startedAt,
      error: "未配置服务地址或令牌（请在弹窗填好并点保存设置）",
      reason: reason || "manual",
    };
    await browser.storage.local.set({ [STATUS_KEY]: status });
    return status;
  }

  syncing = true;
  let status;
  try {
    const roots = await collectRoots();
    const endpoint = cfg.serverUrl.replace(/\/+$/, "") + "/api/sync";
    const resp = await fetch(endpoint, {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        Authorization: "Bearer " + cfg.token,
      },
      body: JSON.stringify({ roots }),
    });
    if (!resp.ok) {
      if (resp.status === 401) {
        // 令牌已失效（服务端撤销或恢复出厂设置）。清掉本地副本，并把提示写进状态。
        await clearExpiredToken();
        status = {
          ok: false,
          at: startedAt,
          error: "同步令牌已失效（服务端已撤销或重置），请在设置页重新生成并填入新令牌",
          tokenExpired: true,
          reason: reason || "manual",
        };
        await browser.storage.local.set({ [STATUS_KEY]: status });
        return status;
      }
      const text = await resp.text().catch(() => "");
      throw new Error("HTTP " + resp.status + (text ? " " + text.slice(0, 120) : ""));
    }
    const data = await resp.json();
    status = {
      ok: true,
      at: startedAt,
      created: data.created || 0,
      updated: data.updated || 0,
      deleted: data.deleted || 0,
      backup: data.backup || "",
      reason: reason || "manual",
    };
  } catch (err) {
    status = {
      ok: false,
      at: startedAt,
      error: String(err && err.message ? err.message : err),
      reason: reason || "manual",
    };
  } finally {
    syncing = false;
  }

  await browser.storage.local.set({ [STATUS_KEY]: status });
  return status;
}

// ---------- 定时 ----------

async function setupAlarm() {
  const cfg = await getConfig();
  await browser.alarms.clear(ALARM_NAME);
  if (cfg.autoSync && cfg.interval > 0) {
    browser.alarms.create(ALARM_NAME, { periodInMinutes: cfg.interval });
  }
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
