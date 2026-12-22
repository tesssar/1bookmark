// 1bookmark 同步扩展 · 后台 service worker
// 职责：把 Edge 书签树读出来，映射成带 ref 的 JSON，POST 到服务端 /api/sync。
// 单向：只从浏览器推到服务端，不回写浏览器。

const ALARM_NAME = "1bookmark-sync";
const DEFAULT_INTERVAL = 60; // 分钟
const DEFAULTS = {
  serverUrl: "",
  token: "",
  interval: DEFAULT_INTERVAL,
  autoSync: true,
};
const STATUS_KEY = "lastSync";

// ---------- 配置 ----------

async function getConfig() {
  return await chrome.storage.local.get(DEFAULTS);
}

async function saveConfig(patch) {
  await chrome.storage.local.set(patch);
}

// ---------- 书签树映射 ----------

// Edge 的 chrome.bookmarks.getTree() 返回一个隐藏根节点（id=0），它的子项是固定外壳：
// 1=收藏夹栏、2=其他收藏夹、3=移动收藏夹。这里把这些固定外壳作为顶层推上去（带真实标题和 id），
// 由服务端按 skipNames 名单决定拆不拆——与 HTML 导入完全同一套规则。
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

async function collectRoots() {
  const roots = await chrome.bookmarks.getTree();
  const result = [];
  for (const root of roots) {
    // 固定的外壳根节点（收藏夹栏/其他收藏夹/移动收藏夹）：拆掉，子项提升到顶层。
    if (root.children) {
      for (const child of root.children) {
        result.push(mapNode(child));
      }
    }
  }
  return result;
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
    await chrome.storage.local.set({ [STATUS_KEY]: status });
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
        await chrome.storage.local.set({ [STATUS_KEY]: status });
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

  await chrome.storage.local.set({ [STATUS_KEY]: status });
  return status;
}

// ---------- 定时 ----------

async function setupAlarm() {
  const cfg = await getConfig();
  await chrome.alarms.clear(ALARM_NAME);
  if (cfg.autoSync && cfg.interval > 0) {
    chrome.alarms.create(ALARM_NAME, { periodInMinutes: cfg.interval });
  }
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
