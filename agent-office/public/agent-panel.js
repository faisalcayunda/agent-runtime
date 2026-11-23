import { renderChats, renderConfig, renderConversation, renderLook } from "./agent-extra.js";

// Painel do agente: resumo público e, depois do login, histórico de runs
// (com os passos de cada uma), issues atribuídas e ações.

const esc = (s) =>
  String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]);

const RUN_STATUS = {
  running: "▶️ running",
  dispatched: "📤 sent",
  queued: "⏳ queued",
  completed: "✅ completed",
  failed: "❌ failed",
  cancelled: "⏹ cancelled",
};
const ISSUE_STATUS = {
  todo: "To do",
  in_progress: "In progress",
  in_review: "In review",
  blocked: "Blocked",
  done: "Done",
  backlog: "Backlog",
  cancelled: "Cancelled",
};
const STATE_LABEL = { working: "Working", blocked: "Blocked", idle: "Idle", offline: "Offline" };

function ago(iso) {
  if (!iso) return "";
  const min = Math.round((Date.now() - new Date(iso)) / 60000);
  if (min < 1) return "just now";
  if (min < 60) return `${min} min ago`;
  if (min < 48 * 60) return `${Math.round(min / 60)} h ago`;
  return `${Math.round(min / 1440)} d ago`;
}
function duration(a, b) {
  if (!a) return "";
  const s = Math.round(((b ? new Date(b) : Date.now()) - new Date(a)) / 1000);
  return s < 60 ? `${s}s` : s < 3600 ? `${Math.round(s / 60)} min` : `${(s / 3600).toFixed(1)} h`;
}

export async function api(path, body) {
  const res = await fetch(path, {
    method: body ? "POST" : "GET",
    credentials: "same-origin",
    headers: body ? { "content-type": "application/json", "x-painel": "1" } : {},
    body: body ? JSON.stringify(body) : undefined,
  });
  const json = await res.json().catch(() => ({}));
  if (!res.ok) throw Object.assign(new Error(json.error ?? `HTTP ${res.status}`), { status: res.status });
  return json;
}

export function createAgentPanel(el, { getAgent, onClose, onAuthChange, onChanged = () => {}, onMeet = () => {} }) {
  let cleanup = () => {};
  let agentId = null;
  let tab = "activity";
  let auth = { enabled: false, auth: false };
  let activity = null;
  let poller = null;
  const openRuns = new Set();

  el.innerHTML = `<button class="close" type="button" aria-label="Close">✕</button><div class="head"></div><div class="body"></div>`;
  const head = el.querySelector(".head");
  const body = el.querySelector(".body");
  el.querySelector(".close").onclick = () => onClose();
  head.addEventListener("click", (e) => {
    const b = e.target.closest("[data-act]");
    if (!b) return;
    if (handleFailAction(b)) return;
    if (b.dataset.act === "meet" || b.dataset.act === "talk") return onMeet(agentId, b.dataset.act === "talk");
    if (b.dataset.act === "rerun" && confirm(`Run ${b.dataset.label} again with this agent?`)) {
      actRaw(() => api(`/api/issues/${b.dataset.issue}/rerun`, {}), `${b.dataset.label} requeued.`);
    }
  });

  function renderHead() {
    const a = getAgent(agentId);
    if (!a) return;
    head.innerHTML = `
      <h2><span>${esc(a.emoji)}</span>${esc(a.name)}</h2>
      <div class="meta"><span class="dot ${a.state}"></span> ${STATE_LABEL[a.state]} · 💻 ${esc(a.machine)} · ${esc(a.provider)}${a.squad ? ` · 👥 ${esc(a.squad)}${a.leader ? " (leader)" : ""}` : ""}</div>
      <div class="meta">${a.today?.runs ? `⚡ <b>${a.today.runs}</b> run${a.today.runs > 1 ? "s" : ""} today · ✅ ${a.today.ok}${a.today.failed ? ` · ❌ ${a.today.failed}` : ""}${a.today.lastAt ? ` · last ${new Date(a.today.lastAt).toLocaleTimeString("en-US", { timeZone: "America/Sao_Paulo", hour: "2-digit", minute: "2-digit" })}` : ""}` : "Has not run anything yet today"}${a.review ? ` · 👀 ${a.review} in review` : ""}</div>
      ${auth.auth ? `<div class="head-actions">
        <button type="button" data-act="talk" title="Opens a conversation between this agent and another, in the same thread">🗣️ Talk to another agent</button>
        <button type="button" data-act="meet" title="Meeting with several agents on one task">🤝 Call to a meeting</button></div>` : ""}
      ${a.work.length ? `<div class="section-title">Now${a.work.length > 1 ? ` · ${a.work.filter((w) => !w.queued).length} at once` : ""}</div>${a.work.map((w) => `<div class="item clickable" data-wrun="${esc(w.id ?? "")}" data-wissue="${esc(w.issue?.id ?? "")}" data-wagent="${esc(a.id)}" title="View details">${w.queued ? "🕓" : w.kind === "chat" ? "💬" : w.kind === "autopilot" ? "⏰" : "📋"} ${w.issue ? `<b>${esc(w.issue.identifier)}</b> ${esc(w.issue.title)}${w.issue.project ? ` <small>· 📁 ${esc(w.issue.project)}</small>` : ""}` : esc(w.about || w.label || w.kind)} <small>· ${w.queued ? "queued" : ago(w.startedAt)}${w.by ? ` · by ${esc(w.by)}` : ""}</small>${w.issue && w.about ? `<div class="sub">📝 ${esc(w.about)}</div>` : ""}${w.now ? `<div class="sub">✍️ ${esc(w.now)}</div>` : ""}</div>`).join("")}` : ""}
      ${a.blocked.length ? `<div class="section-title">🚧 Pending (${a.blocked.length} blocked)</div>${a.blocked
        .map((b) => `<div class="item pend"><div><b>${esc(b.identifier)}</b> ${esc(b.title)}</div>${auth.auth && b.id ? `<div class="run-actions">
            <button type="button" class="primary" data-act="issue-status" data-status="done" data-issue="${b.id}" data-label="${esc(b.identifier)}">✅ Complete</button>
            <button type="button" data-act="issue-status" data-status="todo" data-issue="${b.id}" data-label="${esc(b.identifier)}">↩️ Back to the queue</button>
            <button type="button" data-act="rerun" data-issue="${b.id}" data-label="${esc(b.identifier)}">🔁 Run again</button>
            <button type="button" class="danger" data-act="issue-status" data-status="cancelled" data-issue="${b.id}" data-label="${esc(b.identifier)}">🚫 Cancel</button></div>` : ""}</div>`)
        .join("")}` : ""}
      ${a.description ? `<p class="desc">${esc(a.description)}</p>` : ""}`;
  }

  /** Botões para uma execução que falhou: resolver a issue ou arquivar a falha. */
  function failActions(runId, issue, acked) {
    const iss = issue
      ? `<button type="button" class="primary" data-act="issue-status" data-status="done" data-issue="${issue.id}" data-label="${esc(issue.identifier)}">✅ Complete issue</button>
         <button type="button" class="danger" data-act="issue-status" data-status="cancelled" data-issue="${issue.id}" data-label="${esc(issue.identifier)}">🚫 Cancel issue</button>`
      : "";
    return `${iss}<button type="button" data-act="ack" data-run="${runId}" data-ack="${acked ? "0" : "1"}">${acked ? "↩️ Unarchive failure" : "📦 Archive failure"}</button>`;
  }

  const STATUS_MSG = { done: "completed", cancelled: "cancelled", todo: "moved back to the queue", in_progress: "in progress" };
  /** Trata os botões de falha/pendência (no cabeçalho ou no corpo). Retorna true se tratou. */
  function handleFailAction(b) {
    const { act: kind, run, issue, label, status } = b.dataset;
    if (kind === "issue-status") {
      const verb = { done: "Complete", cancelled: "Cancel", todo: "Move back to the queue" }[status] ?? status;
      if (!confirm(`${verb} ${label}?`)) return true;
      actRaw(() => api(`/api/issues/${issue}/status`, { status }), `${label} ${STATUS_MSG[status] ?? status}.`);
      return true;
    }
    if (kind === "ack") {
      const on = b.dataset.ack === "1";
      actRaw(() => api("/api/acks", { id: run, ack: on }), on ? "Failure archived: removed from pending." : "Failure unarchived.");
      return true;
    }
    return false;
  }

  function renderBody() {
    clearInterval(poller);
    cleanup();
    cleanup = () => {};
    if (!auth.enabled) {
      body.innerHTML = `<p class="muted">History and actions are turned off on this server (no administrator password configured).</p>`;
      return;
    }
    if (!auth.auth) {
      body.innerHTML = `<button type="button" class="primary wide" data-act="login">🔐 Sign in to see history and actions</button>`;
      return;
    }
    body.innerHTML = `
      <div class="tabs" role="tablist">
        ${[["activity", "📜 Activity"], ["chat", "💬 Conversation"], ["chats", "🗨️ Chats"], ["issues", "📋 Issues"], ["new", "➕ Task"], ["look", "👕 Look"], ["config", "⚙️ Settings"]]
          .map(([k, l]) => `<button type="button" role="tab" data-tab="${k}" aria-selected="${tab === k}">${l}</button>`)
          .join("")}
      </div>
      <div class="tab-body"></div>`;
    const tb = body.querySelector(".tab-body");
    if (tab === "new") return renderNew(tb);
    const extra = { chat: renderConversation, chats: renderChats, config: renderConfig, look: renderLook }[tab];
    if (extra) {
      const a = getAgent(agentId);
      cleanup = extra(tb, { agent: a, api, flash, onChanged: (info) => onChanged(agentId, info) }) ?? (() => {});
      return;
    }
    if (!activity) {
      tb.innerHTML = `<p class="muted">Loading…</p>`;
      loadActivity();
      return;
    }
    if (activity.error) {
      tb.innerHTML = `<p class="error">${esc(activity.error)}</p><button type="button" data-act="reload">Try again</button>`;
      return;
    }
    if (tab === "activity") renderActivity(tb);
    else renderIssues(tb);
  }

  function renderActivity(tb) {
    const runs = activity.runs;
    tb.innerHTML =
      `<div class="toolbar"><small class="muted">Latest ${runs.length} runs</small><button type="button" data-act="reload">↻ Refresh</button></div>` +
      (runs.length
        ? runs
            .map((r) => {
              const live = ["running", "dispatched", "queued"].includes(r.status);
              const what = r.issue ? `<b>${esc(r.issue.identifier)}</b> ${esc(r.issue.title)}` : r.kind === "chat" ? `Chat${r.by ? ` with ${esc(r.by)}` : ""}` : esc(r.kind);
              const failed = r.status === "failed";
              return `<div class="run ${live ? "live" : ""} ${failed ? (r.acked ? "acked" : "failed") : ""}" data-run="${r.id}">
                <div class="run-top"><span class="pill">${RUN_STATUS[r.status] ?? esc(r.status)}${failed && r.acked ? " · 📦 archived" : ""}</span><small class="muted">${ago(r.createdAt)} · ${duration(r.startedAt, r.completedAt)}</small></div>
                <div class="run-what">${what}</div>
                ${r.error ? `<div class="error small">${esc(r.error)}</div>` : ""}
                <div class="run-actions">
                  <button type="button" data-act="steps" data-run="${r.id}">${openRuns.has(r.id) ? "▲ Hide steps" : "▼ Show steps"}</button>
                  ${live ? `<button type="button" class="danger" data-act="cancel" data-run="${r.id}">⏹ Cancel</button>` : ""}
                  ${r.issue && !live ? `<button type="button" data-act="rerun" data-issue="${r.issue.id}" data-label="${esc(r.issue.identifier)}">🔁 Run again</button>` : ""}
                  ${failed ? failActions(r.id, r.issue, r.acked) : ""}
                </div>
                <div class="steps" ${openRuns.has(r.id) ? "" : "hidden"}></div>
              </div>`;
            })
            .join("")
        : `<p class="muted">No recent runs.</p>`);
    for (const id of openRuns) loadSteps(id);
    // Enquanto houver run ao vivo aberta, atualiza os passos a cada 6 s.
    if (runs.some((r) => openRuns.has(r.id) && ["running", "dispatched", "queued"].includes(r.status))) {
      poller = setInterval(() => {
        for (const id of openRuns) loadSteps(id);
      }, 6000);
    }
  }

  async function loadSteps(runId) {
    const box = body.querySelector(`.run[data-run="${runId}"] .steps`);
    if (!box) return;
    if (!box.innerHTML) box.innerHTML = `<p class="muted">Loading steps…</p>`;
    try {
      const { messages } = await api(`/api/runs/${runId}/messages`);
      const atBottom = box.scrollTop + box.clientHeight >= box.scrollHeight - 10;
      box.innerHTML = messages.length
        ? messages
            .map((m) =>
              m.type === "text"
                ? `<div class="step text">💬 ${esc(m.text)}</div>`
                : m.type === "tool"
                  ? `<div class="step tool">🔧 <b>${esc(m.tool)}</b> <code>${esc(m.text)}</code></div>`
                  : m.type === "result"
                    ? `<details class="step result"><summary>↳ result</summary><pre>${esc(m.text)}</pre></details>`
                    : "",
            )
            .join("")
        : `<p class="muted">No steps recorded (chats do not always keep messages).</p>`;
      if (atBottom) box.scrollTop = box.scrollHeight;
    } catch (e) {
      box.innerHTML = `<p class="error">${esc(e.message)}</p>`;
    }
  }

  function renderIssues(tb) {
    const issues = activity.issues;
    tb.innerHTML =
      `<div class="toolbar"><small class="muted">Assigned issues (${issues.length} most recent)</small><button type="button" data-act="reload">↻ Refresh</button></div>` +
      (issues.length
        ? issues
            .map(
              (i) => `<div class="issue" data-issue="${i.id}">
                <div><b>${esc(i.identifier)}</b> ${esc(i.title)}</div>
                <div class="issue-actions">
                  <select data-act="status" data-issue="${i.id}" data-label="${esc(i.identifier)}" aria-label="Status of ${esc(i.identifier)}">
                    ${Object.entries(ISSUE_STATUS).map(([k, l]) => `<option value="${k}" ${k === i.status ? "selected" : ""}>${l}</option>`).join("")}
                  </select>
                  <button type="button" data-act="instruct" data-issue="${i.id}">💬 Instruct</button>
                  <button type="button" data-act="rerun" data-issue="${i.id}" data-label="${esc(i.identifier)}">🔁 Run again</button>
                </div>
                <form class="instruct" data-issue="${i.id}" hidden>
                  <textarea required rows="3" placeholder="What should the agent do on this issue?"></textarea>
                  <button type="submit" class="primary">Send to agent</button>
                </form>
              </div>`,
            )
            .join("")
        : `<p class="muted">No assigned issues.</p>`);
  }

  function renderNew(tb) {
    const a = getAgent(agentId);
    tb.innerHTML = `<form class="new-task">
        <label>Title<input name="title" required maxlength="200" placeholder="E.g. Weekly leads report" /></label>
        <label>Instructions<textarea name="prompt" required rows="7" placeholder="Describe the task for ${esc(a?.name ?? "the agent")}…"></textarea></label>
        <button type="submit" class="primary wide">🚀 Create task and start</button>
        <p class="muted small">Creates an issue assigned to the agent; the run starts right away.</p>
        <div class="result"></div>
      </form>`;
  }

  async function loadActivity() {
    const id = agentId;
    if (!id) return;
    try {
      const a = await api(`/api/agents/${id}/activity`);
      if (id !== agentId) return;
      activity = a;
    } catch (e) {
      if (e.status === 401) {
        auth.auth = false;
        onAuthChange(auth);
      }
      activity = { error: e.message };
    }
    renderBody();
  }

  function flash(msg, ok = true) {
    const t = document.createElement("div");
    t.className = `toast ${ok ? "" : "bad"}`;
    t.textContent = msg;
    document.body.appendChild(t);
    setTimeout(() => t.remove(), 4000);
  }

  async function act(fn, okMsg) {
    return actRaw(fn, okMsg);
  }

  async function actRaw(fn, okMsg) {
    try {
      await fn();
      flash(okMsg);
      activity = null;
      renderBody();
      onChanged(agentId);
    } catch (e) {
      flash(e.message, false);
    }
  }

  body.addEventListener("click", (e) => {
    const b = e.target.closest("[data-act], [data-tab]");
    if (!b || b.tagName === "SELECT") return;
    if (b.dataset.tab) {
      tab = b.dataset.tab;
      return renderBody();
    }
    const { act: kind, run, issue, label } = b.dataset;
    if (kind === "login") return login();
    if (handleFailAction(b)) return;
    if (kind === "reload") {
      activity = null;
      return renderBody();
    }
    if (kind === "steps") {
      if (openRuns.has(run)) openRuns.delete(run);
      else openRuns.add(run);
      return renderActivity(body.querySelector(".tab-body"));
    }
    if (kind === "cancel" && confirm("Cancel this run? The agent is stopped immediately.")) {
      return act(() => api(`/api/runs/${run}/cancel`, {}), "Run cancelled.");
    }
    if (kind === "rerun" && confirm(`Run ${label} again with this agent?`)) {
      return act(() => api(`/api/issues/${issue}/rerun`, {}), `${label} reenfileirada.`);
    }
    if (kind === "instruct") {
      const f = body.querySelector(`form.instruct[data-issue="${issue}"]`);
      f.hidden = !f.hidden;
      if (!f.hidden) f.querySelector("textarea").focus();
    }
  });

  body.addEventListener("change", (e) => {
    const s = e.target.closest('select[data-act="status"]');
    if (!s) return;
    const prev = activity.issues.find((i) => i.id === s.dataset.issue)?.status;
    if (!confirm(`Change ${s.dataset.label} to "${ISSUE_STATUS[s.value]}"?`)) {
      s.value = prev;
      return;
    }
    act(() => api(`/api/issues/${s.dataset.issue}/status`, { status: s.value }), `${s.dataset.label}: ${ISSUE_STATUS[s.value]}.`);
  });

  body.addEventListener("submit", async (e) => {
    e.preventDefault();
    const f = e.target;
    const btn = f.querySelector('button[type="submit"]');
    btn.disabled = true;
    try {
      if (f.classList.contains("new-task")) {
        const { issue } = await api(`/api/agents/${agentId}/task`, { title: f.elements.title.value, prompt: f.elements.prompt.value });
        f.querySelector(".result").innerHTML = `<p class="ok">✅ Created <b>${esc(issue.identifier)}</b>. The agent has received the task.</p>`;
        f.reset();
        activity = null;
      } else if (f.classList.contains("instruct")) {
        const a = getAgent(agentId);
        await api(`/api/issues/${f.dataset.issue}/comment`, { text: f.querySelector("textarea").value, agentId, agentName: a?.name });
        flash("Instruction sent; the agent was woken up.");
        f.reset();
        f.hidden = true;
      }
    } catch (err) {
      flash(err.message, false);
    } finally {
      btn.disabled = false;
    }
  });

  async function login() {
    const dlg = document.createElement("dialog");
    dlg.className = "login";
    dlg.innerHTML = `<form method="dialog">
        <h3>🔐 Sign in to the panel</h3>
        <input type="password" name="password" autocomplete="current-password" required placeholder="Administrator password" />
        <p class="error small" hidden></p>
        <div class="row"><button value="cancel" formnovalidate type="submit">Cancel</button><button class="primary" value="ok" type="submit">Sign in</button></div>
      </form>`;
    document.body.appendChild(dlg);
    dlg.showModal();
    const form = dlg.querySelector("form");
    form.addEventListener("submit", async (e) => {
      if (e.submitter?.value !== "ok") return dlg.close();
      e.preventDefault();
      try {
        await api("/api/login", { password: form.password.value });
        auth = await api("/api/me");
        onAuthChange(auth);
        dlg.close();
        activity = null;
        if (agentId) renderBody();
      } catch (err) {
        const p = form.querySelector(".error");
        p.hidden = false;
        p.textContent = err.message;
      }
    });
    dlg.addEventListener("close", () => dlg.remove());
  }

  return {
    async init() {
      auth = await api("/api/me").catch(() => ({ enabled: false, auth: false }));
      onAuthChange(auth);
      return auth;
    },
    login,
    get auth() {
      return auth;
    },
    async logout() {
      await api("/api/logout", {}).catch(() => {});
      auth = { ...auth, auth: false };
      onAuthChange(auth);
      if (agentId) renderBody();
    },
    /** Abre o painel do agente já numa aba (ex.: "new", "chat"). */
    showTab(id, t) {
      this.show(id);
      if (!id) return;
      tab = t;
      renderBody();
    },
    show(id) {
      if (id !== agentId) {
        agentId = id;
        activity = null;
        openRuns.clear();
        tab = "activity";
      }
      el.hidden = !id;
      if (!id) {
        cleanup();
        cleanup = () => {};
        return clearInterval(poller);
      }
      renderHead();
      renderBody();
    },
    /** A cada atualização do escritório: só o resumo, para não apagar formulários. */
    refresh() {
      if (agentId) renderHead();
    },
  };
}
