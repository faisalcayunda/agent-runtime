import { test } from "node:test";
import assert from "node:assert/strict";
import { readOnlyEnabled, readOnlyViolation } from "../readonly.mjs";

const ALLOWED = [
  ["agent", "list"], ["agent", "get", "a1"], ["agent", "tasks", "a1", "--limit", "15"],
  ["autopilot", "list"], ["autopilot", "get", "x"], ["autopilot", "runs", "x"], ["autopilot", "trigger-list", "x"],
  ["issue", "get", "i1"], ["issue", "list", "--limit", "5"], ["issue", "search", "q"], ["issue", "runs", "i1"],
  ["issue", "run-messages", "r1"], ["issue", "timeline", "i1"], ["issue", "usage", "i1"],
  ["issue", "comment", "list", "i1", "--compact"],
  ["project", "list"], ["runtime", "list"], ["skill", "list"], ["squad", "list"], ["squad", "member", "list", "s1"],
];

test("read-only: allowed read verbs pass", () => {
  for (const args of ALLOWED) assert.equal(readOnlyViolation(args), null, args.join(" "));
});

test("read-only: write verbs are rejected with 403 and the documented message", () => {
  const writes = [
    [["issue", "create", "--title", "t"], "issue create"],
    [["issue", "status", "i1", "done"], "issue status"],
    [["issue", "comment", "add", "i1"], "issue comment add"],
    [["autopilot", "trigger", "x"], "autopilot trigger"],
    [["autopilot", "delete", "x"], "autopilot delete"],
    [["agent", "skills", "set", "a1"], "agent skills"],
  ];
  for (const [args, label] of writes) {
    const err = readOnlyViolation(args);
    assert.ok(err instanceof Error, args.join(" "));
    assert.equal(err.status, 403);
    assert.equal(err.message, `read-only mode: ${label} blocked`);
  }
});

test("read-only: bare groups, unknown nouns and empty args are rejected", () => {
  for (const args of [[], ["issue"], ["issue", "comment"], ["squad", "member"], ["workspace", "list"], ["agent", "list-all"]]) {
    assert.equal(readOnlyViolation(args)?.status, 403, JSON.stringify(args));
  }
});

test("read-only: on by default, off only for the literal 0", () => {
  assert.equal(readOnlyEnabled({}), true);
  assert.equal(readOnlyEnabled({ MULTICA_READONLY: "1" }), true);
  assert.equal(readOnlyEnabled({ MULTICA_READONLY: "false" }), true);
  assert.equal(readOnlyEnabled({ MULTICA_READONLY: "" }), true);
  assert.equal(readOnlyEnabled({ MULTICA_READONLY: "0" }), false);
});
