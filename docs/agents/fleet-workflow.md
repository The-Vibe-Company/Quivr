# Agent fleet workflow

Several coding agents may work on Quivr V2 at the same time. **OpenBoard (`quivr`) is the work record for agent tasks, active claims, PR tracking and review holds.** Linear provides optional roadmap context. Each agent takes exactly one of two roles.

## Roles

- **Worker.** Plans, implements and ships one ticket as a green pull request. A worker never merges, never enables auto-merge and never approves its own plan.
- **Coordinator.** Dispatches tickets to workers, approves plans, merges green pull requests, closes tickets and tells the remaining workers what changed on `main`. There is one coordinator at a time. A human, or an agent the human has explicitly designated as coordinator in its session, fills this role. Assume you are a worker unless you were told otherwise. A coordinator follows the `coordinate-fleet` skill; workers get its worker brief.

## Worker lifecycle

1. **Pick a task.** Take the OpenBoard task the coordinator assigned you or choose a ready task from `ob tasks quivr --state ready`. Prefer the coordinator's order when one was given.
2. **Claim it before any work.** Run `ob tasks claim <id> --lease 3600`, then read the task and thread with `ob read <id>`. Work only after the claim succeeds. Renew the lease while working and record iterations as described in the [issue tracker guide](issue-tracker.md).
3. **Branch.** Create a task branch from the latest `origin/main` in your own worktree. Use the branch name in the worker brief when provided.
4. **Plan.** Run the `plan-pr` skill for the task and post the complete plan with `ob reply` so it survives the worktree. Push your branch before you stop, then run `ob tasks block <id> "Plan awaiting coordinator approval" --kind awaiting_approval` to hold the task without a lease.
5. **Implement.** After the coordinator approves the plan and unblocks the task, reclaim it before implementing. Build the approved plan test-first and post progress with `ob reply`. A material change to the approved plan needs a new approval.
6. **Ship.** Run the `ship-pr-dev` skill to verify, review, open the pull request and drive CI to green. Link the PR in an `ob reply`. If the pull request ships a user-visible capability, update the README's "What works today" / "What comes next" lists and the page of the documentation site (`docs-site/`) that documents it in the same pull request.
7. **Rebase before hand-back.** Rebase on the latest `origin/main`, resolve conflicts, restamp your migration if `make verify` reports it ordered before `main`, and get CI green on the final head.
8. **Hand back.** Reply with the PR number, head SHA and verification results, then label and hold the OpenBoard task for review as shown below.

If you stop without finishing, post a reply explaining why and run `ob tasks release <id>` so someone else can claim it.

If blocked, reply with the reason and what would unblock the task, then run `ob tasks block <id> "<reason>"`.

## Coordinator duties

- **Dispatch** ready OpenBoard tasks in parallel waves, following task dependencies.
- **Approve plans** by replying on the task, then unblock it with `ob tasks unblock <id>` so the worker can reclaim it. Settle product decisions with the human; settle technical choices yourself and record them on the task.
- **Merge** only when all of the following hold:
  - the pull request is not a draft and its title follows Commitizen conventions;
  - every check on the current head is green and GitHub reports it mergeable;
  - the worker has handed back.

  Squash-merge pinned to the verified head, for example `gh pr merge <n> --squash --match-head-commit <sha>`. Merge one pull request at a time.
- **After each merge:**
  - finish the OpenBoard task (`ob tasks unblock <id> && ob tasks claim <id> && ob tasks complete <id> "Merged PR #<n>"`), and leave any linked roadmap entry for its human maintainer;
  - if a PR is closed without merging, run `ob tasks unblock <id>` (and `ob tasks cancel <id> "<reason>"` for dropped work, or leave ready for re-claim);
  - delete the branch and the worker's worktree;
  - tell every in-flight worker that `main` moved, including any migration number or shared file that changed;
  - dispatch the tickets the merge unblocked.

## Collision rules

- **Migrations.** Name new migrations `migrations/<UTC YYYYMMDDTHHMMZ>_<slug>.sql` (`make migration name=<slug>`). Never add a numbered `0xx_` file; that set is closed. Readiness derives from the embedded set, so a migration touches no other file. `make verify` fails if your new migration sorts before the latest migration on `origin/main`; if that happens at your final rebase, rename your file to the current UTC time with the `git mv` command it prints (or `make migration-restamp file=<name>.sql`). Nothing else changes.
- **Shared files** such as `internal/transport/httpapi/api.go`, `contracts/http/v0/openapi.yaml`, generated transport code and `scripts/local.py`: keep edits small and localized, and regenerate generated code instead of hand-merging it.
- **Acceptance tests** are order- and load-sensitive. Give new acceptance tests their own Organization or Corpus, and schedule ingestion-heavy tests after the timed scenarios in `scripts/local.py`.

## OpenBoard (mandatory for every PR)

- **Board API & channel**: `https://openboard.thevibecompany.co/api/tvc/main`, channel `quivr` (labels `area=<area>`, `pr=<N>`, `ci=green|running`, `cubic=0`). Check setup with `ob doctor` and `ob whoami`; never commit tokens or secrets.
- **No PR without a task**: every worker or coordinator PR MUST have an OpenBoard task in `quivr` and reference `OpenBoard #<id>` in the PR body (never `Closes #<id>`). Workers self-claim (`ob tasks claim <id> --lease 3600`), renew with `ob tasks renew <id> --lease 3600`, and post progress + PR URL via `ob reply <id> "..."`.
- **Never `complete` before merge**: once a PR is open and verified (CI green + 0 unresolved Cubic), set `ob label <id> pr=<N> ci=green cubic=0` and hold for review with `ob tasks block <id> "PR #<N> ready for review & merge — <URL>" --kind pr_review` (releases lease, keeps task open). After merge, the merger runs `ob tasks unblock <id> && ob tasks claim <id> && ob tasks complete <id> "Merged PR #<N>"` (since `block` ends the prior claim).

## Observing the fleet
The dashboard at https://quivr-v2-dashboard.vercel.app reads Linear roadmap specs; active agent claims and open PRs live in OpenBoard (`ob tasks quivr`).
