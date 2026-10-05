// Spawnpoint status page: auto-refresh and live relative times. No framework, no external code.
// Every data-refresh seconds the current page is fetched again and its <body> replaces this one
// (keeps the scroll position, unlike a full reload); pauses while the tab is hidden. Elements with
// data-ts (unix seconds) show "in 1h 20m" / "5m ago", recomputed every second against the server's
// clock (data-now) so a wrong client clock does not matter. Absolute times are rendered by the
// server in its time zone (Europe/Berlin).
(function () {
  "use strict";
  var offset = 0; // server time minus client time, in seconds

  function syncClock() {
    var now = Number(document.body.dataset.now);
    if (now) offset = now - Date.now() / 1000;
  }

  function human(s) {
    s = Math.round(s);
    if (s < 60) return s + "s";
    if (s < 3600) return Math.floor(s / 60) + "m " + String(s % 60).padStart(2, "0") + "s";
    if (s < 172800) return Math.floor(s / 3600) + "h " + String(Math.floor(s / 60) % 60).padStart(2, "0") + "m";
    return Math.floor(s / 86400) + "d " + (Math.floor(s / 3600) % 24) + "h";
  }

  function tick() {
    var now = Date.now() / 1000 + offset;
    document.querySelectorAll("[data-ts]").forEach(function (el) {
      var ts = Number(el.dataset.ts);
      if (!ts) return;
      var d = ts - now;
      el.textContent = d >= 0 ? "in " + human(d) : human(-d) + " ago";
    });
  }

  function refresh() {
    if (document.hidden) return;
    fetch(location.href, { cache: "no-store", credentials: "same-origin" })
      .then(function (r) {
        if (!r.ok && r.status !== 503) throw new Error(String(r.status));
        return r.text();
      })
      .then(function (html) {
        var doc = new DOMParser().parseFromString(html, "text/html");
        if (!doc.body || !doc.body.dataset.now) return;
        document.title = doc.title;
        var icon = document.querySelector('link[rel="icon"]');
        var newIcon = doc.querySelector('link[rel="icon"]');
        if (icon && newIcon) icon.href = newIcon.getAttribute("href");
        document.body.replaceWith(document.adoptNode(doc.body));
        syncClock();
        tick();
      })
      .catch(function () {
        document.body.classList.add("stale");
      });
  }

  function start() {
    syncClock();
    tick();
    var every = Math.max(5, Number(document.body.dataset.refresh) || 10);
    setInterval(tick, 1000);
    setInterval(refresh, every * 1000);
    document.addEventListener("visibilitychange", function () {
      if (!document.hidden) refresh();
    });
  }

  if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", start);
  else start();
})();
