#!/usr/bin/env bash
set -euo pipefail

: "${MULTICA_TOKEN:?MULTICA_TOKEN belum diisi}"
: "${NINEROUTER_API_KEY:?NINEROUTER_API_KEY belum diisi}"
: "${RUNTIME_ID:?RUNTIME_ID belum diisi}"

ROUTER_URL="${ROUTER_URL:-http://ninerouter.ai.svc.cluster.local}"
# combo per role di 9router; Claude Code hanya boleh combo yang isinya Claude semua (role-exec, role-architect)
DEFAULT_MODEL="${DEFAULT_MODEL:-role-exec}"
SMALL_MODEL="${SMALL_MODEL:-role-exec}"
ROUTER_MODELS="${ROUTER_MODELS:-role-leader role-architect role-exec role-review role-research role-writer role-designer role-decider gemini-3.8-flash}"
# alias yang boleh menerima gambar (combo 9router-nya punya backend vision); hanya dipakai katalog dsh
VISION_MODELS="${VISION_MODELS:-role-decider role-leader gemini-3.8-flash}"
CODEX_WIRE_API="${CODEX_WIRE_API:-responses}"
ASSETS=/opt/agent-assets
DSH_BRIDGE=/opt/dsh-multica-runtime

export MULTICA_WORKSPACES_ROOT="${MULTICA_WORKSPACES_ROOT:-$HOME/workspaces}"
mkdir -p "$MULTICA_WORKSPACES_ROOT" "$HOME/.agent-runtime" \
         "$HOME/.claude" "$HOME/.codex" "$HOME/.config/opencode" "$HOME/.pi/agent"

# ===================== Koneksi semua CLI ke 9router =====================

# --- Claude Code ---
export ANTHROPIC_BASE_URL="${CLAUDE_BASE_URL:-$ROUTER_URL}"
export ANTHROPIC_AUTH_TOKEN="$NINEROUTER_API_KEY"
export ANTHROPIC_MODEL="${ANTHROPIC_MODEL:-$DEFAULT_MODEL}"
export ANTHROPIC_DEFAULT_OPUS_MODEL="${ANTHROPIC_DEFAULT_OPUS_MODEL:-role-architect}"
export ANTHROPIC_DEFAULT_SONNET_MODEL="$DEFAULT_MODEL"
export ANTHROPIC_DEFAULT_HAIKU_MODEL="$SMALL_MODEL"
export CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1

# --- Klien OpenAI-compatible (OpenClaw, Hermes) ---
export OPENAI_BASE_URL="$ROUTER_URL/v1"
export OPENAI_API_KEY="$NINEROUTER_API_KEY"

# --- DeepSeek Harness ---
export DEEPSEEK_BASE_URL="$ROUTER_URL/v1"
export DEEPSEEK_API_KEY="$NINEROUTER_API_KEY"

# --- OpenCode: provider "9router" (sama dengan nama yang dipakai agent) ---
jq -n \
  --arg url "$ROUTER_URL/v1" \
  --arg defmodel "9router/$DEFAULT_MODEL" \
  --arg models "$ROUTER_MODELS" '
  {
    "$schema": "https://opencode.ai/config.json",
    model: $defmodel,
    provider: {
      "9router": {
        npm: "@ai-sdk/openai-compatible",
        name: "9router",
        options: { baseURL: $url, apiKey: "{env:NINEROUTER_API_KEY}" },
        models: ($models | split(" ") | map(select(length > 0)) | map({(.): {name: .}}) | add)
      }
    }
  }' > "$HOME/.config/opencode/opencode.json"

# --- Codex ---
# key top-level dulu; tabel [model_providers.*] ditulis belakangan supaya model_catalog_json tetap di root
cat > "$HOME/.codex/config.toml" <<TOML
model = "$DEFAULT_MODEL"
model_provider = "ninerouter"
TOML

# Katalog model Codex (/model picker): dibuat dari ROUTER_MODELS, dirujuk lewat model_catalog_json.
# Gagal -> log lalu lanjut; tanpa key ini Codex tetap pakai daftar bawaan.
{ bash "$ASSETS/scripts/codex-model-catalog.sh" "$ROUTER_MODELS" "$HOME/.codex/model_catalog.json" \
  && printf 'model_catalog_json = "%s"\n' "$HOME/.codex/model_catalog.json" >> "$HOME/.codex/config.toml" \
  && echo "[agent-runtime] codex model catalog: ok"; } \
  || echo "[agent-runtime] codex model catalog: GAGAL (diabaikan)"

cat >> "$HOME/.codex/config.toml" <<TOML

[model_providers.ninerouter]
name = "9router"
base_url = "$ROUTER_URL/v1"
env_key = "NINEROUTER_API_KEY"
wire_api = "$CODEX_WIRE_API"
TOML

# Langkah konfigurasi opsional: gagal -> log lalu lanjut (set -e tidak boleh mematikan boot)
optional() {
  local label="$1"; shift
  timeout 120 "$@" </dev/null >/dev/null \
    && echo "[agent-runtime] $label: ok" \
    || echo "[agent-runtime] $label: GAGAL (diabaikan)"
}

# --- pi (tanpa key di file; "!printenv" jalan di semua versi pi, sedangkan nama env polos vs ${NAME} beda antar versi) ---
jq -n \
  --arg url "$ROUTER_URL/v1" \
  --arg models "$ROUTER_MODELS" '
  {
    providers: {
      "9router": {
        baseUrl: $url,
        api: "openai-completions",
        apiKey: "!printenv NINEROUTER_API_KEY",
        models: ($models | split(" ") | map(select(length > 0)) | map({id: .}))
      }
    }
  }' > "$HOME/.pi/agent/models.json"
chmod 600 "$HOME/.pi/agent/models.json"

# pi tanpa --model memilih provider sendiri (openai) -> kunci default ke 9router; settings lain dipertahankan
PI_SETTINGS="$HOME/.pi/agent/settings.json"
{ [ -s "$PI_SETTINGS" ] || echo '{}' > "$PI_SETTINGS"; } \
  && jq --arg m "$DEFAULT_MODEL" '. + {defaultProvider: "9router", defaultModel: $m}' "$PI_SETTINGS" > "$PI_SETTINGS.tmp" \
  && mv "$PI_SETTINGS.tmp" "$PI_SETTINGS" \
  && echo "[agent-runtime] pi default model: ok" \
  || echo "[agent-runtime] pi default model: GAGAL (diabaikan)"

# --- Hermes: config.yaml sumber kebenaran endpoint; key dirujuk lewat nama env (model.key_env), bukan ditulis ke disk ---
# urutan wajib provider -> base_url -> default: mengganti provider menghapus base_url lama
# key_env wajib: gateway Hermes (di-spawn otomatis oleh `hermes chat`, dipakai bersama) mewarisi env proses yang
# pertama memulainya. Shell `kubectl exec` hanya punya NINEROUTER_API_KEY (OPENAI_API_KEY di-export entrypoint ini),
# jadi tanpa key_env gateway tanpa key -> semua chat berikutnya 401 sampai gateway idle-exit (600s).
optional "hermes provider" hermes config set model.provider custom
optional "hermes base_url" hermes config set model.base_url "$ROUTER_URL/v1"
optional "hermes model" hermes config set model.default "$DEFAULT_MODEL"
optional "hermes key_env" hermes config set model.key_env NINEROUTER_API_KEY

# --- OpenClaw: provider custom "9router"; key dirujuk lewat ${NINEROUTER_API_KEY} ---
OPENCLAW_PROVIDER="$(jq -nc \
  --arg url "$ROUTER_URL/v1" \
  --arg models "$ROUTER_MODELS" '
  {
    baseUrl: $url,
    api: "openai-completions",
    apiKey: "${NINEROUTER_API_KEY}",
    models: ($models | split(" ") | map(select(length > 0)) | map({id: ., name: .}))
  }')"
optional "openclaw provider" openclaw config set models.providers.9router "$OPENCLAW_PROVIDER" --strict-json
optional "openclaw model" openclaw config set agents.defaults.model.primary "9router/$DEFAULT_MODEL"
# embedding memory search default ke api.openai.com (membawa OPENAI_API_KEY = key 9router) -> hanya keyword
optional "openclaw memory search" openclaw config set memory.search.provider none

# ===================== Kualitas output agent =====================

# --- Identitas git untuk commit dari agent ---
git config --global user.name  "${GIT_USER_NAME:-Agent ($RUNTIME_ID)}"
git config --global user.email "${GIT_USER_EMAIL:-agent+$RUNTIME_ID@users.noreply.github.com}"

# --- Pedoman Karpathy sebagai instruksi global ---
for f in "$HOME/.claude/CLAUDE.md" \
         "$HOME/.codex/AGENTS.md" \
         "$HOME/.config/opencode/AGENTS.md" \
         "$HOME/.pi/agent/AGENTS.md"; do
  cp "$ASSETS/AGENTS.md" "$f"
  # node bisa mati kapan saja (ADR 0001 homelab-infra): kerja yang belum di-push dianggap hilang
  cat >> "$f" <<'MD'

## Push your work

This machine can lose power or be paused at any time, and its disk is treated as a cache.
After each meaningful step, commit and push to a WIP branch (for example `wip/<task>`).
Never leave work only on the local disk.
MD
done

# --- Skill Matt Pocock (hanya skill miliknya yang ditimpa) ---
sync_skills() {
  local dest="$1"
  mkdir -p "$dest"
  find "$ASSETS/mattpocock-skills" -name SKILL.md -not -path '*/deprecated/*' | while read -r s; do
    d="$(dirname "$s")"; n="$(basename "$d")"
    rm -rf "${dest:?}/$n" && cp -r "$d" "$dest/$n"
  done
}
sync_skills "$HOME/.claude/skills"
sync_skills "$HOME/.config/opencode/skills"
sync_skills "$HOME/.agents/skills"
sync_skills "$HOME/.codex/skills"
sync_skills "$HOME/.pi/agent/skills"

# --- RTK: tiap boot, setelah AGENTS.md/CLAUDE.md disalin ulang (init idempoten; edit RTK di file itu ikut tertimpa) ---
# ulimit -c 0: kalau rtk mati (SIGILL di CPU lama), jangan menumpuk core dump di $HOME
for args in "-g --auto-patch" "-g --opencode" "-g --codex" "--agent hermes" "-g --agent pi"; do
  (ulimit -c 0; timeout 60 rtk init $args </dev/null >/dev/null 2>&1) \
    && echo "[agent-runtime] rtk init $args: ok" \
    || echo "[agent-runtime] rtk init $args: GAGAL (diabaikan)"
done

# --- antislop: tanpa settings.json skill bertanya "When do you want to use antislop?" dan run headless menggantung; mode "during" = aturan langsung dipakai ---
ANTISLOP_SETTINGS="$HOME/.config/antislop/settings.json"
{ mkdir -p "$(dirname "$ANTISLOP_SETTINGS")" \
  && printf '{"mode":"during"}\n' > "$ANTISLOP_SETTINGS.tmp" \
  && { cmp -s "$ANTISLOP_SETTINGS.tmp" "$ANTISLOP_SETTINGS" && rm -f "$ANTISLOP_SETTINGS.tmp" \
       || { chmod 644 "$ANTISLOP_SETTINGS.tmp" && mv "$ANTISLOP_SETTINGS.tmp" "$ANTISLOP_SETTINGS"; }; } \
  && echo "[agent-runtime] antislop mode: ok"; } \
  || echo "[agent-runtime] antislop mode: GAGAL (diabaikan)"

# ===================== DeepSeek Harness: bridge Multica =====================

DSH_MARK="$HOME/.agent-runtime/dsh-bridge-$(cat "$DSH_BRIDGE/COMMIT")"
if [ ! -f "$DSH_MARK" ]; then
  if timeout 180 dsh plugin --profile multica add "$DSH_BRIDGE" </dev/null; then
    touch "$DSH_MARK"
    echo "[agent-runtime] dsh bridge terpasang"
  else
    echo "[agent-runtime] dsh plugin add GAGAL (diabaikan)"
  fi
fi
# Katalog model + model default dsh -> alias 9router (lapisan user: cordis.patch.yml; JSON = YAML valid)
# Juga matikan: session-log-deepseek + plugin-package-inventory-deepseek (menambah field body
# dsh_session_log/dsh_plugin_packages; Anthropic menolak "Extra inputs are not permitted") dan
# web_search (tool-web search:false; provider-nya memanggil api.deepseek.com langsung dengan key router).
# web_fetch tetap jalan (provider http, tidak ke DeepSeek).
DSH_PATCH="$HOME/.dsh/profiles/multica/cordis.patch.yml"
{ echo "# dikelola entrypoint.sh, ditimpa tiap boot; patch sendiri lewat --patch"
  jq -n \
  --arg models "$ROUTER_MODELS" \
  --arg vision "$VISION_MODELS" \
  --arg defmodel "$DEFAULT_MODEL" '
  ($vision | split(" ") | map(select(length > 0))) as $v
  | [
    { id: "llm-deepseek",
      config: { models: ($models | split(" ") | map(select(length > 0))
        | map({id: ., name: .}
              | if (.id | IN($v[])) then . + {inputModalities: ["text", "image"], imageMaxBytes: 4194304} else . end)) } },
    { id: "agent-default-model",
      config: { provider: "deepseek-official", model: $defmodel } },
    { id: "session-log-deepseek", disabled: true },
    { id: "plugin-package-inventory-deepseek", disabled: true },
    { id: "tool-web", config: { search: false } }
  ]'; } > "$DSH_PATCH.tmp" \
  && mv "$DSH_PATCH.tmp" "$DSH_PATCH" \
  && echo "[agent-runtime] dsh model patch: ok" \
  || echo "[agent-runtime] dsh model patch: GAGAL (diabaikan)"
timeout 60 dsh --profile multica --probe </dev/null >/dev/null 2>&1 \
  && echo "[agent-runtime] dsh probe: ok" \
  || echo "[agent-runtime] dsh probe: GAGAL"

# ===================== Daemon Multica =====================

echo "[agent-runtime] runtime=$RUNTIME_ID router=$ROUTER_URL default_model=$DEFAULT_MODEL"

multica login --token "$MULTICA_TOKEN" >/dev/null
unset MULTICA_TOKEN # daemon memakai token tersimpan; jangan diwariskan ke proses agent

exec multica daemon start --foreground \
  --no-auto-update --no-auto-reload \
  --daemon-id "$RUNTIME_ID" \
  --device-name "$RUNTIME_ID"
