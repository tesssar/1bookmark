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

  // 拖拽刚结束时浏览器仍可能补一个 click，不能让它顺带切换选中状态
  var justDragged = false;

  if (grid) {
    grid.addEventListener("click", function (ev) {
      if (justDragged) {
        justDragged = false;
        return;
      }
      var tile = ev.target.closest(".manage-tile");
      if (!tile) return;
      toggle(tile);
    });
  }

  // ---------- 排序：指针拖拽 ----------

  // 用 Pointer Events 而不是 HTML5 原生拖拽：
  // 1. 原生拖拽在 iOS Safari 上根本不能用，手机上完全没法排序；
  // 2. 原生 dragover 只能表达「插到这一项之前」，拖到最后一格也只是插到它前面，
  //    用户没法把图标放到末尾 —— 这里按指针在目标格的左半 / 右半判定前 / 后，
  //    落在末尾空白处则直接追加到最后一个。

  var drag = null; // { tile, pointerId, startX, startY, active, marker }

  function currentOrder() {
    return tiles().map(function (t) {
      return t.getAttribute("data-uid");
    });
  }

  function commitOrder() {
    return send({ op: "order", parent: parentUID, uid: currentOrder() });
  }

  function clearMarkers() {
    tiles().forEach(function (t) {
      t.classList.remove("drop-before", "drop-after");
    });
    if (grid) grid.classList.remove("drop-end");
  }

  // 算出指针落点对应的放置位置：{ ref: 插到这个节点之前, end: 是否追加到末尾 }
  function placementAt(clientX, clientY) {
    var under = document.elementFromPoint(clientX, clientY);
    var over = under && under.closest ? under.closest(".manage-tile") : null;

    if (over && over !== drag.tile) {
      var box = over.getBoundingClientRect();
      var after = clientX > box.left + box.width / 2;
      return { over: over, after: after };
    }

    // 没落在任何格子上：只要还在网格范围内，就当作「放到最后」
    if (grid) {
      var g = grid.getBoundingClientRect();
      if (clientX >= g.left && clientX <= g.right && clientY >= g.top && clientY <= g.bottom) {
        return { end: true };
      }
    }
    return null;
  }

  function mark(place) {
    clearMarkers();
    if (!place) return;
    if (place.end) {
      grid.classList.add("drop-end");
    } else {
      place.over.classList.add(place.after ? "drop-after" : "drop-before");
    }
  }

  function apply(place) {
    if (!place) return;
    if (place.end) {
      grid.appendChild(drag.tile);
    } else if (place.after) {
      grid.insertBefore(drag.tile, place.over.nextSibling);
    } else {
      grid.insertBefore(drag.tile, place.over);
    }
    commitOrder().catch(fail);
  }

  if (grid) {
    grid.addEventListener("pointerdown", function (ev) {
      if (ev.button !== undefined && ev.button !== 0) return; // 只认主键 / 触摸
      var tile = ev.target.closest(".manage-tile");
      if (!tile) return;
      // 点在复选框上不算拖拽，交给 click 处理
      if (ev.target.closest(".check")) return;
      drag = {
        tile: tile,
        pointerId: ev.pointerId,
        startX: ev.clientX,
        startY: ev.clientY,
        active: false
      };
    });

    grid.addEventListener("pointermove", function (ev) {
      if (!drag || ev.pointerId !== drag.pointerId) return;

      if (!drag.active) {
        // 移动超过阈值才算拖拽，否则和「点击选中」分不开
        var dx = ev.clientX - drag.startX;
        var dy = ev.clientY - drag.startY;
        if (dx * dx + dy * dy < 64) return;
        drag.active = true;
        drag.tile.classList.add("dragging");
        if (drag.tile.setPointerCapture) {
          try {
            drag.tile.setPointerCapture(ev.pointerId);
          } catch (e) {
            /* 捕获失败不影响排序 */
          }
        }
      }

      ev.preventDefault();
      mark(placementAt(ev.clientX, ev.clientY));
    });

    function finish(ev, cancelled) {
      // 不比较 pointerId：单一指针的场景下它可能因设备 / 模拟方式不同而对不上，
      // 死守这个比较会让拖拽永远收不了尾、图标卡在半透明状态。
      if (!drag) return;
      var wasActive = drag.active;
      var tile = drag.tile;
      drag = null;

      if (!wasActive) return; // 没动起来，交给 click

      var place = cancelled ? null : placementAt(ev.clientX, ev.clientY);
      clearMarkers();
      tile.classList.remove("dragging");
      if (tile.releasePointerCapture && ev.pointerId !== undefined) {
        try {
          tile.releasePointerCapture(ev.pointerId);
        } catch (e) {
          /* 已经释放 */
        }
      }
      justDragged = true;
      window.setTimeout(function () {
        justDragged = false;
      }, 60);
      apply(place);
    }

    grid.addEventListener("pointerup", function (ev) {
      finish(ev, false);
    });
    grid.addEventListener("pointercancel", function (ev) {
      finish(ev, true);
    });

    // 兜底：指针捕获可能失败、或手指滑出网格后释放，这时 grid 收不到 pointerup。
    // 挂在 window 上保证拖拽一定能收尾、不会卡在半透明状态。
    window.addEventListener("pointerup", function (ev) {
      if (drag && drag.active) finish(ev, false);
    });
    window.addEventListener("pointercancel", function (ev) {
      if (drag) finish(ev, true);
    });
    // 有些环境只派发鼠标事件，pointerup 缺席时用 mouseup 收尾
    window.addEventListener("mouseup", function (ev) {
      if (drag && drag.active) finish(ev, false);
    });
    window.addEventListener("blur", function () {
      if (drag) {
        drag.tile.classList.remove("dragging");
        clearMarkers();
        drag = null;
      }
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

    // 「编辑」一个入口：文件夹只能改名称，书签可以同时改名称和网址。
    edit: function () {
      var tile = requireOne();
      if (!tile) return;
      var uid = tile.getAttribute("data-uid");
      var isFolder = tile.getAttribute("data-kind") === "folder";

      openSheet(isFolder ? "编辑文件夹" : "编辑书签", {
        name: true,
        url: !isFolder,
        nameValue: tile.getAttribute("data-name") || "",
        urlValue: isFolder ? "" : tile.getAttribute("data-url") || "",
        onSubmit: function () {
          if (isFolder) {
            return send({ op: "rename", uid: uid, name: sheetForm.elements.name.value });
          }
          return send({
            op: "update",
            uid: uid,
            name: sheetForm.elements.name.value,
            url: sheetForm.elements.url.value
          });
        }
      });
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
