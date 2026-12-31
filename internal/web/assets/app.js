(function () {
  "use strict";

  function formatMB(mb) {
    if (typeof mb !== "number" || isNaN(mb) || mb <= 0) {
      return "0 MB";
    }
    if (mb >= 1024) {
      if (mb % 1024 === 0) {
        return (mb / 1024) + " GB";
      }
      var gb = mb / 1024;
      if (mb % 256 === 0) {
        return gb.toFixed(2).replace(/\.?0+$/, "") + " GB";
      }
      return gb.toFixed(1) + " GB";
    }
    return Math.round(mb) + " MB";
  }

  function formatBytes(b) {
    if (typeof b !== "number" || isNaN(b) || b <= 0) {
      return "0 B";
    }
    if (b < 1024) {
      return Math.round(b) + " B";
    }
    if (b < 1024 * 1024) {
      return (b / 1024).toFixed(1) + " KB";
    }
    if (b < 1024 * 1024 * 1024) {
      return (b / (1024 * 1024)).toFixed(1) + " MB";
    }
    return (b / (1024 * 1024 * 1024)).toFixed(1) + " GB";
  }

  function bindLogStream() {
    var el = document.querySelector("[data-sse-logs]");
    if (!el || typeof EventSource === "undefined") {
      return;
    }

    var viewer = el.closest("[data-log-viewer]");
    var statusEl = viewer ? viewer.querySelector("[data-log-status]") : null;
    var filterInput = viewer ? viewer.querySelector("[data-log-filter]") : null;
    var pauseBtn = viewer ? viewer.querySelector("[data-log-pause]") : null;
    var downloadBtn = viewer ? viewer.querySelector("[data-log-download]") : null;
    var clearBtn = viewer ? viewer.querySelector("[data-log-clear]") : null;

    var paused = false;
    var lines = [];
    var initial = el.textContent || "";
    if (initial && initial !== "Waiting for logs...") {
      lines = initial.replace(/\n$/, "").split("\n");
    }

    function setLogStatus(text, cls) {
      if (!statusEl) {
        return;
      }
      statusEl.textContent = text;
      statusEl.className = "badge " + cls;
    }

    function renderLines() {
      var q = filterInput ? filterInput.value.trim().toLowerCase() : "";
      var filtered = q
        ? lines.filter(function (ln) {
            return ln.toLowerCase().indexOf(q) >= 0;
          })
        : lines;
      el.textContent = filtered.length > 0 ? filtered.join("\n") + "\n" : "";
      if (!paused) {
        el.scrollTop = el.scrollHeight;
      }
    }

    if (filterInput) {
      filterInput.addEventListener("input", renderLines);
    }

    if (pauseBtn) {
      pauseBtn.addEventListener("click", function () {
        paused = !paused;
        pauseBtn.textContent = paused ? "Resume" : "Pause";
        if (!paused) {
          el.scrollTop = el.scrollHeight;
        }
      });
    }

    if (clearBtn) {
      clearBtn.addEventListener("click", function () {
        lines = [];
        el.textContent = "";
      });
    }

    if (downloadBtn) {
      downloadBtn.addEventListener("click", function () {
        var filename = downloadBtn.getAttribute("data-log-download") || "server.log";
        var content = lines.join("\n") + (lines.length ? "\n" : "");
        var blob = new Blob([content], { type: "text/plain;charset=utf-8" });
        var a = document.createElement("a");
        a.href = URL.createObjectURL(blob);
        a.download = filename;
        document.body.appendChild(a);
        a.click();
        setTimeout(function () {
          URL.revokeObjectURL(a.href);
          a.remove();
        }, 0);
      });
    }

    var url = el.getAttribute("data-sse-logs");
    var es = new EventSource(url);
    es.onopen = function () {
      setLogStatus("Live", "ok");
    };
    es.addEventListener("log", function (ev) {
      setLogStatus("Live", "ok");
      lines.push(ev.data);
      if (lines.length > 5000) {
        lines.shift();
      }
      var q = filterInput ? filterInput.value.trim().toLowerCase() : "";
      if (!q || ev.data.toLowerCase().indexOf(q) >= 0) {
        if (el.textContent === "Waiting for logs...") {
          el.textContent = "";
        }
        el.textContent += ev.data + "\n";
        if (!paused) {
          el.scrollTop = el.scrollHeight;
        }
      }
    });
    es.addEventListener("end", function () {
      setLogStatus("Disconnected", "warn");
    });
    es.onerror = function () {
      setLogStatus("Disconnected", "warn");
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
            var instRam = document.querySelector('[data-inst-ram="' + inst.id + '"]');
            if (instRam && typeof inst.ram_reservation_mb === "number") {
              var limitPart = typeof inst.ram_limit_mb === "number" ? " (limit " + formatMB(inst.ram_limit_mb) + ")" : "";
              if (typeof inst.ram_usage_mb === "number" && (inst.ram_usage_mb > 0 || inst.status === "running")) {
                instRam.textContent = formatMB(inst.ram_usage_mb) + " / " + formatMB(inst.ram_reservation_mb) + " reserved" + limitPart;
              } else {
                instRam.textContent = formatMB(inst.ram_reservation_mb) + " reserved" + limitPart;
              }
            }
            var updateBadge = document.querySelector('[data-inst-update="' + inst.id + '"]');
            if (updateBadge) {
              updateBadge.hidden = !inst.update_available;
            }
          });
        }
        var ramText = document.querySelector("[data-host-ram-text]");
        if (ramText && data && typeof data.ram_used_mb === "number" && typeof data.ram_total_mb === "number") {
          var usableSuffix = typeof data.usable_ram_mb === "number" ? " (Usable: " + formatMB(data.usable_ram_mb) + ")" : "";
          ramText.textContent = formatMB(data.ram_used_mb) + " / " + formatMB(data.ram_total_mb) + usableSuffix;
        }
        var ramBar = document.querySelector("[data-host-ram-bar]");
        if (ramBar && data && typeof data.ram_percent === "number") {
          ramBar.style.width = data.ram_percent + "%";
          ramBar.className = data.ram_percent >= 85 ? "warn" : "";
        }
        var diskText = document.querySelector("[data-host-disk-text]");
        if (diskText && data && typeof data.data_disk_summary === "string" && data.data_disk_summary !== "") {
          diskText.textContent = data.data_disk_summary;
        }
        var diskBar = document.querySelector("[data-host-disk-bar]");
        if (diskBar && data && typeof data.data_disk_percent === "number") {
          diskBar.style.width = data.data_disk_percent + "%";
          diskBar.className = data.data_disk_percent >= 85 ? "warn" : "";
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
      if (ev.trace_id) {
        tdTrace.textContent = ev.trace_id + " ";
        var cBtn = document.createElement("button");
        cBtn.type = "button";
        cBtn.className = "btn sm copy-btn";
        cBtn.setAttribute("data-copy", ev.trace_id);
        cBtn.setAttribute("aria-label", "Copy trace ID");
        cBtn.textContent = "Copy";
        tdTrace.appendChild(cBtn);
      } else {
        tdTrace.textContent = "—";
      }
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

  function bindMemoryControls() {
    var controls = document.querySelectorAll("[data-memory-control]");
    for (var i = 0; i < controls.length; i++) {
      (function (ctrl) {
        var input = ctrl.querySelector('input[name="memory_value"]');
        var unitSel = ctrl.querySelector('select[name="memory_unit"]');
        var warnEl = ctrl.querySelector("[data-mem-warning]");
        var usableMB = parseFloat(ctrl.getAttribute("data-usable-ram-mb") || "0") || 0;
        var chips = ctrl.querySelectorAll("[data-mem-preset]");

        function currentMB() {
          if (!input) {
            return 0;
          }
          var v = parseFloat(input.value);
          if (isNaN(v) || v <= 0) {
            return 0;
          }
          var u = unitSel ? unitSel.value.toUpperCase() : "MB";
          return u === "GB" || u === "GIB" ? Math.round(v * 1024) : Math.round(v);
        }

        function updateHeadroom() {
          if (!warnEl || usableMB <= 0) {
            return;
          }
          var mb = currentMB();
          if (mb > usableMB) {
            warnEl.textContent = "Exceeds usable host RAM (" + formatMB(usableMB) + "). Server may fail to start or trigger OOM.";
            warnEl.hidden = false;
          } else {
            warnEl.textContent = "";
            warnEl.hidden = true;
          }
        }

        if (input) {
          input.addEventListener("input", updateHeadroom);
        }
        if (unitSel) {
          unitSel.addEventListener("change", updateHeadroom);
        }

        for (var j = 0; j < chips.length; j++) {
          (function (chip) {
            chip.addEventListener("click", function () {
              var val = chip.getAttribute("data-mem-preset");
              var unit = chip.getAttribute("data-mem-unit") || "GB";
              if (input && val) {
                input.value = val;
              }
              if (unitSel) {
                unitSel.value = unit;
              }
              updateHeadroom();
            });
          })(chips[j]);
        }

        updateHeadroom();
      })(controls[i]);
    }
  }

  function bindConfirmations() {
    document.addEventListener("submit", function (ev) {
      var form = ev.target;
      if (!form || !form.getAttribute) {
        return;
      }
      var msg = form.getAttribute("data-confirm");
      if (msg && !window.confirm(msg)) {
        ev.preventDefault();
      }
    }, true);

    document.addEventListener("click", function (ev) {
      var target = ev.target.closest ? ev.target.closest("[data-open-dialog], [data-close-dialog], button[data-confirm], a[data-confirm]") : null;
      if (!target) {
        return;
      }
      if (target.hasAttribute("data-confirm") && target.tagName !== "FORM") {
        var msg = target.getAttribute("data-confirm");
        if (msg && !window.confirm(msg)) {
          ev.preventDefault();
          return;
        }
      }
      var openId = target.getAttribute("data-open-dialog");
      if (openId) {
        var dlg = document.getElementById(openId);
        if (dlg && typeof dlg.showModal === "function") {
          dlg.showModal();
        }
      }
      var closeId = target.getAttribute("data-close-dialog");
      if (closeId) {
        var closeDlg = document.getElementById(closeId);
        if (closeDlg && typeof closeDlg.close === "function") {
          closeDlg.close();
        }
      }
    });
  }

  function bindLoadingButtons() {
    document.addEventListener("submit", function (ev) {
      if (ev.defaultPrevented) {
        return;
      }
      var form = ev.target;
      if (!form || !form.querySelectorAll) {
        return;
      }
      var method = (form.getAttribute("method") || "get").toLowerCase();
      if (method !== "post") {
        return;
      }
      var submitter = ev.submitter || form.querySelector('button[type="submit"], input[type="submit"]');
      if (submitter && !submitter.disabled) {
        setTimeout(function () {
          submitter.disabled = true;
          if (submitter.tagName === "BUTTON") {
            submitter.dataset.origText = submitter.textContent;
            submitter.textContent = "Working…";
          }
        }, 0);
      }
    });
  }

  function copyText(text, btn) {
    function flashCopied() {
      if (!btn) {
        return;
      }
      var orig = btn.dataset.origLabel || btn.textContent;
      btn.dataset.origLabel = orig;
      btn.textContent = "Copied!";
      clearTimeout(btn._copyTimer);
      btn._copyTimer = setTimeout(function () {
        btn.textContent = orig;
      }, 1500);
    }

    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(flashCopied).catch(function () {
        fallbackCopy(text, flashCopied);
      });
    } else {
      fallbackCopy(text, flashCopied);
    }
  }

  function fallbackCopy(text, done) {
    var ta = document.createElement("textarea");
    ta.value = text;
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.select();
    try {
      document.execCommand("copy");
      done();
    } catch (_e) {
      // Ignore copy failure.
    }
    ta.remove();
  }

  function bindCopyButtons() {
    document.addEventListener("click", function (ev) {
      var btn = ev.target.closest ? ev.target.closest("[data-copy], [data-copy-target]") : null;
      if (!btn) {
        return;
      }
      var direct = btn.getAttribute("data-copy");
      if (direct !== null) {
        copyText(direct, btn);
        return;
      }
      var targetId = btn.getAttribute("data-copy-target");
      if (targetId) {
        var target = document.getElementById(targetId);
        if (target) {
          copyText(target.textContent || "", btn);
        }
      }
    });
  }

  function bindAlerts() {
    document.addEventListener("click", function (ev) {
      var btn = ev.target.closest ? ev.target.closest("[data-dismiss-alert]") : null;
      if (!btn) {
        return;
      }
      var alert = btn.closest(".alert");
      if (alert) {
        alert.remove();
      }
    });

    var autoAlerts = document.querySelectorAll('.alert.ok[data-auto-dismiss="true"]');
    for (var i = 0; i < autoAlerts.length; i++) {
      (function (alert) {
        setTimeout(function () {
          if (alert.parentNode) {
            alert.remove();
          }
        }, 6000);
      })(autoAlerts[i]);
    }
  }

  function bindDropzones() {
    var zones = document.querySelectorAll(".dropzone");
    for (var i = 0; i < zones.length; i++) {
      (function (zone) {
        var input = zone.querySelector('input[type="file"]');
        if (!input) {
          return;
        }
        var statusEl = zone.querySelector(".dropzone-status");
        var updateStatus = function () {
          if (!statusEl) {
            return;
          }
          if (input.files && input.files.length > 0) {
            var f = input.files[0];
            statusEl.textContent = "Selected: " + f.name + " (" + formatBytes(f.size) + ")";
          } else {
            statusEl.textContent = "";
          }
        };
        input.addEventListener("change", updateStatus);

        var highlight = function (on) {
          if (on) {
            zone.classList.add("dragover");
          } else {
            zone.classList.remove("dragover");
          }
        };
        zone.addEventListener("dragenter", function (ev) {
          ev.preventDefault();
          highlight(true);
        });
        zone.addEventListener("dragover", function (ev) {
          ev.preventDefault();
          highlight(true);
        });
        zone.addEventListener("dragleave", function (ev) {
          if (ev.target === zone || !zone.contains(ev.relatedTarget)) {
            highlight(false);
          }
        });
        zone.addEventListener("drop", function (ev) {
          ev.preventDefault();
          highlight(false);
          if (ev.dataTransfer && ev.dataTransfer.files && ev.dataTransfer.files.length > 0) {
            input.files = ev.dataTransfer.files;
            input.dispatchEvent(new Event("change", { bubbles: true }));
          }
        });
      })(zones[i]);
    }
  }

  document.addEventListener("DOMContentLoaded", function () {
    bindLogStream();
    bindDashboardEvents();
    bindProvisionStream();
    bindTraceStream();
    bindMemoryControls();
    bindConfirmations();
    bindLoadingButtons();
    bindCopyButtons();
    bindAlerts();
    bindDropzones();
  });
})();
