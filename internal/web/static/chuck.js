// chuck's one script. Every page works without it: it asks before a form
// marked data-confirm is sent, keeps a question's Something else box and
// its choices in step, refreshes a page marked data-refresh every
// that many seconds unless the reader is in the middle of something, and
// keeps the light or dark choice made with the header's switch.
(function () {
  var root = document.documentElement;
  var saved = null;
  try { saved = window.localStorage.getItem("chuck-theme"); } catch (e) {}
  if (saved === "light" || saved === "dark") {
    root.setAttribute("data-theme", saved);
  }
  document.addEventListener("submit", function (e) {
    var msg = e.target.getAttribute("data-confirm");
    if (msg && !window.confirm(msg)) {
      e.preventDefault();
    }
  });
  // Typing under a question picks its Something else, and tapping any
  // other choice there empties the box, so what is sent is what the form
  // shows picked (#163). Without the script typed words win.
  document.addEventListener("change", function (e) {
    var t = e.target;
    if (!t || t.type !== "radio" || t.value === "other" || !t.checked || !t.form) {
      return;
    }
    var boxes = t.form.querySelectorAll("input[data-other]");
    for (var i = 0; i < boxes.length; i++) {
      if (boxes[i].getAttribute("data-other") === t.name) {
        boxes[i].value = "";
      }
    }
  });
  document.addEventListener("input", function (e) {
    var name = e.target.getAttribute && e.target.getAttribute("data-other");
    if (!name || !e.target.value) {
      return;
    }
    var form = e.target.form;
    var radios = form ? form.querySelectorAll("input[type=radio]") : [];
    for (var i = 0; i < radios.length; i++) {
      if (radios[i].name === name && radios[i].value === "other") {
        radios[i].checked = true;
      }
    }
  });
  document.addEventListener("DOMContentLoaded", function () {
    var toggle = document.querySelector("[data-theme-toggle]");
    if (toggle) {
      toggle.hidden = false;
      toggle.addEventListener("click", function () {
        var dark = root.getAttribute("data-theme") === "dark" ||
          (!root.getAttribute("data-theme") && window.matchMedia("(prefers-color-scheme: dark)").matches);
        var next = dark ? "light" : "dark";
        root.setAttribute("data-theme", next);
        try { window.localStorage.setItem("chuck-theme", next); } catch (e) {}
      });
    }
    var secs = parseInt(document.body.getAttribute("data-refresh") || "", 10);
    if (!(secs > 0)) {
      return;
    }
    // A reload would close what the reader opened or lose what they
    // typed, so it waits until they are done.
    var busy = function () {
      var a = document.activeElement;
      if (a && (a.tagName === "INPUT" || a.tagName === "TEXTAREA" || a.tagName === "SELECT")) {
        return true;
      }
      if (document.querySelector("main details[open]")) {
        return true;
      }
      var fields = document.querySelectorAll("main textarea, main input[type=text]");
      for (var i = 0; i < fields.length; i++) {
        if (fields[i].value) {
          return true;
        }
      }
      var picks = document.querySelectorAll("main input[type=radio]");
      for (var j = 0; j < picks.length; j++) {
        if (picks[j].checked !== picks[j].defaultChecked) {
          return true;
        }
      }
      return false;
    };
    var tick = function () {
      if (busy()) {
        window.setTimeout(tick, secs * 1000);
        return;
      }
      window.location.reload();
    };
    window.setTimeout(tick, secs * 1000);
  });
})();
