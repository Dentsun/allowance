// A button with data-copy="<element id>" copies that element's text. Without the clipboard API (plain http on a
// host other than localhost) it selects the text instead, so the owner can copy it by hand.
document.addEventListener("click", function (e) {
  var button = e.target.closest("[data-copy]");
  if (!button) return;
  var el = document.getElementById(button.getAttribute("data-copy"));
  if (!el) return;
  var text = el.textContent.trim();
  if (navigator.clipboard && window.isSecureContext) {
    navigator.clipboard.writeText(text).then(function () { say(button, "Copied", "Copied"); });
    return;
  }
  var range = document.createRange();
  range.selectNodeContents(el);
  var selection = window.getSelection();
  selection.removeAllRanges();
  selection.addRange(range);
  say(button, "Copy", "Selected, press Ctrl+C or Cmd+C to copy");
});

// say shows the result on the button for a moment; role="status" makes a screen reader announce it.
function say(button, label, spoken) {
  var status = document.getElementById("copy-status");
  if (!status) {
    status = document.createElement("span");
    status.id = "copy-status";
    status.setAttribute("role", "status");
    status.className = "visually-hidden";
    document.body.appendChild(status);
  }
  status.textContent = "";
  setTimeout(function () { status.textContent = spoken; }, 50);
  button.textContent = label;
  clearTimeout(button.copyTimer);
  button.copyTimer = setTimeout(function () { button.textContent = "Copy"; status.textContent = ""; }, 1500);
}
