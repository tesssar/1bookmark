// 1bookmark 同步扩展 · 弹窗逻辑

const $ = (id) => document.getElementById(id);

async function load() {
  const cfg = await chrome.storage.local.get({
    serverUrl: "",
    token: "",
    interval: 60,
    mode: null,
    autoSync: true, // 旧配置兼容字段
  });
  // 旧配置只有 autoSync：true→自动、false→手动，平滑迁移到 mode。
  const mode = cfg.mode || (cfg.autoSync ? "auto" : "manual");
  $("serverUrl").value = cfg.serverUrl;
  $("token").value = cfg.token;
  $("interval").value = String(cfg.interval);
  $("mode").value = mode;
  applyMode();
  await renderStatus();
}

// 同步方式联动：只有「自动」时同步时间可选，否则置灰禁用。
function applyMode() {
  const auto = $("mode").value === "auto";
  $("interval").disabled = !auto;
  $("intervalWrap").classList.toggle("disabled", !auto);
}

async function renderStatus() {
  const data = await chrome.storage.local.get("lastSync");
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
}

function escapeHtml(s) {
  const d = document.createElement("div");
  d.textContent = s;
  return d.innerHTML;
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
  await chrome.storage.local.set(cfg);
  // 后台 service worker 冷启动时 listener 可能还没注册，这条消息失败不应阻断保存。
  await chrome.runtime.sendMessage({ type: "config-changed" }).catch(() => {});
  $("saved").textContent = "已保存";
  setTimeout(() => ($("saved").textContent = ""), 1500);
}

async function syncNow() {
  const btn = $("syncNow");
  btn.disabled = true;
  btn.textContent = "同步中…";
  try {
    // 先保存当前输入，避免用户改了没点保存就同步；保存内部的后台消息失败已容错。
    await save();
    const res = await chrome.runtime.sendMessage({ type: "sync-now" });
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
}

$("mode").addEventListener("change", applyMode);
$("save").addEventListener("click", save);
$("syncNow").addEventListener("click", syncNow);
load();
