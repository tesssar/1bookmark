// 1bookmark 书签管理界面的交互。原生 JavaScript，无框架、无构建。
// 写操作统一走 POST /manage/action，成功后整页刷新，状态永远以服务端为准。

(function () {
  "use strict";

  var root = document.getElementById("manage");
  if (!root) return;

  var grid = document.getElementById("grid");
  var toolbar = document.getElementById("toolbar");
  var sheet = document.getElementById("sheet");
  var sheetForm = document.getElementById("sheet-form");
  var sheetTitle = document.getElementById("sheet-title");
  var sheetError = document.getElementById("sheet-error");
  var fieldName = document.getElementById("field-name");
  var fieldURL = document.getElementById("field-url");
  var fieldTarget = document.getElementById("field-target");
  var parentUID = root.getAttribute("data-parent") || "";

  var sheetSubmit = null; // 当前弹窗提交时要执行的动作

  function tiles() {
    return grid ? Array.prototype.slice.call(grid.querySelectorAll(".manage-tile")) : [];
  }

  function selected() {
    return tiles().filter(function (t) {
      return t.classList.contains("selected");
    });
  }

  function setSelected(tile, on) {
    tile.classList.toggle("selected", on);
    var check = tile.querySelector(".check");
    if (check) check.setAttribute("aria-pressed", on ? "true" : "false");
  }

  function refreshToolbar() {
    var sel = selected();
    var one = sel.length === 1;
    var kind = one ? sel[0].getAttribute("data-kind") : "";
    var acts = toolbar.querySelectorAll("button[data-act]");
    Array.prototype.forEach.call(acts, function (btn) {
      var act = btn.getAttribute("data-act");
      switch (act) {
        case "new-folder":
        case "new-link":
          btn.disabled = false;
          break;
        case "enter":
          btn.disabled = !(one && kind === "folder");
          break;
        case "edit":
          btn.disabled = !(one && kind === "link");
          break;
        case "rename":
          btn.disabled = !one;
          break;
        case "up":
        case "down":
          btn.disabled = !one;
          break;
        case "move":
        case "delete":
          btn.disabled = sel.length === 0;
          break;
      }
    });
  }

  function toggle(tile) {
    setSelected(tile, !tile.classList.contains("selected"));
    refreshToolbar();
  }

  // ---------- 与服务端通信 ----------

  function post(fields) {
    var body = new URLSearchParams();
    Object.keys(fields).forEach(function (k) {
      var v = fields[k];
      if (Array.isArray(v)) {
        v.forEach(function (item) {
          body.append(k, item);
        });
      } else {
        body.append(k, v);
      }
    });
    return fetch("/manage/action", {
      method: "POST",
      headers: { "Content-Type": "application/x-www-form-urlencoded" },
      body: body.toString()
    }).then(function (res) {
      return res.json().catch(function () {
        return { ok: false, error: "服务端返回了无法解析的内容。" };
      });
    });
  }

  function fail(msg) {
    window.alert(msg || "操作失败，请稍后重试。");
  }

  function reload() {
    window.location.reload();
  }

  function send(fields) {
    return post(fields).then(function (data) {
      if (!data || !data.ok) {
        throw new Error((data && data.error) || "操作失败");
      }
      reload();
    });
  }

  // ---------- 弹窗 ----------

  function openSheet(title, opts) {
    sheetTitle.textContent = title;
    sheetError.hidden = true;
    fieldName.hidden = !opts.name;
    fieldURL.hidden = !opts.url;
    fieldTarget.hidden = !opts.target;
    sheetForm.elements.name.value = opts.nameValue || "";
    sheetForm.elements.url.value = opts.urlValue || "";
    sheetForm.elements.name.required = !!opts.name;
    sheetForm.elements.url.required = !!opts.url;
    sheetSubmit = opts.onSubmit;
    sheet.hidden = false;
    var first = opts.name ? sheetForm.elements.name : fieldTarget.querySelector("select");
    if (first) first.focus();
  }

  function closeSheet() {
    sheet.hidden = true;
    sheetSubmit = null;
  }

  document.getElementById("sheet-cancel").addEventListener("click", closeSheet);
  sheet.addEventListener("click", function (ev) {
    if (ev.target === sheet) closeSheet();
  });
  document.addEventListener("keydown", function (ev) {
    if (ev.key === "Escape" && !sheet.hidden) closeSheet();
  });

  sheetForm.addEventListener("submit", function (ev) {
    ev.preventDefault();
    if (!sheetSubmit) return;
    var p;
    try {
      p = sheetSubmit();
    } catch (err) {
      sheetError.textContent = err.message;
      sheetError.hidden = false;
      return;
    }
    Promise.resolve(p).then(closeSheet, function (err) {
      sheetError.textContent = err.message || "操作失败";
      sheetError.hidden = false;
    });
  });

  // ---------- 选择 ----------

  if (grid) {
    grid.addEventListener("click", function (ev) {
      var tile = ev.target.closest(".manage-tile");
      if (!tile) return;
      toggle(tile);
    });
  }

  // ---------- 排序：拖拽 + 上移下移 ----------

  var dragging = null;

  function currentOrder() {
    return tiles().map(function (t) {
      return t.getAttribute("data-uid");
    });
  }

  function commitOrder() {
    return send({ op: "order", parent: parentUID, uid: currentOrder() });
  }

  function moveBy(delta) {
    var sel = selected();
    if (sel.length !== 1) return;
    var tile = sel[0];
    var list = tiles();
    var idx = list.indexOf(tile);
    var target = idx + delta;
    if (target < 0 || target >= list.length) return;
    if (delta < 0) {
      grid.insertBefore(tile, list[target]);
    } else {
      grid.insertBefore(list[target], tile);
    }
    commitOrder().catch(fail);
  }

  if (grid) {
    grid.addEventListener("dragstart", function (ev) {
      var tile = ev.target.closest(".manage-tile");
      if (!tile) return;
      dragging = tile;
      tile.classList.add("dragging");
      if (ev.dataTransfer) {
        ev.dataTransfer.effectAllowed = "move";
        ev.dataTransfer.setData("text/plain", tile.getAttribute("data-uid") || "");
      }
    });

    grid.addEventListener("dragover", function (ev) {
      if (!dragging) return;
      ev.preventDefault();
      var over = ev.target.closest(".manage-tile");
      tiles().forEach(function (t) {
        t.classList.toggle("drop-before", t === over && over !== dragging);
      });
    });

    grid.addEventListener("drop", function (ev) {
      if (!dragging) return;
      ev.preventDefault();
      var over = ev.target.closest(".manage-tile");
      tiles().forEach(function (t) {
        t.classList.remove("drop-before");
      });
      if (over && over !== dragging) {
        var list = tiles();
        if (list.indexOf(over) > list.indexOf(dragging)) {
          grid.insertBefore(dragging, over.nextSibling);
        } else {
          grid.insertBefore(dragging, over);
        }
        commitOrder().catch(fail);
      }
      dragging.classList.remove("dragging");
      dragging = null;
    });

    grid.addEventListener("dragend", function () {
      tiles().forEach(function (t) {
        t.classList.remove("drop-before", "dragging");
      });
      dragging = null;
    });
  }

  // ---------- 工具条动作 ----------

  function uidsOf(list) {
    return list.map(function (t) {
      return t.getAttribute("data-uid");
    });
  }

  function requireOne() {
    var sel = selected();
    if (sel.length !== 1) {
      fail("请先只选中一项。");
      return null;
    }
    return sel[0];
  }

  var actions = {
    "new-folder": function () {
      openSheet("新建文件夹", {
        name: true,
        onSubmit: function () {
          return send({
            op: "create",
            kind: "folder",
            parent: parentUID,
            name: sheetForm.elements.name.value
          });
        }
      });
    },

    "new-link": function () {
      openSheet("新建书签", {
        name: true,
        url: true,
        onSubmit: function () {
          return send({
            op: "create",
            kind: "link",
            parent: parentUID,
            name: sheetForm.elements.name.value,
            url: sheetForm.elements.url.value
          });
        }
      });
    },

    enter: function () {
      var tile = requireOne();
      if (!tile || tile.getAttribute("data-kind") !== "folder") return;
      window.location.href = "/manage/f/" + tile.getAttribute("data-uid");
    },

    rename: function () {
      var tile = requireOne();
      if (!tile) return;
      var uid = tile.getAttribute("data-uid");
      openSheet("重命名", {
        name: true,
        nameValue: tile.getAttribute("data-name") || "",
        onSubmit: function () {
          return send({ op: "rename", uid: uid, name: sheetForm.elements.name.value });
        }
      });
    },

    edit: function () {
      var tile = requireOne();
      if (!tile || tile.getAttribute("data-kind") !== "link") return;
      var uid = tile.getAttribute("data-uid");
      openSheet("修改书签", {
        name: true,
        url: true,
        nameValue: tile.getAttribute("data-name") || "",
        urlValue: tile.getAttribute("data-url") || "",
        onSubmit: function () {
          return send({
            op: "update",
            uid: uid,
            name: sheetForm.elements.name.value,
            url: sheetForm.elements.url.value
          });
        }
      });
    },

    up: function () {
      moveBy(-1);
    },

    down: function () {
      moveBy(1);
    },

    move: function () {
      var uids = uidsOf(selected());
      if (uids.length === 0) return;
      fetch("/manage/targets?exclude=" + encodeURIComponent(uids.join(",")))
        .then(function (res) {
          return res.json();
        })
        .then(function (data) {
          if (!data || !data.ok) throw new Error((data && data.error) || "读取文件夹失败");
          var sel = fieldTarget.querySelector("select");
          sel.innerHTML = "";
          data.targets.forEach(function (t) {
            var opt = document.createElement("option");
            opt.value = t.uid;
            opt.textContent = t.path;
            sel.appendChild(opt);
          });
          openSheet("移动到", {
            target: true,
            onSubmit: function () {
              return send({ op: "move", uid: uids, target: sel.value });
            }
          });
        })
        .catch(function (err) {
          fail(err.message);
        });
    },

    delete: function () {
      var sel = selected();
      if (sel.length === 0) return;
      var folders = sel.filter(function (t) {
        return t.getAttribute("data-kind") === "folder";
      }).length;
      var msg = "确定删除选中的 " + sel.length + " 项？";
      if (folders > 0) msg += "\n其中的文件夹连同里面的全部内容一起删除。";
      if (!window.confirm(msg)) return;
      send({ op: "delete", uid: uidsOf(sel) }).catch(fail);
    }
  };

  toolbar.addEventListener("click", function (ev) {
    var btn = ev.target.closest("button[data-act]");
    if (!btn || btn.disabled) return;
    var fn = actions[btn.getAttribute("data-act")];
    if (fn) fn();
  });

  refreshToolbar();
})();
