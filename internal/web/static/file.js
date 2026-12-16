// 「选择文件」按钮：真按钮包住隐藏的 input，这里只负责把选中的文件名显示出来。
// 原生 input 的「未选择任何文件」文案随浏览器语言变化，和界面其它文案不统一，
// 所以隐藏掉它，自己显示。
(function () {
  "use strict";

  var inputs = document.querySelectorAll(".file-btn input[type=file]");
  Array.prototype.forEach.call(inputs, function (input) {
    var form = input.closest("form");
    if (!form) return;
    var out = form.querySelector(".file-name");
    if (!out) return;

    input.addEventListener("change", function () {
      if (!input.files || input.files.length === 0) {
        out.textContent = "未选择任何文件";
        return;
      }
      out.textContent =
        input.files.length === 1 ? input.files[0].name : "已选择 " + input.files.length + " 个文件";
    });
  });
})();
