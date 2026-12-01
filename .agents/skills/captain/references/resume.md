# Mode: `resume` — Multi-Project Reconciliation & Portable Handoff

Captain never relies on chat history: live OpenBoard, live Armada, live GitHub, and `.captain/` (`config.json`, `state.json`, `rules.md`, `HANDOFF.md`) hold everything needed to resume cleanly across **one or multiple projects** in a fresh thread or different agent harness.

---

## Resuming an existing fleet

1. **Preflight CLI auth first** (especially on a fresh session, machine, or harness):
   - Verify `ob whoami`, `<armada-cli> --version` (`>= 14.x`), `<armada-cli> info --setup --org <org>`, `<armada-cli> template list --org <org> --json`, `bash "$SKILL_DIR/scripts/armada-modal.sh" preflight-mcp --org <org>`, and `gh auth status`.
   - Before running `armada exec` on any recently launched sandbox (`status == "starting"`), wait with `bash "$SKILL_DIR/scripts/armada-modal.sh" wait-ready <sid> --org <org>` (otherwise `armada exec` returns `not_found`).
2. **Read local context:**
   - `.captain/config.json` (schema v3 — lists all active `projects`, `workers`, `routing`, and `automations`).
   - `.captain/state.json` (per-project `last_challenger_sha`, `merged_since_challenger`, `consecutive_drifting`, `total_merged_session`, and `audited_pr_heads`; initialize missing entries per [references/run.md](run.md) Step 1).
   - `.captain/rules.md` (check for `PAUSED: OFF_THE_RAILS` and active `STOP` rules).
   - `.captain/experiments/*/{program.md,results.tsv,leaderboard.md}` if an `autoresearch` campaign is active.
   - `.captain/HANDOFF.md` if present.
3. **Reconcile every active project against live reality:**
   - **Armada active fleet (single org-wide check):** run `bash "$SKILL_DIR/scripts/armada-modal.sh" ls-active --org <org>` (always `ls-active` / `ls`, never a `list` subcommand). Match Captain sandboxes via `externalRef` (`captain:<project>:t<id>` for delivery tasks and `captain:<project>:exp-<exp_id>` for `autoresearch` arms), distinguish them from user-owned sandboxes, inspect questionable ones with `armada-modal.sh inspect <sid> --org <org>`, and stop any orphan Captain sandbox whose PR already merged (or whose experiment arm is already recorded in `results.tsv` / `completed` on OpenBoard) via `armada-modal.sh stop <sid> --org <org>`.
   - **Per project (`projects.<slug>` in `.captain/config.json`):**
     - OpenBoard: `ob tasks counts <channel> --json` and `ob tasks <channel> --state open --json`
     - Open PRs (filtered by `branch_prefix`): `gh pr list --repo <repo> --state open --limit 50 --json number,title,headRefName,headRefOid,mergeStateStatus,isDraft,statusCheckRollup`
     - Base-branch CI: `gh run list --repo <repo> --branch <base> --limit 3`
   - **Wakeup loops:** check `bash "$SKILL_DIR/scripts/watchdog.sh" status --state-dir .captain` (and any native scheduler) before re-arming — never run duplicate wakeup loops.
4. **Report a one-screen multi-project live picture** in the user's language:
   - Per-project OpenBoard counts (`ready` / `waiting` / `claimed` / `blocked` / `completed`), base CI health, and Challenger watermark (`merged_since_challenger / every_n_merged_prs`)
   - Live Captain sandboxes & open PRs (with clickable links)
   - Active `STOP` rules and paused state
   - Immediate next actions.
5. **Confirm authority when needed:**
   - If `PAUSED:` is set in `.captain/rules.md`, wait for explicit user approval before launching new sandboxes on affected projects.
   - If any project uses `merge_mode: "auto-merge"` and this fresh session did not explicitly re-authorize auto-merging, ask a one-line confirmation before merging.
6. Re-arm the host wakeup loop and continue [references/run.md](run.md) (or invoke the standalone **`autoresearch`** skill if resuming an active experiment campaign).

---

## Automatic `HANDOFF.md` checkpoints & context rotation

Long coordinator threads accumulate stale tool memories (e.g., reverting to old CLI flags or forgetting updated `STOP` rules). Keep `.captain/HANDOFF.md` continuously fresh:

- **Auto-refresh triggers:** regenerate `.captain/HANDOFF.md` from live command outputs at:
  1. **Wave start** (immediately after Run Contract confirmation),
  2. **Wave completion** (and major milestones), and
  3. **Before network, compaction, or context-limit risk**.
- **Context-rotation trigger:** once a session exceeds **~25 merged PRs** or **~40 runs** (check sum of `total_merged_session` in `.captain/state.json`), refresh `.captain/HANDOFF.md`, pause/cancel the current thread's timer, and **recommend rotating to a fresh thread** using the one-line Resume Prompt below.

### Multi-project `.captain/HANDOFF.md` template (zero secrets)

```markdown
# Captain Handoff

Generated: `<UTC timestamp>` — zero secrets.

## Resume Prompt
Use the captain skill in resume mode on this workspace using `.captain/HANDOFF.md`, `.captain/config.json`, and `.captain/state.json`.

## Multi-Project Snapshot
| Project | Repo (`base`) | OpenBoard (`r/w/c/b/done`) | Base CI | Open Captain PRs | Challenger Watermark (`merged/every_n`, `last_sha`, `drifting`) |
| --- | --- | --- | --- | --- | --- |
| `<slug>` | `<owner/repo>` (`<base>`) | `<r>/<w>/<c>/<b>/<done>` | `<green \| RED>` | `<N>` | `<merged>/<every_n>` · `<short-sha>` · `<drifting>` |

## Active Captain Sandboxes
| Project | Task / Exp | Sandbox ID | Worker | ExternalRef | Branch | PR / Arm Status | Status |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `<slug>` | `#<id>` | `<sid>` | `<worker-key>` | `captain:<slug>:t<id>` or `captain:<slug>:exp-<exp_id>` | `<branch>` | `#<pr>` or `exp-arm` | `<status>` |

## Active Autoresearch Campaigns *(if any)*
- `<experiment-slug>`: wave `<k>/<max_waves>` · deliverable `<report-only|winning-pr|incremental-prs>` · best `<primary>` vs baseline `<baseline>` · ledger `.captain/experiments/<experiment-slug>/{program.md,results.tsv,leaderboard.md}`

## Active Automations & Routing Notes
- Enabled `after_pr`: `<names + workers>` · `periodic`: `<challenger threshold + worker>` · Disabled workers: `<none | keys>`
- Session totals: `<total_merged_session>` merged PRs (rotate to a fresh thread around ~25 merged PRs / ~40 runs)

## Active STOP Rules
<Copy verbatim from `.captain/rules.md`, including `PAUSED:` if set, or "None.">

## Coordinator Notes
- <3–5 concise bullets: recent decisions, pending human approvals, known CI flakes, next wave priorities>
```

Verify zero secret-like values appear in `.captain/HANDOFF.md`, then share the file link and the one-line resume prompt.
