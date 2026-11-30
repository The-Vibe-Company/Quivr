#!/usr/bin/env bash
# Zero-Python Armada >= 14.x Modal helper for Captain.
# Absorbs real Modal CLI traps:
#   1. `snapshot new --wait` can return while state=running (phase=secret_scan).
#   2. `snapshot show --build <jobId>` rejects `--org` (invalid_config).
#   3. `armada new --provider modal` fails with 409 if defaultForLaunch MCPs are needs_reconnect.
#   4. `armada exec` returns not_found while a fresh sandbox is still `starting`.
#   5. Modal secrets/variables require Vault + Launch Templates (`armada template launch`).
#   6. `templates/launch` can return pre-admission `state: "failed"` or empty sandbox ID.
#   7. Transient `unavailable` / `did not answer in time` / `invalid success receipt` / 502-504 errors.
#
# Usage:
#   armada-modal.sh preflight-mcp --org <ORG>
#   armada-modal.sh wait-build <JOB_ID> [--timeout 600] [--interval 5]
#   armada-modal.sh wait-ready <SANDBOX_ID> --org <ORG> [--timeout 180] [--allow-stopped]
#   armada-modal.sh launch-template <TEMPLATE_ID_OR_NAME> --org <ORG> --request-key <KEY> \
#     [--prompt <TEXT> | --prompt-file <PATH>] [--ttl 4h] [--revision N] [--repo <REPO>] \
#     [--size <SIZE>] [--model-account <UUID> --model-account-version <N>] \
#     [--keep-after-merge] [--external-ref <REF>] [--wait-ready] [--allow-stopped] [--timeout 180]
#   armada-modal.sh launch-raw [<SNAPSHOT>] --org <ORG> --agent <AGENT> [--model <MODEL>] \
#     [--reasoning-effort <LEVEL>] [--credential-id <UUID>] [--repo <REPO>] [--skill <SKILL>]... \
#     [--idempotency-key <KEY>] [--ttl 4h] [--connections <ID,...>] \
#     [--prompt <TEXT> | --prompt-file <PATH>] [--wait-ready] [--allow-stopped] [--timeout 180]
#   armada-modal.sh ls-active --org <ORG> [--ref <REF>] [--limit 200]
#   armada-modal.sh inspect <SANDBOX_ID> --org <ORG>
#   armada-modal.sh extend <SANDBOX_ID> --org <ORG> [--ttl-seconds 3600]
#   armada-modal.sh stop <SANDBOX_ID> --org <ORG>

set -euo pipefail

export PATH="$PATH:$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin"

die() {
  echo "error: $*" >&2
  exit 2
}

require_jq() {
  command -v jq >/dev/null 2>&1 || die "jq is required (install via brew install jq / apt-get install jq)"
}

require_arg() {
  if [ "$#" -lt 2 ]; then
    die "missing value for option $1"
  fi
}

is_uuid() {
  [[ "$1" =~ ^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$ ]]
}

parse_ttl_seconds() {
  local val="$1"
  if [[ "$val" =~ ^[1-9][0-9]*$ ]]; then
    printf '%s\n' "$((10#$val))"
    return 0
  fi
  local rem="$val" total=0 num unit
  while [ -n "$rem" ]; do
    if [[ "$rem" =~ ^([0-9]+)([dhms])(.*)$ ]]; then
      num=$((10#${BASH_REMATCH[1]}))
      unit="${BASH_REMATCH[2]}"
      rem="${BASH_REMATCH[3]}"
      case "$unit" in
        d) total=$((total + num * 86400)) ;;
        h) total=$((total + num * 3600)) ;;
        m) total=$((total + num * 60)) ;;
        s) total=$((total + num)) ;;
      esac
    else
      die "invalid --ttl value '$val' (expected e.g. 4h, 30m, 90s, or integer seconds)"
    fi
  done
  [ "$total" -gt 0 ] || die "invalid --ttl value '$val' (must be > 0)"
  printf '%s\n' "$total"
}

# Resolve Armada >= 14.x CLI into ARMADA_CMD array.
resolve_armada_cli() {
  if [ -n "${ARMADA_CLI:-}" ]; then
    # shellcheck disable=SC2206
    ARMADA_CMD=( $ARMADA_CLI )
  elif command -v armada >/dev/null 2>&1; then
    local ver major
    ver="$(armada --version 2>/dev/null | head -n 1 | tr -d '[:space:]' || true)"
    major="${ver%%.*}"
    if [[ "$major" =~ ^[0-9]+$ ]] && [ "$major" -ge 14 ]; then
      ARMADA_CMD=( armada )
    else
      ARMADA_CMD=( npx -y @the-vibe-company/armada@latest )
    fi
  else
    ARMADA_CMD=( npx -y @the-vibe-company/armada@latest )
  fi
}

run_armada() {
  "${ARMADA_CMD[@]}" "$@"
}

is_transient_error() {
  local text="$1"
  printf '%s' "$text" | grep -qiE 'unavailable|did not answer in time|invalid success receipt|bad gateway|service unavailable|gateway timeout|(^|[^0-9])50[234]([^0-9]|$)'
}

# Retry up to 3 attempts with short backoff (2s, 4s) on transient Armada errors.
# Never use for non-idempotent launches lacking --request-key / --idempotency-key.
retry_armada() {
  local max_attempts=3
  local attempt=1
  local rc=0
  local out_f err_f combined delay

  while [ "$attempt" -le "$max_attempts" ]; do
    out_f="$(mktemp)"
    err_f="$(mktemp)"
    set +e
    run_armada "$@" >"$out_f" 2>"$err_f"
    rc=$?
    set -e

    if [ "$rc" -eq 0 ]; then
      cat "$out_f"
      cat "$err_f" >&2
      rm -f "$out_f" "$err_f"
      return 0
    fi

    combined="$(cat "$out_f" "$err_f")"
    if [ "$attempt" -lt "$max_attempts" ] && is_transient_error "$combined"; then
      if [ "$attempt" -eq 1 ]; then
        delay="${ARMADA_RETRY_DELAY_1:-2}"
      else
        delay="${ARMADA_RETRY_DELAY_2:-4}"
      fi
      echo "warning: transient Armada error (attempt $attempt/$max_attempts); retrying in ${delay}s..." >&2
      rm -f "$out_f" "$err_f"
      sleep "$delay"
      attempt=$((attempt + 1))
      continue
    fi

    cat "$out_f"
    cat "$err_f" >&2
    rm -f "$out_f" "$err_f"
    return "$rc"
  done
}

retry_armada_stdin() {
  local payload="$1"
  shift
  local max_attempts=3
  local attempt=1
  local rc=0
  local out_f err_f combined delay

  while [ "$attempt" -le "$max_attempts" ]; do
    out_f="$(mktemp)"
    err_f="$(mktemp)"
    set +e
    printf '%s' "$payload" | run_armada "$@" >"$out_f" 2>"$err_f"
    rc=$?
    set -e

    if [ "$rc" -eq 0 ]; then
      cat "$out_f"
      cat "$err_f" >&2
      rm -f "$out_f" "$err_f"
      return 0
    fi

    combined="$(cat "$out_f" "$err_f")"
    if [ "$attempt" -lt "$max_attempts" ] && is_transient_error "$combined"; then
      if [ "$attempt" -eq 1 ]; then
        delay="${ARMADA_RETRY_DELAY_1:-2}"
      else
        delay="${ARMADA_RETRY_DELAY_2:-4}"
      fi
      echo "warning: transient Armada error (attempt $attempt/$max_attempts); retrying in ${delay}s..." >&2
      rm -f "$out_f" "$err_f"
      sleep "$delay"
      attempt=$((attempt + 1))
      continue
    fi

    cat "$out_f"
    cat "$err_f" >&2
    rm -f "$out_f" "$err_f"
    return "$rc"
  done
}

cmd_preflight_mcp() {
  require_jq
  local org=""
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --org) require_arg "$@"; org="$2"; shift 2 ;;
      *) die "unknown option for preflight-mcp: $1" ;;
    esac
  done
  [ -n "$org" ] || die "preflight-mcp requires --org <ORG>"

  local body raw
  body="$(jq -cn --arg org "$org" '{org: $org}')"
  raw="$(retry_armada api mcp/list "$body")"

  printf "%s\n" "$raw" | jq '{
    total: ((.connections // .items // .) | length),
    default_blocking: [
      (.connections // .items // .)[]
      | select((.defaultForLaunch // false) == true and (.status // "") != "connected")
      | {id, name, status}
    ],
    connected_ids: [
      (.connections // .items // .)[]
      | select((.status // "") == "connected")
      | .id
    ],
    recommended_launch_flag: "--no-connections"
  }'

  local blocking_count
  blocking_count="$(printf "%s\n" "$raw" | jq '[(.connections // .items // .)[] | select((.defaultForLaunch // false) == true and (.status // "") != "connected")] | length')"
  if [ "$blocking_count" -gt 0 ]; then
    echo "warning: $blocking_count defaultForLaunch MCP connection(s) are not connected (would 409 on bare 'armada new'); use Launch Templates with connections:[] or pass --no-connections." >&2
  fi
}

cmd_wait_build() {
  require_jq
  local job_id="" timeout="600" interval="5"
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --timeout) require_arg "$@"; timeout="$2"; shift 2 ;;
      --interval) require_arg "$@"; interval="$2"; shift 2 ;;
      -*) die "unknown option for wait-build: $1" ;;
      *)
        if [ -z "$job_id" ]; then
          job_id="$1"; shift
        else
          die "unexpected argument for wait-build: $1"
        fi
        ;;
    esac
  done
  [ -n "$job_id" ] || die "wait-build requires <JOB_ID>"
  [[ "$timeout" =~ ^[1-9][0-9]*$ ]] || die "--timeout must be a positive integer"
  [[ "$interval" =~ ^[1-9][0-9]*$ ]] || die "--interval must be a positive integer"

  local start_ts now elapsed raw state phase
  start_ts="$(date +%s)"
  while true; do
    # IMPORTANT: `armada snapshot show --build <jobId>` MUST NOT receive `--org` (refused as invalid_config).
    raw="$(retry_armada snapshot show --build "$job_id" --json)"
    state="$(printf "%s\n" "$raw" | jq -r '.state // ""')"
    phase="$(printf "%s\n" "$raw" | jq -r '.phase // ""')"

    case "$state" in
      succeeded)
        printf "%s\n" "$raw"
        return 0
        ;;
      failed|recovery_required)
        printf "%s\n" "$raw" >&2
        return 1
        ;;
      queued|running)
        now="$(date +%s)"
        elapsed=$((now - start_ts))
        if [ "$elapsed" -ge "$timeout" ]; then
          echo "error: build $job_id still $state (phase=$phase) after ${timeout}s; inspect later with 'armada snapshot show --build $job_id --json' (do NOT resubmit)" >&2
          printf "%s\n" "$raw"
          return 124
        fi
        echo "build $job_id: state=$state phase=$phase (${elapsed}s/${timeout}s)" >&2
        sleep "$interval"
        ;;
      *)
        echo "error: unexpected build state '$state' for $job_id" >&2
        printf "%s\n" "$raw" >&2
        return 1
        ;;
    esac
  done
}

cmd_wait_ready() {
  require_jq
  local sandbox_id="" org="" timeout="180" allow_stopped="0"
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --org) require_arg "$@"; org="$2"; shift 2 ;;
      --timeout) require_arg "$@"; timeout="$2"; shift 2 ;;
      --allow-stopped) allow_stopped="1"; shift ;;
      -*) die "unknown option for wait-ready: $1" ;;
      *)
        if [ -z "$sandbox_id" ]; then
          sandbox_id="$1"; shift
        else
          die "unexpected argument for wait-ready: $1"
        fi
        ;;
    esac
  done
  [ -n "$sandbox_id" ] || die "wait-ready requires <SANDBOX_ID>"
  [ -n "$org" ] || die "wait-ready requires --org <ORG>"
  [[ "$timeout" =~ ^[1-9][0-9]*$ ]] || die "--timeout must be a positive integer"

  local start_ts now elapsed remaining chunk raw status settled launch_ready
  start_ts="$(date +%s)"
  while true; do
    now="$(date +%s)"
    elapsed=$((now - start_ts))
    remaining=$((timeout - elapsed))
    if [ "$remaining" -le 0 ]; then
      echo "error: sandbox $sandbox_id still starting after ${timeout}s" >&2
      return 124
    fi
    chunk="$remaining"
    [ "$chunk" -gt 60 ] && chunk=60

    raw="$(retry_armada info "$sandbox_id" --wait --timeout "$chunk" --org "$org" --json)"
    status="$(printf "%s\n" "$raw" | jq -r '.status // .sandbox.status // ""')"
    settled="$(printf "%s\n" "$raw" | jq -r 'if has("settled") then (.settled | tostring) elif (.sandbox | type == "object" and has("settled")) then (.sandbox.settled | tostring) else "" end')"
    launch_ready="$(printf "%s\n" "$raw" | jq -r 'if (.launch | type == "object" and has("ready")) then (.launch.ready | tostring) elif (.sandbox.launch | type == "object" and has("ready")) then (.sandbox.launch.ready | tostring) else "" end')"

    case "$status" in
      starting|queued|creating|provisioning)
        echo "sandbox $sandbox_id: status=$status (${elapsed}s/${timeout}s)" >&2
        sleep 2
        ;;
      stopped)
        if [ "$allow_stopped" -eq 1 ]; then
          if [ "$settled" = "true" ]; then
            printf "%s\n" "$raw"
            return 0
          fi
          echo "sandbox $sandbox_id: status=stopped settled=${settled:-unknown} (${elapsed}s/${timeout}s)" >&2
          sleep 2
          continue
        fi
        printf "%s\n" "$raw" >&2
        return 1
        ;;
      failed|deleted|expired)
        printf "%s\n" "$raw" >&2
        return 1
        ;;
      "")
        echo "error: could not parse sandbox status for $sandbox_id" >&2
        printf "%s\n" "$raw" >&2
        return 1
        ;;
      *)
        if [ "$launch_ready" = "false" ]; then
          echo "sandbox $sandbox_id: status=$status launch.ready=false (${elapsed}s/${timeout}s)" >&2
          sleep 2
          continue
        fi
        printf "%s\n" "$raw"
        return 0
        ;;
    esac
  done
}

cmd_launch_template() {
  require_jq
  local template="" org="" request_key="" prompt="" prompt_file="" ttl="4h" revision=""
  local repo="" size="" model_account="" model_account_version="" keep_after_merge="false"
  local external_ref="" wait_ready="0" allow_stopped="0" timeout="180"

  while [ "$#" -gt 0 ]; do
    case "$1" in
      --org) require_arg "$@"; org="$2"; shift 2 ;;
      --request-key) require_arg "$@"; request_key="$2"; shift 2 ;;
      --prompt) require_arg "$@"; prompt="$2"; shift 2 ;;
      --prompt-file) require_arg "$@"; prompt_file="$2"; shift 2 ;;
      --ttl) require_arg "$@"; ttl="$2"; shift 2 ;;
      --revision) require_arg "$@"; revision="$2"; shift 2 ;;
      --repo) require_arg "$@"; repo="$2"; shift 2 ;;
      --size) require_arg "$@"; size="$2"; shift 2 ;;
      --model-account) require_arg "$@"; model_account="$2"; shift 2 ;;
      --model-account-version) require_arg "$@"; model_account_version="$2"; shift 2 ;;
      --keep-after-merge) keep_after_merge="true"; shift ;;
      --external-ref) require_arg "$@"; external_ref="$2"; shift 2 ;;
      --wait-ready) wait_ready="1"; shift ;;
      --allow-stopped) allow_stopped="1"; shift ;;
      --timeout) require_arg "$@"; timeout="$2"; shift 2 ;;
      -*) die "unknown option for launch-template: $1" ;;
      *)
        if [ -z "$template" ]; then
          template="$1"; shift
        else
          die "unexpected argument for launch-template: $1"
        fi
        ;;
    esac
  done

  [ -n "$template" ] || die "launch-template requires <TEMPLATE_ID_OR_NAME>"
  [ -n "$org" ] || die "launch-template requires --org <ORG>"
  [ -n "$request_key" ] || die "launch-template requires --request-key <KEY>"
  if [ -n "$revision" ]; then
    [[ "$revision" =~ ^[1-9][0-9]*$ ]] || die "--revision must be a positive integer"
  fi
  if [ -n "$model_account" ] || [ -n "$model_account_version" ]; then
    [ -n "$model_account" ] && [ -n "$model_account_version" ] || die "--model-account and --model-account-version must be provided together"
    [[ "$model_account_version" =~ ^[1-9][0-9]*$ ]] || die "--model-account-version must be a positive integer"
  fi
  if [ -n "$prompt_file" ]; then
    [ -f "$prompt_file" ] || die "prompt file not found: $prompt_file"
    prompt="$(cat "$prompt_file")"
  fi

  local raw state sid
  if [ -n "$external_ref" ]; then
    local tpl_id="$template"
    if ! is_uuid "$tpl_id"; then
      local tpl_raw
      tpl_raw="$(retry_armada template get "$template" --org "$org" --json)"
      tpl_id="$(printf "%s\n" "$tpl_raw" | jq -r '.item.id // .id // ""')"
      [ -n "$tpl_id" ] || die "could not resolve template '$template' to UUID"
    fi
    local ttl_seconds body
    ttl_seconds="$(parse_ttl_seconds "$ttl")"
    body="$(jq -cn \
      --arg org "$org" \
      --arg id "$tpl_id" \
      --arg requestKey "$request_key" \
      --arg externalRef "$external_ref" \
      --argjson ttlSeconds "$ttl_seconds" \
      --arg revision "$revision" \
      --arg prompt "$prompt" \
      --arg repo "$repo" \
      --arg size "$size" \
      --arg modelAccount "$model_account" \
      --arg modelAccountVersion "$model_account_version" \
      --argjson keepAfterMerge "$keep_after_merge" \
      '
        {
          org: $org,
          id: $id,
          requestKey: $requestKey,
          externalRef: $externalRef,
          ttlSeconds: $ttlSeconds
        }
        + (if $revision != "" then {revision: ($revision | tonumber)} else {} end)
        + (if $prompt != "" then {prompt: $prompt} else {} end)
        + (if $repo != "" then {repo: $repo} else {} end)
        + (if $size != "" then {size: $size} else {} end)
        + (if $modelAccount != "" then {modelAccount: {id: $modelAccount, version: ($modelAccountVersion | tonumber)}} else {} end)
        + (if $keepAfterMerge then {stopWhenWorkMerged: false} else {} end)
      ')"
    raw="$(retry_armada_stdin "$body" api templates/launch -)"
  else
    local args=( template launch "$template" --request-key "$request_key" --org "$org" --ttl "$ttl" --json )
    [ -n "$revision" ] && args+=( --revision "$revision" )
    [ -n "$repo" ] && args+=( --repo "$repo" )
    [ -n "$size" ] && args+=( --size "$size" )
    if [ -n "$model_account" ]; then
      args+=( --model-account "$model_account" --model-account-version "$model_account_version" )
    fi
    [ "$keep_after_merge" = "true" ] && args+=( --keep-after-merge )
    [ -n "$prompt" ] && args+=( --prompt "$prompt" )
    raw="$(retry_armada "${args[@]}")"
  fi

  state="$(printf "%s\n" "$raw" | jq -r '.state // .sandbox.state // ""')"
  sid="$(printf "%s\n" "$raw" | jq -r '.id // .sandbox.id // ""')"
  if [ "$state" = "failed" ] || [ -z "$sid" ]; then
    printf "%s\n" "$raw" >&2
    return 1
  fi

  if [ "$wait_ready" -eq 1 ]; then
    local wait_args=( "$sid" --org "$org" --timeout "$timeout" )
    [ "$allow_stopped" -eq 1 ] && wait_args+=( --allow-stopped )
    cmd_wait_ready "${wait_args[@]}" >/dev/null
  fi
  printf "%s\n" "$raw"
}

cmd_launch_raw() {
  require_jq
  local snapshot="" org="" agent="" model="" effort="" cred_id="" ttl="4h" connections=""
  local repo="" idempotency_key="" prompt="" prompt_file="" wait_ready="0" allow_stopped="0" timeout="180"
  local skills=()

  while [ "$#" -gt 0 ]; do
    case "$1" in
      --org) require_arg "$@"; org="$2"; shift 2 ;;
      --agent) require_arg "$@"; agent="$2"; shift 2 ;;
      --model) require_arg "$@"; model="$2"; shift 2 ;;
      --reasoning-effort) require_arg "$@"; effort="$2"; shift 2 ;;
      --credential-id) require_arg "$@"; cred_id="$2"; shift 2 ;;
      --repo) require_arg "$@"; repo="$2"; shift 2 ;;
      --skill) require_arg "$@"; skills+=( "$2" ); shift 2 ;;
      --idempotency-key) require_arg "$@"; idempotency_key="$2"; shift 2 ;;
      --ttl) require_arg "$@"; ttl="$2"; shift 2 ;;
      --connections) require_arg "$@"; connections="$2"; shift 2 ;;
      --prompt) require_arg "$@"; prompt="$2"; shift 2 ;;
      --prompt-file) require_arg "$@"; prompt_file="$2"; shift 2 ;;
      --wait-ready) wait_ready="1"; shift ;;
      --allow-stopped) allow_stopped="1"; shift ;;
      --timeout) require_arg "$@"; timeout="$2"; shift 2 ;;
      -*) die "unknown option for launch-raw: $1" ;;
      *)
        if [ -z "$snapshot" ]; then
          snapshot="$1"; shift
        else
          die "unexpected argument for launch-raw: $1"
        fi
        ;;
    esac
  done

  [ -n "$snapshot" ] || die "launch-raw requires <SNAPSHOT>"
  [ -n "$org" ] || die "launch-raw requires --org <ORG>"
  [ -n "$agent" ] || die "launch-raw requires --agent <AGENT>"
  if [ -n "$idempotency_key" ]; then
    local key_len="${#idempotency_key}"
    if [ "$key_len" -lt 16 ] || [ "$key_len" -gt 128 ]; then
      die "--idempotency-key must be 16–128 characters (got $key_len)"
    fi
  fi
  if [ -n "$prompt_file" ]; then
    [ -f "$prompt_file" ] || die "prompt file not found: $prompt_file"
    prompt="$(cat "$prompt_file")"
  fi

  local args=( new "$snapshot" --provider modal --agent "$agent" --org "$org" --ttl "$ttl" --json )
  [ -n "$model" ] && args+=( --model "$model" )
  [ -n "$effort" ] && args+=( --reasoning-effort "$effort" )
  [ -n "$cred_id" ] && args+=( --credential-id "$cred_id" )
  [ -n "$repo" ] && args+=( --repo "$repo" )
  if [ "${#skills[@]}" -gt 0 ]; then
    local sk
    for sk in "${skills[@]}"; do
      args+=( --skill "$sk" )
    done
  fi
  [ -n "$idempotency_key" ] && args+=( --idempotency-key "$idempotency_key" )
  # Default to --no-connections so defaultForLaunch MCPs in needs_reconnect never cause 409 conflicts.
  if [ -n "$connections" ]; then
    args+=( --connections "$connections" )
  else
    args+=( --no-connections )
  fi
  [ -n "$prompt" ] && args+=( "$prompt" )

  local raw state sid
  # Never retry non-idempotent launches without --idempotency-key.
  if [ -n "$idempotency_key" ]; then
    raw="$(retry_armada "${args[@]}")"
  else
    raw="$(run_armada "${args[@]}")"
  fi

  state="$(printf "%s\n" "$raw" | jq -r '.state // .sandbox.state // ""')"
  sid="$(printf "%s\n" "$raw" | jq -r '.id // .sandbox.id // ""')"
  if [ "$state" = "failed" ] || [ -z "$sid" ]; then
    printf "%s\n" "$raw" >&2
    return 1
  fi

  if [ "$wait_ready" -eq 1 ]; then
    local wait_args=( "$sid" --org "$org" --timeout "$timeout" )
    [ "$allow_stopped" -eq 1 ] && wait_args+=( --allow-stopped )
    cmd_wait_ready "${wait_args[@]}" >/dev/null
  fi
  printf "%s\n" "$raw"
}

cmd_ls_active() {
  require_jq
  local org="" ref="" limit="200"
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --org) require_arg "$@"; org="$2"; shift 2 ;;
      --ref) require_arg "$@"; ref="$2"; shift 2 ;;
      --limit) require_arg "$@"; limit="$2"; shift 2 ;;
      *) die "unknown option for ls-active: $1" ;;
    esac
  done
  [ -n "$org" ] || die "ls-active requires --org <ORG>"
  [[ "$limit" =~ ^[1-9][0-9]*$ ]] || die "--limit must be a positive integer"

  local args=( ls --active --limit "$limit" --org "$org" --json )
  [ -n "$ref" ] && args+=( --ref "$ref" )

  local raw
  raw="$(retry_armada "${args[@]}")"
  printf "%s\n" "$raw" | jq -c '[(.sandboxes // [])[] | {
    id: (.id // null),
    externalRef: (.externalRef // null),
    displayLabel: (.displayLabel // null),
    status: (.status // null),
    provider: (.provider // null),
    harness: (.harness // null),
    model: (.model // null),
    timeLeftSeconds: (.timeLeftSeconds // null),
    pullRequests: (.pullRequests // []),
    preservationNote: (.preservationNote // null)
  }]'
}

cmd_inspect() {
  require_jq
  local sandbox_id="" org=""
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --org) require_arg "$@"; org="$2"; shift 2 ;;
      -*) die "unknown option for inspect: $1" ;;
      *)
        if [ -z "$sandbox_id" ]; then
          sandbox_id="$1"; shift
        else
          die "unexpected argument for inspect: $1"
        fi
        ;;
    esac
  done
  [ -n "$sandbox_id" ] || die "inspect requires <SANDBOX_ID>"
  [ -n "$org" ] || die "inspect requires --org <ORG>"

  local raw
  raw="$(retry_armada info "$sandbox_id" --org "$org" --json)"
  printf "%s\n" "$raw" | jq -c '(.sandbox // .) as $s | {
    id: ($s.id // .id // null),
    status: ($s.status // .status // null),
    settled: (if ($s | has("settled")) then $s.settled elif has("settled") then .settled else null end),
    harness: ($s.harness // .harness // null),
    model: ($s.model // .model // null),
    timeLeftSeconds: ($s.timeLeftSeconds // .timeLeftSeconds // null),
    promptState: ($s.prompt.state // .prompt.state // null),
    pullRequests: ($s.pullRequests // .pullRequests // []),
    launchReady: (if ($s.launch | type == "object" and has("ready")) then $s.launch.ready elif (.launch | type == "object" and has("ready")) then .launch.ready else null end),
    preservationNote: ($s.preservationNote // .preservationNote // null)
  }'
}

cmd_extend() {
  require_jq
  local sandbox_id="" org="" ttl_seconds="3600"
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --org) require_arg "$@"; org="$2"; shift 2 ;;
      --ttl-seconds) require_arg "$@"; ttl_seconds="$2"; shift 2 ;;
      -*) die "unknown option for extend: $1" ;;
      *)
        if [ -z "$sandbox_id" ]; then
          sandbox_id="$1"; shift
        else
          die "unexpected argument for extend: $1"
        fi
        ;;
    esac
  done
  [ -n "$sandbox_id" ] || die "extend requires <SANDBOX_ID>"
  [ -n "$org" ] || die "extend requires --org <ORG>"
  [[ "$ttl_seconds" =~ ^[1-9][0-9]*$ ]] || die "--ttl-seconds must be a positive integer"

  local body
  body="$(jq -cn --arg id "$sandbox_id" --arg org "$org" --argjson ttlSeconds "$ttl_seconds" '{id: $id, ttlSeconds: $ttlSeconds, org: $org}')"
  # IMPORTANT: pass org inside JSON stdin payload, never as a stray --org CLI flag on `armada api`.
  retry_armada_stdin "$body" api sandbox/extend -
}

cmd_stop() {
  require_jq
  local sandbox_id="" org=""
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --org) require_arg "$@"; org="$2"; shift 2 ;;
      -*) die "unknown option for stop: $1" ;;
      *)
        if [ -z "$sandbox_id" ]; then
          sandbox_id="$1"; shift
        else
          die "unexpected argument for stop: $1"
        fi
        ;;
    esac
  done
  [ -n "$sandbox_id" ] || die "stop requires <SANDBOX_ID>"
  [ -n "$org" ] || die "stop requires --org <ORG>"

  retry_armada stop "$sandbox_id" --org "$org" --json
}

ACTION="${1:-}"
shift || true
resolve_armada_cli

case "$ACTION" in
  preflight-mcp) cmd_preflight_mcp "$@" ;;
  wait-build) cmd_wait_build "$@" ;;
  wait-ready) cmd_wait_ready "$@" ;;
  launch-template) cmd_launch_template "$@" ;;
  launch-raw) cmd_launch_raw "$@" ;;
  ls-active) cmd_ls_active "$@" ;;
  inspect) cmd_inspect "$@" ;;
  extend) cmd_extend "$@" ;;
  stop) cmd_stop "$@" ;;
  *)
    echo "usage: armada-modal.sh <preflight-mcp|wait-build|wait-ready|launch-template|launch-raw|ls-active|inspect|extend|stop> [options]" >&2
    exit 2
    ;;
esac
