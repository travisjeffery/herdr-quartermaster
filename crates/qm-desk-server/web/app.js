(function () {
  const M = window.DeskModel;
  const DRAFT_KEY = "qm_desk_draft_v1";
  const state = M.createState();
  let eventSource = null;

  const $ = (id) => document.getElementById(id);
  const chatInput = $("chat-input");
  const parallelToggle = $("parallel-toggle");

  // Restore persisted draft from localStorage.
  const savedDraft = localStorage.getItem(DRAFT_KEY);
  if (savedDraft) chatInput.value = savedDraft;
  chatInput.addEventListener("input", () => {
    localStorage.setItem(DRAFT_KEY, chatInput.value);
  });

  // Mobile tab switching.
  document.querySelectorAll(".mobile-tabs .tab").forEach((btn) => {
    btn.addEventListener("click", () => {
      const tab = btn.getAttribute("data-tab");
      document.querySelector(".layout").setAttribute("data-active-tab", tab);
      document.querySelectorAll(".mobile-tabs .tab").forEach((b) => b.classList.remove("active"));
      btn.classList.add("active");
    });
  });

  function setConnState(cls) {
    const dot = $("conn-dot");
    dot.className = "dot " + cls;
  }

  function renderChat() {
    const feed = $("chat-feed");
    feed.innerHTML = state.messages
      .map((m) => {
        if (m.role === "notice") {
          return '<div class="msg notice">' + M.escapeHtml(m.text) + "</div>";
        }
        const meta = m.role === "user"
          ? "<span>You · " + M.escapeHtml(m.lane) + " · " + M.escapeHtml(m.state || "") + "</span>"
          : '<span>Assistant · ' + M.escapeHtml(m.lane) + '</span><button type="button" class="btn tiny secondary reply-btn" data-turn="' + M.escapeHtml(m.turnId || "") + '">Reply</button>';
        return '<div class="msg ' + m.role + '"><div class="msg-head">' + meta + '</div><div>' + M.renderMarkdown(m.text) + "</div></div>";
      })
      .join("");
    feed.scrollTop = feed.scrollHeight;
    $("cursor-label").textContent = state.streamId ? "cursor: " + state.streamId + ":" + state.lastSeq : "cursor: —";

    // Wire reply-to buttons.
    feed.querySelectorAll(".reply-btn").forEach((btn) => {
      btn.addEventListener("click", () => {
        const turnId = btn.getAttribute("data-turn");
        const msg = state.byTurn[turnId];
        if (!msg) return;
        state.replyTo = { turn_id: turnId, excerpt: (msg.text || "").slice(0, 120) };
        $("reply-chip-text").textContent = "Replying to " + turnId + ": " + state.replyTo.excerpt;
        $("reply-chip").classList.remove("hidden");
      });
    });

    // Collapsed live Working indicator.
    const workBox = $("working-indicator");
    if (state.activeTool) {
      workBox.classList.remove("hidden");
      $("working-summary").textContent = "Working: " + state.activeTool;
      $("working-log").textContent = state.toolLog.slice(-12).join("\n");
    } else {
      workBox.classList.add("hidden");
    }

    // Uncertain inputs banner with explicit Reconcile actions.
    const banner = $("uncertain-banner");
    if (state.uncertain.length > 0) {
      banner.classList.remove("hidden");
      banner.innerHTML =
        "<strong>Uncertain inputs (never auto-resent):</strong>" +
        state.uncertain
          .map(
            (u) =>
              '<div class="uncertain-row"><span><code>' +
              M.escapeHtml(u.input_id) +
              "</code> — " +
              M.escapeHtml(u.reconcile_note || "fate unknown") +
              '</span><span>' +
              '<button type="button" class="btn small secondary rec-btn" data-id="' + M.escapeHtml(u.input_id) + '" data-action="ack">Ack</button> ' +
              '<button type="button" class="btn small warn rec-btn" data-id="' + M.escapeHtml(u.input_id) + '" data-action="retry_new_id">Retry (New ID)</button>' +
              "</span></div>"
          )
          .join("");
      banner.querySelectorAll(".rec-btn").forEach((btn) => {
        btn.addEventListener("click", () => {
          reconcileInput(btn.getAttribute("data-id"), btn.getAttribute("data-action"));
        });
      });
    } else {
      banner.classList.add("hidden");
      banner.innerHTML = "";
    }
  }

  $("clear-reply-btn").addEventListener("click", () => {
    state.replyTo = null;
    $("reply-chip").classList.add("hidden");
  });

  async function apiJson(url, opts) {
    const headers = Object.assign({ "Content-Type": "application/json", "X-Desk-CSRF": "1" }, (opts && opts.headers) || {});
    const res = await fetch(url, Object.assign({}, opts, { headers }));
    const body = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(body.error || "HTTP " + res.status);
    return body;
  }

  async function loadStatus() {
    try {
      const st = await apiJson("/desk/status");
      $("runner-pill").textContent = st.runner_kind + (st.model ? " · " + st.model : "");
      $("lane-pill").textContent = st.main_lane_state + " (p:" + st.parallel_running + "/" + st.parallel_max + ")";
    } catch (_) {}
  }

  function renderQueue(snap) {
    const decs = snap.open_decisions || [];
    $("decisions-count").textContent = String(decs.length);
    $("decisions-list").innerHTML = decs
      .map((d) => '<li data-dec="' + M.escapeHtml(d.id) + '"><strong>' + M.escapeHtml(d.subject || d.id) + '</strong><div class="item-meta">' + M.escapeHtml(d.id) + " · class " + d.class + "</div></li>")
      .join("");
    $("decisions-list").querySelectorAll("li").forEach((li) => {
      li.addEventListener("click", () => showDecisionDetail(decs.find((x) => x.id === li.getAttribute("data-dec"))));
    });

    const workers = snap.active_workers || [];
    $("workers-count").textContent = String(workers.length);
    $("workers-list").innerHTML = workers
      .map((w) => '<li data-task="' + M.escapeHtml(w.task_id) + '"><strong>' + M.escapeHtml(w.task_id) + '</strong><div class="item-meta">' + M.escapeHtml(w.agent_kind || "") + " · " + M.escapeHtml(w.pane_id || "") + "</div></li>")
      .join("");
    $("workers-list").querySelectorAll("li").forEach((li) => {
      li.addEventListener("click", () => loadTaskDetail(li.getAttribute("data-task")));
    });

    const ready = snap.ready_tasks || [];
    $("ready-count").textContent = String(ready.length);
    $("ready-list").innerHTML = ready
      .map((t) => '<li data-task="' + M.escapeHtml(t.id) + '"><strong>' + M.escapeHtml(t.title) + '</strong><div class="item-meta">' + M.escapeHtml(t.id) + " · P" + t.priority + (t.effective_priority != null ? " (eff P" + t.effective_priority + ")" : "") + "</div></li>")
      .join("");
    $("ready-list").querySelectorAll("li").forEach((li) => {
      li.addEventListener("click", () => loadTaskDetail(li.getAttribute("data-task")));
    });
  }

  async function loadTaskDetail(taskId) {
    document.querySelector(".layout").setAttribute("data-active-tab", "detail");
    const box = $("detail-body");
    box.innerHTML = '<p class="muted">Loading ' + M.escapeHtml(taskId) + "…</p>";
    try {
      const t = await apiJson("/v1/tasks/" + encodeURIComponent(taskId));
      const deps = (t.dependencies || []).map((d) => "<li>" + M.escapeHtml(d.dep_type) + ": " + M.escapeHtml(d.depends_on) + "</li>").join("");
      const notes = (t.notes || []).slice(-10).map((n) => '<div class="note-item"><div class="muted">#' + n.seq + " · " + M.escapeHtml(n.actor) + "</div>" + M.renderMarkdown(n.body) + "</div>").join("");
      box.innerHTML =
        '<div class="detail-card"><h3>' + M.escapeHtml(t.title) + '</h3>' +
        '<div class="muted">' + M.escapeHtml(t.id) + " · " + M.escapeHtml(t.status) + " · P" + t.priority + (t.repo ? " · " + M.escapeHtml(t.repo) : "") + "</div>" +
        (t.description ? "<p>" + M.renderMarkdown(t.description) + "</p>" : "") +
        (deps ? "<h4>Relations</h4><ul>" + deps + "</ul>" : "") +
        "</div>" +
        '<div class="detail-card"><h3>Notes (' + (t.total_notes || 0) + ")</h3>" + (notes || '<p class="muted">None</p>') + "</div>";
    } catch (e) {
      box.innerHTML = '<p class="muted">Error: ' + M.escapeHtml(e.message) + "</p>";
    }
  }

  function showDecisionDetail(dec) {
    if (!dec) return;
    document.querySelector(".layout").setAttribute("data-active-tab", "detail");
    const box = $("detail-body");
    box.innerHTML =
      '<div class="detail-card">' +
      "<h3>Decision " + M.escapeHtml(dec.id) + "</h3>" +
      '<div class="muted">Kind: ' + M.escapeHtml(dec.kind) + " · Class: " + dec.class + (dec.task_id ? " · Task: " + M.escapeHtml(dec.task_id) : "") + "</div>" +
      "<p>" + M.renderMarkdown(dec.question || dec.subject) + "</p>" +
      '<textarea id="dec-answer-input" rows="3" style="width:100%;margin-top:8px" placeholder="Enter your decision answer…"></textarea>' +
      '<div style="margin-top:8px"><button type="button" id="dec-review-btn" class="btn primary">Review Answer</button></div>' +
      '<div id="dec-confirm-box" class="confirm-box hidden">' +
      '<div id="dec-confirm-preview"></div>' +
      '<div style="margin-top:8px;display:flex;gap:8px"><button type="button" id="dec-confirm-btn" class="btn warn">Confirm & Submit</button><button type="button" id="dec-cancel-btn" class="btn secondary">Cancel</button></div>' +
      "</div></div>";

    $("dec-review-btn").addEventListener("click", () => {
      const val = $("dec-answer-input").value.trim();
      if (!val) return;
      $("dec-confirm-preview").textContent = "Confirm submitting answer to " + dec.id + ": " + val;
      $("dec-confirm-box").classList.remove("hidden");
    });
    $("dec-cancel-btn").addEventListener("click", () => {
      $("dec-confirm-box").classList.add("hidden");
    });
    $("dec-confirm-btn").addEventListener("click", async () => {
      const val = $("dec-answer-input").value.trim();
      if (!val) return;
      try {
        await apiJson("/v1/decisions/" + encodeURIComponent(dec.id) + "/answer", {
          method: "POST",
          body: JSON.stringify({ answer: val, via: "desk_pwa" })
        });
        box.innerHTML = '<div class="detail-card"><p>Decision ' + M.escapeHtml(dec.id) + " answered.</p></div>";
        loadSnapshot();
      } catch (e) {
        alert("Failed: " + e.message);
      }
    });
  }

  async function loadSnapshot() {
    const snap = await apiJson("/desk/snapshot?limit=100");
    state.threadId = snap.thread && snap.thread.thread_id;
    state.streamId = snap.stream_id;
    state.lastSeq = 0;
    state.messages = [];
    state.byInput = {};
    state.byTurn = {};
    state.uncertain = (snap.uncertain_inputs || []).map((u) => ({
      input_id: u.input_id,
      reconcile_note: u.reconcile_note
    }));
    (snap.events || []).forEach((ev) => M.applyEvent(state, ev));
    if (snap.last_seq > state.lastSeq) state.lastSeq = snap.last_seq;
    renderChat();
    renderQueue(snap);
    loadStatus();
    connectStream();
  }

  function connectStream() {
    if (eventSource) {
      eventSource.close();
      eventSource = null;
    }
    const cursor = state.streamId ? state.streamId + ":" + state.lastSeq : "";
    const url = cursor ? "/desk/events?cursor=" + encodeURIComponent(cursor) : "/desk/events";
    eventSource = new EventSource(url);
    eventSource.onopen = () => setConnState("live");
    eventSource.onerror = () => setConnState("err");
    eventSource.addEventListener("reset_required", () => {
      loadSnapshot();
    });
    eventSource.onmessage = (e) => {
      try {
        const ev = JSON.parse(e.data);
        if (M.applyEvent(state, ev)) {
          renderChat();
          loadStatus();
        }
      } catch (_) {}
    };
  }

  async function reconcileInput(inputId, action) {
    try {
      await apiJson("/desk/reconcile", {
        method: "POST",
        body: JSON.stringify({ input_id: inputId, action })
      });
      loadStatus();
    } catch (e) {
      alert("Reconcile failed: " + e.message);
    }
  }

  function newInputId() {
    const bytes = new Uint8Array(6);
    crypto.getRandomValues(bytes);
    return "inp-" + Array.from(bytes, (b) => b.toString(16).padStart(2, "0")).join("");
  }

  async function submitChat() {
    const text = chatInput.value.trim();
    if (!text) return;
    const mode = parallelToggle.checked ? "parallel" : "normal";
    const payload = {
      input_id: newInputId(),
      client_id: "desk-pwa",
      text,
      mode,
      reply_to: state.replyTo
    };
    try {
      await apiJson("/desk/messages", {
        method: "POST",
        body: JSON.stringify(payload)
      });
      chatInput.value = "";
      localStorage.removeItem(DRAFT_KEY);
      state.replyTo = null;
      $("reply-chip").classList.add("hidden");
    } catch (e) {
      alert("Send failed: " + e.message);
    }
  }

  $("chat-form").addEventListener("submit", (e) => {
    e.preventDefault();
    submitChat();
  });
  chatInput.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && !e.shiftKey) {
      e.preventDefault();
      submitChat();
    }
  });
  $("rotate-btn").addEventListener("click", async () => {
    try {
      await apiJson("/desk/rotate", { method: "POST", body: "{}" });
      loadStatus();
    } catch (e) {
      alert("Rotate failed: " + e.message);
    }
  });
  $("refresh-queue-btn").addEventListener("click", () => loadSnapshot());

  loadSnapshot().catch((e) => {
    setConnState("err");
    console.error(e);
  });
})();
