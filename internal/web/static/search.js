// 搜索框实时筛选：键入过程中就在顶栏下方弹出结果，不用等回车。
// 结果由服务端渲染成 HTML 片段（/search/live），这里只负责取回与替换，
// 保证实时结果与回车后的搜索页长得一模一样。
(function () {
  "use strict";

  var form = document.querySelector(".search");
  if (!form) return;

  var input = form.querySelector("input[name=q]");
  if (!input) return;

  var panel = document.createElement("div");
  panel.className = "live glass";
  panel.hidden = true;
  form.appendChild(panel);

  var timer = null;
  var seq = 0; // 请求序号：只认最后一次发出的结果，丢弃过期响应

  function close() {
    panel.hidden = true;
    panel.innerHTML = "";
  }

  function run(q) {
    var mine = ++seq;
    fetch("/search/live?q=" + encodeURIComponent(q), {
      headers: { "X-Requested-With": "fetch" }
    })
      .then(function (res) {
        if (!res.ok) throw new Error("HTTP " + res.status);
        return res.text();
      })
      .then(function (html) {
        if (mine !== seq) return; // 已有更新的请求在路上，这次结果作废
        panel.innerHTML = html;
        panel.hidden = false;
      })
      .catch(function () {
        // 网络出错就闭嘴，回车仍能走完整的搜索页
        if (mine === seq) close();
      });
  }

  input.addEventListener("input", function () {
    var q = input.value.trim();
    window.clearTimeout(timer);
    if (q === "") {
      seq++; // 让还在路上的请求作废
      close();
      return;
    }
    // 停手 180ms 再发，避免每敲一个字都打一次请求
    timer = window.setTimeout(function () {
      run(q);
    }, 180);
  });

  // 失焦后稍等一下再关，否则点结果里的链接时面板已经消失
  form.addEventListener("focusout", function () {
    window.setTimeout(function () {
      if (!form.contains(document.activeElement)) close();
    }, 160);
  });

  form.addEventListener("focusin", function () {
    if (input.value.trim() !== "" && panel.innerHTML !== "") panel.hidden = false;
  });

  document.addEventListener("keydown", function (ev) {
    if (ev.key === "Escape") close();
  });

  // 回车照旧提交到 /search，这里不拦截
})();
