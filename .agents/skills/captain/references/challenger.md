# Mode: `challenge` — Objective Independent Challenger (Periodic Automation)

Long autonomous runs drift quietly: micro-PRs pile up without converging, mock-heavy tests pass CI while hiding bugs, or the same files thrash across PRs. Whenever a project's newly merged PRs hit its configured `automations.periodic[]` threshold (default `10` or `20`), or on demand, run an **independent read-only Challenger** grounded in objective metrics — never vibes or coordinator narration.

---

## Step 1: Check persisted watermark (`.captain/state.json`) & collect metrics

Challenger watermarks are persisted per project in gitignored `.captain/state.json` so thresholds fire reliably across wakeups and resumed sessions:

```json
{
  "projects": {
    "<slug>": {
      "last_challenger_sha": "<full-sha>",
      "merged_since_challenger": 10,
      "consecutive_drifting": 0,
      "total_merged_session": 10,
      "audited_pr_heads": {}
    }
  }
}
```

### Check whether Challenger is due for project `<slug>`

```bash
EVERY_N="$(jq -r '.automations.periodic[]? | select(.mode == "challenge" and (.enabled != false)) | .every_n_merged_prs // 10' .captain/config.json | head -n 1)"
MERGED_SINCE="$(jq -r --arg p "<slug>" '.projects[$p].merged_since_challenger // 0' .captain/state.json)"
LAST_SHA="$(jq -r --arg p "<slug>" '.projects[$p].last_challenger_sha // ""' .captain/state.json)"
CONSEC_DRIFT="$(jq -r --arg p "<slug>" '.projects[$p].consecutive_drifting // 0' .captain/state.json)"

if [ -n "$EVERY_N" ] && [ "$MERGED_SINCE" -ge "$EVERY_N" ]; then
  echo "CHALLENGER_DUE project=<slug> merged=$MERGED_SINCE threshold=$EVERY_N since=$LAST_SHA"
fi
```

### Gather objective batch metrics (3 fast read-only commands)

Fetch `<base>` freshly in `<local_path>` (or inspect via `gh`), run these against `<LAST_SHA>..origin/<base>`, and save the output to `.captain/challenges/metrics-<slug>-<YYYYMMDD-HHMMSS>.md`:

*(For pre-promotion `autoresearch` audits where candidate arms live on experiment branches before merging to `<base>`, run the same `git log`/`git diff` metrics against `origin/<base>..origin/<branch_prefix>exp-<exp-slug>-<arm>` for each candidate winner branch and include `.captain/experiments/<exp-slug>/{program.md,baseline.json,results.tsv,leaderboard.md}` in the dossier.)*

1. **Convergence, reverts, hot-churn & LOC:**
   ```bash
   git -C "<local_path>" log "$LAST_SHA"..origin/<base> --pretty=format:"%h %s"
   git -C "<local_path>" log "$LAST_SHA"..origin/<base> --numstat --pretty=format:"" | awk 'NF==3 {files[$3]++; add+=$1; del+=$2} END {printf "LOC: +%d -%d (net %+d)\nHot files (>=3 touches):\n", add, del, add-del; for (f in files) if (files[f]>=3) print " ", files[f], f}'
   ```
2. **Slop & mock scan on added (`+`) lines:**
   ```bash
   git -C "<local_path>" diff "$LAST_SHA"..origin/<base> --unified=0 | grep -E '^\+[^+]' | grep -cE '\.(skip|only)\b|@ts-ignore|eslint-disable|#\s*type:\s*ignore|--no-verify' || true
   ```
3. **OpenBoard progress & recent merged PRs:**
   ```bash
   ob tasks counts <channel> --json
   gh pr list --repo <repo> --state merged --limit 30 --json number,title,additions,deletions,changedFiles,mergedAt
   ```

### Mechanical verdict floor (anti-sycophancy)

Compute the **`minimum_verdict` floor** before invoking the Challenger (the Challenger may escalate *upward*, never downgrade below this floor):
- **`OFF_THE_RAILS` floor:** base branch CI is red, revert rate `>= 25%` (`>= 2` reverts), OR **`consecutive_drifting >= 2`** (two consecutive previous Challengers returned `DRIFTING` without resolving the same hot-churn/rule).
- **`DRIFTING` floor:** any added `.skip`/`.only`/`--no-verify`, revert rate `>= 10%`, any hot file touched `>= 3` times in one batch, `> 300` prod LOC with `0` test LOC, or fallback/escalation rate `> 25%`.
- Otherwise **`ON_TRACK` floor**.

---

## Step 2: Launch an isolated, anti-contaminated Challenger

1. **Route via `automations.periodic[]` worker:** resolve the `worker` key configured on the enabled `mode: "challenge"` entry in `.captain/config.json` (e.g., `opus-design`). Run an **independent read-only session** (subagent or read-only Armada sandbox using `projects.<slug>.armada.templates.<worker-key>`) on that worker's model; if unavailable or quota-limited, walk `workers.<key>.fallback[]`. Never substitute the coordinator's own biased chat thread.
2. **Anti-contamination:** give the Challenger ONLY:
   - The original milestone/program objective.
   - The objective metrics snapshot collected in Step 1 + `minimum_verdict=<FLOOR>`.
   - Pointers to inspect the **actual `git diff`** of the top 3–5 highest-risk/largest/flagged PRs (or pre-promotion `origin/<base>..origin/<branch_prefix>exp-*` winner branches) and the current OpenBoard backlog.
   - When auditing an `autoresearch` campaign: `.captain/experiments/<exp-slug>/{program.md,baseline.json,results.tsv,leaderboard.md}`.
   - Current `.captain/rules.md`.
   - **Never** pass coordinator status narration or author PR marketing summaries as truth.
3. For large batches (`>= 20` PRs or monorepos), fan out 2–4 parallel read-only sub-audits (core bugs, architecture/dead code, test honesty, UX/API consistency) and synthesize one verdict.

### Challenger brief template

```text
You are an independent read-only Challenger auditing the last <N> merged PRs on <repo> (project <slug>).
Ground every finding in the objective metrics and raw git diffs — never rubber-stamp progress.
Respect minimum_verdict=<FLOOR> (you may escalate upward, never downgrade).

Inspect:
1. Goal convergence: are we converging on "<objective>" or churning in micro-PRs?
2. Real P0/P1/P2 bugs, regressions, security/tenancy/migration hazards in the flagged diffs.
3. Anti-slop & test honesty: mocked-out tests, dead code, copied workarounds, unverified seams.
4. Routing & process health: worker fallback/escalation rate, hot-churn files, repeat failures.
5. (When auditing an `autoresearch` campaign — `.captain/experiments/<slug>/` exists):
   - Eval-harness integrity: confirm no experiment weakened thresholds, edited frozen eval scripts, or leaked held-out data.
   - Prod code cleanliness: flag leftover test hooks, bare `time.Sleep`, or fragile hand-rolled parsers added to win microbenchmarks.
   - Micro-vs-macro & cold/warm parity: flag macro/held-out/warm-cache guardrail regressions hidden by microbenchmark wins.
   - Exploration honesty: flag `0%` discard rate or mono-family knob-tweaking when `competing-arms` / creative exploration was contracted.

Return EXACTLY:
- VERDICT: ON_TRACK | DRIFTING | OFF_THE_RAILS
- WHY: 3-5 evidence-backed bullets citing exact PR numbers, metrics, and file:line paths
- STOP_RULES: concrete enforceable rules with expiry (`until: <task_id | next_challenge>`), e.g. freeze a path, cap PR size, disable a worker on an area, or ban a pattern (or "none")
- NEW_TASKS: concrete OpenBoard bug/hygiene/harness-hardening tasks (title, priority, root cause, owned globs, verify plan)
- NEXT_DIRECTION: what to prioritize, freeze, or codify into permanent repo lints/CI
```

---

## Step 3: Persist new watermark & apply verdict progressively

1. Save the full report to `.captain/challenges/challenge-<slug>-<YYYYMMDD-HHMMSS>.md`.
2. Reset the project's watermark in `.captain/state.json` atomically (`last_challenger_sha` → new `<base>` HEAD SHA, `merged_since_challenger` → `0`, and update `consecutive_drifting`):
   ```bash
   NEW_SHA="$(gh api "repos/<repo>/commits/<base>" --jq .sha)"
   VERDICT="<ON_TRACK|DRIFTING|OFF_THE_RAILS>"
   tmp="$(mktemp .captain/state.XXXXXX)"
   jq --arg p "<slug>" --arg sha "$NEW_SHA" --arg v "$VERDICT" '
     .projects[$p].last_challenger_sha = $sha |
     .projects[$p].merged_since_challenger = 0 |
     .projects[$p].consecutive_drifting = (
       if $v == "DRIFTING" then ((.projects[$p].consecutive_drifting // 0) + 1)
       else 0 end
     )
   ' .captain/state.json > "$tmp" && mv "$tmp" .captain/state.json
   ```
3. Act progressively by verdict:

| Verdict | Coordinator action |
| --- | --- |
| **`ON_TRACK`** | Add any small P1/P2 hygiene tasks to OpenBoard, update `.captain/rules.md` if useful, and **continue autonomously**. |
| **`DRIFTING`** | Write all `STOP_RULES` to `.captain/rules.md` (and inject them into every subsequent worker brief + pre-launch check), create priority corrective/lint-hardening OpenBoard tasks ahead of features, route problem areas to stronger workers (`routing.rules`), and **continue autonomously** with a concise note to the user. |
| **`OFF_THE_RAILS`** | **Pause all new sandbox launches on this project immediately** (record `PAUSED: OFF_THE_RAILS (<slug>)` at the top of `.captain/rules.md`), stop broken loops via `armada-modal.sh stop`, draft the corrective OpenBoard plan, and **alert the user** with the evidence-backed diagnosis. Do not resume new launches until the user gives the go. |
