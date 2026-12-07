// A button with data-copy="<element id>" copies that element's text. Without the clipboard API (plain http on a
// host other than localhost) it selects the text instead, so the owner can copy it by hand.
document.addEventListener("click", function (e) {
  var button = e.target.closest("[data-copy]");
  if (!button) return;
  var el = document.getElementById(button.getAttribute("data-copy"));
  if (!el) return;
  var text = el.textContent.trim();
  if (navigator.clipboard && window.isSecureContext) {
    navigator.clipboard.writeText(text).then(function () { button.textContent = "Copied"; });
    return;
  }
  var range = document.createRange();
  range.selectNodeContents(el);
  var selection = window.getSelection();
  selection.removeAllRanges();
  selection.addRange(range);
});
