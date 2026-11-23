// Abas extras do painel do agente (com login): Conversa, Chats e Configurar.
// Cada render devolve uma função de limpeza (timers, etc.).

import { HAIRS, OUTFITS, SKINS, hex } from "./looks.js";

const esc = (s) =>
  String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]);
const TZ = "America/Sao_Paulo";
const when = (iso) => (iso ? new Date(iso).toLocaleString("en-US", { timeZone: TZ, day: "2-digit", month: "2-digit", hour: "2-digit", minute: "2-digit" }) : "");
const THINKING = [["", "Runtime default"], ["off", "Off"], ["minimal", "Minimal"], ["low", "Low"], ["medium", "Medium"], ["high", "High"], ["xhigh", "Very high"], ["max", "Max"]];

/** Markdown mínimo e seguro: escapa tudo e só então aplica negrito, código e quebras. */
function md(text) {
  return esc(text)
    .replace(/```([\s\S]*?)```/g, "<pre>$1</pre>")
    .replace(/`([^`\n]+)`/g, "<code>$1</code>")
    .replace(/\*\*([^*\n]+)\*\*/g, "<b>$1</b>")
    .replace(/\n/g, "<br>");
}

// ---------- Conversa pelo painel ----------

export function renderConversation(tb, { agent, api, flash }) {
  let timer = null;
  let alive = true;
  tb.innerHTML = `<p class="muted small">Talk to <b>${esc(agent.name)}</b> here: each message becomes a comment on the agent's chat issue, which wakes the agent up and gets a reply. The thread is saved in Multica.</p>
    <div class="chat-log"><p class="muted">Loading…</p></div>
    <form class="chat-send">
      <textarea rows="3" required placeholder="Write to the agent… (Ctrl+Enter to send)"></textarea>
      <div class="row"><span class="muted small chat-state"></span><button type="submit" class="primary">Send</button></div>
    </form>`;
  const log = tb.querySelector(".chat-log");
  const state = tb.querySelector(".chat-state");
  const form = tb.querySelector("form");
  const ta = form.querySelector("textarea");

  async function load() {
    try {
      const c = await api(`/api/agents/${agent.id}/conversation`);
      if (!alive) return;
      const atBottom = log.scrollTop + log.clientHeight >= log.scrollHeight - 20;
      log.innerHTML = c.messages.length
        ? c.messages.map((m) => `<div class="msg ${m.role}"><div class="who">${m.role === "agent" ? `${esc(agent.emoji)} ${esc(agent.name)}` : "You"} · ${when(m.at)}</div><div class="txt">${md(m.text)}</div></div>`).join("")
        : `<p class="muted">No messages yet. The first one starts the conversation.</p>`;
      state.textContent = c.issue ? `${c.issue.identifier}${c.working ? " · ✍️ agent working…" : ""}` : "";
      if (atBottom || !log.dataset.seen) log.scrollTop = log.scrollHeight;
      log.dataset.seen = "1";
    } catch (e) {
      log.innerHTML = `<p class="error">${esc(e.message)}</p>`;
    }
  }

  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    const btn = form.querySelector("button");
    btn.disabled = true;
    try {
      await api(`/api/agents/${agent.id}/conversation`, { text: ta.value, agentName: agent.name });
      ta.value = "";
      flash("Message sent; the agent was woken up.");
      await load();
    } catch (err) {
      flash(err.message, false);
    } finally {
      btn.disabled = false;
    }
  });
  ta.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) form.requestSubmit();
  });
  load();
  timer = setInterval(load, 8000);
  return () => {
    alive = false;
    clearInterval(timer);
  };
}

// ---------- Chats do Multica (leitura) ----------

export function renderChats(tb, { agent, api }) {
  let alive = true;
  tb.innerHTML = `<p class="muted small">Chats opened in the Multica app with this agent. The agent's replies and steps show up here; the Multica app does not let you start a new chat from outside — to talk to the agent from the panel, use the <b>💬 Conversation</b> tab.</p><div class="chat-sessions"><p class="muted">Loading…</p></div>`;
  const box = tb.querySelector(".chat-sessions");
  api(`/api/agents/${agent.id}/chats`)
    .then(({ sessions }) => {
      if (!alive) return;
      box.innerHTML = sessions.length
        ? sessions
            .map(
              (s) => `<div class="run"><div class="run-top"><b>💬 Chat${s.by ? ` with ${esc(s.by)}` : ""}</b><small class="muted">${s.runs.length} turn(s) · ${when(s.runs[0]?.at)}</small></div>
                ${s.runs.map((r) => `<div class="chat-turn"><button type="button" data-run="${r.id}">▼ ${when(r.at)} · ${esc(r.status)}</button><div class="turn-body" hidden></div></div>`).join("")}</div>`,
            )
            .join("")
        : `<p class="muted">No recent chats.</p>`;
    })
    .catch((e) => (box.innerHTML = `<p class="error">${esc(e.message)}</p>`));
  box.addEventListener("click", async (e) => {
    const b = e.target.closest("button[data-run]");
    if (!b) return;
    const out = b.nextElementSibling;
    out.hidden = !out.hidden;
    if (out.hidden || out.dataset.loaded) return;
    out.innerHTML = `<p class="muted">Loading…</p>`;
    try {
      const { messages } = await api(`/api/runs/${b.dataset.run}/messages`);
      out.dataset.loaded = "1";
      // Respostas em destaque; os passos de ferramenta entre elas ficam recolhidos.
      const parts = [];
      let tools = [];
      const flush = () => {
        if (tools.length) parts.push(`<details class="tools"><summary>🔧 ${tools.length} step(s)</summary>${tools.join("")}</details>`);
        tools = [];
      };
      for (const m of messages) {
        if (m.type === "text") {
          flush();
          parts.push(`<div class="msg agent"><div class="txt">${md(m.text)}</div></div>`);
        } else if (m.type === "tool") tools.push(`<div class="step tool">🔧 <b>${esc(m.tool)}</b> <code>${esc(m.text)}</code></div>`);
      }
      flush();
      out.innerHTML = parts.length ? parts.join("") : `<p class="muted">No messages recorded.</p>`;
    } catch (err) {
      out.innerHTML = `<p class="error">${esc(err.message)}</p>`;
    }
  });
  return () => (alive = false);
}

// ---------- Configurar ----------

export function renderConfig(tb, { agent, api, flash, onChanged }) {
  let alive = true;
  tb.innerHTML = `<p class="muted">Loading settings…</p>`;
  api(`/api/agents/${agent.id}/details`)
    .then((d) => alive && draw(d))
    .catch((e) => (tb.innerHTML = `<p class="error">${esc(e.message)}</p>`));

  function draw({ agent: a, runtimes, workspaceSkills }) {
    const rtOpts = (sel) =>
      runtimes
        .sort((x, y) => Number(y.online) - Number(x.online) || x.name.localeCompare(y.name))
        .map((r) => `<option value="${r.id}" ${r.id === sel ? "selected" : ""}>${r.online ? "🟢" : "⚫"} ${esc(r.name)}</option>`)
        .join("");
    const assigned = new Set(a.skills.map((s) => s.id));
    tb.innerHTML = `
      <form class="cfg">
        <div class="section-title">Identity</div>
        <label>Name<input name="name" maxlength="120" value="${esc(a.name)}" required /></label>
        <label>Description<textarea name="description" rows="2" maxlength="2000">${esc(a.description)}</textarea></label>
        <label>Instructions <small class="muted">(the agent's system prompt)</small><textarea name="instructions" rows="12" class="mono">${esc(a.instructions)}</textarea></label>
        <div class="section-title">Execution</div>
        <div class="grid2">
          <label>Runtime / machine<select name="runtimeId">${rtOpts(a.runtimeId)}</select></label>
          <label>Model<input name="model" value="${esc(a.model)}" placeholder="runtime default" /></label>
          <label>Reasoning<select name="thinkingLevel">${THINKING.map(([v, l]) => `<option value="${v}" ${v === a.thinkingLevel ? "selected" : ""}>${l}</option>`).join("")}</select></label>
          <label>Concurrent runs<input name="maxConcurrent" type="number" min="1" max="50" value="${a.maxConcurrent ?? 1}" /></label>
          <label>Who can trigger<select name="permission">
            <option value="workspace" ${a.permissionMode !== "private" ? "selected" : ""}>Whole workspace</option>
            <option value="private" ${a.permissionMode === "private" ? "selected" : ""}>Owner only</option></select></label>
        </div>
        <button type="submit" class="primary wide">💾 Save changes</button>
      </form>
      <form class="cfg-skills">
        <div class="section-title">Workspace skills (${workspaceSkills.length})</div>
        ${workspaceSkills.length
          ? workspaceSkills.map((s) => `<label class="check"><input type="checkbox" value="${s.id}" ${assigned.has(s.id) ? "checked" : ""}/> <b>${esc(s.name)}</b><small class="muted">${esc(s.description)}</small></label>`).join("")
          : `<p class="muted">No skills in the workspace.</p>`}
        ${workspaceSkills.length ? `<button type="submit">Save skills</button>` : ""}
      </form>
      <div class="section-title">Secrets</div>
      <p class="muted small">Environment variables: ${a.envKeys} · MCP: ${a.hasMcp ? "configured" : "none"}. For safety, secrets do not go through the panel — edit them in the Multica app.</p>
      <div class="section-title">Copy agent</div>
      <form class="cfg-copy grid2">
        <label>Name of the copy<input name="name" value="${esc(a.name)} (copy)" maxlength="120" /></label>
        <label>Which runtime<select name="runtimeId">${rtOpts(a.runtimeId)}</select></label>
        <button type="submit">📄 Create copy</button>
      </form>
      <div class="section-title danger-title">Danger zone</div>
      <button type="button" class="danger" data-act="archive">🗄️ Archive agent</button>
      <p class="muted small">Created ${when(a.createdAt)} · updated ${when(a.updatedAt)}</p>`;

    const form = tb.querySelector("form.cfg");
    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      const f = form.elements;
      const next = {
        name: f.name.value, description: f.description.value, instructions: f.instructions.value, model: f.model.value,
        thinkingLevel: f.thinkingLevel.value, maxConcurrent: Number(f.maxConcurrent.value), runtimeId: f.runtimeId.value, permission: f.permission.value,
      };
      const prev = {
        name: a.name, description: a.description, instructions: a.instructions, model: a.model, thinkingLevel: a.thinkingLevel,
        maxConcurrent: a.maxConcurrent, runtimeId: a.runtimeId, permission: a.permissionMode === "private" ? "private" : "workspace",
      };
      const diff = Object.fromEntries(Object.entries(next).filter(([k, v]) => v !== prev[k]));
      if (!Object.keys(diff).length) return flash("Nothing changed.");
      if (diff.runtimeId && !confirm("Changing the runtime changes the machine the agent runs on. Continue?")) return;
      try {
        await api(`/api/agents/${a.id}/update`, diff);
        Object.assign(a, diff, diff.permission ? { permissionMode: diff.permission === "private" ? "private" : "public_to" } : {});
        flash("Agent updated.");
        onChanged();
      } catch (err) {
        flash(err.message, false);
      }
    });
    tb.querySelector("form.cfg-skills")?.addEventListener("submit", async (e) => {
      e.preventDefault();
      const ids = [...e.target.querySelectorAll("input:checked")].map((i) => i.value);
      try {
        await api(`/api/agents/${a.id}/skills`, { skillIds: ids });
        flash("Skills updated.");
      } catch (err) {
        flash(err.message, false);
      }
    });
    tb.querySelector("form.cfg-copy").addEventListener("submit", async (e) => {
      e.preventDefault();
      const f = e.target.elements;
      if (!confirm(`Create a copy of "${a.name}"?`)) return;
      try {
        const c = await api(`/api/agents/${a.id}/copy`, { name: f.name.value, runtimeId: f.runtimeId.value === a.runtimeId ? "" : f.runtimeId.value });
        flash(`Copy created: ${c.name}`);
        onChanged();
      } catch (err) {
        flash(err.message, false);
      }
    });
    tb.querySelector('[data-act="archive"]').addEventListener("click", async () => {
      const typed = prompt(`Archiving deactivates "${a.name}". To confirm, type the agent's name:`);
      if (typed !== a.name) return typed !== null && flash("Name does not match; nothing was archived.", false);
      try {
        await api(`/api/agents/${a.id}/archive`, {});
        flash("Agent archived.");
        onChanged({ archived: true });
      } catch (err) {
        flash(err.message, false);
      }
    });
  }
  return () => (alive = false);
}


// ---------- Visual (uniforme, pele, cabelo) ----------

const SWATCH = {
  liso: "linear-gradient(135deg,#8d9bb5,#c4cee0)", hotel: "#1b5fd1", social: "linear-gradient(90deg,#f4f6fb 45%,#1e3a8a 45% 55%,#f4f6fb 55%)",
  terno: "linear-gradient(90deg,#1f2430 40%,#f4f6fb 40% 60%,#1f2430 60%)", recepcao: "linear-gradient(#0b3d5c 30%,#f6b94a 30% 36%,#0b3d5c 36%)",
  chef: "#fafafa", esporte: "#6b7280", verao: "radial-gradient(circle at 30% 30%,#ef4444 12%,transparent 13%),radial-gradient(circle at 70% 60%,#22c55e 12%,transparent 13%),#fbbf24",
  flamengo: "repeating-linear-gradient(#c8102e 0 8px,#111 8px 16px)",
};

export function renderLook(tb, { agent, api, flash, onChanged }) {
  const cur = agent.look ?? {};
  let sel = { outfit: cur.outfit ?? "liso", skin: cur.skin, hair: cur.hair };
  const draw = () => {
    tb.innerHTML = `
      <div class="section-title">Outfit</div>
      <div class="looks">${Object.entries(OUTFITS)
        .map(([k, o]) => `<button type="button" class="look ${sel.outfit === k ? "on" : ""}" data-outfit="${k}" title="${esc(o.label)}"><i style="background:${SWATCH[k]}"></i><span>${esc(o.label)}</span></button>`)
        .join("")}</div>
      <div class="section-title">Skin tone</div>
      <div class="dots">${SKINS.map((c) => `<button type="button" class="dotpick ${sel.skin === c ? "on" : ""}" data-skin="${c}" style="background:${hex(c)}" aria-label="skin"></button>`).join("")}<button type="button" class="dotpick auto ${sel.skin == null ? "on" : ""}" data-skin="" title="automatic">A</button></div>
      <div class="section-title">Hair</div>
      <div class="dots">${HAIRS.map((c) => `<button type="button" class="dotpick ${sel.hair === c ? "on" : ""}" data-hair="${c}" style="background:${hex(c)}" aria-label="hair"></button>`).join("")}<button type="button" class="dotpick auto ${sel.hair == null ? "on" : ""}" data-hair="" title="automatic">A</button></div>
      <div class="row" style="margin-top:12px"><button type="button" data-reset>↺ Reset to default</button><button type="button" class="primary" data-save>💾 Save look</button></div>
      <p class="muted small">The look applies to everyone who opens the panel. It updates in the office within seconds.</p>`;
  };
  tb.addEventListener("click", async (e) => {
    const b = e.target.closest("button");
    if (!b) return;
    if (b.dataset.outfit) sel.outfit = b.dataset.outfit;
    else if ("skin" in b.dataset) sel.skin = b.dataset.skin ? Number(b.dataset.skin) : undefined;
    else if ("hair" in b.dataset) sel.hair = b.dataset.hair ? Number(b.dataset.hair) : undefined;
    else if ("save" in b.dataset || "reset" in b.dataset) {
      try {
        await api(`/api/agents/${agent.id}/look`, "reset" in b.dataset ? { reset: true } : sel);
        flash("reset" in b.dataset ? "Default look restored." : "Look saved.");
        onChanged();
      } catch (err) {
        flash(err.message, false);
      }
      return;
    } else return;
    draw();
  });
  draw();
  return () => {};
}
