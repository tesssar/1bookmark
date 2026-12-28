// 1bookmark 同步扩展（Firefox）· 弹窗逻辑

const $ = (id) => document.getElementById(id);

async function load() {
  const [stored, { draft }] = await Promise.all([
    browser.storage.local.get({
      serverUrl: "",
      token: "",
      interval: 60,
      mode: null,
      autoSync: true, // 旧配置兼容字段
    }),
    browser.storage.local.get("draft"),
  ]);
  // 草稿优先：popup 点外部就会关闭，未点保存的输入靠草稿恢复，避免下次打开被已存配置覆盖。
  const cfg = Object.assign({}, stored, draft || {});
  // 旧配置只有 autoSync：true→自动、false→手动，平滑迁移到 mode。
  const mode = cfg.mode || (cfg.autoSync ? "auto" : "manual");
  $("serverUrl").value = cfg.serverUrl;
  $("token").value = cfg.token;
  $("interval").value = String(cfg.interval);
  $("mode").value = mode;
  applyMode();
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

// 同步方式联动：只有「自动」时同步时间可选，否则置灰禁用。
function applyMode() {
  const auto = $("mode").value === "auto";
  $("interval").disabled = !auto;
  $("intervalWrap").classList.toggle("disabled", !auto);
}

async function renderStatus() {
  const data = await browser.storage.local.get("lastSync");
  const s = data.lastSync;
  const el = $("status");
  if (!s) {
    el.className = "status";
    el.textContent = "尚未同步。";
    return;
  }
  const when = new Date(s.at).toLocaleString("zh-CN", { hour12: false });
  if (s.ok) {
    el.className = "status ok";
    el.innerHTML = `<div class="t">${when} · ${s.reason === "alarm" ? "定时" : "手动"}同步</div>` +
      `新增 ${s.created} · 更新 ${s.updated} · 删除 ${s.deleted}` +
      (s.backup ? `<div class="t">已生成备份 ${s.backup}</div>` : "<div class=\"t\">无变更，未生成备份</div>");
  } else {
    el.className = "status err";
    el.innerHTML = `<div class="t">${when} 同步失败</div>${escapeHtml(s.error || "")}`;
  }
  if (s.tokenExpired) clearExpiredTokenField();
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

// 草稿：输入即写 storage，popup 被关掉重开后还能恢复未保存的内容。
const draftFields = ["serverUrl", "token", "interval", "mode"];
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
  const mode = $("mode").value;
  const cfg = {
    serverUrl: $("serverUrl").value.trim().replace(/\/+$/, ""),
    token: $("token").value.trim(),
    interval: Number($("interval").value),
    mode: mode,
    // 后台仍按 autoSync 决定是否挂 alarm，与 mode 保持同步。
    autoSync: mode === "auto",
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
  const when = new Date(s.at || Date.now()).toLocaleString("zh-CN", { hour12: false });
  if (s.ok) {
    el.className = "status ok";
    el.innerHTML = `<div class="t">${when} · ${s.reason === "alarm" ? "定时" : "手动"}同步</div>` +
      `新增 ${s.created} · 更新 ${s.updated} · 删除 ${s.deleted}` +
      (s.backup ? `<div class="t">已生成备份 ${s.backup}</div>` : "<div class=\"t\">无变更，未生成备份</div>");
  } else if (s.skipped === "busy") {
    el.className = "status";
    el.textContent = "上一次同步还在进行中，请稍候。";
  } else {
    el.className = "status err";
    el.innerHTML = `<div class="t">${when} 同步失败</div>${escapeHtml(s.error || "")}`;
  }
  if (s.tokenExpired) clearExpiredTokenField();
}

$("mode").addEventListener("change", applyMode);
$("save").addEventListener("click", save);
$("syncNow").addEventListener("click", syncNow);
load();
