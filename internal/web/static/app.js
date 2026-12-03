(function () {
  "use strict";

  // Ask before destructive form submissions: <form data-confirm="..."> or <button data-confirm="...">.
  document.addEventListener("submit", function (e) {
    var el = e.submitter && e.submitter.getAttribute("data-confirm") ? e.submitter : e.target;
    var msg = el.getAttribute("data-confirm");
    if (msg && !window.confirm(msg)) e.preventDefault();
  });

  // Mirrors statusOf() in server.go: label, tone, pulse.
  var STATUS = {
    queued: ["Queued", "neutral", false],
    running: ["Running", "info", true],
    success: ["Succeeded", "ok", false],
    failed: ["Failed", "err", false]
  };
  function setStatus(el, s) {
    var m = STATUS[s] || [s, "neutral", false];
    el.className = "status tone-" + m[1] + (m[2] ? " pulse" : "");
    var label = el.querySelector(".label");
    if (label) label.textContent = m[0];
  }

  // Close the account menu when clicking elsewhere.
  document.addEventListener("click", function (e) {
    document.querySelectorAll("details.menu[open]").forEach(function (d) {
      if (!d.contains(e.target)) d.removeAttribute("open");
    });
  });

  // Recovery codes are shown in the response to turning two-factor login on;
  // point the address bar back at Settings so a reload doesn't resubmit.
  if (location.pathname === "/settings/2fa/enable") history.replaceState(null, "", "/settings#security");

  // Database import: upload the file in pieces (each fits under the panel
  // proxy's request size limit), then submit the form with the upload's id.
  var imp = document.getElementById("import-form");
  if (imp) {
    var fileInput = imp.querySelector('input[type="file"]');
    var uploadField = imp.querySelector('input[name="upload"]');
    var progress = imp.querySelector(".upload-progress");
    var bar = imp.querySelector(".upload-progress .bar span");
    var status = imp.querySelector(".upload-status");
    var errBox = imp.querySelector(".upload-error");
    var pick = function (v) {
      var r = imp.querySelector('input[name="from"][value="' + v + '"]');
      if (r && !r.disabled) r.checked = true;
    };
    fileInput.addEventListener("change", function () { pick("upload"); uploadField.value = ""; });
    var serverSel = imp.querySelector('select[name="file"]');
    if (serverSel) serverSel.addEventListener("change", function () { pick("server"); });
    var fmt = function (n) {
      var u = ["B", "KB", "MB", "GB", "TB"], i = 0;
      while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
      return (i ? n.toFixed(1) : n) + " " + u[i];
    };
    var showErr = function (msg) { errBox.textContent = msg; errBox.hidden = false; };
    var sleep = function (ms) { return new Promise(function (r) { setTimeout(r, ms); }); };
    var uploading = false;
    window.addEventListener("beforeunload", function (e) {
      if (uploading) { e.preventDefault(); e.returnValue = ""; }
    });
    // postChunk sends one piece with XMLHttpRequest, which (unlike fetch)
    // reports upload progress. A connection that sends nothing for a minute
    // is given up on, so a stalled upload is retried instead of hanging.
    // Resolves to {status, j} or null when the request didn't get through.
    var postChunk = function (url, blob, onProgress) {
      return new Promise(function (resolve) {
        var x = new XMLHttpRequest(), last = Date.now();
        var stall = setInterval(function () { if (Date.now() - last > 60000) x.abort(); }, 5000);
        var end = function (v) { clearInterval(stall); resolve(v); };
        x.open("POST", url);
        x.setRequestHeader("X-CSRF-Token", imp.dataset.csrf);
        x.setRequestHeader("Content-Type", "application/octet-stream");
        x.upload.onprogress = function (e) { last = Date.now(); onProgress(e.loaded); };
        x.upload.onload = function () { last = Date.now(); };
        x.onload = function () {
          var j = {};
          try { j = JSON.parse(x.responseText); } catch (e) { /* not JSON: an error page */ }
          end({ status: x.status, j: j });
        };
        x.onerror = x.onabort = function () { end(null); };
        x.send(blob);
      });
    };
    var send = async function (f) {
      var CHUNK = 3 * 1024 * 1024, id = "", off = 0;
      var show = function (sent) {
        bar.style.width = Math.max(1, 100 * sent / f.size).toFixed(1) + "%";
        status.textContent = "Uploading " + f.name + ": " + fmt(sent) + " of " + fmt(f.size) +
          " (" + Math.floor(100 * sent / f.size) + "%). Keep this page open.";
      };
      progress.hidden = false;
      show(0);
      while (off < f.size) {
        var url = "/backups/import/upload?offset=" + off + (id ? "&id=" + id : "&total=" + f.size);
        var res = null;
        for (var attempt = 0; attempt < 4 && !res; attempt++) {
          if (attempt) {
            status.textContent = "The connection dropped; retrying (" + attempt + " of 3)…";
            await sleep(2000 * attempt);
          }
          var base = off;
          res = await postChunk(url, f.slice(off, off + CHUNK), function (n) { show(base + n); });
        }
        if (!res) throw new Error("The upload stopped: the server couldn't be reached for a while. Check your connection and try again, or copy the file to the server instead (the second option above).");
        if (res.status < 200 || res.status >= 300 || !res.j.id) {
          throw new Error(res.j.error || "The upload failed (HTTP " + res.status + "). Reload the page and try again.");
        }
        id = res.j.id; off = res.j.size;
        show(off);
      }
      return id;
    };
    imp.addEventListener("submit", function (e) {
      if (e.defaultPrevented) return;
      errBox.hidden = true;
      var from = imp.querySelector('input[name="from"]:checked');
      if (!from || from.value !== "upload" || uploadField.value) return;
      e.preventDefault();
      var f = fileInput.files[0];
      if (!f) { showErr("Choose a file to upload."); return; }
      if (f.size === 0) { showErr("That file is empty."); return; }
      var btn = imp.querySelector("button");
      btn.disabled = true;
      uploading = true;
      send(f).then(function (id) {
        uploading = false;
        uploadField.value = id;
        status.textContent = "Uploaded. Starting the import…";
        fileInput.disabled = true; // the file is on the server now; don't send it again
        imp.submit();
      }).catch(function (err) {
        uploading = false;
        btn.disabled = false;
        progress.hidden = true;
        showErr(err.message);
      });
    });
  }

  // Live job log.
  var log = document.getElementById("job-log");
  if (log) {
    var id = log.getAttribute("data-job");
    var offset = 0;
    var status = document.getElementById("job-status");
    var duration = document.getElementById("job-duration");
    var poll = function () {
      fetch("/jobs/" + id + "/log?offset=" + offset, { credentials: "same-origin" })
        .then(function (r) {
          if (!r.ok) throw new Error("HTTP " + r.status);
          return r.json();
        })
        .then(function (d) {
          var stick = log.scrollTop + log.clientHeight >= log.scrollHeight - 40;
          if (d.data) log.appendChild(document.createTextNode(d.data));
          offset = d.offset;
          if (stick) log.scrollTop = log.scrollHeight;
          setStatus(status, d.status);
          if (d.duration) duration.textContent = d.duration;
          if (d.steps && d.steps.length) renderSteps(d.steps, d.done, d.status);
          if (d.link) {
            var next = document.getElementById("job-next");
            var a = document.getElementById("job-next-link");
            a.href = d.link;
            a.textContent = "Open " + d.link.replace(/\/settings$/, "");
            next.hidden = false;
          }
          if (!d.done || d.more) setTimeout(poll, d.more ? 50 : 1000);
        })
        .catch(function () { setTimeout(poll, 3000); });
    };
    // The job as a timeline: each "==>" step, its state and how long it
    // took, with a bar to scale against the longest step.
    var timeline = document.getElementById("job-timeline");
    var stepsList = document.getElementById("job-steps");
    var stepsTotal = document.getElementById("job-steps-total");
    var icons = document.getElementById("tl-icons");
    var fmtMs = function (ms) {
      if (ms < 1000) return ms + " ms";
      var s = ms / 1000;
      if (s < 60) return (s < 10 ? s.toFixed(1) : Math.round(s)) + " s";
      return Math.floor(s / 60) + " min " + Math.round(s % 60) + " s";
    };
    var renderSteps = function (steps, done, jobStatus) {
      timeline.hidden = false;
      var max = 1, total = 0;
      steps.forEach(function (st) { max = Math.max(max, st.ms); total += st.ms; });
      stepsList.textContent = "";
      steps.forEach(function (st) {
        var li = document.createElement("li");
        li.className = "tl-step tl-" + st.s;
        var mark = document.createElement("span");
        mark.className = "tl-mark";
        if (st.s === "running") {
          mark.innerHTML = '<span class="status tone-info pulse"><i></i></span>';
        } else {
          var ic = icons.content.querySelector('[data-s="' + (st.s === "failed" ? "failed" : "done") + '"]');
          if (ic) mark.appendChild(ic.firstElementChild.cloneNode(true));
        }
        var name = document.createElement("span");
        name.className = "tl-name";
        name.textContent = st.t;
        var bar = document.createElement("span");
        bar.className = "tl-bar";
        var fill = document.createElement("i");
        fill.style.width = Math.max(2, (st.ms / max) * 100) + "%";
        bar.appendChild(fill);
        var time = document.createElement("span");
        time.className = "tl-time";
        time.textContent = (st.s === "running" ? "" : "") + fmtMs(st.ms);
        var share = total ? Math.round((st.ms / total) * 100) : 0;
        li.title = st.t + ": " + fmtMs(st.ms) + (steps.length > 1 ? " (" + share + "% of the time)" : "") + (st.s === "running" ? ", still running" : st.s === "failed" ? ", failed here" : "");
        li.append(mark, name, bar, time);
        stepsList.appendChild(li);
      });
      stepsTotal.textContent = (done ? (jobStatus === "failed" ? "Failed after " : "Finished in ") : "Running for ") + fmtMs(total);
      // A finished, successful job needs its log less; a failed one more.
      var box = document.getElementById("job-log-box");
      if (done && box && !box.dataset.touched) box.open = jobStatus === "failed";
    };
    var logBox = document.getElementById("job-log-box");
    if (logBox) logBox.addEventListener("toggle", function () { logBox.dataset.touched = "1"; });
    poll();
  }

  // Commands page: presets / history fill the box; risky commands confirm;
  // Cmd/Ctrl+Enter runs.
  var cmdBox = document.getElementById("command");
  if (cmdBox) {
    document.querySelectorAll("[data-command]").forEach(function (b) {
      b.addEventListener("click", function () {
        cmdBox.value = b.getAttribute("data-command");
        cmdBox.focus();
        window.scrollTo({ top: 0, behavior: "smooth" });
      });
    });
    var risky = /migrate:(fresh|reset|refresh|rollback)|db:wipe|\brm\s+-[a-z]*r|drop\s+(table|database)/i;
    document.getElementById("command-form").addEventListener("submit", function (e) {
      if (risky.test(cmdBox.value) && !window.confirm("This command can delete data:\n\n" + cmdBox.value + "\n\nRun it?")) {
        e.preventDefault();
      }
    });
    cmdBox.addEventListener("keydown", function (e) {
      if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
        e.preventDefault();
        document.getElementById("command-form").requestSubmit();
      }
    });
  }

  // New site: the framework picks the project type; show only its fields and
  // fill in its defaults (unless the user already typed something else).
  var fw = document.getElementById("framework");
  if (fw) {
    var lastDefaults = { start: "", output: "" };
    var applyFramework = function (fill) {
      var opt = fw.options[fw.selectedIndex];
      var kind = opt.getAttribute("data-kind");
      document.querySelectorAll("[data-kinds]").forEach(function (el) {
        el.hidden = el.getAttribute("data-kinds").split(" ").indexOf(kind) === -1;
      });
      if (!fill) return;
      // A database is the usual choice for Laravel, not for JS or Python apps,
      // unless the user picked one.
      var db = document.getElementById("database");
      if (db && !db.dataset.touched && db.options.length > 1) db.value = kind === "laravel" ? db.options[1].value : "";
      [["start_command", "start", "data-start"], ["output_dir", "output", "data-output"]].forEach(function (f) {
        var input = document.getElementById(f[0]);
        if (input && (input.value === "" || input.value === lastDefaults[f[1]])) input.value = opt.getAttribute(f[2]);
        lastDefaults[f[1]] = opt.getAttribute(f[2]);
      });
    };
    lastDefaults.start = (document.getElementById("start_command") || {}).value || "";
    lastDefaults.output = (document.getElementById("output_dir") || {}).value || "";
    fw.addEventListener("change", function () { fw.dataset.touched = "1"; applyFramework(true); });
    // Picking a repository asks the server what it is and preselects the
    // framework, unless the user chose one themselves.
    var detectHint = document.getElementById("framework-detected");
    var detect = function () {
      var repo = (document.getElementById("repo") || {}).value || "";
      var branch = (document.getElementById("branch") || {}).value || "main";
      if (!repo || fw.dataset.touched) return;
      fetch("/sites/detect?repo=" + encodeURIComponent(repo) + "&branch=" + encodeURIComponent(branch), { credentials: "same-origin" })
        .then(function (r) { return r.ok ? r.json() : {}; })
        .then(function (res) {
          if (!res.framework || fw.dataset.touched) return;
          fw.value = res.framework;
          applyFramework(true);
          if (detectHint) { detectHint.textContent = "Detected " + res.name + " from the repository."; detectHint.hidden = false; }
        })
        .catch(function () {});
    };
    var repoInput = document.getElementById("repo");
    if (repoInput) repoInput.addEventListener("change", detect);
    document.addEventListener("skiff:repo-picked", detect);
    var dbSel = document.getElementById("database");
    if (dbSel) dbSel.addEventListener("change", function () { dbSel.dataset.touched = "1"; });
    applyFramework(false);
  }

  // Logs page: start scrolled to the newest lines.
  var siteLog = document.getElementById("site-log");
  if (siteLog) siteLog.scrollTop = siteLog.scrollHeight;

  // Client-side repository filter.
  var filter = document.getElementById("repo-filter");
  if (filter) {
    filter.addEventListener("input", function () {
      var q = filter.value.trim().toLowerCase();
      document.querySelectorAll("[data-repo]").forEach(function (el) {
        el.hidden = q !== "" && el.getAttribute("data-repo").toLowerCase().indexOf(q) === -1;
      });
    });
  }

  // Picking a repository fills in the repo and its default branch.
  var pick = document.getElementById("repo-pick");
  if (pick) {
    pick.addEventListener("change", function () {
      var opt = pick.options[pick.selectedIndex];
      if (!opt || !opt.value) return;
      document.getElementById("repo").value = opt.value;
      document.getElementById("branch").value = opt.getAttribute("data-branch") || "main";
      document.dispatchEvent(new Event("skiff:repo-picked"));
    });
  }
})();

// Sidebar drawer on small screens.
document.addEventListener("click", (e) => {
  const t = e.target.closest("[data-sidebar-toggle]");
  if (!t) return;
  document.body.classList.toggle("sb-open");
});
document.addEventListener("keydown", (e) => {
  if (e.key === "Escape") document.body.classList.remove("sb-open");
});

// Client-side filter for lists such as the sites grid.
document.querySelectorAll("input[data-filter]").forEach((input) => {
  const items = () => document.querySelectorAll(input.dataset.filter);
  input.addEventListener("input", () => {
    const q = input.value.trim().toLowerCase();
    let shown = 0;
    items().forEach((el) => {
      const hit = !q || (el.dataset.search || el.textContent).toLowerCase().includes(q);
      el.hidden = !hit;
      if (hit) shown++;
    });
    const none = document.getElementById("site-grid-none");
    if (none) none.hidden = shown > 0;
  });
});

// Server charts: crosshair + tooltip with the nearest sample.
document.querySelectorAll("svg.chart[data-points]").forEach((svg) => {
  // Each point is x:y (in viewBox units), unix time, value.
  const pts = svg.dataset.points.split(";").map((p) => p.split(":").map(Number)).filter((p) => p.length === 4);
  if (pts.length === 0) return;
  const cross = svg.querySelector(".chart-cross");
  const dot = svg.querySelector(".chart-dot");
  const tip = svg.parentElement.querySelector(".chart-tip");
  const xs = pts.map((p) => p[0]);
  const ys = pts.map((p) => p[1]);
  const hide = () => { cross.hidden = dot.hidden = tip.hidden = true; };
  svg.addEventListener("mouseleave", hide);
  svg.addEventListener("mousemove", (e) => {
    const r = svg.getBoundingClientRect();
    const x = ((e.clientX - r.left) / r.width) * 640;
    let best = 0;
    for (let i = 1; i < xs.length; i++) if (Math.abs(xs[i] - x) < Math.abs(xs[best] - x)) best = i;
    if (!pts[best]) return;
    cross.setAttribute("x1", xs[best]); cross.setAttribute("x2", xs[best]);
    dot.setAttribute("cx", xs[best]); dot.setAttribute("cy", ys[best]);
    cross.hidden = dot.hidden = tip.hidden = false;
    const t = new Date(pts[best][2] * 1000);
    tip.innerHTML = "";
    const v = document.createElement("strong");
    v.textContent = pts[best][3].toFixed(0) + "%";
    tip.append(v, " " + svg.dataset.title + " · " + t.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }));
    const wrap = svg.parentElement.getBoundingClientRect();
    // Keep the tooltip inside the chart near its edges.
    const half = tip.offsetWidth / 2;
    const left = r.left - wrap.left + (xs[best] / 640) * r.width;
    tip.style.left = Math.max(half, Math.min(wrap.width - half, left)) + "px";
    tip.style.top = (r.top - wrap.top + (ys[best] / 150) * r.height) + "px";
  });
});

// "Go to" palette: Ctrl+K / ⌘K (or "/") finds sites, pages, settings,
// actions, recent jobs and docs. The server sends the index (with the
// words people use for each thing); matches are ranked here as you type.
(() => {
  const dlg = document.getElementById("palette");
  if (!dlg) return;
  const input = dlg.querySelector("[data-palette-input]");
  const list = dlg.querySelector("[data-palette-list]");
  const empty = dlg.querySelector("[data-palette-empty]");
  let items = [];
  try { items = JSON.parse(document.getElementById("palette-data").textContent || "[]") || []; } catch { items = []; }
  const mac = /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent);
  document.querySelectorAll("[data-kbd]").forEach((k) => { k.textContent = mac ? "⌘K" : "Ctrl K"; });

  // Recently opened pages, for an empty search.
  const RECENT = "skiff.recent";
  const recent = () => { try { return JSON.parse(localStorage.getItem(RECENT) || "[]"); } catch { return []; } };
  const remember = (url) => {
    const r = recent().filter((u) => u !== url);
    r.unshift(url);
    try { localStorage.setItem(RECENT, JSON.stringify(r.slice(0, 8))); } catch {}
  };
  const here = location.pathname + location.hash;
  if (items.some((it) => it.u === here || it.u === location.pathname)) remember(items.find((it) => it.u === here) ? here : location.pathname);

  const words = (s) => (s || "").toLowerCase().split(/[^a-z0-9.@:_-]+/).filter(Boolean);
  // Typo tolerance: one edit for words of 4+ letters, two for 8+.
  const near = (a, b) => {
    if (Math.abs(a.length - b.length) > 2) return false;
    const max = a.length >= 8 ? 2 : 1;
    let prev = Array.from({ length: b.length + 1 }, (_, i) => i);
    for (let i = 1; i <= a.length; i++) {
      const cur = [i];
      let best = i;
      for (let j = 1; j <= b.length; j++) {
        cur[j] = Math.min(prev[j] + 1, cur[j - 1] + 1, prev[j - 1] + (a[i - 1] === b[j - 1] ? 0 : 1));
        best = Math.min(best, cur[j]);
      }
      if (best > max) return false;
      prev = cur;
    }
    return prev[b.length] <= max;
  };
  items.forEach((it) => {
    it._title = words(it.t); it._sub = words(it.s); it._kw = words(it.k);
    it._t = (it.t || "").toLowerCase();
  });
  const scoreToken = (it, q) => {
    if (it._title.includes(q)) return 12;
    if (it._title.some((w) => w.startsWith(q))) return 9;
    if (it._t.includes(q)) return 7;
    if (it._kw.includes(q)) return 6;
    if (it._kw.some((w) => w.startsWith(q)) || it._sub.some((w) => w.startsWith(q))) return 4;
    if (q.length >= 4 && [...it._title, ...it._kw].some((w) => near(q, w))) return 2;
    if (q.length >= 3 && (it.k || "").toLowerCase().includes(q)) return 1;
    return 0;
  };
  const GROUPS = ["Actions", "This site", "Sites", "Pages", "Databases", "Recent jobs", "Docs"];
  let shown = [];
  let at = 0;

  const icon = (it) => {
    if ((it.i || "").startsWith("site:")) {
      const m = document.createElement("span");
      m.className = "monogram sm";
      m.textContent = it.i.slice(5);
      return m;
    }
    const t = dlg.querySelector('template[data-icon="' + (it.i || "i-arrow") + '"]') || dlg.querySelector('template[data-icon="i-grid"]');
    return t.content.firstElementChild.cloneNode(true);
  };
  const render = (groups) => {
    list.textContent = "";
    shown = [];
    groups.forEach(([name, its]) => {
      if (!its.length) return;
      const h = document.createElement("div");
      h.className = "palette-group";
      h.textContent = name;
      list.appendChild(h);
      its.forEach((it) => {
        const a = document.createElement("a");
        a.href = it.u;
        a.className = "palette-item";
        a.setAttribute("role", "option");
        if (it.x) { a.target = "_blank"; a.rel = "noopener noreferrer"; }
        a.appendChild(icon(it));
        const main = document.createElement("span");
        main.className = "palette-main";
        const strong = document.createElement("strong");
        strong.textContent = it.t;
        main.appendChild(strong);
        if (it.s) { const sub = document.createElement("span"); sub.textContent = it.s; main.appendChild(sub); }
        a.appendChild(main);
        if (it.p) { const k = document.createElement("span"); k.className = "palette-tag"; k.textContent = "Action"; a.appendChild(k); }
        if (it.x) { const k = document.createElement("span"); k.className = "palette-tag"; k.textContent = "Docs ↗"; a.appendChild(k); }
        a._item = it;
        list.appendChild(a);
        shown.push(a);
      });
    });
    empty.hidden = shown.length > 0;
    at = 0;
    mark();
  };
  const mark = () => {
    shown.forEach((a, i) => a.classList.toggle("active", i === at));
    if (shown[at]) shown[at].scrollIntoView({ block: "nearest" });
  };
  const search = () => {
    const q = words(input.value);
    if (!q.length) {
      const byURL = new Map(items.map((it) => [it.u, it]));
      const rec = recent().map((u) => byURL.get(u)).filter(Boolean).slice(0, 5);
      const site = items.filter((it) => it.h && !it.p).slice(0, 6);
      const actions = items.filter((it) => it.p).slice(0, 3);
      const pages = items.filter((it) => it.g === "Pages").slice(0, 6);
      render([["Recent", rec], ["Actions", actions], ["This site", site.filter((it) => !rec.includes(it))], ["Pages", pages.filter((it) => !rec.includes(it))]]);
      return;
    }
    const scored = [];
    items.forEach((it) => {
      let total = 0;
      for (const t of q) {
        const s = scoreToken(it, t);
        if (!s) return;
        total += s;
      }
      if (it.h) total += 2;
      // "deploy" means the Deploy action more than "Push to deploy".
      if (it._title[0] && it._title[0].startsWith(q[0])) total += it.p ? 4 : 2;
      if (it.g === "Docs" || it.g === "Recent jobs") total -= 2;
      scored.push([total, it]);
    });
    scored.sort((a, b) => b[0] - a[0]);
    const top = scored.slice(0, 30).map((x) => x[1]);
    // The best match leads; the rest are grouped.
    const best = top.slice(0, 1);
    const rest = top.slice(1);
    render([["Best match", best], ...GROUPS.map((g) => [g, rest.filter((it) => it.g === g)])]);
  };
  const go = (a) => {
    if (!a) return;
    const it = a._item;
    if (it.u.startsWith("#theme=")) { setTheme(it.u.slice(7)); dlg.close(); return; }
    remember(it.u);
    if (!it.p) { if (it.x) window.open(it.u, "_blank", "noopener"); else location.href = it.u; return; }
    if (it.c && !window.confirm(it.c)) return;
    const f = document.createElement("form");
    f.method = "post";
    f.action = it.u;
    const add = (n, v) => { const i = document.createElement("input"); i.type = "hidden"; i.name = n; i.value = v; f.appendChild(i); };
    add("csrf", document.getElementById("palette-csrf").value);
    if (it.f) { const [n, v] = it.f.split("="); add(n, v); }
    document.body.appendChild(f);
    f.submit();
  };
  const open = () => {
    if (dlg.open) return;
    input.value = "";
    search();
    dlg.showModal();
    input.focus();
  };
  document.addEventListener("click", (e) => {
    if (e.target.closest("[data-palette-open]")) open();
    else if (e.target === dlg) dlg.close();
  });
  list.addEventListener("click", (e) => {
    const a = e.target.closest(".palette-item");
    if (!a) return;
    if (a._item.p || a._item.x) e.preventDefault();
    if (a._item.p || a._item.x) go(a); else remember(a._item.u);
  });
  document.addEventListener("keydown", (e) => {
    const el = document.activeElement;
    const typing = el && (/^(INPUT|TEXTAREA|SELECT)$/.test(el.tagName) || el.isContentEditable);
    if ((e.key === "k" || e.key === "K") && (e.metaKey || e.ctrlKey)) { e.preventDefault(); dlg.open ? dlg.close() : open(); }
    else if (e.key === "/" && !typing && !dlg.open) { e.preventDefault(); open(); }
  });
  input.addEventListener("input", search);
  input.addEventListener("keydown", (e) => {
    if (e.key === "ArrowDown") { e.preventDefault(); at = Math.min(at + 1, shown.length - 1); mark(); }
    else if (e.key === "ArrowUp") { e.preventDefault(); at = Math.max(at - 1, 0); mark(); }
    else if (e.key === "Enter") { e.preventDefault(); go(shown[at]); }
  });
  list.addEventListener("mousemove", (e) => {
    const a = e.target.closest(".palette-item");
    const i = shown.indexOf(a);
    if (i >= 0 && i !== at) { at = i; mark(); }
  });
})();

// Example buttons that fill in a form: <button data-fill='{"name":"…"}'>.
document.addEventListener("click", (e) => {
  const b = e.target.closest("[data-fill]");
  if (!b) return;
  const form = b.closest("form");
  let values;
  try { values = JSON.parse(b.dataset.fill); } catch { return; }
  Object.entries(values).forEach(([k, v]) => {
    const f = form && form.elements[k];
    if (f) f.value = v;
  });
  const first = form && form.querySelector("input:not([type=hidden])");
  if (first) first.focus();
});

// Buttons that start something slow show it: <button data-busy-label="Testing…">.
document.addEventListener("submit", (e) => {
  const b = e.submitter;
  if (!b || !b.dataset.busyLabel || e.defaultPrevented) return;
  setTimeout(() => { b.disabled = true; b.textContent = b.dataset.busyLabel; }, 0);
});

// Sites' own icons replace their initial once they've loaded (a site without
// one keeps the letter).
document.querySelectorAll("[data-site-icon]").forEach((m) => {
  const img = new Image();
  img.alt = "";
  img.decoding = "async";
  img.onload = () => { if (img.naturalWidth > 0) { m.textContent = ""; m.appendChild(img); m.classList.add("has-icon"); } };
  img.src = m.dataset.siteIcon;
});

// Bars sized from data (inline style attributes are blocked by the CSP).
document.querySelectorAll("[data-pct]").forEach((el) => { el.style.width = Math.max(0, Math.min(100, Number(el.dataset.pct) || 0)) + "%"; });

// Small form helpers: <select data-autosubmit>, <input data-toggle="#id">
// (shows #id while checked), <textarea data-submit-shortcut> (Ctrl/⌘+Enter).
document.querySelectorAll("select[data-autosubmit]").forEach((s) => s.addEventListener("change", () => s.form.submit()));
document.querySelectorAll("input[data-toggle]").forEach((c) => {
  const t = document.querySelector(c.dataset.toggle);
  if (!t) return;
  const sync = () => { t.hidden = !c.checked; };
  c.addEventListener("change", sync);
  sync();
});
document.querySelectorAll("textarea[data-submit-shortcut]").forEach((t) => t.addEventListener("keydown", (e) => {
  if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) { e.preventDefault(); t.form.requestSubmit(); }
}));

// Theme: System, Light or Dark (account menu, or "dark theme" in Ctrl+K).
// Kept in a cookie so the server renders pages in it, without a flash.
// Dark is the default; "system" follows the computer's setting.
function setTheme(t) {
  if (t !== "light" && t !== "system") t = "dark";
  if (t === "system") delete document.documentElement.dataset.theme;
  else document.documentElement.dataset.theme = t;
  document.cookie = "skiff_theme=" + t + "; path=/; max-age=31536000; SameSite=Lax" + (location.protocol === "https:" ? "; Secure" : "");
  document.querySelectorAll("[data-theme-set]").forEach((b) => b.setAttribute("aria-checked", String(b.dataset.themeSet === t)));
}
document.addEventListener("click", (e) => {
  const b = e.target.closest("[data-theme-set]");
  if (b) { e.preventDefault(); setTheme(b.dataset.themeSet); }
});
