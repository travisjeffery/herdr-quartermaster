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
      if (tab === "watches") {
        showWatchesPanel();
        return;
      }
      if (tab === "memory") {
        showMemoryPanel();
        return;
      }
      if (tab === "traces") {
        showTracesPanel();
        return;
      }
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

  function b64urlToBuf(b64) {
    const pad = "=".repeat((4 - (b64.length % 4)) % 4);
    const std = (b64 + pad).replace(/-/g, "+").replace(/_/g, "/");
    const bin = atob(std);
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out.buffer;
  }

  function bufToB64url(buf) {
    const bytes = new Uint8Array(buf);
    let bin = "";
    for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
    return btoa(bin).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  }

  function decodeCreationOptions(opts) {
    const pk = Object.assign({}, opts.publicKey || opts);
    pk.challenge = b64urlToBuf(pk.challenge);
    pk.user = Object.assign({}, pk.user, { id: b64urlToBuf(pk.user.id) });
    if (pk.excludeCredentials) {
      pk.excludeCredentials = pk.excludeCredentials.map((c) => Object.assign({}, c, { id: b64urlToBuf(c.id) }));
    }
    return { publicKey: pk };
  }

  function decodeRequestOptions(opts) {
    const pk = Object.assign({}, opts.publicKey || opts);
    pk.challenge = b64urlToBuf(pk.challenge);
    if (pk.allowCredentials) {
      pk.allowCredentials = pk.allowCredentials.map((c) => Object.assign({}, c, { id: b64urlToBuf(c.id) }));
    }
    return { publicKey: pk };
  }

  function encodeRegistrationCred(cred) {
    return {
      id: cred.id,
      rawId: bufToB64url(cred.rawId),
      type: cred.type,
      response: {
        attestationObject: bufToB64url(cred.response.attestationObject),
        clientDataJSON: bufToB64url(cred.response.clientDataJSON)
      },
      extensions: cred.getClientExtensionResults ? cred.getClientExtensionResults() : {}
    };
  }

  function encodeAssertionCred(cred) {
    return {
      id: cred.id,
      rawId: bufToB64url(cred.rawId),
      type: cred.type,
      response: {
        authenticatorData: bufToB64url(cred.response.authenticatorData),
        clientDataJSON: bufToB64url(cred.response.clientDataJSON),
        signature: bufToB64url(cred.response.signature),
        userHandle: cred.response.userHandle ? bufToB64url(cred.response.userHandle) : null
      },
      extensions: cred.getClientExtensionResults ? cred.getClientExtensionResults() : {}
    };
  }

  function renderDraftsList(drafts) {
    const items = drafts || [];
    $("drafts-count").textContent = String(items.length);
    $("drafts-list").innerHTML = items
      .map((d) => {
        const stateCls = d.state === "send_uncertain" ? " state-uncertain" : "";
        const riskCls = d.risk_class >= 7 ? " risk-high" : "";
        const keyTag = d.requires_passkey ? " · Passkey" : "";
        return (
          '<li data-draft="' + M.escapeHtml(d.draft_id) + '">' +
          '<div class="badge-row">' +
          '<span class="badge target">' + M.escapeHtml(d.connector) + ":" + M.escapeHtml(d.action_kind) + "</span>" +
          '<span class="badge' + riskCls + '">C' + M.escapeHtml(String(d.risk_class)) + "</span>" +
          '<span class="badge' + stateCls + '">' + M.escapeHtml(d.state) + "</span>" +
          "</div>" +
          "<strong>" + M.escapeHtml(d.target_summary) + "</strong>" +
          '<div class="item-meta">' + M.escapeHtml(d.draft_id) + " · r" + d.revision + keyTag + "</div>" +
          "</li>"
        );
      })
      .join("");
    $("drafts-list").querySelectorAll("li").forEach((li) => {
      li.addEventListener("click", () => loadDraftDetail(li.getAttribute("data-draft")));
    });
  }

  async function refreshDrafts() {
    try {
      const drafts = await apiJson("/v1/drafts?limit=50");
      renderDraftsList(drafts);
    } catch (_) {}
  }

  function formatCountdown(isoTs) {
    if (!isoTs) return "—";
    const diffSec = Math.round((Date.parse(isoTs) - Date.now()) / 1000);
    if (Number.isNaN(diffSec)) return isoTs;
    if (diffSec <= 0) return "due now";
    if (diffSec < 60) return diffSec + "s";
    if (diffSec < 3600) return Math.floor(diffSec / 60) + "m " + (diffSec % 60) + "s";
    const h = Math.floor(diffSec / 3600);
    const m = Math.floor((diffSec % 3600) / 60);
    return h + "h " + m + "m";
  }

  function renderWatchesList(watches) {
    const items = watches || [];
    $("watches-count").textContent = String(items.length);
    $("watches-list").innerHTML = items
      .map((w) => {
        const ttl = w.expires_at ? " · TTL " + formatCountdown(w.expires_at) : "";
        return (
          '<li data-watch="' + M.escapeHtml(w.watch_id) + '">' +
          '<div class="badge-row">' +
          '<span class="badge target">' + M.escapeHtml(w.probe_kind) + "</span>" +
          '<span class="badge">' + M.escapeHtml(w.state) + "</span>" +
          "</div>" +
          "<strong>" + M.escapeHtml(w.label) + "</strong>" +
          '<div class="item-meta">next ' + M.escapeHtml(formatCountdown(w.next_check_at)) + M.escapeHtml(ttl) + "</div>" +
          "</li>"
        );
      })
      .join("");
    $("watches-list").querySelectorAll("li").forEach((li) => {
      li.addEventListener("click", () => loadWatchDetail(li.getAttribute("data-watch")));
    });
  }

  async function refreshWatches() {
    try {
      const watches = await apiJson("/v1/watches?limit=50");
      renderWatchesList(watches);
    } catch (_) {}
  }

  function renderMemoryProposalsList(proposals) {
    const items = proposals || [];
    const countEl = $("memory-proposals-count");
    const listEl = $("memory-proposals-list");
    if (!countEl || !listEl) return;
    countEl.textContent = String(items.length);
    listEl.innerHTML = items
      .map(
        (p) =>
          '<li data-proposal="' + M.escapeHtml(p.proposal_id) + '">' +
          '<div class="badge-row">' +
          '<span class="badge target">' + M.escapeHtml(p.kind) + "</span>" +
          (p.supersedes_id ? '<span class="badge risk-high">supersedes</span>' : "") +
          (p.source_untrusted ? '<span class="badge state-uncertain">external</span>' : "") +
          "</div>" +
          "<strong>" + M.escapeHtml(p.summary) + "</strong>" +
          '<div class="item-meta">' + M.escapeHtml(p.proposal_id) + (p.canonical_key ? " · " + M.escapeHtml(p.canonical_key) : "") + "</div>" +
          "</li>"
      )
      .join("");
    listEl.querySelectorAll("li").forEach((li) => {
      li.addEventListener("click", () => showMemoryPanel());
    });
  }

  function renderCandidateRunsList(runs) {
    const items = runs || [];
    const countEl = $("candidates-count");
    const listEl = $("candidates-list");
    if (!countEl || !listEl) return;
    countEl.textContent = String(items.length);
    listEl.innerHTML = items
      .map(
        (r) =>
          '<li data-run="' + M.escapeHtml(r.run_id) + '">' +
          '<div class="badge-row">' +
          '<span class="badge target">' + M.escapeHtml(r.task_id) + "</span>" +
          '<span class="badge">' + M.escapeHtml(r.state) + "</span>" +
          '<span class="badge">N=' + r.candidate_count + "</span>" +
          "</div>" +
          "<strong>" + M.escapeHtml(r.run_id) + "</strong>" +
          '<div class="item-meta">' + (r.winner_candidate_id ? "winner " + M.escapeHtml(r.winner_candidate_id) : "awaiting selection") + "</div>" +
          "</li>"
      )
      .join("");
    listEl.querySelectorAll("li").forEach((li) => {
      li.addEventListener("click", () => loadCandidateRunDetail(li.getAttribute("data-run")));
    });
  }

  function renderQueue(snap) {
    renderDraftsList(snap.pending_drafts || []);
    renderMemoryProposalsList(snap.pending_memory_proposals || []);
    renderCandidateRunsList(snap.active_candidate_runs || []);
    renderWatchesList(snap.active_watches || []);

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

  async function loadDraftDetail(draftId) {
    document.querySelector(".layout").setAttribute("data-active-tab", "detail");
    const box = $("detail-body");
    box.innerHTML = '<p class="muted">Loading draft ' + M.escapeHtml(draftId) + "…</p>";
    try {
      const data = await apiJson("/v1/drafts/" + encodeURIComponent(draftId));
      const d = data.draft;
      const reqKey = !!data.requires_passkey;
      const art = data.delivery_artifact;
      const receiptHtml = d.delivery_artifact_id
        ? '<div class="badge-row"><button type="button" id="receipt-btn" class="badge receipt" data-art="' +
          M.escapeHtml(d.delivery_artifact_id) + '">Delivery Receipt ' + M.escapeHtml(d.delivery_artifact_id) +
          "</button></div>" +
          '<pre id="receipt-detail" class="draft-editor">' +
          M.escapeHtml(art ? JSON.stringify({ artifact_id: art.artifact_id, kind: art.kind, receipt_sha256: art.receipt_sha256, recorded_at: art.recorded_at }, null, 2) : "Click Delivery Receipt to inspect.") +
          "</pre>"
        : "";

      const editorDisabled = d.state !== "pending_review" ? " disabled" : "";
      const approveSection = d.state === "pending_review"
        ? '<div class="approve-bar">' +
          '<button type="button" id="draft-save-btn" class="btn secondary">Save Edit</button>' +
          '<button type="button" id="draft-approve-btn" class="btn ok">' + (reqKey ? "Approve &amp; Send (Passkey)" : "Approve &amp; Send") + "</button>" +
          '<button type="button" id="draft-reject-btn" class="btn danger">Reject</button>' +
          "</div>" +
          (reqKey && data.passkey_enrolled_count === 0
            ? '<p class="muted" style="color:var(--warn)">Passkey required under policy (' + M.escapeHtml(data.passkey_policy) + '), but none enrolled. Enroll a passkey from the top bar first.</p>'
            : "")
        : "";

      const reconcileSection = d.state === "send_uncertain"
        ? '<div class="reconcile-card">' +
          "<strong>Verify &amp; Reconcile (SendUncertain — never auto-retried)</strong>" +
          '<div class="muted">' + M.escapeHtml(d.error_detail || "Delivery outcome unknown; verify externally before retrying.") + "</div>" +
          '<div class="approve-bar">' +
          '<button type="button" id="rec-probe-btn" class="btn primary">Verify via Connector (Read-Only)</button>' +
          '<button type="button" id="rec-sent-btn" class="btn secondary">Confirm Sent</button>' +
          '<button type="button" id="rec-notsent-btn" class="btn warn">Confirm Not Sent (Re-open)</button>' +
          "</div></div>"
        : "";

      box.innerHTML =
        '<div class="detail-card">' +
        '<div class="badge-row">' +
        '<span class="badge target">' + M.escapeHtml(d.connector) + ":" + M.escapeHtml(d.action_kind) + "</span>" +
        '<span class="badge">' + M.escapeHtml(d.state) + "</span>" +
        '<span class="badge">rev ' + d.revision + "</span>" +
        '<span class="badge">sha256:' + M.escapeHtml((d.payload_sha256 || "").slice(0, 12)) + "</span>" +
        "</div>" +
        "<h3>" + M.escapeHtml(d.target_summary) + "</h3>" +
        (d.rationale ? '<p class="muted">Rationale: ' + M.escapeHtml(d.rationale) + "</p>" : "") +
        receiptHtml +
        '<label class="muted">Target</label>' +
        '<input id="draft-target-input" class="draft-editor" value="' + M.escapeHtml(d.target_summary) + '"' + editorDisabled + ">" +
        '<label class="muted">Payload JSON</label>' +
        '<textarea id="draft-payload-input" rows="8" class="draft-editor"' + editorDisabled + ">" +
        M.escapeHtml(JSON.stringify(d.payload_json, null, 2)) + "</textarea>" +
        approveSection +
        reconcileSection +
        "</div>";

      const receiptBtn = $("receipt-btn");
      if (receiptBtn) {
        receiptBtn.addEventListener("click", async () => {
          try {
            const artId = receiptBtn.getAttribute("data-art");
            const fullArt = await apiJson("/v1/artifacts/" + encodeURIComponent(artId));
            const pre = $("receipt-detail");
            if (pre) pre.textContent = JSON.stringify(fullArt, null, 2);
          } catch (e) {
            alert("Load receipt failed: " + e.message);
          }
        });
      }

      const saveBtn = $("draft-save-btn");
      if (saveBtn) {
        saveBtn.addEventListener("click", async () => {
          try {
            const parsed = JSON.parse($("draft-payload-input").value);
            await apiJson("/v1/drafts/" + encodeURIComponent(d.draft_id), {
              method: "PATCH",
              body: JSON.stringify({
                expected_revision: d.revision,
                target_summary: $("draft-target-input").value,
                payload_json: parsed
              })
            });
            await loadDraftDetail(d.draft_id);
            loadSnapshot();
          } catch (e) {
            alert("Save edit failed: " + e.message);
          }
        });
      }

      const approveBtn = $("draft-approve-btn");
      if (approveBtn) {
        approveBtn.addEventListener("click", async () => {
          try {
            const body = {
              expected_revision: d.revision,
              expected_digest: d.payload_sha256
            };
            if (reqKey) {
              const opts = await apiJson("/v1/drafts/" + encodeURIComponent(d.draft_id) + "/assertion/options", {
                method: "POST",
                body: "{}"
              });
              const cred = await navigator.credentials.get(decodeRequestOptions(opts.public_key_options));
              body.challenge_id = opts.challenge_id;
              body.credential = encodeAssertionCred(cred);
            }
            await apiJson("/v1/drafts/" + encodeURIComponent(d.draft_id) + "/approve", {
              method: "POST",
              body: JSON.stringify(body)
            });
            await loadDraftDetail(d.draft_id);
            loadSnapshot();
          } catch (e) {
            alert("Approve failed: " + e.message);
          }
        });
      }

      const rejectBtn = $("draft-reject-btn");
      if (rejectBtn) {
        rejectBtn.addEventListener("click", async () => {
          const reason = prompt("Rejection reason (optional):") || "";
          try {
            await apiJson("/v1/drafts/" + encodeURIComponent(d.draft_id) + "/reject", {
              method: "POST",
              body: JSON.stringify({ reason })
            });
            await loadDraftDetail(d.draft_id);
            loadSnapshot();
          } catch (e) {
            alert("Reject failed: " + e.message);
          }
        });
      }

      const recProbe = $("rec-probe-btn");
      if (recProbe) {
        recProbe.addEventListener("click", async () => {
          try {
            await apiJson("/v1/drafts/" + encodeURIComponent(d.draft_id) + "/reconcile", {
              method: "POST",
              body: JSON.stringify({})
            });
            await loadDraftDetail(d.draft_id);
            loadSnapshot();
          } catch (e) {
            alert("Reconcile probe failed: " + e.message);
          }
        });
      }
      const recSent = $("rec-sent-btn");
      if (recSent) {
        recSent.addEventListener("click", async () => {
          try {
            await apiJson("/v1/drafts/" + encodeURIComponent(d.draft_id) + "/reconcile", {
              method: "POST",
              body: JSON.stringify({ outcome: "confirmed_sent", note: "verified by operator" })
            });
            await loadDraftDetail(d.draft_id);
            loadSnapshot();
          } catch (e) {
            alert("Reconcile failed: " + e.message);
          }
        });
      }
      const recNotSent = $("rec-notsent-btn");
      if (recNotSent) {
        recNotSent.addEventListener("click", async () => {
          try {
            await apiJson("/v1/drafts/" + encodeURIComponent(d.draft_id) + "/reconcile", {
              method: "POST",
              body: JSON.stringify({ outcome: "confirmed_not_sent", note: "verified absent by operator" })
            });
            await loadDraftDetail(d.draft_id);
            loadSnapshot();
          } catch (e) {
            alert("Reconcile failed: " + e.message);
          }
        });
      }
    } catch (e) {
      box.innerHTML = '<p class="muted">Error: ' + M.escapeHtml(e.message) + "</p>";
    }
  }

  async function showPasskeyPanel() {
    document.querySelector(".layout").setAttribute("data-active-tab", "detail");
    const box = $("detail-body");
    try {
      const st = await apiJson("/desk/auth/status");
      const list = (st.credentials || [])
        .map((c) => "<li><code>" + M.escapeHtml(c.label) + "</code> · " + M.escapeHtml(c.created_at) + "</li>")
        .join("");
      box.innerHTML =
        '<div class="detail-card">' +
        "<h3>WebAuthn Passkeys &amp; Approval Policy</h3>" +
        '<div class="muted">Policy: <strong>' + M.escapeHtml(st.passkey_policy) + "</strong> (threshold C" + st.high_risk_threshold + ") · RP: " + M.escapeHtml(st.rp_id) + "</div>" +
        '<div class="muted">Session: ' + (st.session_active ? "Active" : "Not logged in") + " · Enrolled: " + st.enrolled_count + "</div>" +
        (list ? "<ul>" + list + "</ul>" : '<p class="muted">No passkeys enrolled yet.</p>') +
        '<input id="pk-label" class="draft-editor" placeholder="Passkey label (e.g. Desktop YubiKey)">' +
        '<div class="approve-bar">' +
        '<button type="button" id="pk-enroll-btn" class="btn primary">Enroll Passkey</button>' +
        '<button type="button" id="pk-login-btn" class="btn secondary">Passkey Login</button>' +
        '<button type="button" id="pk-logout-btn" class="btn secondary">Logout</button>' +
        "</div></div>";

      $("pk-enroll-btn").addEventListener("click", async () => {
        try {
          const label = $("pk-label").value.trim() || "Operator Passkey";
          const opts = await apiJson("/desk/auth/enroll/options", { method: "POST", body: JSON.stringify({ label }) });
          const cred = await navigator.credentials.create(decodeCreationOptions(opts.public_key_options));
          await apiJson("/desk/auth/enroll/finish", {
            method: "POST",
            body: JSON.stringify({ challenge_id: opts.challenge_id, credential: encodeRegistrationCred(cred) })
          });
          showPasskeyPanel();
        } catch (e) {
          alert("Enroll failed: " + e.message);
        }
      });

      $("pk-login-btn").addEventListener("click", async () => {
        try {
          const opts = await apiJson("/desk/auth/login/options", { method: "POST", body: "{}" });
          const cred = await navigator.credentials.get(decodeRequestOptions(opts.public_key_options));
          await apiJson("/desk/auth/login/finish", {
            method: "POST",
            body: JSON.stringify({ challenge_id: opts.challenge_id, credential: encodeAssertionCred(cred) })
          });
          showPasskeyPanel();
        } catch (e) {
          alert("Login failed: " + e.message);
        }
      });

      $("pk-logout-btn").addEventListener("click", async () => {
        try {
          await apiJson("/desk/auth/logout", { method: "POST", body: "{}" });
          showPasskeyPanel();
        } catch (e) {
          alert("Logout failed: " + e.message);
        }
      });
    } catch (e) {
      box.innerHTML = '<p class="muted">Error: ' + M.escapeHtml(e.message) + "</p>";
    }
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
          if (ev.kind === "daemon_notice" && ev.payload && ev.payload.refresh_drafts) {
            refreshDrafts();
          }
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
  async function showWatchesPanel() {
    document.querySelector(".layout").setAttribute("data-active-tab", "detail");
    const box = $("detail-body");
    box.innerHTML = '<p class="muted">Loading watches &amp; routines…</p>';
    try {
      const watches = await apiJson("/v1/watches?include_terminal=true&limit=100");
      renderWatchesList(watches.filter((w) => !["triggered", "expired", "canceled"].includes(w.state)));
      const rows = watches
        .map((w) => {
          const isTerminal = ["triggered", "expired", "canceled"].includes(w.state);
          const pauseOrResume = w.state === "paused"
            ? '<button type="button" class="btn small secondary w-act" data-act="resume" data-id="' + M.escapeHtml(w.watch_id) + '">Resume</button>'
            : '<button type="button" class="btn small secondary w-act" data-act="pause" data-id="' + M.escapeHtml(w.watch_id) + '">Pause</button>';
          return (
            '<div class="detail-card">' +
            '<div class="badge-row">' +
            '<span class="badge target">' + M.escapeHtml(w.probe_kind) + "</span>" +
            '<span class="badge">' + M.escapeHtml(w.state) + "</span>" +
            '<span class="badge">triggers: ' + w.trigger_count + (w.max_triggers != null ? "/" + w.max_triggers : "") + "</span>" +
            "</div>" +
            '<h3><a href="#" class="watch-open-link" data-id="' + M.escapeHtml(w.watch_id) + '">' + M.escapeHtml(w.label) + "</a></h3>" +
            '<div class="item-meta">ID: ' + M.escapeHtml(w.watch_id) +
            " · Next check: " + M.escapeHtml(formatCountdown(w.next_check_at)) +
            (w.expires_at ? " · Expires: " + M.escapeHtml(formatCountdown(w.expires_at)) : "") +
            (w.snoozed_until ? " · Snoozed until: " + M.escapeHtml(w.snoozed_until) : "") +
            "</div>" +
            (isTerminal ? "" :
              '<div class="approve-bar">' +
              '<button type="button" class="btn small primary w-act" data-act="check" data-id="' + M.escapeHtml(w.watch_id) + '">Force Check</button>' +
              pauseOrResume +
              '<button type="button" class="btn small danger w-act" data-act="cancel" data-id="' + M.escapeHtml(w.watch_id) + '">Cancel</button>' +
              "</div>") +
            "</div>"
          );
        })
        .join("");

      box.innerHTML =
        '<div class="detail-card">' +
        "<h3>Watches &amp; Routines</h3>" +
        '<p class="muted">Active read-only probes and cron routines driven by LISTEN qm_events + min-heap deadlines.</p>' +
        '<div class="watch-form">' +
        '<input id="new-watch-label" class="draft-editor" placeholder="Label (e.g. PR #42 CI)">' +
        '<div class="approve-bar">' +
        '<select id="new-watch-kind" class="draft-editor" style="width:auto">' +
        '<option value="gh_pr">gh_pr</option><option value="gh_run">gh_run</option><option value="gh_release">gh_release</option>' +
        '<option value="slack_thread">slack_thread</option><option value="linear_issue">linear_issue</option>' +
        '<option value="gmail_query">gmail_query</option><option value="http">http</option>' +
        '<option value="task_state">task_state</option><option value="cron_routine">cron_routine</option>' +
        "</select>" +
        '<input id="new-watch-interval" class="draft-editor" style="width:90px" type="number" min="30" value="300" title="Interval seconds">' +
        '<input id="new-watch-ttl" class="draft-editor" style="width:110px" placeholder="TTL (e.g. 2h)">' +
        "</div>" +
        '<textarea id="new-watch-spec" rows="3" class="draft-editor" placeholder=\'{"repo":"owner/repo","pr":42}\'></textarea>' +
        '<div class="approve-bar"><button type="button" id="arm-watch-btn" class="btn primary">Arm Watch</button></div>' +
        "</div></div>" +
        (rows || '<p class="muted">No watches configured yet.</p>');

      $("arm-watch-btn").addEventListener("click", async () => {
        try {
          const label = $("new-watch-label").value.trim();
          const probe_kind = $("new-watch-kind").value;
          const interval_secs = parseInt($("new-watch-interval").value, 10) || 300;
          const expires_at = $("new-watch-ttl").value.trim() || null;
          const probe_spec_json = JSON.parse($("new-watch-spec").value || "{}");
          await apiJson("/v1/watches", {
            method: "POST",
            body: JSON.stringify({ label, probe_kind, probe_spec_json, interval_secs, expires_at })
          });
          showWatchesPanel();
        } catch (e) {
          alert("Arm watch failed: " + e.message);
        }
      });

      box.querySelectorAll(".watch-open-link").forEach((a) => {
        a.addEventListener("click", (e) => {
          e.preventDefault();
          loadWatchDetail(a.getAttribute("data-id"));
        });
      });

      box.querySelectorAll(".w-act").forEach((btn) => {
        btn.addEventListener("click", async () => {
          const id = btn.getAttribute("data-id");
          const act = btn.getAttribute("data-act");
          try {
            await apiJson("/v1/watches/" + encodeURIComponent(id) + "/" + act, {
              method: "POST",
              body: "{}"
            });
            showWatchesPanel();
          } catch (e) {
            alert("Watch " + act + " failed: " + e.message);
          }
        });
      });
    } catch (e) {
      box.innerHTML = '<div class="detail-card"><p class="muted">Error: ' + M.escapeHtml(e.message) + "</p></div>";
    }
  }

  async function loadWatchDetail(watchId) {
    document.querySelector(".layout").setAttribute("data-active-tab", "detail");
    const box = $("detail-body");
    box.innerHTML = '<p class="muted">Loading watch ' + M.escapeHtml(watchId) + "…</p>";
    try {
      const data = await apiJson("/v1/watches/" + encodeURIComponent(watchId));
      const w = data.watch;
      const evals = data.evaluations || [];
      const evalHtml = evals.length === 0
        ? '<p class="muted">No evaluations recorded yet.</p>'
        : evals
            .map((ev) => {
              const artBtn = ev.artifact_id
                ? ' <button type="button" class="badge receipt watch-art-btn" data-art="' + M.escapeHtml(ev.artifact_id) + '">' + M.escapeHtml(ev.artifact_id) + "</button>"
                : "";
              return (
                '<div class="note-item">' +
                '<div class="badge-row"><span class="badge">' + M.escapeHtml(ev.outcome) + "</span>" +
                '<span class="muted">' + M.escapeHtml(ev.evaluated_at) + " (" + ev.duration_ms + "ms)</span>" +
                artBtn + "</div>" +
                '<pre class="draft-editor">' + M.escapeHtml(JSON.stringify(ev.evidence_json, null, 2)) + "</pre>" +
                "</div>"
              );
            })
            .join("");
      const isTerminal = ["triggered", "expired", "canceled"].includes(w.state);
      box.innerHTML =
        '<div class="detail-card">' +
        '<div class="badge-row">' +
        '<span class="badge target">' + M.escapeHtml(w.probe_kind) + "</span>" +
        '<span class="badge">' + M.escapeHtml(w.state) + "</span>" +
        '<span class="badge">' + M.escapeHtml(w.on_trigger) + "</span>" +
        "</div>" +
        "<h3>" + M.escapeHtml(w.label) + "</h3>" +
        '<div class="item-meta">ID: ' + M.escapeHtml(w.watch_id) +
        " · Next: " + M.escapeHtml(formatCountdown(w.next_check_at)) + " (" + M.escapeHtml(w.next_check_at) + ")" +
        (w.expires_at ? " · TTL: " + M.escapeHtml(formatCountdown(w.expires_at)) : "") +
        "</div>" +
        '<pre class="draft-editor">' + M.escapeHtml(JSON.stringify(w.probe_spec_json, null, 2)) + "</pre>" +
        (isTerminal ? "" :
          '<div class="approve-bar">' +
          '<button type="button" id="wd-check" class="btn primary">Force Check</button>' +
          (w.state === "paused"
            ? '<button type="button" id="wd-resume" class="btn secondary">Resume</button>'
            : '<button type="button" id="wd-pause" class="btn secondary">Pause</button>') +
          '<button type="button" id="wd-cancel" class="btn danger">Cancel</button>' +
          "</div>") +
        '<pre id="watch-receipt-view" class="draft-editor hidden"></pre>' +
        "</div>" +
        '<div class="detail-card"><h3>Recent Evaluations</h3>' + evalHtml + "</div>";

      if ($("wd-check")) {
        $("wd-check").addEventListener("click", async () => {
          try {
            await apiJson("/v1/watches/" + encodeURIComponent(w.watch_id) + "/check", { method: "POST", body: "{}" });
            loadWatchDetail(w.watch_id);
            refreshWatches();
          } catch (e) { alert("Check failed: " + e.message); }
        });
      }
      if ($("wd-pause")) {
        $("wd-pause").addEventListener("click", async () => {
          await apiJson("/v1/watches/" + encodeURIComponent(w.watch_id) + "/pause", { method: "POST", body: "{}" });
          loadWatchDetail(w.watch_id);
          refreshWatches();
        });
      }
      if ($("wd-resume")) {
        $("wd-resume").addEventListener("click", async () => {
          await apiJson("/v1/watches/" + encodeURIComponent(w.watch_id) + "/resume", { method: "POST", body: "{}" });
          loadWatchDetail(w.watch_id);
          refreshWatches();
        });
      }
      if ($("wd-cancel")) {
        $("wd-cancel").addEventListener("click", async () => {
          await apiJson("/v1/watches/" + encodeURIComponent(w.watch_id) + "/cancel", { method: "POST", body: "{}" });
          loadWatchDetail(w.watch_id);
          refreshWatches();
        });
      }
      box.querySelectorAll(".watch-art-btn").forEach((btn) => {
        btn.addEventListener("click", async () => {
          try {
            const art = await apiJson("/v1/artifacts/" + encodeURIComponent(btn.getAttribute("data-art")));
            const pre = $("watch-receipt-view");
            pre.classList.remove("hidden");
            pre.textContent = JSON.stringify(art, null, 2);
          } catch (e) { alert("Load receipt failed: " + e.message); }
        });
      });
    } catch (e) {
      box.innerHTML = '<div class="detail-card"><p class="muted">Error: ' + M.escapeHtml(e.message) + "</p></div>";
    }
  }

  async function showSettingsPanel() {
    document.querySelector(".layout").setAttribute("data-active-tab", "detail");
    const box = $("detail-body");
    box.innerHTML = '<p class="muted">Loading notification settings…</p>';
    try {
      const data = await apiJson("/v1/notifications?limit=25");
      const subs = data.subscriptions || [];
      const eps = data.episodes || [];
      const vapidKey = data.vapid_public_key || "";
      const qh = data.quiet_hours
        ? data.quiet_hours.start + "–" + data.quiet_hours.end + " (" + data.quiet_hours.tz + ")"
        : "Disabled";
      const savedSubId = localStorage.getItem("qm_desk_push_sub_id") || "";

      const subsHtml = subs.length === 0
        ? '<p class="muted">No Web Push devices subscribed.</p>'
        : subs
            .map((s) =>
              '<div class="note-item"><strong>' + M.escapeHtml(s.device_name) + "</strong> (" + M.escapeHtml(s.endpoint_host) + ") " +
              '<button type="button" class="btn tiny danger unsub-btn" data-id="' + M.escapeHtml(s.sub_id) + '">Remove</button></div>'
            )
            .join("");

      const epsHtml = eps.length === 0
        ? '<p class="muted">No notification episodes recorded.</p>'
        : eps
            .map((ep) =>
              '<div class="note-item"><span class="badge">' + M.escapeHtml(ep.state) + "</span> " +
              '<span class="badge">' + M.escapeHtml(ep.category) + "</span> " +
              "<strong>" + M.escapeHtml(ep.title) + "</strong>" +
              '<div class="item-meta">' + M.escapeHtml(ep.episode_id) + " · attempts=" + ep.attempts + " · " + M.escapeHtml(ep.created_at) + "</div></div>"
            )
            .join("");

      box.innerHTML =
        '<div class="detail-card">' +
        "<h3>Settings &amp; Push Notifications</h3>" +
        '<p class="muted">Quiet Hours: <strong>' + M.escapeHtml(qh) + "</strong></p>" +
        '<label class="toggle" style="margin:8px 0">' +
        '<input type="checkbox" id="push-opt-in-toggle"' + (savedSubId ? " checked" : "") + ">" +
        "<span>Enable Web Push notifications on this device</span>" +
        "</label>" +
        '<div class="approve-bar">' +
        '<button type="button" id="test-notify-btn" class="btn secondary">Send Test Notification</button>' +
        "</div>" +
        (vapidKey ? "" : '<p class="muted">Server VAPID key not configured yet; desktop notify-send remains available.</p>') +
        "</div>" +
        '<div class="detail-card"><h3>Subscribed Devices</h3>' + subsHtml + "</div>" +
        '<div class="detail-card"><h3>Recent Notification Episodes</h3>' + epsHtml + "</div>";

      $("push-opt-in-toggle").addEventListener("change", async (e) => {
        const enabled = e.target.checked;
        try {
          if (enabled) {
            if (!("serviceWorker" in navigator) || !("PushManager" in window)) {
              throw new Error("Web Push is not supported in this browser");
            }
            if (!vapidKey) {
              throw new Error("Server VAPID public key is not configured");
            }
            const perm = await Notification.requestPermission();
            if (perm !== "granted") throw new Error("Notification permission denied");
            const reg = await navigator.serviceWorker.register("/desk/sw.js", { scope: "/desk" });
            const sub = await reg.pushManager.subscribe({
              userVisibleOnly: true,
              applicationServerKey: new Uint8Array(b64urlToBuf(vapidKey))
            });
            const subJson = sub.toJSON();
            const created = await apiJson("/v1/push/subscribe", {
              method: "POST",
              body: JSON.stringify({
                device_name: navigator.platform || "desk-pwa",
                endpoint: subJson.endpoint,
                keys: subJson.keys
              })
            });
            localStorage.setItem("qm_desk_push_sub_id", created.sub_id);
          } else {
            const existingId = localStorage.getItem("qm_desk_push_sub_id");
            if (existingId) {
              await apiJson("/v1/push/subscribe/" + encodeURIComponent(existingId), { method: "DELETE" });
              localStorage.removeItem("qm_desk_push_sub_id");
            }
          }
          showSettingsPanel();
        } catch (err) {
          e.target.checked = !enabled;
          alert("Push toggle failed: " + err.message);
        }
      });

      $("test-notify-btn").addEventListener("click", async () => {
        try {
          await apiJson("/v1/notifications/test", { method: "POST", body: "{}" });
          showSettingsPanel();
        } catch (err) {
          alert("Test notification failed: " + err.message);
        }
      });

      box.querySelectorAll(".unsub-btn").forEach((btn) => {
        btn.addEventListener("click", async () => {
          const sid = btn.getAttribute("data-id");
          await apiJson("/v1/push/subscribe/" + encodeURIComponent(sid), { method: "DELETE" });
          if (localStorage.getItem("qm_desk_push_sub_id") === sid) {
            localStorage.removeItem("qm_desk_push_sub_id");
          }
          showSettingsPanel();
        });
      });
    } catch (e) {
      box.innerHTML = '<div class="detail-card"><p class="muted">Error: ' + M.escapeHtml(e.message) + "</p></div>";
    }
  }

  // -------------------------------------------------------------------------
  // Sprint 4: Memory & Preferences, Skills Catalog, Causal Trace, Candidates
  // -------------------------------------------------------------------------

  async function showMemoryPanel(initialQuery) {
    document.querySelector(".layout").setAttribute("data-active-tab", "detail");
    const box = $("detail-body");
    box.innerHTML = '<p class="muted">Loading memory graph, proposals &amp; skills…</p>';
    const q = initialQuery || "";
    try {
      const [searchRes, proposals, skillsRes] = await Promise.all([
        apiJson("/v1/memory/search?q=" + encodeURIComponent(q) + "&limit=25"),
        apiJson("/v1/memory/proposals?state=pending&limit=25"),
        apiJson("/v1/skills")
      ]);
      renderMemoryProposalsList(proposals);
      const hits = searchRes.hits || [];
      const skills = skillsRes.skills || [];

      const propsHtml = proposals.length === 0
        ? '<p class="muted">No pending memory proposals.</p>'
        : proposals
            .map((p) =>
              '<div class="note-item">' +
              '<div class="badge-row"><span class="badge target">' + M.escapeHtml(p.kind) + "</span>" +
              (p.canonical_key ? '<span class="badge">' + M.escapeHtml(p.canonical_key) + "</span>" : "") +
              (p.supersedes_id ? '<span class="badge risk-high">supersedes ' + M.escapeHtml(p.supersedes_id) + "</span>" : "") +
              (p.source_untrusted ? '<span class="badge state-uncertain">untrusted source</span>' : "") + "</div>" +
              "<strong>" + M.escapeHtml(p.summary) + "</strong>" +
              (p.body ? '<div class="item-meta">' + M.escapeHtml(p.body) + "</div>" : "") +
              '<div class="approve-bar">' +
              '<button type="button" class="btn small ok mp-approve" data-id="' + M.escapeHtml(p.proposal_id) + '">Approve</button>' +
              '<button type="button" class="btn small danger mp-dismiss" data-id="' + M.escapeHtml(p.proposal_id) + '">Dismiss</button>' +
              "</div></div>"
            )
            .join("");

      const hitsHtml = hits.length === 0
        ? '<p class="muted">No matching active memory nodes.</p>'
        : hits
            .map((h) => {
              const n = h.node;
              return (
                '<div class="note-item">' +
                '<div class="badge-row">' +
                '<span class="badge target">' + M.escapeHtml(n.kind) + "</span>" +
                (n.pinned ? '<span class="badge receipt">pinned</span>' : "") +
                (n.canonical_key ? '<span class="badge">' + M.escapeHtml(n.canonical_key) + "</span>" : "") +
                '<span class="badge">score ' + Number(h.score || 0).toFixed(2) + "</span>" +
                (h.hop_distance > 0 ? '<span class="badge">' + h.hop_distance + "-hop</span>" : "") +
                "</div>" +
                '<div><a href="#" class="watch-open-link mem-open" data-id="' + M.escapeHtml(n.node_id) + '"><strong>' + M.escapeHtml(n.summary) + "</strong></a></div>" +
                '<div class="item-meta">' + M.escapeHtml(n.node_id) + " · " + M.escapeHtml((h.matched_via || []).join(", ")) + "</div>" +
                "</div>"
              );
            })
            .join("");

      const skillsHtml = skills.length === 0
        ? '<p class="muted">No skills indexed in configured skills directory.</p>'
        : skills
            .slice(0, 30)
            .map((s) =>
              '<div class="note-item">' +
              '<strong>' + M.escapeHtml(s.name) + '</strong> ' +
              '<button type="button" class="btn tiny secondary skill-load-btn" data-name="' + M.escapeHtml(s.name) + '">Load Body</button>' +
              '<div class="item-meta">' + M.escapeHtml(s.description) + " (" + s.body_bytes + " B)</div></div>"
            )
            .join("");

      box.innerHTML =
        '<div class="detail-card">' +
        "<h3>Memory &amp; Preferences</h3>" +
        '<div class="search-bar">' +
        '<input id="mem-search-input" type="text" placeholder="Hybrid FTS + trigram + 2-hop search…" value="' + M.escapeHtml(q) + '">' +
        '<button type="button" id="mem-search-btn" class="btn small primary">Search</button>' +
        "</div>" +
        '<div class="item-meta">pg_trgm=' + (searchRes.pg_trgm_enabled ? "on" : "fallback") + " · " + Number(searchRes.elapsed_ms || 0).toFixed(2) + " ms</div>" +
        hitsHtml +
        "</div>" +
        '<div class="detail-card"><h3>Pending Memory Proposals (' + proposals.length + ")</h3>" + propsHtml + "</div>" +
        '<div class="detail-card"><h3>Add Active Memory</h3>' +
        '<div class="watch-form">' +
        '<select id="mem-add-kind" class="draft-editor"><option value="preference">preference</option><option value="fact">fact</option><option value="person">person</option><option value="project">project</option><option value="repo">repo</option><option value="service">service</option><option value="workstream">workstream</option><option value="decision_precedent">decision_precedent</option><option value="playbook_note">playbook_note</option></select>' +
        '<input id="mem-add-key" class="draft-editor" placeholder="Canonical key (optional, e.g. pref:pr_style)">' +
        '<input id="mem-add-summary" class="draft-editor" placeholder="Summary (required, <= 280 chars)">' +
        '<textarea id="mem-add-body" rows="2" class="draft-editor" placeholder="Detailed body (optional)"></textarea>' +
        '<div class="approve-bar"><label class="toggle"><input type="checkbox" id="mem-add-pin"><span>Pin to Tier 0</span></label>' +
        '<button type="button" id="mem-add-btn" class="btn small primary">Save Memory</button></div>' +
        "</div></div>" +
        '<div class="detail-card"><h3>Progressive Skills Catalog (' + skills.length + ")</h3>" + skillsHtml +
        '<pre id="skill-body-preview" class="draft-editor hidden"></pre></div>';

      $("mem-search-btn").addEventListener("click", () => showMemoryPanel($("mem-search-input").value.trim()));
      $("mem-search-input").addEventListener("keydown", (e) => {
        if (e.key === "Enter") { e.preventDefault(); showMemoryPanel($("mem-search-input").value.trim()); }
      });
      $("mem-add-btn").addEventListener("click", async () => {
        try {
          await apiJson("/v1/memory/nodes", {
            method: "POST",
            body: JSON.stringify({
              kind: $("mem-add-kind").value,
              canonical_key: $("mem-add-key").value.trim() || null,
              summary: $("mem-add-summary").value.trim(),
              body: $("mem-add-body").value.trim(),
              pinned: $("mem-add-pin").checked
            })
          });
          showMemoryPanel(q);
        } catch (err) { alert("Add memory failed: " + err.message); }
      });
      box.querySelectorAll(".mp-approve").forEach((btn) => {
        btn.addEventListener("click", async () => {
          try {
            await apiJson("/v1/memory/proposals/" + encodeURIComponent(btn.getAttribute("data-id")) + "/approve", { method: "POST", body: "{}" });
            showMemoryPanel(q);
          } catch (err) { alert("Approve failed: " + err.message); }
        });
      });
      box.querySelectorAll(".mp-dismiss").forEach((btn) => {
        btn.addEventListener("click", async () => {
          try {
            await apiJson("/v1/memory/proposals/" + encodeURIComponent(btn.getAttribute("data-id")) + "/dismiss", { method: "POST", body: "{}" });
            showMemoryPanel(q);
          } catch (err) { alert("Dismiss failed: " + err.message); }
        });
      });
      box.querySelectorAll(".mem-open").forEach((a) => {
        a.addEventListener("click", (e) => { e.preventDefault(); loadMemoryNodeDetail(a.getAttribute("data-id")); });
      });
      box.querySelectorAll(".skill-load-btn").forEach((btn) => {
        btn.addEventListener("click", async () => {
          try {
            const res = await apiJson("/v1/skills/" + encodeURIComponent(btn.getAttribute("data-name")));
            const pre = $("skill-body-preview");
            pre.classList.remove("hidden");
            pre.textContent = "// Traced load event: " + res.trace_event_id + "\n\n" + (res.skill ? res.skill.body : "");
          } catch (err) { alert("Load skill failed: " + err.message); }
        });
      });
    } catch (e) {
      box.innerHTML = '<div class="detail-card"><p class="muted">Error: ' + M.escapeHtml(e.message) + "</p></div>";
    }
  }

  async function loadMemoryNodeDetail(nodeId) {
    document.querySelector(".layout").setAttribute("data-active-tab", "detail");
    const box = $("detail-body");
    box.innerHTML = '<p class="muted">Loading memory ' + M.escapeHtml(nodeId) + "…</p>";
    try {
      const detail = await apiJson("/v1/memory/nodes/" + encodeURIComponent(nodeId));
      const n = detail.node;
      const hist = detail.supersession_history || [];
      const histHtml = hist
        .map((h) =>
          '<div class="note-item"><span class="badge">' + M.escapeHtml(h.status) + "</span> " +
          '<a href="#" class="watch-open-link mem-open" data-id="' + M.escapeHtml(h.node_id) + '"><strong>' + M.escapeHtml(h.summary) + "</strong></a>" +
          '<div class="item-meta">' + M.escapeHtml(h.node_id) + " · valid_from=" + M.escapeHtml(h.valid_from) +
          (h.valid_until ? " · valid_until=" + M.escapeHtml(h.valid_until) : "") + "</div></div>"
        )
        .join("");
      box.innerHTML =
        '<div class="detail-card">' +
        '<div class="badge-row"><span class="badge target">' + M.escapeHtml(n.kind) + "</span>" +
        '<span class="badge">' + M.escapeHtml(n.status) + "</span>" +
        (n.pinned ? '<span class="badge receipt">pinned</span>' : "") +
        (n.canonical_key ? '<span class="badge">' + M.escapeHtml(n.canonical_key) + "</span>" : "") + "</div>" +
        "<h3>" + M.escapeHtml(n.summary) + "</h3>" +
        (n.body ? '<pre class="draft-editor">' + M.escapeHtml(n.body) + "</pre>" : "") +
        '<div class="item-meta">' + M.escapeHtml(n.node_id) + " · by " + M.escapeHtml(n.created_by) + "</div>" +
        (n.status === "active"
          ? '<div class="approve-bar">' +
            '<button type="button" id="mem-pin-btn" class="btn small secondary">' + (n.pinned ? "Unpin" : "Pin to Tier 0") + "</button>" +
            '<button type="button" id="mem-back-btn" class="btn small secondary">Back to Memory</button></div>' +
            '<div class="watch-form">' +
            '<input id="mem-sup-summary" class="draft-editor" placeholder="Replacement summary to atomically supersede this memory">' +
            '<textarea id="mem-sup-body" rows="2" class="draft-editor" placeholder="Replacement body (optional)"></textarea>' +
            '<div class="approve-bar"><button type="button" id="mem-sup-btn" class="btn small warn">Supersede Atomically</button></div></div>'
          : '<div class="approve-bar"><button type="button" id="mem-back-btn" class="btn small secondary">Back to Memory</button></div>') +
        "</div>" +
        '<div class="detail-card"><h3>Supersession History (' + hist.length + ")</h3>" + histHtml + "</div>";

      $("mem-back-btn").addEventListener("click", () => showMemoryPanel());
      if ($("mem-pin-btn")) {
        $("mem-pin-btn").addEventListener("click", async () => {
          await apiJson("/v1/memory/nodes/" + encodeURIComponent(n.node_id) + "/pin", {
            method: "POST",
            body: JSON.stringify({ pinned: !n.pinned })
          });
          loadMemoryNodeDetail(n.node_id);
        });
      }
      if ($("mem-sup-btn")) {
        $("mem-sup-btn").addEventListener("click", async () => {
          try {
            const res = await apiJson("/v1/memory/nodes/" + encodeURIComponent(n.node_id) + "/supersede", {
              method: "POST",
              body: JSON.stringify({
                summary: $("mem-sup-summary").value.trim(),
                body: $("mem-sup-body").value.trim()
              })
            });
            loadMemoryNodeDetail(res.new_node.node_id);
          } catch (err) { alert("Supersede failed: " + err.message); }
        });
      }
      box.querySelectorAll(".mem-open").forEach((a) => {
        a.addEventListener("click", (e) => { e.preventDefault(); loadMemoryNodeDetail(a.getAttribute("data-id")); });
      });
    } catch (e) {
      box.innerHTML = '<div class="detail-card"><p class="muted">Error: ' + M.escapeHtml(e.message) + "</p></div>";
    }
  }

  async function showTracesPanel(initialCorrId) {
    document.querySelector(".layout").setAttribute("data-active-tab", "detail");
    const box = $("detail-body");
    box.innerHTML = '<p class="muted">Loading causal traces…</p>';
    try {
      const recent = await apiJson("/v1/traces?limit=25");
      const listHtml = recent.length === 0
        ? '<p class="muted">No causal correlation roots recorded yet.</p>'
        : recent
            .map((r) =>
              '<div class="note-item">' +
              '<a href="#" class="watch-open-link trace-open" data-corr="' + M.escapeHtml(r.root_correlation_id) + '"><strong>' + M.escapeHtml(r.root_correlation_id) + "</strong></a> " +
              '<span class="badge">turns ' + r.turn_count + "</span> " +
              '<span class="badge">drafts ' + r.draft_count + "</span> " +
              '<span class="badge">watches ' + r.watch_count + "</span> " +
              '<span class="badge">tasks ' + r.task_count + "</span>" +
              '<div class="item-meta">' + M.escapeHtml(r.preview || "") + " · " + M.escapeHtml(r.last_activity_at) + "</div></div>"
            )
            .join("");
      box.innerHTML =
        '<div class="detail-card"><h3>Causal Trace Explorer</h3>' +
        '<div class="search-bar">' +
        '<input id="trace-lookup-input" type="text" placeholder="root_correlation_id, turn_id, task_id, draft_id, or watch_id" value="' + M.escapeHtml(initialCorrId || "") + '">' +
        '<button type="button" id="trace-lookup-btn" class="btn small primary">Inspect</button>' +
        "</div>" +
        '<div id="trace-waterfall-mount"></div>' +
        "</div>" +
        '<div class="detail-card"><h3>Recent Correlation Roots</h3>' + listHtml + "</div>";

      $("trace-lookup-btn").addEventListener("click", () => {
        const id = $("trace-lookup-input").value.trim();
        if (id) loadCausalTrace(id);
      });
      box.querySelectorAll(".trace-open").forEach((a) => {
        a.addEventListener("click", (e) => {
          e.preventDefault();
          const id = a.getAttribute("data-corr");
          $("trace-lookup-input").value = id;
          loadCausalTrace(id);
        });
      });
      if (initialCorrId) loadCausalTrace(initialCorrId);
    } catch (e) {
      box.innerHTML = '<div class="detail-card"><p class="muted">Error: ' + M.escapeHtml(e.message) + "</p></div>";
    }
  }

  async function loadCausalTrace(correlationId) {
    const mount = $("trace-waterfall-mount");
    if (!mount) return;
    mount.innerHTML = '<p class="muted">Loading waterfall for ' + M.escapeHtml(correlationId) + "…</p>";
    try {
      const tr = await apiJson("/v1/traces/" + encodeURIComponent(correlationId));
      const spans = tr.spans || [];
      let minStart = Infinity;
      let maxEnd = 0;
      spans.forEach((s) => {
        if (s.start_time_unix_nano > 0) {
          minStart = Math.min(minStart, s.start_time_unix_nano);
          maxEnd = Math.max(maxEnd, s.end_time_unix_nano);
        }
      });
      const totalNs = Math.max(1, maxEnd - (Number.isFinite(minStart) ? minStart : 0));
      const rows = spans
        .map((s) => {
          const leftPct = Number.isFinite(minStart) && s.start_time_unix_nano >= minStart
            ? ((s.start_time_unix_nano - minStart) / totalNs) * 100
            : 0;
          const widthPct = Math.max(2, ((Math.max(0, s.end_time_unix_nano - s.start_time_unix_nano)) / totalNs) * 100);
          const cls = s.status === "ok" ? "status-ok" : (s.status === "error" ? "status-error" : "");
          return (
            '<div class="waterfall-row">' +
            '<div title="' + M.escapeHtml(s.kind + " · " + s.span_id) + '"><code>' + M.escapeHtml(s.name) + "</code></div>" +
            '<div class="waterfall-track"><div class="waterfall-bar ' + cls + '" style="left:' + leftPct.toFixed(1) + '%;width:' + Math.min(100 - leftPct, widthPct).toFixed(1) + '%"></div></div>' +
            '<div class="muted">' + s.duration_ms + "ms</div>" +
            "</div>"
          );
        })
        .join("");
      mount.innerHTML =
        '<div class="badge-row" style="margin-top:8px">' +
        '<span class="badge target">trace ' + M.escapeHtml(tr.trace_id) + "</span>" +
        '<span class="badge">spans ' + tr.span_count + "</span>" +
        '<span class="badge">depth ' + tr.max_causal_depth + "</span>" +
        '<button type="button" id="trace-otel-btn" class="btn tiny secondary">OTel JSON</button>' +
        "</div>" + rows +
        '<pre id="trace-otel-pre" class="draft-editor hidden"></pre>';
      $("trace-otel-btn").addEventListener("click", async () => {
        const otel = await apiJson("/v1/traces/" + encodeURIComponent(correlationId) + "?format=otel");
        const pre = $("trace-otel-pre");
        pre.classList.remove("hidden");
        pre.textContent = JSON.stringify(otel, null, 2);
      });
    } catch (e) {
      mount.innerHTML = '<p class="muted">Trace error: ' + M.escapeHtml(e.message) + "</p>";
    }
  }

  async function showCandidatesPanel() {
    document.querySelector(".layout").setAttribute("data-active-tab", "detail");
    const box = $("detail-body");
    box.innerHTML = '<p class="muted">Loading candidate runs…</p>';
    try {
      const runs = await apiJson("/v1/candidates?limit=25");
      renderCandidateRunsList(runs);
      const listHtml = runs.length === 0
        ? '<p class="muted">No multi-candidate runs yet. Dispatch via chat (`dispatch &lt;task-id&gt; --candidates 3`) or below.</p>'
        : runs
            .map((r) =>
              '<div class="note-item"><a href="#" class="watch-open-link cand-open" data-run="' + M.escapeHtml(r.run_id) + '"><strong>' + M.escapeHtml(r.run_id) + "</strong></a> " +
              '<span class="badge target">' + M.escapeHtml(r.task_id) + "</span> " +
              '<span class="badge">' + M.escapeHtml(r.state) + "</span> " +
              '<span class="badge">N=' + r.candidate_count + "</span>" +
              (r.winner_candidate_id ? ' <span class="badge receipt">winner ' + M.escapeHtml(r.winner_candidate_id) + "</span>" : "") +
              "</div>"
            )
            .join("");
      box.innerHTML =
        '<div class="detail-card"><h3>Multi-Candidate Workflows</h3>' +
        '<div class="search-bar">' +
        '<input id="cand-task-id" type="text" placeholder="Task ID (e.g. t-abc123)">' +
        '<input id="cand-count" type="number" min="2" max="8" value="2" style="max-width:70px">' +
        '<button type="button" id="cand-dispatch-btn" class="btn small primary">Dispatch</button>' +
        "</div>" + listHtml + "</div>";
      $("cand-dispatch-btn").addEventListener("click", async () => {
        try {
          const run = await apiJson("/v1/candidates/dispatch", {
            method: "POST",
            body: JSON.stringify({
              task_id: $("cand-task-id").value.trim(),
              candidate_count: Number($("cand-count").value || 2)
            })
          });
          loadCandidateRunDetail(run.run_id);
        } catch (err) { alert("Dispatch failed: " + err.message); }
      });
      box.querySelectorAll(".cand-open").forEach((a) => {
        a.addEventListener("click", (e) => { e.preventDefault(); loadCandidateRunDetail(a.getAttribute("data-run")); });
      });
    } catch (e) {
      box.innerHTML = '<div class="detail-card"><p class="muted">Error: ' + M.escapeHtml(e.message) + "</p></div>";
    }
  }

  async function loadCandidateRunDetail(runId) {
    document.querySelector(".layout").setAttribute("data-active-tab", "detail");
    const box = $("detail-body");
    box.innerHTML = '<p class="muted">Loading candidate run ' + M.escapeHtml(runId) + "…</p>";
    try {
      const data = await apiJson("/v1/candidates/" + encodeURIComponent(runId));
      const run = data.run;
      const cards = (run.candidates || [])
        .map((c) => {
          const gateBadge = c.gate_passed === true
            ? '<span class="badge receipt">GATES PASS</span>'
            : (c.gate_passed === false ? '<span class="badge state-uncertain">GATES FAIL</span>' : '<span class="badge">gates pending</span>');
          const artBtns = (c.gate_artifact_ids || [])
            .map((aid) => '<button type="button" class="badge receipt cand-art-btn" data-art="' + M.escapeHtml(aid) + '">' + M.escapeHtml(aid) + "</button>")
            .join(" ");
          const canSelect = run.state !== "selected" && c.state !== "failed" && c.state !== "cleaned";
          return (
            '<div class="candidate-card' + (c.state === "winner" ? " winner" : "") + '">' +
            '<div class="badge-row"><span class="badge target">c' + c.candidate_index + "</span>" +
            '<span class="badge">' + M.escapeHtml(c.state) + "</span>" + gateBadge + "</div>" +
            "<strong>" + M.escapeHtml(c.agent_kind + (c.model ? " / " + c.model : "")) + "</strong>" +
            '<div class="item-meta">' + M.escapeHtml(c.candidate_id) + "<br>branch: " + M.escapeHtml(c.branch || "-") +
            (c.head_sha ? "<br>head: " + M.escapeHtml(c.head_sha.slice(0, 12)) : "") + "</div>" +
            (c.gate_summary ? '<div class="item-meta">' + M.escapeHtml(c.gate_summary) + "</div>" : "") +
            (artBtns ? '<div class="badge-row" style="margin-top:6px">' + artBtns + "</div>" : "") +
            (canSelect
              ? '<div class="approve-bar"><button type="button" class="btn small ok cand-select-btn" data-cid="' + M.escapeHtml(c.candidate_id) + '">Select Winner</button></div>'
              : "") +
            "</div>"
          );
        })
        .join("");

      box.innerHTML =
        '<div class="detail-card">' +
        '<div class="badge-row"><span class="badge target">' + M.escapeHtml(run.task_id) + "</span>" +
        '<span class="badge">' + M.escapeHtml(run.state) + "</span>" +
        (run.winner_candidate_id ? '<span class="badge receipt">winner ' + M.escapeHtml(run.winner_candidate_id) + "</span>" : "") + "</div>" +
        "<h3>Candidate Run " + M.escapeHtml(run.run_id) + "</h3>" +
        '<p class="muted">Operator winner selection records the winning candidate locally; it never merges or sends anything externally.</p>' +
        '<input id="cand-select-reason" class="draft-editor" placeholder="Selection reason (optional)">' +
        '<div class="candidate-grid">' + cards + "</div>" +
        '<pre id="cand-receipt-pre" class="draft-editor hidden"></pre>' +
        '<div class="approve-bar"><button type="button" id="cand-back-btn" class="btn small secondary">All Runs</button></div>' +
        "</div>";

      $("cand-back-btn").addEventListener("click", () => showCandidatesPanel());
      box.querySelectorAll(".cand-select-btn").forEach((btn) => {
        btn.addEventListener("click", async () => {
          try {
            await apiJson("/v1/candidates/" + encodeURIComponent(run.run_id) + "/select", {
              method: "POST",
              body: JSON.stringify({
                candidate_id: btn.getAttribute("data-cid"),
                reason: $("cand-select-reason").value.trim()
              })
            });
            loadCandidateRunDetail(run.run_id);
          } catch (err) { alert("Select winner failed: " + err.message); }
        });
      });
      box.querySelectorAll(".cand-art-btn").forEach((btn) => {
        btn.addEventListener("click", async () => {
          const art = await apiJson("/v1/artifacts/" + encodeURIComponent(btn.getAttribute("data-art")));
          const pre = $("cand-receipt-pre");
          pre.classList.remove("hidden");
          pre.textContent = JSON.stringify(art, null, 2);
        });
      });
    } catch (e) {
      box.innerHTML = '<div class="detail-card"><p class="muted">Error: ' + M.escapeHtml(e.message) + "</p></div>";
    }
  }

  $("memory-tab-btn").addEventListener("click", () => showMemoryPanel());
  $("traces-tab-btn").addEventListener("click", () => showTracesPanel());
  $("candidates-tab-btn").addEventListener("click", () => showCandidatesPanel());
  $("watches-tab-btn").addEventListener("click", () => showWatchesPanel());
  $("settings-btn").addEventListener("click", () => showSettingsPanel());
  $("passkey-btn").addEventListener("click", () => showPasskeyPanel());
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
