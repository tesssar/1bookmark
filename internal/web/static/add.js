// 图标墙上的「新增书签」弹窗。原生 <dialog>，无框架、无构建。
// 没有 JS 时按钮不工作，所以这里同时保证：表单本身是普通 POST，弹窗只是增强。
(function () {
  "use strict";

  var open = document.getElementById("add-open");
  var sheet = document.getElementById("add-sheet");
  var cancel = document.getElementById("add-cancel");
  var urlField = document.getElementById("add-url");
  var titleField = document.getElementById("add-title-input");
  var parentField = document.getElementById("add-parent");
  // 页面渲染时「保存到」默认选中当前层；记下来，关窗后恢复，
  // 不能交给 form.reset()——它会把下拉重置到第一项（根层）。
  var defaultParent = parentField ? parentField.value : "";

  if (!open || !sheet) {
    return;
  }

  // 老浏览器没有 <dialog>：直接跳到设置页，至少不会卡在这里。
  if (typeof sheet.showModal !== "function") {
    open.addEventListener("click", function () {
      window.location.href = "/settings";
    });
    return;
  }

  open.addEventListener("click", function () {
    sheet.showModal();
    if (urlField) {
      urlField.focus();
    }
  });

  if (cancel) {
    cancel.addEventListener("click", function () {
      sheet.close();
    });
  }

  // 点弹窗外面的遮罩关闭：<dialog> 本身铺满全屏，所以点在 dialog 上但不在卡片上就算外面。
  sheet.addEventListener("click", function (e) {
    if (e.target === sheet) {
      sheet.close();
    }
  });

  // 提交后清空，避免下次打开还留着上一次的内容；「保存到」回到当前层。
  sheet.addEventListener("close", function () {
    if (urlField) {
      urlField.value = "";
    }
    if (titleField) {
      titleField.value = "";
    }
    if (parentField) {
      parentField.value = defaultParent;
    }
  });
})();
