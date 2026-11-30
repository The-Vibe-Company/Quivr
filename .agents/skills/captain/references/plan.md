# Mode: `plan` — Grill, Investigate, and Ticketize into OpenBoard

Keep `plan` in one clean context window until the OpenBoard tasks are created so every task carries the exact settled seams and decisions.

---

## Step 1: Delegate codebase discovery first

- Read only high-level orientation files (`.captain/config.json`, `README.md`, `AGENTS.md`, and `ob tasks counts <channel> --json` for each target project channel).
- Verify write permissions early for every target channel: `ob grants explain <channel>`.
- Note any repo-specific `AGENTS.md` rules (test/lint commands, design system rules, and **file-size / LOC budgets**) so task briefs never contradict them.
- Delegate deep codebase reading (seams, contracts, DB migrations, tests, CI, reference mockups) to a local read-only subagent by default (or an Armada Scout sandbox only if Armada is already configured).

---

## Step 2: Grill consequential decisions

Invoke **`grilling`** (or run frontier-round questions directly if `grilling` is not installed):
1. State the decision branch and completion condition.
2. Ask the unsettled frontier in numbered rounds with a recommended answer on every question (`❓ **Q1** ...` / `➡️ ...`).
3. Stop once consequential choices are settled; record non-blocking assumptions explicitly.

*(If the problem itself is still foggy or needs multi-angle SOTA research before grilling, invoke **`deep-dive`** first.)*

---

## Step 3: Slice into disjoint, verifiable OpenBoard tasks

- **Multi-project waves:** when `.captain/config.json` defines multiple projects:
  - Group tasks by project (`projects.<slug>.openboard.channel`) — each project channel receives its own `plan.json` batch.
  - Make **cross-repo ordering explicit**: OpenBoard `needs` only links tasks inside the same channel, so when repo B depends on repo A (e.g. shared API contract/package PR must merge before consumer repo PR), record the cross-repo dependency explicitly in `## Context & Decisions` (including upstream project/task key) and sequence launches across waves or mark the consumer task gated until the upstream PR merges.
  - Tag every task with `project`, `tier`, `area`, `verify`, and optional `worker_hint` so semantic routing in [config.md](config.md) matches cleanly.
- **One producer owns every shared contract.** Put shared API types, schemas, or DB migrations in a small prerequisite task (`key: "contract-..."`) and wire consumers via `needs: [{"key": "contract-..."}]`.
- **Serialize DB migrations strictly.** Chain any tasks touching `migrations/**`, `prisma/migrations/**`, `drizzle/**`, `alembic/**`, or `db/migrate/**` sequentially via `needs` (max 1 in flight at a time — disjoint migration filenames still corrupt migration ordering with zero git conflict).
- **Keep write scopes disjoint.** List exact `Owned globs` and explicit `Out of scope` exclusions in every task. Shared append points (manifests, lockfiles, barrel exports) do not block launches.
- **Respect `AGENTS.md` file-size / LOC budgets.** Never undercut a repository's `AGENTS.md` line-count or file-size limits in a task brief — overly tight custom budgets trigger endless formatter-vs-LOC compaction loops.
- **Classify risk, routing & verification cleanly:**
  - `"tier": "core"` — gating prerequisites, shared contracts, migrations, auth, tenancy, billing, CI, security, concurrency, or complex logic.
  - `"tier": "leaf"` — isolated leaf task with zero dependents, small blast radius, no sensitive areas.
  - `"verify": "unit"` — tests at public seams + real binary/endpoint run.
  - `"verify": "ui"` — **section-by-section visual parity verification** (plus `aeom check` / screenshot comparison against any reference mockup if present) **and final-SHA screenshots**. Passing CI and Lighthouse is **NOT** proof that no visual sections were deleted or regressed.
  - `"verify": "live"` — real-provider evidence or post-deploy check.
  - Optional `"worker_hint"` — worker key from `config.json` `workers` (e.g. `"opus-design"`, `"codex-backend"`, `"neon-fullstack"`, `"morph-flash"`) when a task clearly belongs to one profile.
- **Root-cause & anti-slop rules on every task:**
  - Bug tasks **must** name the root cause with evidence, audit sibling call sites for the same flaw, and add a regression test (never a "smallest spot fix").
  - Every task names concrete public seams and an observable "verify by using it" check.

### Task body template

```markdown
## Goal
<One concrete, observable outcome>

## Context & Decisions
- <Settled decision from grilling>
- <Cross-repo handoff dependency, if any: e.g. requires `api` PR for `contract-auth` merged first>

## Owned Scope
- Project: `<project-slug>` (`<owner/repo>`)
- Owned globs: `<glob1>`, `<glob2>`
- Exclusive lane: `<none | migrations>`
- Out of scope: `<explicit exclusions>`
- Repo guardrails: follow `AGENTS.md` (including any file-size / LOC budgets — do not invent stricter ad-hoc limits)

## Seams & Verification Plan
- Public seam: `<CLI / HTTP route / UI route / API>`
- Observable check (verify by using it): `<exact command or user flow + empty/error case>`
- UI parity (required when `verify=ui`): verify section-by-section visual parity (run `aeom check` / compare against reference mockup if present) and attach final-SHA screenshots — green CI/Lighthouse alone is not proof no sections were deleted
- Bug tasks only: document root cause with evidence, audit sibling call sites, and add a regression test
- [ ] <Acceptance criterion 1>
- [ ] <Acceptance criterion 2>
- [ ] Tests and repo CI checks pass locally

## Worker Rules
- Follow `## OpenBoard` (`ob whoami`, `ob tasks claim <id>`, `ob read <id>`, `ob tasks renew <id>`, `ob reply <id>`, `ob tasks complete <id>`).
- Reference `OpenBoard #<id>` in the PR body (never `Closes #<id>`).
- If blocked on a human decision or missing prerequisite, place the hold yourself (`ob tasks block <id> "<reason>" --kind awaiting_approval`) before ending with `BLOCKED:`.
- Hard refusals: never skip/disable tests, add `@ts-ignore`/`eslint-disable`/`# type: ignore`, loosen lint/CI rules, use `--no-verify`, or fake auth/permissions/billing/PII.
```

---

## Step 4: Publish atomically to OpenBoard (per project channel)

Write one ordered batch file per target project channel to `.captain/plans/<YYYYMMDD-HHMMSS>-<project>-<slug>.json` (or `<YYYYMMDD-HHMMSS>-<slug>.json` for single-project workspaces).

**OpenBoard contract:** `labels` MUST be a JSON **object** (`{"project": "api", "tier": "core", "area": "backend", "verify": "unit"}`), **never** a string array!

```json
[
  {
    "key": "schema-contract",
    "text": "<task markdown>",
    "labels": {
      "project": "api",
      "tier": "core",
      "area": "backend",
      "verify": "unit",
      "worker_hint": "codex-backend"
    }
  },
  {
    "key": "ui-search-bar",
    "text": "<task markdown>",
    "labels": {
      "project": "api",
      "tier": "leaf",
      "area": "ui",
      "verify": "ui",
      "worker_hint": "opus-design"
    },
    "needs": [{ "key": "schema-contract" }]
  }
]
```

Show a concise summary table (`project`, `key`, title, `needs` / cross-repo gate, `tier`, `area`, `verify`, `worker_hint`, owned globs), confirm once if not already authorized, and publish each project batch with a unique timestamped idempotency key:

```bash
ob tasks create <channel> \
  --file .captain/plans/<YYYYMMDD-HHMMSS>-<project>-<slug>.json \
  --idempotency-key "captain-<project>-<slug>-<YYYYMMDD-HHMM>"
```

Verify every target channel with `ob tasks counts <channel> --json`, then move into [references/run.md](run.md).
