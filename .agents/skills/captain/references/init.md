# Mode: `init` — Preflight & Turnkey Onboarding (v3)

Use this guide to onboard **one repo** (`<repo>/.captain/config.json`), a **multi-project workspace** (`<workspace>/.captain/config.json`), **add a project** into an existing v3 config, or **upgrade a v2 config to v3** without losing settings (`repo`, `base_branch`, `branch_prefix`, `openboard`, `armada`, `delivery`, `cadence`, `circuit_breakers`).

Inspect everything yourself first, propose **one concrete plan**, confirm once, and apply.

---

## Step 1: Inspect live tools, models & repositories (in one pass)

1. **OpenBoard CLI & reachability:**
   - `ob --version && ob doctor && ob whoami && ob channels` (if missing: `curl -fsSL https://openboard.thevibecompany.co/install.sh | sh`, or `npx -y @the-vibe-company/openboard-cli` on Node >= 22.1).
   - Remote Modal sandboxes require an **HTTPS `BOARD_URL`** reachable from Modal — a local SQLite `ob serve` on `localhost` will fail inside Modal sandboxes.

2. **Armada `>= 14.x`, live model/Morph discovery & MCP preflight:**
   - `armada --version` — **must be `>= 14.x`** (older `3.x`/`10.x` lack `templates`, `--no-connections`, and current Modal receipts; if `< 14` or missing, set `defaults.armada.cli` to `npx -y @the-vibe-company/armada@latest`).
   - Query live org state, harnesses, models (including Morph custom models such as `morph-dsv41flash`, `morph-kimik31`), and per-model `modelLimits` / `maxAgents`:
     ```bash
     <armada-cli> org list
     <armada-cli> info --setup --org <org>
     <armada-cli> api launch/options '{"org":"<org>"}'
     <armada-cli> account ls --org <org> --json
     <armada-cli> snapshot ls --provider modal --org <org> --json
     <armada-cli> template list --org <org> --json
     <armada-cli> host ls --org <org>
     ```
   - **Exact live JSON shapes** (avoid jq parsing bugs):
     - `snapshot ls --json` → top-level **JSON array** (`[...]`)
     - `template list --json` → wraps **`.items[]`**
     - `account ls --json` → wraps **`.orgs[].credentials[]`**
   - **MCP connection preflight (prevents `409 conflict` on launch):**
     ```bash
     bash "$SKILL_DIR/scripts/armada-modal.sh" preflight-mcp --org <org>
     ```
     If any connection has `defaultForLaunch: true` and `status != "connected"` (e.g. `needs_reconnect`), flag it upfront: worker Launch Templates pin `"connections": []` by default, and any bare `armada new` must pass `--no-connections` (or explicit connected IDs only).

3. **Git, GitHub App & per-project repo inspection (for every repo in `projects`):**
   - `gh auth status`, `git remote get-url origin`, and `git symbolic-ref --short refs/remotes/origin/HEAD` (preserve dots in repo names like `next.js` and detect the real default branch instead of assuming `main`). Warn if a remote is GitLab/Bitbucket (automated PR supervision targets GitHub `gh`).
   - **GitHub App access:** verify the Armada GitHub App installation has access to **every** target repository (especially cross-org repos) before building snapshots.
   - **GPG signing warning:** check `git config --get commit.gpgsign`. If `true`, warn that interactive GPG prompts can stall local commits if a human/agent ever commits locally.
   - **Monorepo vs single-repo:** check `pnpm-workspace.yaml`, `turbo.json`, `nx.json`, `go.work`, `Cargo.toml` `[workspace]`, `pyproject.toml` `[tool.uv.workspace]`, `apps/`+`packages/`, `backend/`+`frontend/`. Propose scoped `area=` labels and shared append points.
   - **Solo vs team:** check `CODEOWNERS`, recent `git shortlog -sn --since="90 days ago"`, and `.github/workflows/`.
     - Solo **with CI** → recommend `auto-merge` (release PRs still always require explicit human approval).
     - Team (`CODEOWNERS` / multiple authors) or **zero CI** → recommend `review-gate` or `draft-only`.
   - **Harness readiness:** note local test/lint/typecheck commands, warn if `AGENTS.md` is missing or > 9 KB, and recommend GitHub Merge Queue for `>= 4` parallel sandboxes.

4. **Existing code-review, shipping & skill-shadowing check:**
   - Check `.agents/skills/`, `.claude/skills/`, `.codex/skills/`, `.github/workflows/`, and PR templates for `ship-pr-dev`, `review-code-dev`, `code-review`, Cubic, CodeRabbit, or Danger.
   - **Skill-shadowing & collision preflight:** flag any committed `.agents/skills/captain` older than `~/.agents/skills/captain` (which silently shadows newer global versions on `git pull`) and any legacy competing orchestrator skills (`armada-coordinator`, `armada-runtime-*`, `coordinate-fleet`, duplicate `research`/`grill*`/`handoff`) that steal triggers or overflow the harness skill budget.
   - **Adopt what already exists.** Only if **none exists**, check `skillpack doctor` and inspect `.agents/skills/` for manual symlink collisions before offering `skillpack install ship-pr-dev --scope project --project <repo-root>` (manual symlinks in `.agents/skills/` can collide with `skillpack install`). Otherwise fall back to `"builtin:isolated-review"`. Never modify `ship-pr-dev`.

---

## Step 2: Confirm once

Summarize your findings concisely and confirm:
- **Onboarding scope:** single-repo, multi-project workspace, adding a project to existing v3, or migrating v2 → v3 (preserving all existing settings).
- **Per-project settings:** `repo`, `local_path`, detected `base_branch`, `topology`, `is_monorepo`, OpenBoard `channel` (create if missing), `area_labels`, `review_tool`, and `merge_mode`.
- **OpenBoard worker auth:** `board_url`, scoped worker connection, `worker_profile_prefix` matching the connection's allowed profile glob (e.g. `worker*`, `codex*`, `claude*`), and `## OpenBoard` block for `AGENTS.md`/`CLAUDE.md` (standard vs compact).
- **Workers, semantic routing & automations:** discovered models/limits (e.g. `codex-backend`, `neon-fullstack`, `opus-design`, `morph-flash`), initial `routing` rules/weights, and default `automations` (`after_pr`, `periodic` Challenger).
- **Armada snapshots & Launch Templates:** CLI (`>= 14.x` or `npx`), org, provider, golden snapshot(s) with hardened `ob` install, Vault entries (`BOARD_URL`, `OPENBOARD_SECRET`), per-worker Launch Templates, and 1-turn harness smoke test.
- **`.captain/` gitignore choice:** **local** (add `.captain/` to `.git/info/exclude`) or **shared** (commit only `.captain/config.json` + `.captain/.gitignore`).

---

## Step 3: Apply after confirmation

### 1. OpenBoard setup & `AGENTS.md`
- Create missing channel(s) and verify/create a scoped worker connection. Keep connection secrets outside every repo (e.g. `~/.config/openboard/<conn>.secret`, mode `600`).
- **Profile glob check:** confirm `defaults.openboard.worker_profile_prefix` matches the connection's allowed profile glob (e.g. `worker*`, `codex*`, `claude*`). Repo-prefixed names like `captain-<repo>-t<id>` **fail** if the connection restricts profiles to `worker*`.
- Add `## OpenBoard` to each project's `AGENTS.md` / `CLAUDE.md`:

**Standard (~680 B):**
```markdown
## OpenBoard

- Board API: <BOARD_URL> · Default task channel: `<channel>`
- Verify your identity with `ob whoami`, claim your task with `ob tasks claim <id>`, and read the thread with `ob read <id>`.
- Renew before lease expiry with `ob tasks renew <id>`.
- Post progress and the PR URL with `ob reply <id> "<update>"`. Put `OpenBoard #<id>` in the PR body (never `Closes #<id>`).
- If blocked on a human decision, place the hold yourself with `ob tasks block <id> "<reason>" --kind awaiting_approval`.
- When all acceptance criteria are verified, run `ob tasks complete <id> "<result>"` under the same profile. Keep all credentials out of tracked files.
```

**Compact (~440 B, for byte-budgeted `AGENTS.md`):**
```markdown
## OpenBoard
Board: <BOARD_URL> · Tasks: `<channel>`
Run `ob whoami`, `ob tasks claim <id>`, `ob read <id>`. Renew with `ob tasks renew <id>`.
Post progress + PR URL with `ob reply <id> "<update>"`. Use `OpenBoard #<id>` in PR bodies (never `Closes #<id>`).
If blocked on a human, run `ob tasks block <id> "<reason>" --kind awaiting_approval`.
When verified, run `ob tasks complete <id> "<result>"` under the same profile. Zero secrets in tracked files.
```

### 2. Review workflow
- Install `ship-pr-dev` if accepted (only after verifying `skillpack doctor` / no `.agents/skills/` symlink collision); otherwise keep the adopted workflow.

### 3. Hardened golden snapshot & `secret_scan` handling (per project)
- **Upgrade-safe root + non-root `ob` install in `--init`:** Armada runs `--init` as `root` during snapshot build and may re-run it at sandbox boot as non-root `user`. Do **not** skip upgrades when an outdated `ob` is already present in the base image; install/upgrade with `chmod 0755` as root (attaching `OPENBOARD_INSTALL_DIR` to `sh`, NOT `curl`), and no-op cleanly when non-root finds `ob` on `PATH`:
  ```sh
  if [ "$(id -u)" -eq 0 ]; then
    curl -fsSL https://openboard.thevibecompany.co/install.sh | OPENBOARD_INSTALL_DIR=/usr/local/bin sh
    chmod 0755 /usr/local/bin/ob
    ob --version
  elif command -v ob >/dev/null 2>&1; then
    ob --version
  else
    curl -fsSL https://openboard.thevibecompany.co/install.sh | sh
    ob --version
  fi
  ```
- **Known `secret_scan` false-positive fixes:**
  1. **Postgres snakeoil key:** if Postgres (or `ssl-cert`) is installed during `--init`, delete `/etc/ssl/private/ssl-cert-snakeoil.key` (`rm -f /etc/ssl/private/ssl-cert-snakeoil.key`) before snapshot capture.
  2. **Legacy git history trip:** if an old git commit triggers `secret_scan`, configure the snapshot with `"history": "shallow"` (workers can run `git fetch --unshallow` later only if deep history is needed).
- **macOS asset transfers:** whenever tarring local macOS files/assets into a sandbox, prefix `COPYFILE_DISABLE=1 tar ...` so `._*` AppleDouble files never pollute workspaces.
- **Wait & pin `providerSnapshotId`:** `armada snapshot new ... --wait --json` can return while `state == "running"` (`phase: "secret_scan"`), and `armada snapshot show --build <jobId>` **rejects `--org`** (`invalid_config`). Always poll to terminal `succeeded`/`failed`, then verify the new `providerSnapshotId` (`expected_snapshot_id`) is active in `snapshot ls` before smoke-testing so rebuilds never race a stale golden:
  ```bash
  BUILD_OUT="$(bash "$SKILL_DIR/scripts/armada-modal.sh" wait-build <jobId> --timeout 600)"
  EXPECTED_SNAP_ID="$(printf '%s\n' "$BUILD_OUT" | jq -r '.providerSnapshotId // .snapshot.providerSnapshotId // empty')"
  <armada-cli> snapshot ls --provider modal --org <org> --json \
    | jq --arg id "$EXPECTED_SNAP_ID" '.[] | select(.providerSnapshotId == $id) | {id, name, providerSnapshotId}'
  ```
  Never resubmit a snapshot build while a job is still running.

### 4. Modal Vault + Semantic Worker Launch Templates (aligned with [config.md](config.md))
`--secret` and `--variable` on `armada new` are Docker-only (`invalid_config` on Modal). Use Armada Vault + Launch Templates:
1. **Inspect & reuse existing Vault items:** run `<armada-cli> api secrets/list '{"org":"<org>"}'` and `<armada-cli> api variables/list '{"org":"<org>"}'`. Reuse existing `OPENBOARD_SECRET` / `BOARD_URL` IDs & versions if already present and current.
2. **Store `OPENBOARD_SECRET` via stdin (`-`)** (never in argv, logs, or git):
   ```bash
   jq -n --arg org "<org-uuid>" --arg name "OPENBOARD_SECRET" --arg val "$(cat ~/.config/openboard/<conn>.secret)" \
     '{org:$org, scope:"personal", name:$name, value:$val}' \
     | <armada-cli> api secrets/set -
   ```
   *(Use `scope: "org"` only if you are an org admin sharing templates with teammates.)*
3. **Store `BOARD_URL`:**
   ```bash
   <armada-cli> api variables/set '{"org":"<org-uuid>","scope":"personal","name":"BOARD_URL","value":"https://<board-host>/api/<org>/<board>"}'
   ```
4. **Create one Launch Template per worker profile in `workers` for each project** (e.g. `codex-backend`, `neon-fullstack`, `opus-design`, `morph-flash`), binding `goldenId`, `variables`, `secrets`, and `"connections": []`:
   ```bash
   jq -n \
     --arg org "<org-uuid>" --arg name "<slug>-<worker-key>" \
     --arg goldenId "<snapshot-uuid>" --arg harness "<codex|claude|opencode|antigravity>" \
     --arg model "<model-id>" --arg effort "<medium|high|default>" \
     --arg varId "<board-url-var-uuid>" --argjson varVer 1 \
     --arg secId "<openboard-secret-uuid>" --argjson secVer 1 \
     '{
       org: $org, scope: "personal", name: $name,
       definition: {
         goldenId: $goldenId, provider: "modal", harness: $harness,
         model: $model, reasoningEffort: $effort,
         variables: [{key: "BOARD_URL", variableId: $varId, version: $varVer}],
         secrets: [{key: "OPENBOARD_SECRET", secretId: $secId, version: $secVer}],
         connections: [], skills: []
       }
     }' | <armada-cli> api templates/create -
   ```
   *(Include `modelAccount: {id, version}` when multiple accounts exist or when pinning a Morph account. On secret/variable rotation, publish a new template revision via `templates/publish`.)*
5. **Verify template alignment** (zero split-brain with `workers` in `config.json`):
   ```bash
   <armada-cli> template get "<template-id-or-name>" --org "<org-uuid>" --json \
     | jq '{name: .item.name, harness: .revision.definition.harness, model: .revision.definition.model, variables: .revision.definition.variables, secrets: .revision.definition.secrets, connections: .revision.definition.connections}'
   ```
6. **1-turn harness smoke test (NEVER `armada exec`):** Armada injects template secrets into the **agent harness process environment** (and auto-redacts them from logs), whereas `armada exec` runs in `execEnv` without harness secrets. Launch, inspect until `.settled == true`, verify `ob whoami && ob grants explain <channel>` in `events`, and stop immediately:
   ```bash
   LAUNCH_OUT="$(bash "$SKILL_DIR/scripts/armada-modal.sh" launch-template "<template-id-or-name>" \
     --org "<org-uuid>" --request-key "captain-smoke-$(date +%s)" --ttl 15m \
     --wait-ready --allow-stopped \
     --prompt 'Run `ob --version && ob connect "$BOARD_URL" --as worker-smoke && ob whoami && ob grants explain <channel>` (ob connect reads OPENBOARD_SECRET from env; never echo secrets). Report only the non-secret output.')"
   SID="$(printf '%s\n' "$LAUNCH_OUT" | jq -r '.sandbox.id // .id')"
   bash "$SKILL_DIR/scripts/armada-modal.sh" inspect "$SID" --org "<org-uuid>"
   <armada-cli> events "$SID" --tail 40 --org "<org-uuid>" --json
   # Confirm `.settled == true` in inspect and `ob whoami` + `ob grants explain` in events, then stop:
   bash "$SKILL_DIR/scripts/armada-modal.sh" stop "$SID" --org "<org-uuid>"
   ```
   *(Docker hosts can use the exact same Launch Template workflow, or direct `armada new --provider docker --variable BOARD_URL:<uuid>:<v> --secret OPENBOARD_SECRET:<uuid>:<v> --no-connections ...`.)*

### 5. Write v3 `.captain/config.json` & `.captain/.gitignore`
- Write `.captain/config.json` following the full `schema_version: 3` contract in [config.md](config.md) (zero secrets):
  - `defaults`: `base_branch`, `branch_prefix`, `openboard` (`board_url`, `worker_profile_prefix`), `armada` (`cli`, `org`, `provider`, `connections: []`, `max_inflight`, `default_ttl`), `delivery`, `cadence`, `circuit_breakers`.
  - `projects.<slug>`: one entry per repo (`repo`, `local_path`, `base_branch`, `topology`, `is_monorepo`, `openboard.channel`, `openboard.area_labels`, `armada.snapshot`, `armada.templates` keyed identically to `workers`, and optional `delivery` overrides).
  - `workers`: semantic worker profiles (`harness`, `model`, `reasoning_effort`, `account_kind`, `cost_tier`, `max_inflight`, `when`, `fallback`).
  - `routing`: weighted `default`, ordered semantic `rules[]`, and `escalate_on_failure_to`.
  - `automations`: `after_pr[]`, `periodic[]`, `post_merge[]`.
  - `autoresearch` *(optional)*: defaults (`default_exploration`, `default_deliverable`, `max_waves`, `plateau_waves`, `require_held_out`).
- Configure git ignores so runtime files never dirty commits:
  - **Local mode:** add `.captain/` to `.git/info/exclude`.
  - **Shared mode:** commit `.captain/config.json` and `.captain/.gitignore` containing:
    ```gitignore
    orch.log
    orch.log.*
    watchdog.pid
    watchdog.lock/
    state.json
    rules.md
    HANDOFF.md
    plans/
    challenges/
    experiments/
    rescues/
    ```
