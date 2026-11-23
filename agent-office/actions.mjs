// Histórico e ações sobre os agentes, só para quem fez login.
//
// Login: uma senha de administrador, guardada como hash scrypt em
// ADMIN_PASSWORD_HASH ("scrypt$<sal hex>$<hash hex>"). Sem essa variável,
// tudo aqui responde 403 e o painel continua só de leitura.
// Sessão: cookie HttpOnly + SameSite=Strict assinado com HMAC; toda escrita
// exige também o cabeçalho X-Painel (barra CSRF de formulários de fora).

import { createHmac, randomBytes, scrypt, scryptSync, timingSafeEqual } from "node:crypto";
import { promisify } from "node:util";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createAdmin } from "./admin.mjs";
import { readOnlyEnabled } from "./readonly.mjs";

const SESSION_HOURS = Number(process.env.SESSION_HOURS ?? 12); // 12 horas
const STATUSES = new Set(["todo", "in_progress", "in_review", "done", "blocked", "backlog", "cancelled"]);
const FOOTER = "\n\n---\n_Sent from the Agent Office panel._";

const scryptAsync = promisify(scrypt);
const MAX_HASHING = 2; // concurrent scrypt hashes; more get a 429 so logins cannot exhaust the thread pool
const FAIL_WINDOW_MS = 15 * 60_000;
const FAIL_MAP_MAX = 10_000;

// Used only by the `--hash-password` CLI; the login path uses the async scrypt below.
export function hashPassword(password) {
  if (!password) throw new Error("password must not be empty");
  const salt = randomBytes(16);
  return `scrypt$${salt.toString("hex")}$${scryptSync(password, salt, 32).toString("hex")}`;
}

async function checkPassword(password, stored) {
  const [kind, saltHex, hashHex] = String(stored ?? "").split("$");
  if (kind !== "scrypt" || !saltHex || !hashHex) return false;
  const want = Buffer.from(hashHex, "hex");
  if (!want.length) return false;
  const got = await scryptAsync(String(password), Buffer.from(saltHex, "hex"), want.length);
  return timingSafeEqual(want, got);
}

/** Segredos que costumam aparecer em saídas de ferramentas. */
export function redactSecrets(text) {
  return String(text ?? "")
    .replace(/(bearer\s+)[A-Za-z0-9._~+/=-]{12,}/gi, "$1[segredo]")
    .replace(/\b(sk|pk|rk|ghp|gho|ghs|github_pat|xox[abpr]|AKIA)[-_A-Za-z0-9]{10,}/g, "[segredo]")
    .replace(/((?:password|senha|secret|token|api[_-]?key|client_secret)["']?\s*[:=]\s*["']?)[^\s"',}]{4,}/gi, "$1[segredo]")
    .replace(/\b[A-Za-z0-9+/]{40,}={0,2}/g, "[segredo]");
}

export function createActions({ multica, redact, onChange, onStart = () => {}, onScheduleStart = () => {}, acks, looks, meetings = null, history = null, manage = null, demo = false }) {
  const passwordHash = process.env.ADMIN_PASSWORD_HASH;
  const secret = process.env.SESSION_SECRET || randomBytes(32).toString("hex");
  const failures = new Map(); // client ip → { count, until, at }
  const globalMax = Number(process.env.LOGIN_GLOBAL_MAX ?? 50); // failed logins per window, all clients together
  const globalFails = { count: 0, resetAt: 0 };
  let hashing = 0;

  /** Drops expired entries and keeps the map under FAIL_MAP_MAX (oldest first). */
  function pruneFailures(now) {
    for (const [k, v] of failures) if (now - v.at > FAIL_WINDOW_MS) failures.delete(k);
    while (failures.size >= FAIL_MAP_MAX) failures.delete(failures.keys().next().value);
  }

  const sign = (value) => createHmac("sha256", secret).update(value).digest("hex");
  const clean = (t) => redactSecrets(redact(t));

  function sessionOk(req) {
    const m = /(?:^|;\s*)painel=([^;]+)/.exec(req.headers.cookie ?? "");
    if (!m) return false;
    let decoded;
    try {
      decoded = decodeURIComponent(m[1]);
    } catch {
      return false; // malformed percent-encoding: no session
    }
    const [exp, mac] = decoded.split(".");
    if (!exp || !mac || Number(exp) < Date.now()) return false;
    const want = Buffer.from(sign(exp));
    const got = Buffer.from(mac);
    return want.length === got.length && timingSafeEqual(want, got);
  }

  function cookie(req, value, maxAge) {
    // COOKIE_SECURE=1 forces Secure; otherwise rely on the proxy telling us the scheme.
    const secure = process.env.COOKIE_SECURE === "1" || req.headers["x-forwarded-proto"] === "https";
    return `painel=${encodeURIComponent(value)}; Path=/; HttpOnly; SameSite=Strict; Max-Age=${maxAge}${secure ? "; Secure" : ""}`;
  }

  function send(res, status, body, headers = {}) {
    res.writeHead(status, { "content-type": "application/json", "cache-control": "no-store", ...headers });
    res.end(JSON.stringify(body));
  }

  async function readJson(req) {
    let size = 0;
    const chunks = [];
    for await (const c of req) {
      size += c.length;
      if (size > 256 * 1024) throw Object.assign(new Error("body too large"), { status: 413 });
      chunks.push(c);
    }
    return chunks.length ? JSON.parse(Buffer.concat(chunks).toString("utf8")) : {};
  }

  /** Roda a CLI com um arquivo temporário (descrição/comentário) e apaga depois. */
  async function withTempFile(content, fn) {
    const dir = await mkdtemp(join(tmpdir(), "painel-"));
    const file = join(dir, "texto.md");
    try {
      await writeFile(file, content, "utf8");
      return await fn(file);
    } finally {
      await rm(dir, { recursive: true, force: true });
    }
  }

  const issueSummary = (i) => ({ id: i.id, identifier: i.identifier, title: clean(i.title), status: i.status, updatedAt: i.updated_at });

  async function activity(agentId) {
    const [runs, issues] = await Promise.all([
      multica(["agent", "tasks", agentId, "--limit", "15"]),
      multica(["issue", "list", "--assignee-id", agentId, "--limit", "20", "--sort", "created_at", "--direction", "desc",
        "--fields", "id,identifier,title,status,updated_at"]),
    ]);
    const list = issues.issues ?? [];
    const byId = new Map(list.map((i) => [i.id, i]));
    const runRows = await Promise.all(
      (Array.isArray(runs) ? runs : []).map(async (r) => {
        let issue = r.issue_id ? byId.get(r.issue_id) : null;
        if (r.issue_id && !issue) {
          issue = await multica(["issue", "get", r.issue_id]).catch(() => null);
        }
        return {
          id: r.id,
          status: r.status,
          kind: r.kind,
          issue: issue ? issueSummary(issue) : null,
          by: r.attribution?.initiator?.name ?? null,
          createdAt: r.created_at,
          startedAt: r.started_at,
          completedAt: r.completed_at,
          error: r.error ? clean(typeof r.error === "string" ? r.error : JSON.stringify(r.error)).slice(0, 400) : null,
          acked: acks?.has(r.id) ?? false,
        };
      }),
    );
    return { runs: runRows, issues: list.map(issueSummary) };
  }

  async function messages(runId) {
    const raw = await multica(["issue", "run-messages", runId]);
    // Read-only: tool input (command, url, query) and tool output stay in the server; only the tool name is shown.
    const ro = readOnlyEnabled();
    return (Array.isArray(raw) ? raw : []).slice(-150).flatMap((m) => {
      if (m.type === "text") return [{ type: "text", seq: m.seq, at: m.created_at, text: clean(m.content).slice(0, 4000) }];
      if (m.type === "tool_use") {
        const input = m.input?.command ?? m.input?.description ?? JSON.stringify(m.input ?? {});
        return [{ type: "tool", seq: m.seq, at: m.created_at, tool: m.tool, ...(ro ? {} : { text: clean(input).slice(0, 600) }) }];
      }
      if (m.type === "tool_result") return ro ? [] : [{ type: "result", seq: m.seq, at: m.created_at, text: clean(m.output).slice(0, 1200) }];
      return [{ type: m.type, seq: m.seq, at: m.created_at, text: "" }];
    });
  }

  async function schedule(id) {
    const [got, runs] = await Promise.all([multica(["autopilot", "get", id]), multica(["autopilot", "runs", id])]);
    const ap = got.autopilot ?? got;
    const rows = (runs.runs ?? []).slice(0, 12);
    const issues = await Promise.all(
      rows.map((r) => (r.issue_id ? multica(["issue", "get", r.issue_id]).catch(() => null) : null)),
    );
    return {
      description: clean(ap.description ?? "").slice(0, 3000),
      titleTemplate: clean(ap.issue_title_template ?? ""),
      runs: rows.map((r, i) => ({
        id: r.id,
        status: r.status,
        source: r.source,
        at: r.triggered_at ?? r.created_at,
        completedAt: r.completed_at,
        failure: r.failure_reason ? clean(r.failure_reason).slice(0, 300) : null,
        acked: acks?.has(r.id) ?? false,
        issue: issues[i] ? issueSummary(issues[i]) : null,
      })),
    };
  }

  const ID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i; // strict UUID: no leading "-"
  const admin = createAdmin({ multica, clean, readJson, send, withTempFile, issueSummary, onChange, onStart, acks, looks, readOnly: readOnlyEnabled() });

  /** Retorna true se tratou a requisição. */
  // O servidor usa isto para trancar o site inteiro atrás do login.
  handle.sessionOk = sessionOk;
  handle.enabled = Boolean(passwordHash);
  return handle;

  async function handle(req, res, url) {
    const path = url.pathname;
    if (!path.startsWith("/api/") || path === "/api/office") return false;
    try {
      // Demonstração: tudo aberto para ver; a CLI simulada recusa qualquer escrita.
      if (path === "/api/me") return send(res, 200, demo ? { enabled: true, auth: true, demo: true } : { enabled: Boolean(passwordHash), auth: sessionOk(req) }), true;

      if (path === "/api/login" && req.method === "POST") {
        if (!passwordHash) return send(res, 403, { error: "Login is not configured on the server." }), true;
        // Key on the edge-set client IP (Cloudflare), never on x-forwarded-for, which the client can forge.
        const ip = String(req.headers["cf-connecting-ip"] ?? req.socket.remoteAddress ?? "").trim().slice(0, 64);
        const now = Date.now();
        // Check and reserve the attempt before any await, so parallel requests cannot all slip under the limit.
        pruneFailures(now);
        const f = failures.get(ip);
        if (f?.until > now) return send(res, 429, { error: "Too many attempts. Try again in a few minutes." }), true;
        if (now >= globalFails.resetAt) Object.assign(globalFails, { count: 0, resetAt: now + FAIL_WINDOW_MS });
        if (globalFails.count >= globalMax) return send(res, 429, { error: "Too many attempts. Try again in a few minutes." }), true;
        const count = (f?.count ?? 0) + 1;
        failures.delete(ip); // re-insert: Map order doubles as least-recently-used order for the size cap
        failures.set(ip, { count, until: count >= 5 ? now + FAIL_WINDOW_MS : 0, at: now });
        globalFails.count++;
        const refund = () => {
          globalFails.count = Math.max(0, globalFails.count - 1);
          const cur = failures.get(ip);
          if (cur && cur.count <= 1) failures.delete(ip);
          else if (cur) failures.set(ip, { ...cur, count: cur.count - 1, until: 0 });
        };
        const { password } = await readJson(req);
        let ok = false;
        if (typeof password === "string" && password.length > 0) {
          if (hashing >= MAX_HASHING) return refund(), send(res, 429, { error: "Server busy. Try again in a moment." }), true;
          hashing++;
          try {
            ok = await checkPassword(password, passwordHash);
          } finally {
            hashing--;
          }
        }
        if (!ok) {
          await new Promise((r) => setTimeout(r, 600));
          return send(res, 401, { error: "Wrong password." }), true;
        }
        failures.delete(ip);
        globalFails.count = Math.max(0, globalFails.count - 1);
        const exp = String(Date.now() + SESSION_HOURS * 3600_000);
        return send(res, 200, { auth: true }, { "set-cookie": cookie(req, `${exp}.${sign(exp)}`, SESSION_HOURS * 3600) }), true;
      }

      if (path === "/api/logout" && req.method === "POST") {
        if (req.headers["x-painel"] !== "1") return send(res, 403, { error: "Request refused." }), true;
        return send(res, 200, { auth: false }, { "set-cookie": cookie(req, "", 0) }), true;
      }

      if (!demo && (!passwordHash || !sessionOk(req))) return send(res, 401, { error: "Sign in." }), true;
      // Read-only mode: every write is refused here, before the CSRF check or any handler runs.
      // /api/login and /api/logout already returned above, so they stay available.
      if (readOnlyEnabled() && req.method !== "GET") return send(res, 403, { error: "read-only mode" }), true;
      if (req.method !== "GET" && req.headers["x-painel"] !== "1") return send(res, 403, { error: "Request refused." }), true;

      let m;
      if ((m = /^\/api\/agents\/([^/]+)\/activity$/.exec(path)) && req.method === "GET") {
        if (!ID.test(m[1])) return send(res, 400, { error: "invalid id" }), true;
        return send(res, 200, await activity(m[1])), true;
      }
      if ((m = /^\/api\/runs\/([^/]+)\/messages$/.exec(path)) && req.method === "GET") {
        if (!ID.test(m[1])) return send(res, 400, { error: "invalid id" }), true;
        return send(res, 200, { messages: await messages(m[1]) }), true;
      }
      if ((m = /^\/api\/schedules\/([^/]+)$/.exec(path)) && req.method === "GET") {
        if (!ID.test(m[1])) return send(res, 400, { error: "invalid id" }), true;
        return send(res, 200, await schedule(m[1])), true;
      }
      if ((m = /^\/api\/schedules\/([^/]+)\/trigger$/.exec(path)) && req.method === "POST") {
        if (!ID.test(m[1])) return send(res, 400, { error: "invalid id" }), true;
        await multica(["autopilot", "trigger", m[1]]);
        onScheduleStart(m[1]);
        return send(res, 200, { ok: true }), true;
      }
      if ((m = /^\/api\/schedules\/([^/]+)\/status$/.exec(path)) && req.method === "POST") {
        const { status } = await readJson(req);
        if (!ID.test(m[1]) || !["active", "paused"].includes(status)) return send(res, 400, { error: "invalid status" }), true;
        await multica(["autopilot", "update", m[1], "--status", status]);
        return send(res, 200, { ok: true }), true;
      }
      if ((m = /^\/api\/agents\/([^/]+)\/task$/.exec(path)) && req.method === "POST") {
        const { title, prompt } = await readJson(req);
        if (!ID.test(m[1]) || !String(title ?? "").trim() || !String(prompt ?? "").trim()) {
          return send(res, 400, { error: "Enter a title and instructions." }), true;
        }
        const issue = await withTempFile(String(prompt) + FOOTER, (file) =>
          multica(["issue", "create", "--title", String(title).slice(0, 200), "--description-file", file, "--allow-external-file",
            "--assignee-id", m[1], "--status", "todo"]),
        );
        onStart(m[1], `${issue.identifier ?? ""} ${String(title).slice(0, 80)}`.trim());
        return send(res, 200, { issue: issueSummary(issue) }), true;
      }
      if ((m = /^\/api\/issues\/([^/]+)\/comment$/.exec(path)) && req.method === "POST") {
        const { text, agentId, agentName } = await readJson(req);
        if (!ID.test(m[1]) || !String(text ?? "").trim()) return send(res, 400, { error: "Write the instruction." }), true;
        // A menção é o que acorda o agente: comentário sem menção não dispara run.
        const mention = agentId && ID.test(agentId) ? `[@${String(agentName ?? "agent").replace(/[[\]]/g, "")}](mention://agent/${agentId}) ` : "";
        await withTempFile(mention + String(text) + FOOTER, (file) =>
          multica(["issue", "comment", "add", m[1], "--content-file", file, "--allow-external-file"]),
        );
        if (mention) onStart(agentId, "Replying to comment");
        return send(res, 200, { ok: true }), true;
      }
      if ((m = /^\/api\/runs\/([^/]+)\/cancel$/.exec(path)) && req.method === "POST") {
        if (!ID.test(m[1])) return send(res, 400, { error: "invalid id" }), true;
        await multica(["issue", "cancel-task", m[1]]);
        return send(res, 200, { ok: true }), true;
      }
      if ((m = /^\/api\/issues\/([^/]+)\/rerun$/.exec(path)) && req.method === "POST") {
        if (!ID.test(m[1])) return send(res, 400, { error: "invalid id" }), true;
        await multica(["issue", "rerun", m[1]]);
        return send(res, 200, { ok: true }), true;
      }
      if ((m = /^\/api\/issues\/([^/]+)\/status$/.exec(path)) && req.method === "POST") {
        const { status } = await readJson(req);
        if (!ID.test(m[1]) || !STATUSES.has(status)) return send(res, 400, { error: "invalid status" }), true;
        await multica(["issue", "status", m[1], status]);
        return send(res, 200, { ok: true }), true;
      }
      if (meetings && (await meetings.handle(req, res, path, { readJson, send, withTempFile }))) return true;
      if (history && (await history.handle(req, res, path, url, { send }))) return true;
      if (manage && (await manage.handle(req, res, path, url, { readJson, send }))) return true;
      if (await admin(req, res, path)) return true;
      return send(res, 404, { error: "unknown route" }), true;
    } catch (e) {
      // Details (CLI stderr, workspace ids) stay in the log; the client gets a generic message.
      console.error(`[${new Date().toISOString()}] ${req.method} ${path}: ${e.stack ?? e.message}`);
      const status = Number(e.status) || 500;
      const error = status < 500 ? "Request refused." : "Request failed.";
      return send(res, status, { error }), true;
    }
  };
}
