// Read-only guard for the multica CLI wrapper (added by us; not in upstream).
// Allow-list on the leading words of the CLI args. Anything not listed is a write
// (or unknown) and is rejected with a 403 before the CLI is spawned.

const READ_2 = new Set([
  "agent list", "agent get", "agent tasks",
  "autopilot list", "autopilot get", "autopilot runs", "autopilot trigger-list",
  "issue get", "issue list", "issue search", "issue runs", "issue run-messages", "issue timeline", "issue usage",
  "project list",
  "runtime list",
  "skill list",
  "squad list",
]);
// Sub-groups: the third word decides.
const READ_3 = new Set(["issue comment list", "squad member list"]);
const GROUPS = new Set(["issue comment", "squad member"]);

/** Guard is ON unless MULTICA_READONLY is exactly "0". */
export function readOnlyEnabled(env = process.env) {
  return env.MULTICA_READONLY !== "0";
}

/** Returns null when the args are allowed, else the 403 Error to throw/reject with. */
export function readOnlyViolation(args) {
  const [a = "", b = "", c = ""] = args.map(String);
  const two = `${a} ${b}`;
  if (READ_2.has(two) || READ_3.has(`${two} ${c}`)) return null;
  const label = GROUPS.has(two) ? `${two} ${c}` : two;
  return Object.assign(new Error(`read-only mode: ${label.trim()} blocked`), { status: 403 });
}
