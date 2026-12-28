// 1bookmark 同步扩展（Firefox）· 弹窗逻辑

const $ = (id) => document.getElementById(id);

async function load() {
  const [stored, { draft }] = await Promise.all([
    browser.storage.local.get({
      serverUrl: "",
      token: "",
      interval: 60,
      direction: "c2s",
      deviceName: "",
      autoSync: true, // 旧配置兼容字段
    }),
    browser.storage.local.get("draft"),
  ]);
  // 旧配置只有「同步方式」auto/manual：迁移为 direction=c2s + interval（0 = 手动）。
  if (!stored.scheduleV2) {
    if (stored.mode === "manual" || stored.autoSync === false) stored.interval = 0;
    else if (!(stored.interval > 0)) stored.interval = 60;
    await browser.storage.local.set({ interval: stored.interval, scheduleV2: true });
  }
  // 草稿优先：popup 点外部就会关闭，未点保存的输入靠草稿恢复，避免下次打开被已存配置覆盖。
  const cfg = Object.assign({}, stored, draft || {});
  $("serverUrl").value = cfg.serverUrl;
  $("token").value = cfg.token;
  $("direction").value = cfg.direction === "s2c" ? "s2c" : "c2s";
  $("interval").value = String(Number(cfg.interval) || 0);
  $("deviceName").value = cfg.deviceName || "";
  applyHttpWarning(cfg.serverUrl);
  await renderStatus();
}

// 本机/内网地址用 http 没问题；公网 http 会明文传输同步令牌，给个醒目提示。
function isPrivateHost(host) {
  if (host === "localhost" || host === "127.0.0.1" || host === "::1" || host.endsWith(".local")) return true;
  const m = host.match(/^(\d+)\.(\d+)\.(\d+)\.(\d+)$/);
  if (!m) return false;
  const a = Number(m[1]);
  const b = Number(m[2]);
  return a === 127 || a === 10 || (a === 192 && b === 168) || (a === 172 && b >= 16 && b <= 31);
}

function applyHttpWarning(serverUrl) {
  let warn = false;
  try {
    const u = new URL(serverUrl);
    warn = u.protocol === "http:" && !isPrivateHost(u.hostname);
  } catch {
    // 地址还没填完整，不提示。
  }
  $("httpWarn").hidden = !warn;
}

async function renderStatus() {
  const data = await browser.storage.local.get("lastSync");
  const el = $("status");
  if (!data.lastSync) {
    el.className = "status";
    el.textContent = "尚未同步。";
    return;
  }
  renderSyncResult(data.lastSync);
}

// 后台报令牌失效时，界面上的旧令牌也要抹掉，否则下次「保存设置」又把它写回去。
function clearExpiredTokenField() {
  $("token").value = "";
}

function escapeHtml(s) {
  const d = document.createElement("div");
  d.textContent = s;
  return d.innerHTML;
}

function formatStatus(s) {
  const when = new Date(s.at || Date.now()).toLocaleString("zh-CN", { hour12: false });
  const dir = s.direction === "s2c" ? "服务器到客户端" : "客户端到服务器";
  const trigger = s.reason === "alarm" ? "定时" : "手动";
  const head = `<div class="t">${when} · ${dir} · ${trigger}同步</div>`;
  if (s.direction === "s2c") {
    return head + `新增 ${s.created || 0} · 更新 ${s.updated || 0} · 删除 ${s.deleted || 0}` +
      (s.backup ? `<div class="t">已上传客户端备份 ${escapeHtml(s.backup)}</div>` : "<div class=\"t\">未生成备份</div>");
  }
  return head + `新增 ${s.created || 0} · 更新 ${s.updated || 0} · 删除 ${s.deleted || 0}` +
    (s.backup ? `<div class="t">已生成服务器备份 ${escapeHtml(s.backup)}</div>` : "<div class=\"t\">无变更，未生成备份</div>");
}

// 草稿：输入即写 storage，popup 被关掉重开后还能恢复未保存的内容。
const draftFields = ["serverUrl", "token", "direction", "interval", "deviceName"];
function saveDraft() {
  const draft = {};
  for (const id of draftFields) draft[id] = $(id).value;
  browser.storage.local.set({ draft });
}
for (const id of draftFields) {
  $(id).addEventListener("input", saveDraft);
  $(id).addEventListener("change", saveDraft);
}

async function save() {
  const interval = Number($("interval").value) || 0;
  const deviceName = $("deviceName").value.trim()
    .replace(/[^A-Za-z0-9_-]+/g, "-").replace(/^[-_]+|[-_]+$/g, "").slice(0, 16);
  const cfg = {
    serverUrl: $("serverUrl").value.trim().replace(/\/+$/, ""),
    token: $("token").value.trim(),
    direction: $("direction").value === "s2c" ? "s2c" : "c2s",
    interval,
    deviceName,
    // 旧字段留着兼容更早的后台代码。
    autoSync: interval > 0,
  };

  // 只申请当前服务地址的访问权限，不再一上来就要 <all_urls>。
  // 用户已授权时浏览器直接返回 true，不会重复弹窗。
  if (cfg.serverUrl) {
    let origin;
    try {
      origin = new URL(cfg.serverUrl).origin;
    } catch {
      $("saved").textContent = "服务地址格式不对";
      return false;
    }
    const granted = await browser.permissions.request({ origins: [origin + "/*"] });
    if (!granted) {
      $("saved").textContent = "需要允许访问该服务地址";
      return false;
    }
  }

  await browser.storage.local.set(cfg);
  // 已正式保存，草稿使命完成；下次打开直接读正式配置。
  await browser.storage.local.remove("draft");
  // 新令牌已填入：清掉旧的失效标记，免得下次打开弹窗又把输入框清空。
  if (cfg.token) {
    const { lastSync } = await browser.storage.local.get("lastSync");
    if (lastSync && lastSync.tokenExpired) {
      await browser.storage.local.set({ lastSync: Object.assign({}, lastSync, { tokenExpired: false }) });
    }
  }
  // 后台 event page 被唤醒后 listener 会注册，这条消息失败不应阻断保存。
  await browser.runtime.sendMessage({ type: "config-changed" }).catch(() => {});
  applyHttpWarning(cfg.serverUrl);
  $("saved").textContent = "已保存";
  setTimeout(() => ($("saved").textContent = ""), 1500);
  return true;
}

async function syncNow() {
  const btn = $("syncNow");
  btn.disabled = true;
  btn.textContent = "同步中…";
  try {
    // 先保存当前输入，避免用户改了没点保存就同步；权限被拒时不继续。
    if (!(await save())) return;
    const res = await browser.runtime.sendMessage({ type: "sync-now" });
    // 不再只读 storage：直接用后台返回的 result 渲染，避免消息送达但状态没落盘的假象。
    if (res) {
      renderSyncResult(res);
    } else {
      await renderStatus();
    }
  } catch (err) {
    const el = $("status");
    el.className = "status err";
    el.textContent = "调用后台失败：" + String(err && err.message ? err.message : err);
  } finally {
    btn.disabled = false;
    btn.textContent = "立即同步";
  }
}

// 直接渲染一次同步结果（与 renderStatus 同源，但不依赖 storage 读取时机）。
function renderSyncResult(s) {
  const el = $("status");
  if (s.ok) {
    el.className = "status ok";
    el.innerHTML = formatStatus(s);
  } else if (s.skipped === "busy") {
    el.className = "status";
    el.textContent = "上一次同步还在进行中，请稍候。";
  } else {
    const when = new Date(s.at || Date.now()).toLocaleString("zh-CN", { hour12: false });
    el.className = "status err";
    el.innerHTML = `<div class="t">${when} 同步失败</div>${escapeHtml(s.error || "")}`;
  }
  if (s.tokenExpired) clearExpiredTokenField();
}

$("save").addEventListener("click", save);
$("syncNow").addEventListener("click", syncNow);
load();
