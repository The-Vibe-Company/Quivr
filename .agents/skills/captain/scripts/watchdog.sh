#!/usr/bin/env bash
# Lightweight, zero-Python, PID+cmdline-guarded wakeup watchdog for Captain.
# Emits a compact live heartbeat (OpenBoard counts + GitHub open PRs + base CI)
# to <state-dir>/orch.log so Monitor-capable hosts wake every 2m/5m cleanly.
# Supports both v3 multi-project and legacy v2 single-repo .captain/config.json.
#
# Usage:
#   watchdog.sh start  --config .captain/config.json --state-dir .captain \
#     [--interval 120] [--max-idle-ticks 0] [--repo <owner/repo>] \
#     [--channel <ch>] [--base-branch <branch>] [--branch-prefix <prefix>]
#   watchdog.sh status --state-dir .captain
#   watchdog.sh stop   --state-dir .captain

set -euo pipefail

export PATH="$PATH:$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin"

ACTION="${1:-}"
shift || true

CONFIG=""
STATE_DIR=""
INTERVAL="120"
MAX_IDLE_TICKS="0"
REPO=""
CHANNEL=""
BASE_BRANCH="main"
BASE_BRANCH_SET="0"
BRANCH_PREFIX=""
BRANCH_PREFIX_SET="0"

require_arg() {
  if [ "$#" -lt 2 ]; then
    echo "error: missing value for option $1" >&2
    exit 2
  fi
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --config) require_arg "$@"; CONFIG="$2"; shift 2 ;;
    --state-dir) require_arg "$@"; STATE_DIR="$2"; shift 2 ;;
    --interval) require_arg "$@"; INTERVAL="$2"; shift 2 ;;
    --max-idle-ticks) require_arg "$@"; MAX_IDLE_TICKS="$2"; shift 2 ;;
    --repo) require_arg "$@"; REPO="$2"; shift 2 ;;
    --channel) require_arg "$@"; CHANNEL="$2"; shift 2 ;;
    --base-branch) require_arg "$@"; BASE_BRANCH="$2"; BASE_BRANCH_SET="1"; shift 2 ;;
    --branch-prefix) require_arg "$@"; BRANCH_PREFIX="$2"; BRANCH_PREFIX_SET="1"; shift 2 ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
done

if [ -z "$STATE_DIR" ]; then
  echo "error: --state-dir is required" >&2
  exit 2
fi

if ! [[ "$INTERVAL" =~ ^[1-9][0-9]*$ ]]; then
  echo "error: --interval must be a positive integer in seconds (got '$INTERVAL'; use 120 instead of 2m)" >&2
  exit 2
fi

if ! [[ "$MAX_IDLE_TICKS" =~ ^[0-9]+$ ]]; then
  echo "error: --max-idle-ticks must be a non-negative integer (got '$MAX_IDLE_TICKS')" >&2
  exit 2
fi

mkdir -p "$STATE_DIR"
STATE_DIR="$(cd "$STATE_DIR" && pwd)"

PID_FILE="$STATE_DIR/watchdog.pid"
LOG_FILE="$STATE_DIR/orch.log"
LOCK_DIR="$STATE_DIR/watchdog.lock"
TAG="captain-watchdog:$STATE_DIR"

is_running() {
  if [ -f "$PID_FILE" ]; then
    local pid cmdline
    pid="$(cat "$PID_FILE" 2>/dev/null || true)"
    if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
      cmdline="$(ps -p "$pid" -o args= 2>/dev/null || true)"
      if echo "$cmdline" | grep -Fq "$TAG"; then
        return 0
      fi
    fi
  fi
  return 1
}

acquire_lock() {
  if mkdir "$LOCK_DIR" 2>/dev/null; then
    echo "$$" > "$LOCK_DIR/pid"
    return 0
  fi

  local stale="0"
  local lock_pid="" dir_mtime="0" now_ts="0" lock_age="0"
  if [ -f "$LOCK_DIR/pid" ]; then
    lock_pid="$(cat "$LOCK_DIR/pid" 2>/dev/null || true)"
    if [ -z "$lock_pid" ] || ! kill -0 "$lock_pid" 2>/dev/null; then
      stale="1"
    fi
  fi

  dir_mtime="$(stat -f %m "$LOCK_DIR" 2>/dev/null || stat -c %Y "$LOCK_DIR" 2>/dev/null || echo 0)"
  now_ts="$(date +%s)"
  if [[ "$dir_mtime" =~ ^[1-9][0-9]*$ ]]; then
    lock_age=$((now_ts - dir_mtime))
    if [ "$lock_age" -gt 60 ]; then
      stale="1"
    fi
  fi

  if [ "$stale" -eq 1 ]; then
    echo "warning: removing stale watchdog lock ($LOCK_DIR)" >&2
    rm -rf "$LOCK_DIR"
    if mkdir "$LOCK_DIR" 2>/dev/null; then
      echo "$$" > "$LOCK_DIR/pid"
      return 0
    fi
  fi

  echo "error: another watchdog start is in progress ($LOCK_DIR)" >&2
  return 1
}

build_projects_json() {
  command -v jq >/dev/null 2>&1 || {
    echo "error: jq is required (install via brew install jq / apt-get install jq)" >&2
    exit 2
  }

  if [ -n "$CONFIG" ] && [ -f "$CONFIG" ]; then
    CONFIG="$(cd "$(dirname "$CONFIG")" && pwd)/$(basename "$CONFIG")"
    jq -c \
      --arg ov_repo "$REPO" \
      --arg ov_channel "$CHANNEL" \
      --arg ov_base "$BASE_BRANCH" \
      --arg ov_base_set "$BASE_BRANCH_SET" \
      --arg ov_prefix "$BRANCH_PREFIX" \
      --arg ov_prefix_set "$BRANCH_PREFIX_SET" \
      '
        if (.schema_version == 3) and ((.projects | type) == "object") and ((.projects | length) > 0) then
          (.defaults // {}) as $d |
          [
            (.projects | to_entries | sort_by(.key)[]) |
            {
              name: .key,
              repo: (if (.value.repo | type) == "string" then .value.repo else (.value.repo.slug // "") end),
              channel: (.value.openboard.channel // $d.openboard.channel // ""),
              base_branch: (.value.base_branch // (if (.value.repo | type) == "object" then .value.repo.base_branch else null end) // $d.base_branch // "main"),
              branch_prefix: (
                if (.value | has("branch_prefix")) then (.value.branch_prefix // "")
                elif ($d | has("branch_prefix")) then ($d.branch_prefix // "")
                else ""
                end
              )
            }
            | (if $ov_repo != "" then .repo = $ov_repo else . end)
            | (if $ov_channel != "" then .channel = $ov_channel else . end)
            | (if $ov_base_set == "1" then .base_branch = $ov_base else . end)
            | (if $ov_prefix_set == "1" then .branch_prefix = $ov_prefix else . end)
          ]
        else
          (.defaults // {}) as $d |
          [
            {
              name: "",
              repo: (
                if $ov_repo != "" then $ov_repo
                elif (.repo | type) == "string" then .repo
                else (.repo.slug // "")
                end
              ),
              channel: (
                if $ov_channel != "" then $ov_channel
                else (.openboard.channel // $d.openboard.channel // "")
                end
              ),
              base_branch: (
                if $ov_base_set == "1" then $ov_base
                else (.base_branch // (if (.repo | type) == "object" then .repo.base_branch else null end) // $d.base_branch // "main")
                end
              ),
              branch_prefix: (
                if $ov_prefix_set == "1" then $ov_prefix
                elif has("branch_prefix") then (.branch_prefix // "")
                elif ($d | has("branch_prefix")) then ($d.branch_prefix // "")
                else ""
                end
              )
            }
          ]
        end
      ' "$CONFIG"
  else
    jq -cn \
      --arg repo "$REPO" \
      --arg channel "$CHANNEL" \
      --arg base "$BASE_BRANCH" \
      --arg prefix "$BRANCH_PREFIX" \
      '[{name: "", repo: $repo, channel: $channel, base_branch: $base, branch_prefix: $prefix}]'
  fi
}

case "$ACTION" in
  status)
    if is_running; then
      echo "running pid=$(cat "$PID_FILE") log=$LOG_FILE"
      exit 0
    else
      echo "stopped"
      exit 1
    fi
    ;;

  stop)
    if is_running; then
      pid="$(cat "$PID_FILE")"
      kill -TERM "$pid" 2>/dev/null || true
      pkill -TERM -P "$pid" 2>/dev/null || true
      rm -f "$PID_FILE"
      echo "stopped pid=$pid"
    else
      rm -f "$PID_FILE"
      echo "already stopped"
    fi
    ;;

  start)
    acquire_lock || exit 1
    trap 'rm -rf "$LOCK_DIR" 2>/dev/null || true' EXIT

    if is_running; then
      echo "already running pid=$(cat "$PID_FILE") (refusing duplicate loop)"
      exit 0
    fi

    PROJECTS_JSON="$(build_projects_json)"

    nohup bash -c '
      set -u
      PID_FILE="$1"
      LOG_FILE="$2"
      INTERVAL="$3"
      STATE_DIR="$4"
      PROJECTS_JSON="$5"
      MAX_IDLE_TICKS="$6"
      MAX_LOG_BYTES=5242880
      idle_ticks=0

      echo "$$" > "$PID_FILE"
      trap "pkill -TERM -P \$\$ 2>/dev/null || true; rm -f \"$PID_FILE\"; exit 0" INT TERM

      proj_count="$(printf "%s" "$PROJECTS_JSON" | jq "length" 2>/dev/null || echo 0)"

      while true; do
        if [ -f "$LOG_FILE" ]; then
          sz="$(wc -c < "$LOG_FILE" 2>/dev/null | tr -d " " || echo 0)"
          if [ "${sz:-0}" -ge "$MAX_LOG_BYTES" ]; then
            mv -f "$LOG_FILE" "${LOG_FILE}.1" 2>/dev/null || true
          fi
        fi

        ts="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
        line_body=""
        all_idle=1
        if [ "$proj_count" -eq 0 ]; then
          all_idle=0
        fi

        i=0
        while [ "$i" -lt "$proj_count" ]; do
          p_name="$(printf "%s" "$PROJECTS_JSON" | jq -r ".[$i].name // \"\"")"
          p_repo="$(printf "%s" "$PROJECTS_JSON" | jq -r ".[$i].repo // \"\"")"
          p_channel="$(printf "%s" "$PROJECTS_JSON" | jq -r ".[$i].channel // \"\"")"
          p_base="$(printf "%s" "$PROJECTS_JSON" | jq -r ".[$i].base_branch // \"main\"")"
          p_prefix="$(printf "%s" "$PROJECTS_JSON" | jq -r ".[$i].branch_prefix // \"\"")"

          ob_summary="ob=n/a"
          if [ -n "$p_channel" ] && command -v ob >/dev/null 2>&1; then
            if raw_ob="$(ob tasks counts "$p_channel" --json 2>/dev/null)" && [ -n "$raw_ob" ]; then
              if ob_parsed="$(printf "%s" "$raw_ob" | jq -r "[(.counts.ready//0), (.counts.waiting//0), (.counts.claimed//0), (.counts.blocked//0), (.counts.completed//0), (.counts.failed//0), (.counts.canceled // .counts.cancelled // 0)] | map(tostring) | join(\" \")" 2>/dev/null)" && [ -n "$ob_parsed" ]; then
                read -r ob_r ob_w ob_c ob_b ob_d ob_f ob_x <<< "$ob_parsed"
                ob_summary="ob[r=${ob_r} w=${ob_w} c=${ob_c} b=${ob_b} d=${ob_d} f=${ob_f} x=${ob_x}]"
                if [ "${ob_r:-0}" -ne 0 ] || [ "${ob_c:-0}" -ne 0 ]; then
                  all_idle=0
                fi
              else
                ob_summary="ob=err"
                all_idle=0
              fi
            else
              ob_summary="ob=err"
              all_idle=0
            fi
          fi

          pr_summary="prs=n/a"
          base_summary="base=n/a"
          if [ -n "$p_repo" ] && command -v gh >/dev/null 2>&1; then
            if raw_prs="$(gh pr list --repo "$p_repo" --state open --limit 50 --json number,headRefName 2>/dev/null)"; then
              pr_nums="$(printf "%s" "$raw_prs" | jq -r --arg prefix "$p_prefix" "[.[] | select(\$prefix == \"\" or ((.headRefName // \"\") | startswith(\$prefix))) | .number] | join(\",\")" 2>/dev/null || echo "err")"
            else
              pr_nums="err"
            fi
            pr_summary="open_prs=[${pr_nums}]"
            if [ -n "$pr_nums" ]; then
              all_idle=0
            fi

            if raw_runs="$(gh run list --repo "$p_repo" --branch "$p_base" --limit 1 --json status,conclusion 2>/dev/null)"; then
              base_concl="$(printf "%s" "$raw_runs" | jq -r ".[0] | ((if .conclusion == \"\" then null else .conclusion end) // .status // \"none\")" 2>/dev/null || echo "err")"
            else
              base_concl="err"
            fi
            base_summary="base(${p_base})=${base_concl}"
          fi

          if [ -n "$p_name" ]; then
            seg="[${p_name}] ${ob_summary} ${pr_summary} ${base_summary}"
          else
            seg="${ob_summary} | ${pr_summary} | ${base_summary}"
          fi

          if [ -n "$line_body" ]; then
            line_body="${line_body} | ${seg}"
          else
            line_body="${seg}"
          fi

          i=$((i + 1))
        done

        paused_flag=""
        if [ -f "$STATE_DIR/rules.md" ] && grep -qE "^PAUSED:" "$STATE_DIR/rules.md" 2>/dev/null; then
          paused_flag=" | PAUSED"
        fi

        printf "%s Heartbeat: %s%s\n" "$ts" "$line_body" "$paused_flag" >> "$LOG_FILE"

        if [ "$MAX_IDLE_TICKS" -gt 0 ]; then
          if [ "$all_idle" -eq 1 ]; then
            idle_ticks=$((idle_ticks + 1))
            if [ "$idle_ticks" -ge "$MAX_IDLE_TICKS" ]; then
              printf "%s Idle limit reached; stopping watchdog (ticks=%s)\n" "$ts" "$idle_ticks" >> "$LOG_FILE"
              rm -f "$PID_FILE"
              exit 0
            fi
          else
            idle_ticks=0
          fi
        fi

        sleep "$INTERVAL" &
        wait $! || true
      done
    ' "$TAG" "$PID_FILE" "$LOG_FILE" "$INTERVAL" "$STATE_DIR" "$PROJECTS_JSON" "$MAX_IDLE_TICKS" >/dev/null 2>&1 &

    sleep 1
    if is_running; then
      echo "started pid=$(cat "$PID_FILE") interval=${INTERVAL}s log=$LOG_FILE"
    elif [ -f "$LOG_FILE" ] && grep -q "Idle limit reached; stopping watchdog" "$LOG_FILE" 2>/dev/null; then
      echo "started and stopped cleanly (idle limit reached) log=$LOG_FILE"
    else
      echo "error: watchdog failed to stay alive; inspect $LOG_FILE" >&2
      exit 1
    fi
    ;;

  *)
    echo "usage: watchdog.sh <start|status|stop> --state-dir <dir> [--config <file>] [--interval 120] [--max-idle-ticks 0]" >&2
    exit 2
    ;;
esac
