#!/usr/bin/env bash
# Bangun katalog model Codex ($2) dari daftar id 9router ($1, dipisah spasi).
# Codex 0.172 membaca `model_catalog_json` di config.toml saat start: array ModelInfo.
# Field minimal dari fixture upstream; sisanya serde default.
set -euo pipefail

models="${1:-}"
out="${2:-}"
[ -n "$models" ] || { echo "usage: $0 '<model ids>' <out.json>" >&2; exit 1; }
[ -n "$out" ] || { echo "usage: $0 '<model ids>' <out.json>" >&2; exit 1; }

# Codex mem-parse file ini sebagai objek { "models": [...] }, bukan array telanjang.
jq -n --arg models "$models" '
  ($models | split(" ") | map(select(length > 0))) as $ids
  | { models: [ $ids | to_entries[] | .value as $id | .key as $i
      | {
          slug: $id,
          display_name: $id,
          description: null,
          supported_reasoning_levels: [],
          shell_type: "shell_command",
          visibility: "list",
          supported_in_api: true,
          priority: ($i + 1),
          availability_nux: null,
          upgrade: null,
          # Codex menolak model tanpa instruksi: minimal instructions_template non-kosong.
          model_messages: { instructions_template: "You are a coding agent running in the Codex CLI." },
          default_reasoning_summary: "auto",
          support_verbosity: false,
          default_verbosity: null,
          apply_patch_tool_type: null,
          truncation_policy: { mode: "bytes", limit: 10000 },
          supports_image_detail_original: true,
          context_window: null,
          auto_compact_token_limit: null,
          effective_context_window_percent: 95,
          experimental_supported_tools: [],
          input_modalities: ["text"],
          supports_search_tool: false
        } ] }' > "$out"

# harus ada minimal satu model, kalau tidak Codex menolak katalognya
jq -e '.models | length > 0' "$out" >/dev/null
