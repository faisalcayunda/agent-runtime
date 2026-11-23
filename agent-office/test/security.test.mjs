import { test } from "node:test";
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { createServer, request } from "node:http";
import { connect } from "node:net";
import { mkdtempSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { hashPassword } from "../actions.mjs";

const SERVER = fileURLToPath(new URL("../server.mjs", import.meta.url));

async function freePort() {
  const s = createServer();
  await new Promise((r) => s.listen(0, "127.0.0.1", r));
  const { port } = s.address();
  await new Promise((r) => s.close(r));
  return port;
}

/** Starts server.mjs as a child process on a free loopback port. Resolves once it listens. */
export async function startServer(env = {}) {
  const port = await freePort();
  const dir = mkdtempSync(join(tmpdir(), "office-test-"));
  const child = spawn(process.execPath, [SERVER], {
    env: {
      PATH: process.env.PATH,
      PORT: String(port),
      HOST: "127.0.0.1",
      DEMO: "1",
      POLL_SECONDS: "3600",
      FAST_SECONDS: "3600",
      LOOK_FILE: join(dir, "looks.json"),
      ACK_FILE: join(dir, "acks.json"),
      MEETING_FILE: join(dir, "meetings.json"),
      ...env,
    },
    stdio: ["ignore", "pipe", "pipe"],
  });
  let out = "";
  child.stdout.on("data", (d) => (out += d));
  child.stderr.on("data", (d) => (out += d));
  await new Promise((resolve, reject) => {
    const t = setTimeout(() => reject(new Error(`server did not start: ${out}`)), 8000);
    child.stdout.on("data", () => out.includes("Agent Office at") && (clearTimeout(t), resolve()));
    child.on("exit", (code) => (clearTimeout(t), reject(new Error(`server exited ${code}: ${out}`))));
  });
  return { port, child, log: () => out, stop: () => child.kill() };
}

/** Plain HTTP request; resolves { status, headers, body }. */
export function http(port, { method = "GET", path = "/", headers = {}, body } = {}) {
  return new Promise((resolve, reject) => {
    const req = request({ host: "127.0.0.1", port, method, path, headers }, (res) => {
      let data = "";
      res.on("data", (d) => (data += d));
      res.on("end", () => resolve({ status: res.statusCode, headers: res.headers, body: data }));
    });
    req.on("error", reject);
    req.end(body);
  });
}

/** Raw TCP request so the request target can be malformed (e.g. `GET //`). */
function raw(port, text) {
  return new Promise((resolve) => {
    const s = connect(port, "127.0.0.1", () => s.write(text));
    let data = "";
    s.on("data", (d) => (data += d));
    s.on("close", () => resolve(data));
    s.on("error", () => resolve(data));
    setTimeout(() => s.destroy(), 1500);
  });
}

const PASSWORD = "correct horse";
const baseEnv = () => ({ ADMIN_PASSWORD_HASH: hashPassword(PASSWORD), SESSION_SECRET: "test-secret" });

test("item 1: malformed cookie and request target do not crash the server", async () => {
  const srv = await startServer(baseEnv());
  try {
    // Bad percent-encoding in the session cookie: treated as no session.
    const a = await http(srv.port, { path: "/api/office", headers: { cookie: "painel=%" } });
    assert.equal(a.status, 401);
    // `GET //` makes new URL(req.url, base) throw.
    const b = await raw(srv.port, "GET // HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n");
    assert.match(b, /^HTTP\/1\.1 (400|500)/);
    assert.doesNotMatch(b, /at |\.mjs/); // no internals
    // Still alive and serving.
    const c = await http(srv.port, { path: "/" });
    assert.equal(c.status, 200);
    assert.equal(srv.child.exitCode, null);
  } finally {
    srv.stop();
  }
});

const login = (port, password, headers = {}) =>
  http(port, { method: "POST", path: "/api/login", headers: { "content-type": "application/json", ...headers }, body: JSON.stringify({ password }) });

test("item 2: x-forwarded-for cannot dodge the per-client throttle; socket address is the fallback key", async () => {
  const srv = await startServer(baseEnv());
  try {
    for (let i = 0; i < 5; i++) assert.equal((await login(srv.port, "wrong", { "x-forwarded-for": `9.9.9.${i}` })).status, 401);
    // Same socket address, new spoofed forwarded-for: still locked out.
    assert.equal((await login(srv.port, "wrong", { "x-forwarded-for": "8.8.8.8" })).status, 429);
    // A different cf-connecting-ip is a different client.
    assert.equal((await login(srv.port, "wrong", { "cf-connecting-ip": "1.2.3.4" })).status, 401);
  } finally {
    srv.stop();
  }
});

test("item 2: cf-connecting-ip keys the throttle", async () => {
  const srv = await startServer(baseEnv());
  try {
    for (let i = 0; i < 5; i++) assert.equal((await login(srv.port, "wrong", { "cf-connecting-ip": "1.1.1.1" })).status, 401);
    assert.equal((await login(srv.port, PASSWORD, { "cf-connecting-ip": "1.1.1.1" })).status, 429);
    assert.equal((await login(srv.port, PASSWORD, { "cf-connecting-ip": "2.2.2.2" })).status, 200);
  } finally {
    srv.stop();
  }
});

test("item 2: global failure budget locks every client out", async () => {
  const srv = await startServer({ ...baseEnv(), LOGIN_GLOBAL_MAX: "3" });
  try {
    for (let i = 0; i < 3; i++) assert.equal((await login(srv.port, "wrong", { "cf-connecting-ip": `3.3.3.${i}` })).status, 401);
    assert.equal((await login(srv.port, PASSWORD, { "cf-connecting-ip": "3.3.3.99" })).status, 429);
  } finally {
    srv.stop();
  }
});

test("item 2: a burst of parallel logins is rate-limited by the hash concurrency cap", async () => {
  const srv = await startServer(baseEnv());
  try {
    const rs = await Promise.all(Array.from({ length: 24 }, (_, i) => login(srv.port, "wrong", { "cf-connecting-ip": `4.4.4.${i}` })));
    const codes = rs.map((r) => r.status);
    assert.ok(codes.includes(429), `expected some 429, got ${codes.join(",")}`);
    assert.ok(codes.includes(401), `expected some 401, got ${codes.join(",")}`);
    assert.ok(codes.every((c) => c === 401 || c === 429));
  } finally {
    srv.stop();
  }
});

function hashCli(stdin, args = []) {
  return new Promise((resolve) => {
    const c = spawn(process.execPath, [SERVER, "--hash-password", ...args], { env: { PATH: process.env.PATH }, stdio: ["pipe", "pipe", "pipe"] });
    let out = "";
    let err = "";
    c.stdout.on("data", (d) => (out += d));
    c.stderr.on("data", (d) => (err += d));
    c.on("close", (code) => resolve({ code, out, err }));
    c.stdin.end(stdin);
  });
}

test("item 3: --hash-password reads stdin and rejects an empty password", async () => {
  const empty = await hashCli("\n");
  assert.notEqual(empty.code, 0);
  assert.equal(empty.out, "");
  const ok = await hashCli("s3cret\n");
  assert.equal(ok.code, 0);
  assert.match(ok.out.trim(), /^scrypt\$[0-9a-f]+\$[0-9a-f]+$/);
  // argv is not a source: a password given there is ignored (and so is empty here).
  const viaArgv = await hashCli("", ["s3cret"]);
  assert.notEqual(viaArgv.code, 0);
});

test("item 3: POST /api/login {} never matches, even if the stored hash is of the empty password", async () => {
  const { randomBytes, scryptSync } = await import("node:crypto");
  const salt = randomBytes(16);
  const emptyHash = `scrypt$${salt.toString("hex")}$${scryptSync("", salt, 32).toString("hex")}`;
  const srv = await startServer({ ADMIN_PASSWORD_HASH: emptyHash, SESSION_SECRET: "test-secret" });
  try {
    for (const body of [{}, { password: "" }, { password: null }, { password: 123 }]) {
      const r = await http(srv.port, { method: "POST", path: "/api/login", headers: { "content-type": "application/json" }, body: JSON.stringify(body) });
      assert.equal(r.status, 401, JSON.stringify(body));
    }
  } finally {
    srv.stop();
  }
});

const parseSetCookie = (setCookie) => (setCookie ?? []).map((c) => c.split(";")[0]).join("; ");
const sessionCookie = async (port, headers = {}) => {
  const r = await login(port, PASSWORD, headers);
  assert.equal(r.status, 200, r.body);
  return parseSetCookie(r.headers["set-cookie"]);
};

test("item 5: get an agent id and a run id from the demo snapshot", async () => {
  const srv = await startServer(baseEnv());
  try {
    // /api/office needs a session now; use the demo login.
    const cookie = await sessionCookie(srv.port);
    const office = await http(srv.port, { path: "/api/office", headers: { cookie } });
    const body = JSON.parse(office.body);
    assert.ok(body.agents.length > 0);
    const agentId = body.agents[0].id;
    const det = await http(srv.port, { path: `/api/agents/${agentId}/details`, headers: { cookie } });
    assert.equal(det.status, 200, det.body);
  } finally {
    srv.stop();
  }
});

test("item 5: read-only rejects every non-GET except login and logout", async () => {
  const srv = await startServer(baseEnv());
  try {
    const cookie = await sessionCookie(srv.port);
    const h = { cookie, "content-type": "application/json", "x-painel": "1" };
    for (const path of ["/api/schedules", "/api/acks", "/api/agents/x/update", "/api/agents/x/look"]) {
      const r = await http(srv.port, { method: "POST", path, headers: h, body: "{}" });
      assert.equal(r.status, 403, path);
      assert.match(JSON.parse(r.body).error, /read-only/, path);
    }
    // GET stays open; the session check still gates it (details route works).
    const me = await http(srv.port, { path: "/api/me", headers: { cookie } });
    assert.equal(me.status, 200);
    // Logout is exempt so the user can always leave.
    const out = await http(srv.port, { method: "POST", path: "/api/logout", headers: h });
    assert.equal(out.status, 200);
  } finally {
    srv.stop();
  }
});

test("item 5: read-only details omits instructions and starters", async () => {
  const srv = await startServer(baseEnv());
  try {
    const cookie = await sessionCookie(srv.port);
    const office = JSON.parse((await http(srv.port, { path: "/api/office", headers: { cookie } })).body);
    const id = office.agents[0].id;
    const r = await http(srv.port, { path: `/api/agents/${id}/details`, headers: { cookie } });
    assert.equal(r.status, 200, r.body);
    const { agent } = JSON.parse(r.body);
    assert.ok(!("instructions" in agent), "instructions leaked");
    assert.ok(!("starters" in agent), "starters leaked");
    assert.equal(agent.id, id);
  } finally {
    srv.stop();
  }
});

test("item 5: read-only off (MULTICA_READONLY=0) still allows writes through to the CLI", async () => {
  const srv = await startServer({ ...baseEnv(), MULTICA_READONLY: "0" });
  try {
    const cookie = await sessionCookie(srv.port);
    const h = { cookie, "content-type": "application/json", "x-painel": "1" };
    const r = await http(srv.port, { method: "POST", path: "/api/schedules", headers: h, body: JSON.stringify({ title: "t", agentId: "aaaaaaaa-0000-4000-8000-000000000100", mode: "run_only" }) });
    // Demo CLI refuses writes itself (403 "Demo mode"); the point is we did not get the read-only gate.
    assert.doesNotMatch(r.body, /read-only/);
    // And the client only sees a generic message, never the CLI's stderr or the command.
    assert.equal(JSON.parse(r.body).error, "Request refused.");
  } finally {
    srv.stop();
  }
});

test("item 6: read-only run messages expose only the tool name and no result text", async () => {
  const srv = await startServer(baseEnv());
  try {
    const cookie = await sessionCookie(srv.port);
    const r = await http(srv.port, { path: "/api/runs/e0000000-0000-4000-8000-000000000100/messages", headers: { cookie } });
    assert.equal(r.status, 200, r.body);
    const { messages } = JSON.parse(r.body);
    assert.ok(messages.length > 0);
    const tools = messages.filter((m) => m.type === "tool");
    assert.ok(tools.length > 0, "expected a tool message");
    for (const t of tools) {
      assert.equal(t.tool, "Bash");
      assert.ok(!("text" in t) || !t.text, `tool input leaked: ${JSON.stringify(t)}`);
      assert.doesNotMatch(JSON.stringify(t), /ls reports|reports\//);
    }
    assert.ok(!messages.some((m) => m.type === "result"), "tool_result should be dropped");
    // Assistant free text survives.
    assert.ok(messages.some((m) => m.type === "text" && m.text.includes("planning")));
  } finally {
    srv.stop();
  }
});

test("item 6: read-only snapshot never carries tool input in about/now", async () => {
  const srv = await startServer(baseEnv());
  try {
    const cookie = await sessionCookie(srv.port);
    // Give the poll a moment to warm the snapshot.
    let office;
    for (let i = 0; i < 40; i++) {
      office = JSON.parse((await http(srv.port, { path: "/api/office", headers: { cookie } })).body);
      if (office.agents) break;
      await new Promise((r) => setTimeout(r, 150));
    }
    const text = JSON.stringify(office);
    assert.doesNotMatch(text, /ls reports|reports\/|weekly\.csv/);
  } finally {
    srv.stop();
  }
});

test("item 6: summarize with toolNamesOnly shows only the tool name", async () => {
  const { summarize } = await import("../context.mjs");
  const msgs = [{ seq: 1, type: "tool_use", tool: "Bash", input: { command: "curl https://secret.example/x?token=abc" } }];
  assert.match(summarize(msgs, { toolNamesOnly: true }).now, /^🔧 Bash$/);
  assert.doesNotMatch(summarize(msgs, { toolNamesOnly: true }).now, /secret|curl|token/);
});

test("item 8: session cookie lasts 12 hours by default", async () => {
  const srv = await startServer(baseEnv());
  try {
    const cookie = await sessionCookie(srv.port);
    const m = /Max-Age=(\d+)/.exec((await login(srv.port, PASSWORD)).headers["set-cookie"].join());
    assert.equal(Number(m[1]), 12 * 3600, cookie);
  } finally {
    srv.stop();
  }
});

test("item 8: logout requires the X-Painel header", async () => {
  const srv = await startServer(baseEnv());
  try {
    const cookie = await sessionCookie(srv.port);
    const no = await http(srv.port, { method: "POST", path: "/api/logout", headers: { cookie } });
    assert.equal(no.status, 403);
    const yes = await http(srv.port, { method: "POST", path: "/api/logout", headers: { cookie, "x-painel": "1" } });
    assert.equal(yes.status, 200);
  } finally {
    srv.stop();
  }
});

test("item 9: an id starting with '-' is rejected (no CLI flag injection) on agent, run, manage routes", async () => {
  const srv = await startServer(baseEnv());
  try {
    const cookie = await sessionCookie(srv.port);
    const evil = "-aaaaaaa-0000-4000-8000-000000000000";
    for (const path of [`/api/agents/${evil}/activity`, `/api/agents/${evil}/details`, `/api/runs/${evil}/messages`, `/api/schedules/${evil}`, `/api/manage/issues/${evil}`]) {
      const r = await http(srv.port, { path, headers: { cookie } });
      assert.equal(r.status, 400, `${path} -> ${r.status} ${r.body}`);
    }
    // A real UUID still passes; a KEY still passes through manage.
    const office = JSON.parse((await http(srv.port, { path: "/api/office", headers: { cookie } })).body);
    const id = office.agents[0].id;
    assert.equal((await http(srv.port, { path: `/api/agents/${id}/details`, headers: { cookie } })).status, 200);
  } finally {
    srv.stop();
  }
});

test("item 10: COOKIE_SECURE=1 sends Secure and HSTS; always Secure when set", async () => {
  const srv = await startServer({ ...baseEnv(), COOKIE_SECURE: "1" });
  try {
    const r = await login(srv.port, PASSWORD);
    const setCookie = (r.headers["set-cookie"] ?? []).join();
    assert.match(setCookie, /; Secure/);
    assert.match(r.headers["strict-transport-security"] ?? "", /max-age=31536000/);
    // A normal GET also carries HSTS.
    const home = await http(srv.port, { path: "/" });
    assert.match(home.headers["strict-transport-security"] ?? "", /max-age=31536000/);
  } finally {
    srv.stop();
  }
});
