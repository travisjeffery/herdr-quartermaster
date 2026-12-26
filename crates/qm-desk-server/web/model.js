// Pure client-side render model & safe zero-CDN Markdown renderer.
window.DeskModel = (function () {
  function escapeHtml(raw) {
    return String(raw || "")
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");
  }

  function renderMarkdown(text) {
    const src = String(text || "");
    const parts = src.split(/```/);
    let html = "";
    for (let i = 0; i < parts.length; i++) {
      if (i % 2 === 1) {
        const lines = parts[i].split("\n");
        const body = lines.length > 1 && /^[a-z0-9_-]+$/i.test(lines[0].trim())
          ? lines.slice(1).join("\n")
          : parts[i];
        html += "<pre><code>" + escapeHtml(body) + "</code></pre>";
      } else {
        let seg = escapeHtml(parts[i]);
        seg = seg.replace(/`([^`]+)`/g, "<code>$1</code>");
        seg = seg.replace(/\*\*([^*]+)\*\*/g, "<strong>$1</strong>");
        seg = seg.replace(/\n/g, "<br>");
        html += seg;
      }
    }
    return html;
  }

  function createState() {
    return {
      threadId: null,
      streamId: null,
      lastSeq: 0,
      messages: [],
      byInput: {},
      byTurn: {},
      uncertain: [],
      activeTool: null,
      toolLog: [],
      replyTo: null
    };
  }

  function applyEvent(state, ev) {
    if (!ev || typeof ev.seq !== "number" || ev.seq <= state.lastSeq) return false;
    state.lastSeq = ev.seq;
    state.streamId = ev.stream_id || state.streamId;
    const p = ev.payload || {};

    switch (ev.kind) {
      case "input_admitted": {
        const item = {
          role: "user",
          inputId: ev.input_id,
          lane: ev.lane || "main",
          state: p.state || "admitted",
          text: p.text_body || "",
          replyTo: p.reply_to || null
        };
        state.byInput[ev.input_id] = item;
        state.messages.push(item);
        break;
      }
      case "input_state": {
        const item = state.byInput[ev.input_id];
        if (item) item.state = p.state || item.state;
        if (p.state === "uncertain") {
          if (!state.uncertain.some((u) => u.input_id === ev.input_id)) {
            state.uncertain.push({
              input_id: ev.input_id,
              reconcile_note: p.reconcile_note || "fate unknown"
            });
          }
        } else if (p.state === "reconciled") {
          state.uncertain = state.uncertain.filter((u) => u.input_id !== ev.input_id);
        }
        break;
      }
      case "turn_start": {
        const msg = {
          role: "assistant",
          turnId: ev.turn_id,
          inputId: ev.input_id,
          lane: ev.lane || "main",
          text: "",
          done: false
        };
        state.byTurn[ev.turn_id] = msg;
        state.messages.push(msg);
        break;
      }
      case "assistant_text_delta": {
        let msg = state.byTurn[ev.turn_id];
        if (!msg) {
          msg = { role: "assistant", turnId: ev.turn_id, lane: ev.lane || "main", text: "", done: false };
          state.byTurn[ev.turn_id] = msg;
          state.messages.push(msg);
        }
        msg.text += p.delta || "";
        break;
      }
      case "assistant_message": {
        let msg = state.byTurn[ev.turn_id];
        if (!msg) {
          msg = { role: "assistant", turnId: ev.turn_id, lane: ev.lane || "main", text: "", done: true };
          state.byTurn[ev.turn_id] = msg;
          state.messages.push(msg);
        }
        msg.text = p.text || msg.text;
        msg.done = true;
        break;
      }
      case "tool_start": {
        state.activeTool = p.tool_name || "tool";
        state.toolLog.push("START " + state.activeTool + " " + (p.summary || ""));
        break;
      }
      case "tool_end": {
        state.toolLog.push("END " + (p.tool_name || "tool") + (p.ok ? " ok" : " err"));
        state.activeTool = null;
        break;
      }
      case "turn_end": {
        const msg = state.byTurn[ev.turn_id];
        if (msg) msg.done = true;
        state.activeTool = null;
        break;
      }
      case "session_rotated": {
        state.messages.push({
          role: "notice",
          text: "Session rotated (" + (p.reason || "settled") + ")"
        });
        break;
      }
      case "daemon_notice": {
        const text = p.message || p.reason || p.error || p.notice_kind || "Daemon notice";
        state.messages.push({
          role: "notice",
          text: text,
          noticeKind: p.notice_kind || "",
          draftId: p.draft_id || null
        });
        break;
      }
      default:
        break;
    }
    return true;
  }

  return { escapeHtml, renderMarkdown, createState, applyEvent };
})();
