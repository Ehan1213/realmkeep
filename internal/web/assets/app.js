(function () {
  "use strict";

  function bindLogStream() {
    var el = document.querySelector("[data-sse-logs]");
    if (!el || typeof EventSource === "undefined") {
      return;
    }
    var url = el.getAttribute("data-sse-logs");
    var es = new EventSource(url);
    es.addEventListener("log", function (ev) {
      if (el.textContent === "Waiting for logs...") {
        el.textContent = "";
      }
      el.textContent += ev.data + "\n";
      el.scrollTop = el.scrollHeight;
    });
    es.onerror = function () {
      // Keep rendered output if stream closes on stopped container.
    };
  }

  function bindDashboardEvents() {
    var marker = document.querySelector("[data-sse-dashboard]");
    if (!marker || typeof EventSource === "undefined") {
      return;
    }
    var es = new EventSource("/events");
    es.addEventListener("status", function (ev) {
      try {
        var data = JSON.parse(ev.data);
        if (data && Array.isArray(data.instances)) {
          data.instances.forEach(function (inst) {
            var badge = document.querySelector('[data-inst-status="' + inst.id + '"]');
            if (badge) {
              badge.textContent = inst.status;
              badge.className = "badge " + inst.status;
            }
            var players = document.querySelector('[data-inst-players="' + inst.id + '"]');
            if (players && typeof inst.online_players === "number") {
              players.textContent = inst.online_players + (inst.max_players > 0 ? " / " + inst.max_players : "");
            }
          });
        }
        var ramText = document.querySelector("[data-host-ram-text]");
        if (ramText && data && typeof data.ram_used_mb === "number" && typeof data.ram_total_mb === "number") {
          ramText.textContent = data.ram_used_mb + " / " + data.ram_total_mb + " MB";
        }
      } catch (_e) {
        // Ignore malformed tick payloads.
      }
    });
  }

  function bindProvisionStream() {
    var box = document.querySelector("[data-sse-provision]");
    if (!box || typeof EventSource === "undefined") {
      return;
    }
    var url = box.getAttribute("data-sse-provision");
    var es = new EventSource(url);
    es.addEventListener("output", function (ev) {
      box.textContent += ev.data + "\n";
      box.scrollTop = box.scrollHeight;
    });
    es.addEventListener("done", function () {
      es.close();
    });
  }

  document.addEventListener("DOMContentLoaded", function () {
    bindLogStream();
    bindDashboardEvents();
    bindProvisionStream();
  });
})();
