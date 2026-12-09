// chuck's one script. Every page works without it: it only asks before a
// form marked data-confirm is sent, and refreshes a page marked
// data-refresh every that many seconds.
(function () {
  document.addEventListener("submit", function (e) {
    var msg = e.target.getAttribute("data-confirm");
    if (msg && !window.confirm(msg)) {
      e.preventDefault();
    }
  });
  var secs = parseInt(document.body.getAttribute("data-refresh") || "", 10);
  if (secs > 0) {
    window.setTimeout(function () { window.location.reload(); }, secs * 1000);
  }
})();
