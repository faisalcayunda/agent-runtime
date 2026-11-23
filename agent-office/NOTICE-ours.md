# Notice
Derived from https://github.com/cspgabriel/agent-office-3d (MIT), upstream commit efd4142fc6d8e57c4372a1e7e2132e9f889b3de7.
The UI and server messages were translated from pt-BR to English.
A read-only guard was added: `readonly.mjs`, wired into `multica()` in `server.mjs`; env `MULTICA_READONLY` (default on, `0` disables).
Deployment files (`Dockerfile`, `entrypoint.sh`, `.dockerignore`) are ours. Upstream LICENSE and THIRD_PARTY_NOTICES.md are kept unchanged.
