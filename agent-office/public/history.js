// Histórico: o que já rodou e o que foi feito.
// - Execuções: últimas runs de todos os agentes (tarefas, chats, agendadas).
// - Agendadas: execuções das tarefas agendadas (autopilots), com falhas em destaque.
// - Issues: todas as tarefas em ordem de atividade (a mais recente primeiro), por dia.

import { api } from "./agent-panel.js";

const esc = (s) =>
  String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]);
const TZ = { timeZone: "America/Sao_Paulo" };
const hm = (d) => new Date(d).toLocaleTimeString("en-US", { ...TZ, hour: "2-digit", minute: "2-digit" });
const dayKey = (d) => new Date(d).toLocaleDateString("en-US", { ...TZ, year: "numeric", month: "2-digit", day: "2-digit" });
function dayLabel(d) {
  const k = dayKey(d);
  if (k === dayKey(Date.now())) return "Today";
  if (k === dayKey(Date.now() - 86400_000)) return "Yesterday";
  return new Date(d).toLocaleDateString("en-US", { ...TZ, weekday: "long", day: "2-digit", month: "long" });
}
function dur(a, b) {
  if (!a || !b) return "";
  const s = Math.max(0, (new Date(b) - new Date(a)) / 1000);
  return s < 60 ? `${Math.round(s)} s` : s < 3600 ? `${Math.round(s / 60)} min` : `${(s / 3600).toFixed(1)} h`;
}
const RUN_ST = {
  completed: ["✅", "ok", "Completed"],
  succeeded: ["✅", "ok", "Completed"],
  done: ["✅", "ok", "Completed"],
  failed: ["❌", "bad", "Failed"],
  error: ["❌", "bad", "Failed"],
  cancelled: ["⏹", "muted", "Cancelled"],
  canceled: ["⏹", "muted", "Cancelled"],
  running: ["⏳", "live", "Running"],
  dispatched: ["⏳", "live", "Starting"],
  queued: ["🕓", "muted", "Queued"],
  pending: ["🕓", "muted", "Queued"],
  skipped: ["⏭", "muted", "Skipped"],
};
const ISSUE_ST = {
  backlog: ["Backlog", "muted"], todo: ["To do", "muted"], in_progress: ["In progress", "live"], in_review: ["In review", "warn"],
  blocked: ["Blocked", "bad"], done: ["Done", "ok"], cancelled: ["Cancelled", "muted"],
};
const KIND = { direct: "Task", chat: "Chat", autopilot: "Scheduled", mention: "Mention", comment: "Comment" };

export function createHistory(el, { getData, getAuth, login, onAgent, onSchedule, onIssue, onRun, toast }) {
  let tab = "runs";
  let filter = "all";
  let q = "";
  const selected = new Set(); // issues marcadas para ação em lote
  let found = null; // resultado da busca no servidor (títulos, descrições e comentários)
  const source = (t) => (t === "chats" ? "runs" : t); // a aba Chats usa as execuções
  let issuePages = 3; // páginas de 100 issues (as mais recentes primeiro)
  const loaded = {}; // tab → { at, items }
  let loading = false;

  const agentOf = (id) => getData()?.agents.find((a) => a.id === id);
  const who = (id) => {
    const a = agentOf(id);
    return a ? `<button type="button" class="h-agent" data-agent="${esc(a.id)}">${esc(a.emoji)} ${esc(a.name)}</button>` : `<span class="muted">—</span>`;
  };

  async function load(fresh = false) {
    if (!getAuth().auth) {
      el.innerHTML = `<div class="h-empty"><p>History shows Multica runs and issues — sign in to see it.</p><button type="button" class="primary" data-h="login">🔐 Sign in</button></div>`;
      return;
    }
    const key = source(tab);
    if (loaded[key] && !fresh) return render();
    loading = true;
    render();
    const path = { runs: "/api/history/runs", schedules: "/api/history/schedules", issues: "/api/history/issues" }[key];
    try {
      const qs = new URLSearchParams();
      if (fresh) qs.set("refresh", "1");
      if (key === "issues" && issuePages > 3) qs.set("pages", String(issuePages));
      const res = await api(`${path}${qs.size ? `?${qs}` : ""}`);
      loaded[key] = { at: Date.now(), items: res.runs ?? res.issues ?? [], more: Boolean(res.more) };
    } catch (e) {
      loaded[key] = { at: Date.now(), items: [], error: e.message };
    }
    loading = false;
    render();
  }

  function head(items) {
    const tabs = [
      ["runs", "⏱️ Runs"],
      ["chats", "💬 Chats"],
      ["schedules", "⏰ Scheduled"],
      ["issues", "📋 Issues"],
    ];
    const chips =
      tab === "issues"
        ? [["all", "All"], ["done", "Done"], ["in_progress", "In progress"], ["in_review", "In review"], ["todo", "To do"], ["blocked", "Blocked"], ["cancelled", "Cancelled"]]
        : [["all", "All"], ["ok", "Completed"], ["bad", "Failed"], ["live", "Running"]];
    return `
      <div class="h-top">
        <div class="h-tabs">${tabs.map(([k, l]) => `<button type="button" data-tab="${k}" aria-pressed="${tab === k}">${l}</button>`).join("")}</div>
        <input class="h-search" placeholder="${tab === "issues" ? "🔎 Filter… (Enter also searches descriptions and comments)" : "🔎 Filter by agent, issue or title…"}" value="${esc(q)}" />
        <button type="button" data-h="reload" title="Read from Multica again">↻ Refresh</button>
      </div>
      ${summary(items)}
      <div class="h-chips">${chips.map(([k, l]) => `<button type="button" data-f="${k}" aria-pressed="${filter === k}">${l}</button>`).join("")}
        ${loaded[source(tab)]?.at ? `<small class="muted">read at ${hm(loaded[source(tab)].at)} · click a row to manage it</small>` : ""}</div>
      ${tab === "issues" && selected.size ? `<div class="h-bulk"><b>${selected.size} selected</b>
        <select class="h-bulk-status">${Object.entries(ISSUE_ST).map(([k, [l]]) => `<option value="${k}" ${k === "done" ? "selected" : ""}>${esc(l)}</option>`).join("")}</select>
        <button type="button" class="primary" data-h="bulk">Apply status</button><button type="button" data-h="unselect">Clear selection</button></div>` : ""}
      ${found ? `<div class="h-found">🔎 ${found.loading ? "Searching" : `${found.items.length} result${found.items.length === 1 ? "" : "s"}`} for “${esc(found.q)}” in titles, descriptions and comments <button type="button" data-h="unfind">✕ clear</button></div>` : ""}`;
  }

  /** Cartões de resumo (últimas 24 h) e alerta de falta de créditos. */
  function summary(items) {
    if (!items?.length) return "";
    const since = Date.now() - 86400_000;
    if (tab === "issues") {
      const done = items.filter((i) => i.status === "done" && new Date(i.activityAt) > since).length;
      const open = items.filter((i) => ["todo", "in_progress", "in_review", "backlog"].includes(i.status)).length;
      const blocked = items.filter((i) => i.status === "blocked").length;
      const created = items.filter((i) => new Date(i.createdAt) > since).length;
      return `<div class="h-cards">${card("✅", done, "completed in 24 h")}${card("🆕", created, "created in 24 h")}${card("🔄", open, "open")}${card("⛔", blocked, "blocked", blocked ? "bad" : "")}</div>`;
    }
    const at = (r) => r.createdAt ?? r.at;
    const day = items.filter((r) => new Date(at(r)) > since);
    const ok = day.filter((r) => RUN_ST[r.status]?.[1] === "ok").length;
    const bad = day.filter((r) => RUN_ST[r.status]?.[1] === "bad").length;
    const live = items.filter((r) => RUN_ST[r.status]?.[1] === "live").length;
    const rate = ok + bad ? Math.round((ok / (ok + bad)) * 100) : null;
    const credits = items.slice(0, 40).some((r) => /out of credits|sem cr[eé]dito/i.test(r.failure ?? r.error ?? ""));
    return `${credits ? `<div class="h-alert">⚠️ Recent runs failed with <b>“workspace is out of credits”</b>: the Multica workspace has no credits left. Ask the workspace owner to top it up — until then, tasks and scheduled runs will not run.</div>` : ""}
      <div class="h-cards">${card("▶️", day.length, "runs in 24 h")}${card("✅", ok, "completed")}${card("❌", bad, "failed", bad ? "bad" : "")}${card("📈", rate == null ? "—" : `${rate}%`, "success rate")}${card("⏳", live, "running now")}</div>`;
  }
  const card = (icon, n, label, cls = "") => `<div class="h-card ${cls}"><span>${icon}</span><b>${n}</b><small>${label}</small></div>`;

  function match(text) {
    return !q || text.toLowerCase().normalize("NFD").replace(/[̀-ͯ]/g, "").includes(q.toLowerCase().normalize("NFD").replace(/[̀-ͯ]/g, ""));
  }

  function rowsRuns(items) {
    return items
      .filter((r) => filter === "all" || RUN_ST[r.status]?.[1] === filter)
      .filter((r) => match(`${agentOf(r.agentId)?.name ?? ""} ${r.issue?.identifier ?? ""} ${r.issue?.title ?? ""} ${r.by ?? ""} ${r.error ?? ""}`))
      .map((r) => {
        const [ic, cls, label] = RUN_ST[r.status] ?? ["•", "muted", r.status];
        const what = r.issue ? `<b>${esc(r.issue.identifier)}</b> ${esc(r.issue.title)}` : esc(r.kind === "chat" ? `Chat${r.by ? ` with ${r.by}` : ""}` : (KIND[r.kind] ?? r.kind));
        return {
          at: r.createdAt,
          html: `<div class="h-row clickable" data-st="${cls}" ${r.issueId ? `data-open-issue="${esc(r.issueId)}"` : `data-open-run="${esc(r.id)}"`}>
            <span class="h-time">${hm(r.createdAt)}</span>
            <span class="h-st ${cls}" title="${esc(label)}">${ic} ${esc(label)}</span>
            <span class="h-what">${what}<small>${esc(KIND[r.kind] ?? r.kind ?? "")}${r.by ? ` · by ${esc(r.by)}` : ""}${r.completedAt ? ` · ${dur(r.startedAt ?? r.createdAt, r.completedAt)}` : ""}</small>
              ${r.error ? `<small class="h-err">${esc(r.error)}</small>` : ""}</span>
            ${who(r.agentId)}
          </div>`,
        };
      });
  }

  function rowsSchedules(items) {
    return items
      .filter((r) => filter === "all" || RUN_ST[r.status]?.[1] === filter)
      .filter((r) => match(`${r.title} ${agentOf(r.agentId)?.name ?? ""} ${r.failure ?? ""}`))
      .map((r) => {
        const [ic, cls, label] = RUN_ST[r.status] ?? ["•", "muted", r.status];
        return {
          at: r.at,
          html: `<div class="h-row ${r.issueId ? "clickable" : ""}" data-st="${cls}" ${r.issueId ? `data-open-issue="${esc(r.issueId)}"` : ""}>
            <span class="h-time">${hm(r.at)}</span>
            <span class="h-st ${cls}">${ic} ${esc(label)}</span>
            <span class="h-what"><button type="button" class="h-link" data-sched="${esc(r.scheduleId)}">⏰ ${esc(r.title)}</button>
              <small>${r.source === "manual" ? "manual trigger" : r.source === "schedule" ? "on schedule" : esc(r.source ?? "")}${r.completedAt ? ` · ${dur(r.at, r.completedAt)}` : ""}</small>
              ${r.failure ? `<small class="h-err">${esc(r.failure)}</small>` : ""}</span>
            ${who(r.agentId)}
          </div>`,
        };
      });
  }

  function rowsIssues(items) {
    return items
      .filter((i) => filter === "all" || i.status === filter)
      .filter((i) => match(`${i.identifier} ${i.title} ${agentOf(i.assignee)?.name ?? ""}`))
      .map((i) => {
        const [label, cls] = ISSUE_ST[i.status] ?? [i.status, "muted"];
        return {
          at: i.activityAt,
          html: `<div class="h-row clickable ${selected.has(i.id) ? "sel" : ""}" data-open-issue="${esc(i.id)}">
            <span class="h-time"><input type="checkbox" class="h-sel" data-sel="${esc(i.id)}" ${selected.has(i.id) ? "checked" : ""} aria-label="Select ${esc(i.identifier)}" /> ${hm(i.activityAt)}</span>
            <span class="h-st ${cls}">${esc(label)}</span>
            <span class="h-what"><b>${esc(i.identifier)}</b> ${esc(i.title)}<small>${i.createdAt ? `created ${esc(dayKey(i.createdAt))} ${hm(i.createdAt)}` : ""}${i.match ? ` · found in ${i.match === "comment" ? "comment" : i.match === "description" ? "description" : "title"}` : ""}</small></span>
            ${i.assignee ? who(i.assignee) : `<span class="muted">${i.assigneeType === "member" ? "👤 member" : "—"}</span>`}
          </div>`,
        };
      });
  }

  function render() {
    const st = tab === "issues" && found ? { at: Date.now(), items: found.items } : loaded[source(tab)];
    const items = (st?.items ?? []).filter((r) => tab !== "chats" || r.kind === "chat");
    let body;
    if (loading && !st) body = `<p class="muted">⏳ Reading from Multica… (the first read of runs can take ~20 s)</p>`;
    else if (st?.error) body = `<p class="error">Could not read: ${esc(st.error)}</p>`;
    else {
      const rows = tab === "runs" || tab === "chats" ? rowsRuns(items) : tab === "schedules" ? rowsSchedules(items) : rowsIssues(items);
      if (!rows.length) body = `<p class="muted">Nothing found with this filter.</p>`;
      else {
        // Agrupa por dia: Hoje, Ontem, …
        let last = "";
        body = rows
          .slice(0, 400)
          .map((r) => {
            const k = dayKey(r.at);
            const h = k !== last ? `<h3 class="h-day">${esc(dayLabel(r.at))}</h3>` : "";
            last = k;
            return h + r.html;
          })
          .join("");
      }
    }
    const more = tab === "issues" && !found && loaded.issues?.more
      ? `<button type="button" class="wide" data-h="more">⬇️ Load 200 more older issues (now ${items.length})</button>` : "";
    el.innerHTML = `<div class="h-wrap">${head(items)}${loading && st ? `<p class="muted">⏳ Atualizando…</p>` : ""}<div class="h-list">${body}</div>${more}</div>`;
  }

  el.addEventListener("click", async (e) => {
    const sel = e.target.closest(".h-sel");
    if (sel) {
      if (sel.checked) selected.add(sel.dataset.sel);
      else selected.delete(sel.dataset.sel);
      return render();
    }
    const b = e.target.closest("button");
    if (!b) {
      const row = e.target.closest("[data-open-issue], [data-open-run]");
      if (row?.dataset.openIssue) return onIssue(row.dataset.openIssue);
      if (row?.dataset.openRun) {
        const r = (loaded.runs?.items ?? []).find((x) => x.id === row.dataset.openRun);
        if (r) return onRun(r);
      }
      return;
    }
    if (b.dataset.h === "unselect") return selected.clear(), render();
    if (b.dataset.h === "more") {
      issuePages = Math.min(20, issuePages + 2);
      b.disabled = true;
      b.textContent = "⏳ Loading…";
      return load(true);
    }
    if (b.dataset.h === "unfind") return (found = null), render();
    if (b.dataset.h === "bulk") {
      const status = el.querySelector(".h-bulk-status").value;
      if (!confirm(`Change ${selected.size} issue(s) to “${ISSUE_ST[status][0]}”?`)) return;
      b.disabled = true;
      try {
        const r = await api("/api/manage/bulk-status", { ids: [...selected], status });
        toast(`${r.ok.length} updated${r.failed.length ? `, ${r.failed.length} failed` : ""}.`, !r.failed.length);
        selected.clear();
        found = null;
      } catch (err) {
        toast(`Failed: ${err.message}`, false);
      }
      return load(true);
    }
    if (b.dataset.h === "login") return login();
    if (b.dataset.h === "reload") return load(true);
    if (b.dataset.tab) {
      tab = b.dataset.tab;
      filter = "all";
      found = null;
      return load();
    }
    if (b.dataset.f) {
      filter = b.dataset.f;
      return render();
    }
    if (b.dataset.agent) return onAgent(b.dataset.agent);
    if (b.dataset.sched) return onSchedule(b.dataset.sched);
  });
  el.addEventListener("input", (e) => {
    if (!e.target.classList.contains("h-search")) return;
    q = e.target.value.trim();
    const pos = e.target.selectionStart;
    render();
    const inp = el.querySelector(".h-search");
    inp.focus();
    inp.setSelectionRange(pos, pos);
  });

  // Enter na aba Issues: busca no servidor (inclui descrições, comentários e concluídas).
  el.addEventListener("keydown", async (e) => {
    if (e.key !== "Enter" || !e.target.classList.contains("h-search") || tab !== "issues") return;
    const text = e.target.value.trim();
    if (text.length < 2) return;
    found = { q: text, items: [], loading: true };
    q = "";
    render();
    try {
      found = { q: text, items: (await api(`/api/manage/search?q=${encodeURIComponent(text)}`)).issues };
    } catch (err) {
      found = null;
      toast(`Search failed: ${err.message}`, false);
    }
    render();
  });

  return { load, render };
}
