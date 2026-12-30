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

  function bindTraceStream() {
    var box = document.querySelector("[data-sse-traces]");
    if (!box || typeof EventSource === "undefined") {
      return;
    }
    var tbody = box.querySelector("[data-trace-rows]");
    if (!tbody) {
      return;
    }
    var statusEl = document.getElementById("trace-stream-status");
    var baseUrl = box.getAttribute("data-sse-traces");
    var lastId = parseInt(box.getAttribute("data-last-trace-id") || "0", 10) || 0;
    var url = baseUrl;
    if (lastId > 0) {
      url += (url.indexOf("?") >= 0 ? "&" : "?") + "since_id=" + encodeURIComponent(String(lastId));
    }

    var seen = {};
    var existingRows = tbody.querySelectorAll("tr[data-trace-seq]");
    for (var i = 0; i < existingRows.length; i++) {
      var seq = existingRows[i].getAttribute("data-trace-seq");
      if (seq) {
        seen[seq] = true;
      }
    }

    function setStatus(text, cls) {
      if (!statusEl) {
        return;
      }
      statusEl.textContent = text;
      statusEl.className = "badge " + cls;
    }

    function levelBadgeClass(level) {
      switch ((level || "").toLowerCase()) {
        case "error":
          return "badge bad";
        case "warn":
        case "warning":
          return "badge warn";
        case "debug":
          return "badge";
        default:
          return "badge info";
      }
    }

    function formatTimeUTC(ts) {
      if (!ts) {
        return "—";
      }
      var d = new Date(ts);
      if (isNaN(d.getTime())) {
        return ts;
      }
      var pad = function (n, w) {
        var s = String(n);
        while (s.length < w) {
          s = "0" + s;
        }
        return s;
      };
      return pad(d.getUTCHours(), 2) + ":" + pad(d.getUTCMinutes(), 2) + ":" + pad(d.getUTCSeconds(), 2) + "." + pad(d.getUTCMilliseconds(), 3);
    }

    function appendEvent(ev) {
      if (!ev) {
        return;
      }
      if (ev.id && seen[String(ev.id)]) {
        return;
      }
      if (ev.id) {
        seen[String(ev.id)] = true;
      }

      var emptyRow = tbody.querySelector("[data-trace-empty]");
      if (emptyRow) {
        emptyRow.remove();
      }

      var wasAtBottom = (box.scrollHeight - box.scrollTop - box.clientHeight) < 60;

      var tr = document.createElement("tr");
      if (ev.id) {
        tr.setAttribute("data-trace-seq", String(ev.id));
      }

      var tdTime = document.createElement("td");
      tdTime.className = "mono muted";
      tdTime.textContent = formatTimeUTC(ev.timestamp);
      tr.appendChild(tdTime);

      var tdLevel = document.createElement("td");
      var badge = document.createElement("span");
      badge.className = levelBadgeClass(ev.level);
      badge.textContent = ev.level || "info";
      tdLevel.appendChild(badge);
      tr.appendChild(tdLevel);

      var tdSource = document.createElement("td");
      tdSource.className = "mono";
      tdSource.textContent = ev.source || "";
      tr.appendChild(tdSource);

      var tdEvent = document.createElement("td");
      tdEvent.className = "mono";
      tdEvent.textContent = ev.event || "";
      tr.appendChild(tdEvent);

      var tdTrace = document.createElement("td");
      tdTrace.className = "mono muted";
      tdTrace.textContent = ev.trace_id || "—";
      tr.appendChild(tdTrace);

      var tdMsg = document.createElement("td");
      var msgDiv = document.createElement("div");
      msgDiv.textContent = ev.message || "";
      tdMsg.appendChild(msgDiv);

      if (ev.error) {
        var errDiv = document.createElement("div");
        errDiv.className = "mono";
        errDiv.style.color = "#fca5a5";
        errDiv.style.fontSize = "0.8rem";
        errDiv.textContent = "error: " + ev.error;
        tdMsg.appendChild(errDiv);
      }

      var metaParts = [];
      if (ev.instance_id) metaParts.push("instance=" + ev.instance_id);
      if (ev.actor_id) metaParts.push("actor=" + ev.actor_id);
      if (ev.status) metaParts.push("status=" + ev.status);
      if (ev.duration_ms && ev.duration_ms > 0) metaParts.push("duration=" + ev.duration_ms + "ms");
      if (ev.fields && typeof ev.fields === "object") {
        Object.keys(ev.fields).sort().forEach(function (k) {
          metaParts.push(k + "=" + ev.fields[k]);
        });
      }
      if (metaParts.length > 0) {
        var metaDiv = document.createElement("div");
        metaDiv.className = "mono muted";
        metaDiv.style.fontSize = "0.78rem";
        metaDiv.style.marginTop = "0.2rem";
        metaDiv.textContent = metaParts.join(" ");
        tdMsg.appendChild(metaDiv);
      }

      tr.appendChild(tdMsg);
      tbody.appendChild(tr);

      while (tbody.children.length > 500) {
        tbody.removeChild(tbody.firstChild);
      }
      if (wasAtBottom) {
        box.scrollTop = box.scrollHeight;
      }
    }

    var es = new EventSource(url);
    es.onopen = function () {
      setStatus("Live", "ok");
    };
    es.addEventListener("trace", function (msg) {
      setStatus("Live", "ok");
      try {
        appendEvent(JSON.parse(msg.data));
      } catch (_e) {
        // Ignore malformed trace payloads.
      }
    });
    es.onerror = function () {
      setStatus("Reconnecting…", "warn");
    };
  }

  document.addEventListener("DOMContentLoaded", function () {
    bindLogStream();
    bindDashboardEvents();
    bindProvisionStream();
    bindTraceStream();
  });
})();
