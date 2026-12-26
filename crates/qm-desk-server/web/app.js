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

  function renderQueue(snap) {
    renderDraftsList(snap.pending_drafts || []);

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
