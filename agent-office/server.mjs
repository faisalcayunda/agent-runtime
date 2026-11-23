// Escritório de Agentes — servidor local.
// Lê o workspace Multica pela CLI (`multica ... --output json`) a cada
// POLL_SECONDS e serve um snapshot sanitizado em /api/office, mais o
// frontend estático de ./public. Sem dependências: só Node 20+.
//
// Sem login, só expõe nome, avatar, descrição, status, máquina e a issue
// atual de cada agente. Histórico e ações ficam em actions.mjs, atrás de
// login. Instruções, env, MCP e skills nunca saem do servidor.

import { execFile } from "node:child_process";
import { readFileSync } from "node:fs";
import { createServer } from "node:http";
import { mkdir, readFile, writeFile } from "node:fs/promises";
import { dirname, extname, join, normalize } from "node:path";
import { fileURLToPath } from "node:url";
import { createActions, hashPassword, redactSecrets } from "./actions.mjs";
import { createMeetings } from "./meetings.mjs";
import { createHistory } from "./history.mjs";
import { createManage } from "./manage.mjs";
import { createDemoCli, demoMeetings } from "./demo.mjs";
import { createToday } from "./today.mjs";
import { summarize } from "./context.mjs";
import { readOnlyEnabled, readOnlyViolation } from "./readonly.mjs";

// `node server.mjs --hash-password` reads the password from stdin (keeps it out of argv and shell history).
if (process.argv[2] === "--hash-password") {
  const password = readFileSync(0, "utf8").replace(/\r?\n$/, "");
  if (!password) {
    console.error("Refusing to hash an empty password: pipe the password on stdin.");
    process.exit(1);
  }
  console.log(hashPassword(password));
  process.exit(0);
}

// A stray rejection or exception must be logged, not kill the process (Node 15+ exits on unhandled rejections).
process.on("unhandledRejection", (e) => console.error(`[${new Date().toISOString()}] unhandledRejection: ${e?.stack ?? e}`));
process.on("uncaughtException", (e) => console.error(`[${new Date().toISOString()}] uncaughtException: ${e?.stack ?? e}`));

const PORT = Number(process.env.PORT ?? 3050);
const HOST = process.env.HOST ?? "127.0.0.1";
const POLL_SECONDS = Number(process.env.POLL_SECONDS ?? 30);
// Leitura leve (só `agent list`) para o status mudar em segundos, não em meio minuto.
const FAST_SECONDS = Number(process.env.FAST_SECONDS ?? 2);
const MULTICA = process.env.MULTICA_BIN ?? "multica";
// DEMO=1: agentes fictícios de uma CLI simulada (para conhecer o painel sem um workspace Multica).
const DEMO = process.env.DEMO === "1";
// Fail closed: a public listener without a password hash or a stable session secret would expose
// an unauthenticated panel or sign cookies with a random key that changes on every restart.
if (!DEMO && !["127.0.0.1", "::1", "localhost"].includes(HOST)) {
  const missing = ["ADMIN_PASSWORD_HASH", "SESSION_SECRET"].filter((k) => !String(process.env[k] ?? "").trim());
  if (missing.length) {
    console.error(`Refusing to start on ${HOST} without ${missing.join(" and ")}. Set them, or use DEMO=1 or HOST=127.0.0.1.`);
    process.exit(1);
  }
}
const demoCli = DEMO ? createDemoCli() : null;
const PUBLIC_DIR = fileURLToPath(new URL("./public/", import.meta.url));
// Marca configurável: cada instalação define nome e logo (BRAND_NAME, BRAND_LOGO).
const BRAND_NAME = process.env.BRAND_NAME ?? "";
const BRAND_LOGO = process.env.BRAND_LOGO ?? "";
function brand(body, file) {
  if (!BRAND_NAME && !BRAND_LOGO) return body;
  if (!/\.(html|js)$/.test(file)) return body;
  let s = body.toString("utf8");
  if (BRAND_NAME) s = s.replaceAll("Agent Office", BRAND_NAME).replaceAll("AGENT OFFICE", BRAND_NAME.toUpperCase());
  if (BRAND_LOGO) s = s.replaceAll("/brand/logo.svg", BRAND_LOGO);
  return Buffer.from(s, "utf8");
}
const LOGIN_PAGE = fileURLToPath(new URL("./login.html", import.meta.url));
const ROBOTS = "noindex, nofollow, noarchive, nosnippet, noimageindex";
const LOOK_FILE = process.env.LOOK_FILE ?? fileURLToPath(new URL("./data/looks.json", import.meta.url));
// Visual (uniforme, pele, cabelo) por agente, escolhido no painel.
const looks = {
  map: {}, // cada instalação guarda o seu em data/looks.json
  async load() {
    try {
      this.map = JSON.parse(await readFile(LOOK_FILE, "utf8"));
    } catch {}
  },
  get(id) {
    return this.map[id] ?? null;
  },
  async set(id, look) {
    if (look) this.map[id] = look;
    else delete this.map[id];
    await mkdir(dirname(LOOK_FILE), { recursive: true });
    await writeFile(LOOK_FILE, JSON.stringify(this.map, null, 1));
  },
};
const MEETING_FILE = process.env.MEETING_FILE ?? fileURLToPath(new URL("./data/meetings.json", import.meta.url));
const ACK_FILE = process.env.ACK_FILE ?? fileURLToPath(new URL("./data/acks.json", import.meta.url));

// Falhas "arquivadas" pelo painel. O Multica não tem como arquivar uma run,
// então o painel guarda quais falhas já foram vistas/tratadas.
const acks = {
  ids: new Map(), // id da run → { at }
  async load() {
    try {
      const raw = JSON.parse(await readFile(ACK_FILE, "utf8"));
      this.ids = new Map(Object.entries(raw.runs ?? {}));
    } catch {}
  },
  has(id) {
    return this.ids.has(id);
  },
  async set(id, on) {
    if (on) this.ids.set(id, { at: new Date().toISOString() });
    else this.ids.delete(id);
    await mkdir(dirname(ACK_FILE), { recursive: true });
    await writeFile(ACK_FILE, JSON.stringify({ runs: Object.fromEntries(this.ids) }, null, 1));
  },
};

/** Roda a CLI. Alguns comandos (delete) não aceitam --output: passe { json: false }. */
function multica(args, { json = true } = {}) {
  if (DEMO) return demoCli(args);
  // Read-only guard (ours): reject writes before spawning the CLI. MULTICA_READONLY=0 turns it off.
  if (readOnlyEnabled()) {
    const blocked = readOnlyViolation(args);
    if (blocked) return Promise.reject(blocked);
  }
  return new Promise((resolve, reject) => {
    execFile(
      MULTICA,
      [...(process.env.MULTICA_WORKSPACE_ID ? ["--workspace-id", process.env.MULTICA_WORKSPACE_ID] : []), ...(json ? [...args, "--output", "json"] : args)],
      { maxBuffer: 64 * 1024 * 1024, timeout: 60_000, windowsHide: true },
      (err, stdout, stderr) => {
        if (err) return reject(Object.assign(err, { stderr }));
        if (!json) return resolve(stdout);
        try {
          resolve(JSON.parse(stdout));
        } catch (e) {
          reject(new Error(`Invalid JSON from multica ${args.join(" ")}: ${e.message}`));
        }
      },
    );
  });
}

// "Claude (Studio-Mac)" → "Studio-Mac"
function machineOf(runtime) {
  const m = /\(([^)]+)\)\s*$/.exec(runtime?.name ?? "");
  return m ? m[1] : runtime?.custom_name || runtime?.name || "No machine";
}

// O painel pode ficar público: e-mails e telefones citados em títulos de
// issues ou descrições viram "f***@dominio" e "(telefone)".
function redact(text) {
  return String(text ?? "")
    .replace(/([A-Za-z0-9._%+-])[A-Za-z0-9._%+-]*@([A-Za-z0-9.-]+\.[A-Za-z]{2,})/g, "$1***@$2")
    .replace(/(?:\+?55[\s-]?)?\(?\b\d{2}\)?[\s-]?9?\d{4}[\s-]?\d{4}\b/g, "(telefone)");
}

// Full redaction for anything that reaches the browser: contacts plus secrets.
const clean = (text) => redactSecrets(redact(text));

function emojiOf(avatarUrl) {
  return avatarUrl?.startsWith("emoji:") ? avatarUrl.slice(6) : "🤖";
}

const issueCache = new Map(); // id → { at, issue }
const workAt = new Map(); // agentId → última leitura das execuções em andamento
async function issueById(id) {
  const hit = issueCache.get(id);
  if (hit && Date.now() - hit.at < 5 * 60_000) return hit.issue;
  const full = await multica(["issue", "get", id]);
  const project = full.project_id ? (await projectNames().catch(() => new Map())).get(full.project_id) : null;
  const issue = { id: full.id ?? id, identifier: full.identifier, title: redact(full.title), status: full.status, ...(project ? { project } : {}) };
  issueCache.set(id, { at: Date.now(), issue });
  return issue;
}

let projectCache = { at: 0, names: new Map() };
/** id do projeto → nome (cache de 10 min). */
async function projectNames() {
  if (Date.now() - projectCache.at < 10 * 60_000) return projectCache.names;
  const res = await multica(["project", "list"]);
  const list = Array.isArray(res) ? res : (res.projects ?? []);
  projectCache = { at: Date.now(), names: new Map(list.map((p) => [p.id, redact(p.title ?? p.name ?? "")])) };
  return projectCache.names;
}

const contextCache = new Map(); // runId → { at, about, now }
/** Do que se trata a execução e o que o agente está fazendo agora (mensagens da run, cache de 25 s). */
async function runContext(runId) {
  const hit = contextCache.get(runId);
  if (hit && Date.now() - hit.at < 25_000) return hit;
  const { about, now } = summarize(await multica(["issue", "run-messages", runId]), { toolNamesOnly: readOnlyEnabled() });
  const ctx = { at: Date.now(), about: clean(about), now: clean(now) };
  contextCache.set(runId, ctx);
  if (contextCache.size > 300) contextCache.delete(contextCache.keys().next().value);
  return ctx;
}

const LIVE_RUN = new Set(["running", "dispatched"]);
const QUEUED_RUN = new Set(["queued", "pending", "waiting_local_directory"]);
/** O que o agente está fazendo agora: todas as execuções em andamento (e as na fila, marcadas). */
async function currentWork(agentId) {
  workAt.set(agentId, Date.now());
  const runs = await multica(["agent", "tasks", agentId, "--limit", "15"]);
  const list = Array.isArray(runs) ? runs : (runs.tasks ?? runs.runs ?? []);
  const active = [...list.filter((r) => LIVE_RUN.has(r.status)), ...list.filter((r) => QUEUED_RUN.has(r.status))];
  return Promise.all(
    active.map(async (r) => {
      const queued = QUEUED_RUN.has(r.status);
      const by = r.attribution?.initiator?.name ?? null;
      const ctx = queued ? null : await runContext(r.id).catch(() => null);
      const base = {
        id: r.id,
        kind: r.kind,
        startedAt: r.started_at ?? r.created_at,
        ...(queued ? { queued: true } : {}),
        ...(by ? { by } : {}),
        ...(ctx?.about ? { about: ctx.about } : {}),
        ...(ctx?.now ? { now: ctx.now } : {}),
      };
      if (r.issue_id) {
        try {
          return { ...base, issue: await issueById(r.issue_id) };
        } catch {
          return base;
        }
      }
      const who = r.attribution?.initiator?.name;
      return { ...base, label: r.kind === "chat" ? `Chat${who ? ` com ${who}` : ""}` : r.kind };
    }),
  );
}

let squadCache = { at: 0, byAgent: new Map() };
/** agente → nome do squad (cache de 5 min; squads mudam pouco). */
async function squadsByAgent() {
  if (Date.now() - squadCache.at < 5 * 60_000) return squadCache.byAgent;
  const squads = await multica(["squad", "list"]);
  const byAgent = new Map();
  for (const sq of squads.filter((q) => !q.archived_at)) {
    const members = await multica(["squad", "member", "list", sq.id]);
    for (const m of members) {
      if (m.member_type === "agent" && !byAgent.has(m.member_id)) {
        byAgent.set(m.member_id, { name: sq.name, leader: m.role === "leader" });
      }
    }
  }
  squadCache = { at: Date.now(), byAgent };
  return byAgent;
}

const triggerCache = new Map(); // autopilot → { at, triggers }
/** Crons das tarefas agendadas (cache de 10 min; mudam pouco). */
async function triggersOf(id) {
  const hit = triggerCache.get(id);
  if (hit && Date.now() - hit.at < 10 * 60_000) return hit.triggers;
  const res = await multica(["autopilot", "trigger-list", id]);
  const triggers = (res.triggers ?? [])
    .filter((t) => t.enabled)
    .map((t) => ({ kind: t.kind, cron: t.cron_expression ?? null, tz: t.timezone ?? null, nextRunAt: t.next_run_at ?? null }));
  triggerCache.set(id, { at: Date.now(), triggers });
  return triggers;
}

const lastRunCache = new Map(); // autopilot → { at, last }
/** Última execução (para colorir os quiosques); cache de 5 min. */
async function lastRunOf(id) {
  const hit = lastRunCache.get(id);
  if (hit && Date.now() - hit.at < 5 * 60_000) return hit.last;
  const res = await multica(["autopilot", "runs", id]);
  const r = (res.runs ?? [])[0];
  const last = r ? { id: r.id, status: r.status, at: r.triggered_at ?? r.created_at } : null;
  lastRunCache.set(id, { at: Date.now(), last });
  return last;
}

async function buildSchedules() {
  const res = await multica(["autopilot", "list"]);
  const list = res.autopilots ?? [];
  const out = [];
  // Em lotes de 6 para não abrir 35 processos da CLI de uma vez.
  for (let i = 0; i < list.length; i += 6) {
    const batch = list.slice(i, i + 6);
    const [triggers, lasts] = await Promise.all([
      Promise.all(batch.map((a) => triggersOf(a.id).catch(() => []))),
      Promise.all(batch.map((a) => lastRunOf(a.id).catch(() => null))),
    ]);
    batch.forEach((a, k) =>
      out.push({
        id: a.id,
        title: redact(a.title),
        agentId: a.assignee_type === "agent" ? a.assignee_id : null,
        status: a.status,
        mode: a.execution_mode,
        nextRunAt: a.next_run_at,
        lastRunAt: a.last_run_at,
        triggers: triggers[k],
        lastRun: lasts[k] ? { ...lasts[k], acked: acks.has(lasts[k].id) } : null,
      }),
    );
  }
  return out.sort((a, b) => (a.nextRunAt ?? "9").localeCompare(b.nextRunAt ?? "9"));
}

/** Todas as issues "Em revisão" (até 5 páginas de 100). */
async function inReviewIssues() {
  const issues = [];
  for (let page = 0; page < 5; page++) {
    const res = await multica(["issue", "list", "--status", "in_review", "--limit", "100", "--offset", String(page * 100), "--fields", "assignee_type,assignee_id"]);
    issues.push(...(res.issues ?? []));
    if (!res.has_more) break;
  }
  return { issues };
}

async function buildSnapshot() {
  const [agents, runtimesRaw, blockedRaw, squads, , schedules, reviewRaw] = await Promise.all([
    multica(["agent", "list"]),
    multica(["runtime", "list"]),
    multica(["issue", "list", "--status", "blocked", "--limit", "100", "--fields", "id,identifier,title,assignee_type,assignee_id"]),
    squadsByAgent().catch(() => new Map()),
    meetings.refresh().catch(() => {}),
    buildSchedules().catch((e) => {
      console.error(`agendadas: ${e.message}`);
      return snapshot?.schedules ?? [];
    }),
    // Issues "Em revisão" por agente: quem já entregou e espera revisão.
    inReviewIssues().catch(() => ({ issues: [] })),
  ]);
  const inReview = new Map();
  for (const i of reviewRaw.issues ?? []) if (i.assignee_type === "agent") inReview.set(i.assignee_id, (inReview.get(i.assignee_id) ?? 0) + 1);
  const runtimes = Array.isArray(runtimesRaw) ? runtimesRaw : (runtimesRaw.runtimes ?? []);
  const runtimeById = new Map(runtimes.map((r) => [r.id, r]));
  const blocked = (blockedRaw.issues ?? []).filter((i) => i.assignee_type === "agent");

  const active = agents.filter((a) => !a.archived_at);
  const work = new Map(
    await Promise.all(
      active
        .filter((a) => a.status === "working")
        .map(async (a) => [a.id, await currentWork(a.id).catch(() => [])]),
    ),
  );

  const machines = new Map();
  for (const rt of runtimes) {
    const name = machineOf(rt);
    const m = machines.get(name) ?? { name, online: false, providers: [] };
    m.online ||= rt.status === "online";
    m.providers.push({ provider: rt.provider, online: rt.status === "online" });
    machines.set(name, m);
  }

  const out = active.map((a) => {
    const rt = runtimeById.get(a.runtime_id);
    const myBlocked = blocked
      .filter((i) => i.assignee_id === a.id)
      .map(({ id, identifier, title }) => ({ id, identifier, title: redact(title) }));
    const online = rt?.status === "online";
    let state = "idle";
    if (a.status === "working") state = "working";
    else if (myBlocked.length) state = "blocked";
    else if (!online) state = "offline";
    return {
      id: a.id,
      name: a.name,
      emoji: emojiOf(a.avatar_url),
      description: redact(a.description),
      state,
      provider: rt?.provider ?? "?",
      machine: machineOf(rt),
      squad: squads.get(a.id)?.name ?? null,
      look: looks.get(a.id),
      leader: squads.get(a.id)?.leader ?? false,
      work: work.get(a.id) ?? [],
      blocked: myBlocked,
      review: inReview.get(a.id) ?? 0,
    };
  });

  return {
    updatedAt: new Date().toISOString(),
    pollSeconds: POLL_SECONDS,
    fastSeconds: FAST_SECONDS,
    machines: [...machines.values()].filter((m) => out.some((a) => a.machine === m.name)),
    agents: out,
    schedules,
  };
}

let snapshot = null;
let lastError = null;
let pollTimer = null;
let polling = null;
async function poll() {
  clearTimeout(pollTimer);
  // Uma leitura completa por vez; chamadas extras esperam a que já está rodando.
  if (polling) return polling;
  polling = (async () => {
    const startedAt = Date.now();
    try {
      const next = await buildSnapshot();
      // A leitura rápida pode ter visto uma mudança depois que esta começou: vale a mais nova.
      const cur = new Map((snapshot?.agents ?? []).map((a) => [a.id, a]));
      next.agents = next.agents.map((a) =>
        (changedAt.get(a.id) ?? 0) > startedAt && cur.has(a.id) ? { ...a, state: cur.get(a.id).state, work: cur.get(a.id).work } : a,
      );
      // Quem o painel acabou de acionar continua "chegando à mesa" até o Multica confirmar.
      applyStarting(next.agents);
      const firstLoad = !snapshot;
      snapshot = next;
      lastError = null;
      // Primeira leitura pronta: aquece o Histórico para abrir sem espera.
      if (firstLoad) {
        today.refresh(next.agents.map((a) => a.id)).then(broadcast, () => {});
        setTimeout(() => history.warm(), 5000);
      }
      broadcast();
    } catch (e) {
      lastError = e.message;
      console.error(`[${new Date().toISOString()}] failed to read Multica: ${e.message}`);
    }
  })();
  await polling;
  polling = null;
  pollTimer = setTimeout(poll, POLL_SECONDS * 1000);
}

// Execuções de hoje por agente: relê a cada 5 min e avisa os navegadores.
const today = createToday({ multica });
setInterval(() => snapshot && today.refresh(snapshot.agents.map((a) => a.id)).then(broadcast, () => {}), 5 * 60_000).unref();
const changedAt = new Map(); // agentId → quando a leitura rápida viu o status mudar

// ---------- tempo real ----------
// Navegadores ficam conectados em /api/events (SSE) e recebem o snapshot assim que muda.
const clients = new Set();
function officeBody() {
  return snapshot
    ? { ...snapshot, meetings: meetings.active(), agents: snapshot.agents.map((ag) => ({ ...ag, look: looks.get(ag.id), today: today.of(ag.id) })) }
    : { error: clean(lastError) || "carregando" };
}
let lastSent = "";
function broadcast() {
  if (!snapshot) return;
  const { updatedAt, ...rest } = officeBody();
  const sig = JSON.stringify(rest);
  if (sig === lastSent) return;
  lastSent = sig;
  const msg = `data: ${JSON.stringify({ updatedAt, ...rest })}\n\n`;
  for (const res of clients) res.write(msg);
}
setInterval(() => {
  for (const res of clients) res.write(": ping\n\n");
}, 25_000).unref();

// Acionado pelo painel: mostra o agente trabalhando na hora (até 90 s sem confirmação).
const starting = new Map(); // agentId → { at, until, label }
function applyStarting(agents) {
  const now = Date.now();
  for (const a of agents) {
    const s = starting.get(a.id);
    if (!s) continue;
    if (s.until < now || (a.state === "working" && a.work.length && a.work[0].kind !== "starting")) {
      starting.delete(a.id);
      continue;
    }
    if (a.state !== "working" || !a.work.length) {
      a.state = "working";
      a.work = [{ kind: "starting", label: s.label, startedAt: new Date(s.at).toISOString() }];
    }
  }
}
let fastTimer = null;
let boostUntil = 0;
function markStarting(agentId, label = "Iniciando…") {
  if (!agentId) return;
  starting.set(agentId, { at: Date.now(), until: Date.now() + 90_000, label });
  if (snapshot) {
    snapshot = { ...snapshot, agents: snapshot.agents.map((a) => ({ ...a })) };
    applyStarting(snapshot.agents);
    broadcast();
  }
  boostUntil = Date.now() + 60_000;
  clearTimeout(fastTimer);
  fastTimer = setTimeout(fastPoll, 1000);
}

// Leitura rápida: `agent list` (~1-2 s). Quando alguém muda de status, busca só a tarefa dele.
async function fastPoll() {
  clearTimeout(fastTimer);
  try {
    if (snapshot) {
      const list = await multica(["agent", "list"]);
      const byId = new Map(list.filter((a) => !a.archived_at).map((a) => [a.id, a]));
      // Agente novo ou arquivado: a leitura completa resolve.
      if (byId.size !== snapshot.agents.length || snapshot.agents.some((a) => !byId.has(a.id))) {
        if (!polling) poll();
      } else {
        // 1º avisa a mudança de status; 2º completa com a tarefa (mais uma chamada à CLI).
        const needWork = [];
        const agents = snapshot.agents.map((a) => {
          const working = byId.get(a.id).status === "working";
          const confirmed = a.state === "working" && a.work.length > 0 && a.work[0].kind !== "starting";
          if (working !== (a.state === "working")) changedAt.set(a.id, Date.now());
          if (working) {
            if (!confirmed) needWork.push(a.id);
            return a.state === "working" ? a : { ...a, state: "working", work: [] };
          }
          if (a.state !== "working") return a;
          // Parou: volta ao estado de base (pendência > desligado > ocioso) e conta a execução de hoje.
          today.finished(a.id);
          const offline = snapshot.machines.find((m) => m.name === a.machine)?.online === false;
          return { ...a, state: a.blocked.length ? "blocked" : offline ? "offline" : "idle", work: [] };
        });
        applyStarting(agents);
        snapshot = { ...snapshot, agents, updatedAt: new Date().toISOString() };
        broadcast();
        if (needWork.length) {
          const works = new Map(await Promise.all(needWork.map(async (id) => [id, await currentWork(id).catch(() => [])])));
          snapshot = {
            ...snapshot,
            agents: snapshot.agents.map((a) => (works.get(a.id)?.length && a.state === "working" ? { ...a, work: works.get(a.id) } : a)),
          };
          applyStarting(snapshot.agents);
          broadcast();
        }
        // Quem já está trabalhando pode pegar mais um chat/tarefa em paralelo:
        // relê as execuções de até 6 agentes por ciclo, a cada ~12 s cada.
        const stale = snapshot.agents
          .filter((a) => a.state === "working" && !needWork.includes(a.id) && Date.now() - (workAt.get(a.id) ?? 0) > 12_000)
          .slice(0, 6);
        if (stale.length) {
          const fresh = new Map(await Promise.all(stale.map(async (a) => [a.id, await currentWork(a.id).catch(() => null)])));
          snapshot = {
            ...snapshot,
            agents: snapshot.agents.map((a) => (fresh.get(a.id)?.length && a.state === "working" ? { ...a, work: fresh.get(a.id) } : a)),
          };
          broadcast();
        }
      }
    }
  } catch (e) {
    console.error(`[${new Date().toISOString()}] fast read: ${e.message}`);
  }
  // Logo depois de uma ação pelo painel lê a cada 1,5 s; no resto do tempo, FAST_SECONDS.
  fastTimer = setTimeout(fastPoll, Date.now() < boostUntil ? 1500 : FAST_SECONDS * 1000);
}

// Depois de uma escrita pelo painel: esquece os caches e relê o Multica já.
function refreshNow() {
  triggerCache.clear();
  lastRunCache.clear();
  squadCache.at = 0;
  boostUntil = Date.now() + 30_000;
  return poll();
}
function onStart(agentId, label) {
  markStarting(agentId, label);
}
// Disparo de tarefa agendada: o agente vem do snapshot.
function onScheduleStart(scheduleId) {
  const s = snapshot?.schedules.find((x) => x.id === scheduleId);
  if (s?.agentId) markStarting(s.agentId, `⏰ ${s.title}`);
}
const meetings = createMeetings({ multica, file: MEETING_FILE, onStart, onChange: refreshNow, initial: DEMO ? demoMeetings() : [] });
await meetings.load();
const history = createHistory({ multica, clean, getSnapshot: () => snapshot });
const handleActions = createActions({ multica, redact, onChange: refreshNow, onStart, onScheduleStart, acks, looks, meetings, history, manage: createManage({ multica, clean }), demo: DEMO });
await looks.load();
await acks.load();

const TYPES = {
  ".html": "text/html; charset=utf-8",
  ".js": "text/javascript; charset=utf-8",
  ".css": "text/css; charset=utf-8",
  ".svg": "image/svg+xml",
  ".png": "image/png",
  ".jpg": "image/jpeg",
  ".glb": "model/gltf-binary",
  ".txt": "text/plain; charset=utf-8",
};

function failJson(res, status, error) {
  if (res.headersSent) return res.end();
  res.writeHead(status, { "content-type": "application/json", "cache-control": "no-store" });
  res.end(JSON.stringify({ error }));
}

async function route(req, res, url) {
  // Nada deste site deve aparecer em buscadores.
  res.setHeader("X-Robots-Tag", ROBOTS);
  // Behind TLS: tell the browser to stay on HTTPS and always mark cookies Secure.
  if (process.env.COOKIE_SECURE === "1") res.setHeader("Strict-Transport-Security", "max-age=31536000");
  if (url.pathname === "/robots.txt") {
    res.writeHead(200, { "content-type": "text/plain; charset=utf-8" });
    return res.end("User-agent: *\nDisallow: /\n");
  }
  // Site inteiro atrás de senha: sem sessão, só a tela de login e as rotas de login.
  if (handleActions.enabled && !handleActions.sessionOk(req)) {
    if (["/api/login", "/api/me", "/api/logout"].includes(url.pathname)) {
      if (await handleActions(req, res, url)) return;
    }
    if (url.pathname.startsWith("/brand/") && /\.(png|jpg|svg)$/.test(url.pathname)) {
      try {
        const body = await readFile(join(PUBLIC_DIR, normalize(url.pathname.slice(1))));
        res.writeHead(200, { "content-type": TYPES[extname(url.pathname)], "cache-control": "public, max-age=86400" });
        return res.end(body);
      } catch {
        return res.writeHead(404).end();
      }
    }
    if (url.pathname.startsWith("/api/")) {
      res.writeHead(401, { "content-type": "application/json", "cache-control": "no-store" });
      return res.end(JSON.stringify({ error: "Sign in." }));
    }
    if (/\.(js|css|png|jpg|svg|json|map|glb)$/.test(url.pathname)) return res.writeHead(401).end();
    res.writeHead(200, { "content-type": "text/html; charset=utf-8", "cache-control": "no-store" });
    return res.end(brand(await readFile(LOGIN_PAGE), "login.html"));
  }
  if (url.pathname === "/login") {
    res.writeHead(302, { location: "/" });
    return res.end();
  }
  if (url.pathname === "/api/office") {
    res.writeHead(snapshot ? 200 : 503, { "content-type": "application/json", "cache-control": "no-store" });
    // O visual vem do arquivo na hora (não espera a próxima leitura do Multica).
    return res.end(JSON.stringify(officeBody()));
  }
  if (url.pathname === "/api/events") {
    res.writeHead(200, {
      "content-type": "text/event-stream; charset=utf-8",
      "cache-control": "no-store, no-transform",
      connection: "keep-alive",
      "x-accel-buffering": "no",
    });
    res.write("retry: 3000\n\n");
    if (snapshot) res.write(`data: ${JSON.stringify(officeBody())}\n\n`);
    clients.add(res);
    req.on("close", () => clients.delete(res));
    return;
  }
  if (await handleActions(req, res, url)) return;
  const rel = normalize(url.pathname === "/" ? "index.html" : url.pathname.slice(1));
  if (rel.startsWith("..")) return res.writeHead(400).end();
  try {
    const body = brand(await readFile(join(PUBLIC_DIR, rel)), rel);
    const longCache = /^(models|brand)[\\/]/.test(rel);
    res.writeHead(200, { "content-type": TYPES[extname(rel)] ?? "application/octet-stream", "cache-control": longCache ? "private, max-age=604800" : "no-cache" });
    res.end(body);
  } catch {
    res.writeHead(404).end("not found");
  }
}

createServer(async (req, res) => {
  // One choke point: a bad request or a handler bug must never take the process down.
  try {
    let url;
    try {
      url = new URL(req.url, "http://x");
    } catch {
      return failJson(res, 400, "Bad request.");
    }
    await route(req, res, url);
  } catch (e) {
    console.error(`[${new Date().toISOString()}] ${req.method} ${String(req.url).slice(0, 200)}: ${e.stack ?? e.message}`);
    failJson(res, 500, "Internal error.");
  }
}).listen(PORT, HOST, () => {
  console.log(`Agent Office at http://${HOST}:${PORT} (status every ${FAST_SECONDS}s, full refresh every ${POLL_SECONDS}s)${DEMO ? " · DEMO MODE" : ""}`);
  poll().then(() => fastPoll());
});
