# Mode: `run` — Run Contract, Launch & Autonomous Supervision

Use this guide when OpenBoard has ready tasks and the user wants Captain to launch and supervise the Armada fleet across **one or multiple projects**. Rely directly on live OpenBoard (`ob`), Armada (`>= 14.x`), and GitHub (`gh`), plus lightweight `.captain/state.json` watermarks — zero shadow databases, zero Python.

---

## Step 1: Inspect live capabilities & queue (1 or N projects)

1. **Armada live capacity, templates & active fleet:**
   - `<armada-cli> api launch/options '{"org":"<org>"}'` and `<armada-cli> account ls --org <org> --json` — inspect live `modelLimits` and `maxAgents` per account/model before sizing concurrency.
   - `<armada-cli> template list --org <org> --json` — verify Launch Templates exist.
   - `bash "$SKILL_DIR/scripts/armada-modal.sh" preflight-mcp --org <org>` — ensure disconnected `defaultForLaunch` MCPs never block launches (Launch Templates pin `connections: []`).
   - `bash "$SKILL_DIR/scripts/armada-modal.sh" ls-active --org <org>` — inspect running sandboxes (always use `ls-active` / `ls`, never a `list` subcommand).
2. **Verify template alignment (zero split-brain):**
   - For every enabled worker key in `workers` referenced by an active project in `projects.<slug>.armada.templates`, check `<armada-cli> template get <tpl> --org <org> --json` to confirm pinned `harness`, `model`, `variables` (`BOARD_URL`), `secrets` (`OPENBOARD_SECRET`), and `connections` match `workers.<key>`.
3. **Per-project live queue & GitHub state** (repeat for each `projects.<slug>` in `.captain/config.json`):
   - `ob tasks counts <channel> --json` and `ob tasks <channel> --state ready --json`
   - `gh pr list --repo <repo> --state open --limit 50`
   - `gh run list --repo <repo> --branch <base> --limit 3`
4. **Initialize `.captain/state.json` (gitignored) per project if missing:**
   Record each project's current `<base>` HEAD SHA as `last_challenger_sha` with `merged_since_challenger: 0` so historical PRs never false-trigger on tick #1 while newly merged PRs **are** counted accurately:
   ```bash
   mkdir -p .captain
   [ -f .captain/state.json ] || printf '{"projects":{}}\n' > .captain/state.json
   BASE_SHA="$(gh api "repos/<repo>/commits/<base>" --jq .sha)"
   tmp="$(mktemp .captain/state.XXXXXX)"
   jq --arg p "<slug>" --arg sha "$BASE_SHA" '
     .projects[$p] //= {
       last_challenger_sha: $sha,
       merged_since_challenger: 0,
       consecutive_drifting: 0,
       total_merged_session: 0,
       audited_pr_heads: {}
     }
   ' .captain/state.json > "$tmp" && mv "$tmp" .captain/state.json
   ```

---

## Step 2: Negotiate the Run Contract (one confirmation before autonomy)

Propose smart defaults from `.captain/config.json` (schema v3, [references/config.md](config.md)) and confirm **once**:

1. **Workers, cost tiers & live quotas (`workers`):**
   - Show each worker's `harness`, `model`, `cost_tier` (`free` / `standard` / `premium`), `max_inflight` (bounded by live `account ls` `modelLimits` / `maxAgents`), and `fallback[]`.
   - Changing or disabling (`"enabled": false`) **one worker** in `workers` updates **every project** in the session instantly.
2. **Semantic `routing.rules` & weighted `routing.default` pools:**
   - Confirm top-to-bottom semantic rules + weighted pools (e.g., free `morph-flash` for post-PR security audits/docs, `codex-backend` for simple leaf backend tasks, `neon-fullstack` for complex full-stack work, `opus-design` for UI/design/high-stakes work and `escalate_on_failure_to`).
   - **Sensitive-path auto-escalation:** if a lower-tier worker stalls, fails once, or touches sensitive paths (`auth`, `migrations`, `postgres`/`database`, `tenant`, `security`, `secret`, `billing`, `.github/workflows`), stop it and relaunch via `escalate_on_failure_to` (or `fallback[]`).
3. **Automations (`automations`):**
   - **`after_pr[]`** (e.g., `morph-flash` security audit, `blocking: false|true`): runs automatically once per PR head SHA.
   - **`periodic[]`** (e.g., Challenger every `10` or `20` newly merged PRs via `opus-design`, or disabled): progressive `ON_TRACK` / `DRIFTING` / `OFF_THE_RAILS`.
   - **`post_merge[]`**: off (`[]`) by default; when enabled, always delegated to a worker/subagent.
4. **Per-project `merge_mode`, ceilings & concurrency:**
   - Per-project `merge_mode`: `auto-merge` *(requires CI; release PRs NEVER auto-merge; `tier=core` requires `ship-pr-dev`, a CI review bot, or an isolated read-only reviewer sandbox — never author self-review alone)*, `review-gate`, or `draft-only`.
   - Global `defaults.armada.max_inflight`, per-project `max_open_prs`, and `default_ttl` (`4h`).
5. **Wakeup cadence & hard circuit breakers:**
   - Wakeup cadence: `2m` (`120s`) active sprints or `5m` (`300s`) calmer runs.
   - Hard caps: `max_ttl_extensions` (`3`), `max_ci_fail_rounds` (`3`), `max_rebase_rounds` (`3`), `max_nudges` (`2`).

Save confirmed updates to `.captain/config.json` and write an initial `.captain/HANDOFF.md` checkpoint (see [references/resume.md](resume.md)). After this single confirmation, operate autonomously and notify the user only on meaningful state transitions, milestones, or genuine blockers.

---

## Step 3: Launch workers cleanly (1 sandbox = 1 ticket = 1 PR)

Before launching a ready OpenBoard task on project `<slug>`:
- Check `.captain/rules.md` for active Challenger `STOP` rules or `PAUSED:` state.
- Check live `gh run list --repo <repo> --branch <base> --limit 3` — if base CI is RED, freeze launches, rebases, and merges on that project until fixed.
- Check open Captain PR count (`< max_open_prs`), global active sandboxes (`< defaults.armada.max_inflight`), per-worker `max_inflight`, and live `modelLimits`.
- Verify no active sandbox touches overlapping non-shareable globs — and **never launch two concurrent tasks touching DB migrations (`migrations/**`, `prisma/migrations/**`, `drizzle/**`, `alembic/**`)**.
- Route the task via `routing.rules` (semantic `when` + structured filters) or weighted `routing.default` pool to pick `<worker-key>`, then resolve `<template>` from `projects.<slug>.armada.templates.<worker-key>`.

### Launch commands (Armada `>= 14.x` + Modal Launch Templates)

- **Modal with OpenBoard auth (required default — enforces `--ttl 4h`, Vault `BOARD_URL` + `OPENBOARD_SECRET`, pinned `connections: []`, and `externalRef` tagging):**
  ```bash
  bash "$SKILL_DIR/scripts/armada-modal.sh" launch-template "<template-id-or-name>" \
    --org "<org>" \
    --request-key "captain-<project>-t<id>-a<attempt>-$(date +%s)" \
    --external-ref "captain:<project>:t<id>" \
    --ttl 4h \
    --prompt-file "<prompt-file>"
  ```
  - Always default to `--ttl 4h` (never short `45m` TTLs that force emergency extensions).
  - Keep the same `--request-key` if retrying an uncertain/timed-out launch request.
  - **Strict fallback chain (zero secret leaks):** if a template or model fails/refuses (quota, `invalid_request`, provider outage), **NEVER** fall back to bare `armada new` + passing `OPENBOARD_SECRET` via `armada exec` argv. Instead, walk `workers.<key>.fallback[]` to the next configured Launch Template in `projects.<slug>.armada.templates`. Fail closed and alert the user if no fallback template succeeds.
- **Modal bare snapshot (ONLY for read-only/secret-free sandboxes that never touch OpenBoard):**
  ```bash
  bash "$SKILL_DIR/scripts/armada-modal.sh" launch-raw "<snapshot>" \
    --org "<org>" --agent "<agent>" --model "<model>" --ttl 4h --prompt-file "<prompt-file>"
  ```
- **Docker hosts:** use `launch-template` or `armada new --provider docker ... --variable BOARD_URL:<uuid>:<v> --secret OPENBOARD_SECRET:<uuid>:<v> --no-connections --ttl 4h`.
- **Wait before `armada exec`:** a freshly launched Modal sandbox starts in `status: "starting"`, during which `armada exec` returns `not_found`. Always wait via `bash "$SKILL_DIR/scripts/armada-modal.sh" wait-ready <sid> --org <org>` before any `armada exec`.

### Canonical Worker Brief (field-hardened)

Include in every worker prompt:
- **OpenBoard auth & lifecycle:** connect with the allowed profile prefix if not yet authenticated (`ob whoami >/dev/null 2>&1 || ob connect "$BOARD_URL" --as "<worker_profile_prefix>-<id>"` — `ob connect` natively reads `OPENBOARD_SECRET` from harness env; never echo or print secrets), then `ob tasks claim <id>`, `ob read <id>`, `ob tasks renew <id>`, `ob reply <id> "<update + PR URL>"`, and `ob tasks complete <id> "<result>"` only after verification passes.
- **Headless synchronous-turn rule (CRITICAL for Antigravity ACP / headless harnesses):** run **ALL** tests, builds, linters, and `<review_tool>` **synchronously in the foreground**. **NEVER** end a turn while waiting on a background command or subagent — headless sandboxes do not auto-resume on background callbacks.
- **Early draft push (Modal secret durability):** Modal sandboxes with application secrets **cannot resume after stop** (`application-secret exposure forbids archives and disk reuse`). Pull freshly from `<base>`, branch `<branch_prefix><id>-<slug>`, push commits to your branch early and often, and put `OpenBoard #<id>` in the PR body (never `Closes #<id>`).
- **Verify by using it, visual parity & hard refusals:** write tests at public seams (never mock the module under test), run the real artifact/CLI/server/browser against every acceptance criterion (including empty/error states), and include `## Verification` + `## Seams Tested` in the PR body. For `verify=ui`, verify **every section against any reference mockup + attach final-SHA screenshots** (green CI/Lighthouse alone is insufficient). Never add `.skip`/`.only`/`@ts-ignore`/`eslint-disable`/`# type: ignore`, loosen lint/CI rules, use `--no-verify`, or fake auth/permissions/billing/PII.
- **Explicit holds & dynamic splits:** if blocked on a human decision, oversized, or missing a prerequisite, run `ob tasks block <id> "<reason>" --kind awaiting_approval` **before stopping**, then end with `BLOCKED: <reason>` (or `BLOCKED: SPLIT_PROPOSED ...` / `BLOCKED: MISSING_PREREQ ...`).
- **Active rules:** paste any active `STOP` rules from `.captain/rules.md`.
- **Sentinel:** end with `READY TO MERGE: branch <branch> head <full SHA>` or `BLOCKED: <reason>`.

---

## Step 4: Arm the wakeup loop (silent-tick discipline)

- **Host with native scheduler (`schedule` / `CronCreate`):** do **not** also run `watchdog.sh`. Schedule a recurring `2m`/`5m` timer whose prompt explicitly instructs you to:
  1. Check every active project in `.captain/config.json` (`armada-modal.sh ls-active --org <org>`, per-project `ob tasks counts`, open Captain PRs, base-branch CI).
  2. Trigger enabled `automations.after_pr[]` on newly opened or head-updated PRs (once per PR head SHA, tracked in `.captain/state.json`).
  3. Check `.captain/state.json` per project for `merged_since_challenger >= every_n_merged_prs` and trigger [references/challenger.md](challenger.md) when due.
  4. **Stay silent on no-op ticks:** only notify the user on real state transitions, PR opens/merges, blockers/questions, or automation/Challenger outputs — never spam repeated no-op `Tick #N` status messages.
- **Fallback `watchdog.sh` (hosts without native scheduler, e.g. Claude Code + `Monitor`):** reads v3 multi-project (and v2 single-repo) `.captain/config.json` directly. Check `watchdog.sh status --state-dir .captain` first, and pass `--max-idle-ticks 15` so it stops cleanly instead of spinning indefinitely at `c=0,r=0`:
  ```bash
  bash "$SKILL_DIR/scripts/watchdog.sh" start \
    --config .captain/config.json --state-dir .captain --interval 120 --max-idle-ticks 15
  ```
  Attach `Monitor` to `.captain/orch.log` (all timestamps UTC).

---

## Step 5: Act on every wakeup

On each tick, reconcile live state across all active projects and act cleanly:

### 1. Base-branch CI health (per project)
- **Base branch RED (`gh run list --repo <repo> --branch <base>` failed):** freeze all new launches, rebases, and merges on that project immediately. Launch one P0 Builder task (`fix: restore red <base>` or revert the offending PR).

### 2. Active sandboxes (`ls-active` + `inspect`)
Inspect active sandboxes using `bash "$SKILL_DIR/scripts/armada-modal.sh" ls-active --org <org>` (always `ls-active` / `ls`, never a `list` subcommand) and `bash "$SKILL_DIR/scripts/armada-modal.sh" inspect <sid> --org <org>`:
- **TTL `< 15m`** (PR not merged, `< max_ttl_extensions`): extend cleanly via:
  ```bash
  bash "$SKILL_DIR/scripts/armada-modal.sh" extend <sid> --org <org> --ttl-seconds 3600
  ```
- **Expired git credentials (`401` / `Bad credentials`) on a running sandbox:** rescue commits **before** stopping (`armada exec` returns a JSON envelope `{exitCode, stdout, stderr}`, so unwrap `.stdout` and verify `.exitCode == 0`):
  ```bash
  mkdir -p .captain/rescues
  RESCUE_JSON="$(<armada-cli> exec <sid> --org <org> --json -- "git format-patch origin/<base>..HEAD --stdout")"
  printf '%s\n' "$RESCUE_JSON" | jq -e '.exitCode == 0' >/dev/null
  printf '%s\n' "$RESCUE_JSON" | jq -r '.stdout // ""' > .captain/rescues/task-<id>.patch
  ```
- **Modal secret non-resumability:** if a secret-bearing Modal sandbox is already `stopped`, **do NOT attempt to resume its disk** (`application-secret exposure forbids archives and disk reuse`). Launch a fresh sandbox on its already-pushed remote branch (or from scratch if nothing was pushed).
- **Auto-nudge headless premature stops:** if `inspect` shows `settled == true && promptState == "finished"` and `pullRequests == []` (and the OpenBoard task is neither `blocked` nor `completed`), check `externalRef`:
  - For normal delivery sandboxes (`captain:<project>:t<id>`), nudge up to `max_nudges`:
    ```bash
    <armada-cli> prompt --org <org> --json <sid> -- "Your turn ended before opening a PR. Run all checks and review synchronously in the foreground (never wait on background tasks), commit, push your branch, open the PR referencing OpenBoard #<id>, and reply on OpenBoard."
    ```
  - For PR-less `autoresearch` arms (`captain:<project>:exp-*`), do **not** ask for a PR — check whether the experiment branch was pushed and the structured result footer was posted on OpenBoard, and only nudge if the arm stopped mid-benchmark before reporting results.
- **Implicit `awaiting_approval` stall detection:** if a sandbox is `ready`/`idle` with no PR and its latest OpenBoard reply or sandbox events ask a human/scope question without calling `ob tasks block`, surface the question to the user immediately (or answer it via `prompt` if already settled in the plan) instead of letting it sit silently.
- **Lease expired while worker still running:** if the OpenBoard task fell back to `ready` while its sandbox is actively working, prompt the existing sandbox to run `ob tasks claim <id>` / `ob tasks renew <id>` — do **not** spawn a duplicate sandbox.
- **Escalation on stall/failure:** once `max_nudges` or a fatal failure is reached, stop the sandbox (`armada-modal.sh stop <sid> --org <org>`), release/reopen the task if needed, and relaunch via `workers.<key>.fallback[]` or `routing.escalate_on_failure_to`.
- **Orphan & local-takeover cleanup:** stop any active `captain:*` sandbox whose PR already merged. **If you ever take over a ticket locally, immediately call `armada-modal.sh stop <sid> --org <org>` on the superseded sandbox.**

### 3. Open PRs (per project, filtered by `branch_prefix`)
Query `gh pr list --repo <repo> --state open --limit 100 --json number,title,headRefName,headRefOid,mergeable,mergeStateStatus,reviewDecision,isDraft,body,labels,statusCheckRollup`:
- **Release PRs** (`chore(release)`, `release-please`, `Version Packages`, `release` label): **ALWAYS HOLD** for explicit human approval. Ignore `release-please` cancelled first-runs.
- **Non-Captain PRs** (teammates / Dependabot): ignore completely.
- **Trigger `automations.after_pr[]`** (e.g., `morph-flash` security audit): run **once per PR head SHA and automation** for matching enabled automations. Check `.captain/state.json` `projects.<slug>.audited_pr_heads["<pr>:<automation_name>"] == "<headRefOid>"` before launching, and record the SHA immediately upon launch so it never re-fires on subsequent ticks for the same commit (and re-runs automatically if a new commit is pushed). If `blocking: true`, wait for a clean pass before merging; if `blocking: false`, surface any findings to the user / PR thread on wakeup.
- **Conflicting PR** (base green, `< max_rebase_rounds`): prompt the PR's existing sandbox to rebase onto `origin/<base>`, re-verify, and push. If its sandbox is already `stopped`/terminal, launch a fresh worker on that branch.
- **CI failures & flakes (`< max_ci_fail_rounds`):** for flaky CI runs, **wait until sibling jobs finish** before running `gh run rerun <id> --failed` (rerunning mid-flight fails or cancels healthy siblings); ignore `release-please` cancelled first-runs. For real test/build failures, relay the exact failing lines back to the PR's existing sandbox.
- **External review bots (Cubic / CodeRabbit / etc.):** verify **0 unresolved review threads** via GitHub PR review threads before merging; relay unresolved comments back to the worker sandbox to address and resolve.
- **Behind base (`mergeStateStatus == BEHIND`):** run `gh pr update-branch` (or let Merge Queue handle it) and wait for green checks on the new head.
- **Green & clean** (`mergeStateStatus == CLEAN`, latest deduplicated checks all `SUCCESS`, 0 unresolved review threads, `OpenBoard #<id>` present and no `Closes #<id>`, any blocking `after_pr` automation clean, no `.captain/rules.md` violation):
  - Under `auto-merge`: confirm `tier=core` PRs passed `ship-pr-dev`, a review bot, or an isolated read-only reviewer sandbox; squash-merge or enqueue in GitHub Merge Queue (one direct merge at a time).

### 4. Post-merge hygiene & periodic Challenger
Immediately after every confirmed merge on project `<slug>`:
1. Call `unwatch_pull_request` (if watching the PR via host PR tools).
2. Stop the worker sandbox immediately: `bash "$SKILL_DIR/scripts/armada-modal.sh" stop <sid> --org <org>`.
3. Confirm the OpenBoard task is `completed` (never leave merged tasks open in OpenBoard).
4. Increment `.captain/state.json` (`projects.<slug>.merged_since_challenger += 1`, `total_merged_session += 1`):
   ```bash
   tmp="$(mktemp .captain/state.XXXXXX)"
   jq --arg p "<slug>" '
     .projects[$p].merged_since_challenger = ((.projects[$p].merged_since_challenger // 0) + 1) |
     .projects[$p].total_merged_session = ((.projects[$p].total_merged_session // 0) + 1)
   ' .captain/state.json > "$tmp" && mv "$tmp" .captain/state.json
   ```
5. Run any enabled `automations.post_merge[]` (always delegated to a worker/subagent).
6. Refresh `.captain/HANDOFF.md` at wave boundaries (and recommend rotating to a fresh thread once total session merges exceed ~25 PRs or ~40 runs; see [references/resume.md](resume.md)).
7. Check whether `merged_since_challenger >= every_n_merged_prs` for an enabled `periodic` Challenger automation — if so, run [references/challenger.md](challenger.md) before launching the next batch.
8. Launch newly unblocked OpenBoard tasks to keep the fleet saturated (`4–5` active sandboxes up to `max_inflight` whenever ready disjoint tasks exist).

### 5. Post-deploy live check & wave complete
- **Post-deploy live verification (whenever a release or deploy is triggered):** wait for CI/GHCR `publish` to complete before redeploying; verify the live deployment with **cold** real requests / E2E Tester Army and confirm newly shipped flags/profiles are active end-to-end (never declare victory on warm cache, mocks, or qualitative-only tables when metrics were requested).
- **Wave complete:** confirm **0 merged OpenBoard tasks remain open**, prune any temporary local test Docker images (`docker rmi`), cancel the native scheduler / stop `watchdog.sh`, confirm zero stray Captain sandboxes via `armada-modal.sh ls-active --org <org>`, refresh `.captain/HANDOFF.md`, fold repeated `STOP` rules into repo lints/`AGENTS.md`, and send a concise summary with clickable PR links and measured before/after numbers where applicable.
