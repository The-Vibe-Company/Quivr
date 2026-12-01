# Issue tracker: OpenBoard

Use OpenBoard for every unit of agent work, including research, prototyping and implementation. Tasks live in the `quivr` channel at `https://openboard.thevibecompany.co/api/tvc/main`. See the [fleet workflow](fleet-workflow.md) for leases and PR hand-off.

## Work on a task

1. Use the assigned task or create one in `quivr` if none exists. Claim it with `ob tasks claim <id> --lease 3600`, then read its spec and thread with `ob read <id>`.
2. Before starting, use `ob reply <id> "<update>"` to record the objective, intended outcome and assumptions you will test.
3. After each substantive iteration, reply in the task thread with what you did, links to evidence, results against the objective and the next decision or step with its rationale. Include failed attempts and remaining uncertainty when they affect the decision.
4. Add `OpenBoard #<id>` to the PR body and reply to the task with the PR URL.

## Tracker operations used by skills

- **Publish to the issue tracker.** Create tasks with `ob tasks create quivr "<description>"`. Publish approved implementation slices in dependency order. Give each slice observable acceptance criteria, link its source spec or decision, and use `--needs <id>` for prerequisites.
- **Fetch the relevant ticket.** Read the OpenBoard task and its thread with `ob read <id>`. A supplied Linear issue can provide roadmap context if accessible. Continue from the OpenBoard task when Linear access is missing.
- **Record a decision.** Reply to its OpenBoard task with the decision, rationale and evidence. Link related tasks or the decision map from the reply.

## Roadmap and dashboard

Humans maintain roadmap specs in the Quivr V2 project under [`THE-531`](https://linear.app/thevibecompany/issue/THE-531/investigation-et-planification-profonde-technique-du-projet). See [the dashboard conventions](../../AGENTS.md#implementation-dashboard) when maintaining those entries.

## Spec and ticket format

Every spec and ticket description starts with a short section in plain English, readable by someone who does not know the code. Everything technical comes after the separator. This format overrides the templates bundled in `/to-spec`, `/to-tickets` and `/triage`: keep their sections, but put them under **Technical detail**.

Ticket:

```markdown
## In short

- **What changes:** one or two sentences on what a user, operator or developer can do afterwards.
- **Why:** one sentence on the problem it solves.
- **Done when:**
  - two to four checks a person could observe, such as "a 3-page PDF is found by a sentence from page 2";
- **Depends on:** the blocking tickets, or "nothing".

---

## Technical detail

Parent, what to build, acceptance criteria, decisions, notes.
```

Spec:

```markdown
## In short

- **Problem:** two sentences, in the reader's words.
- **After this spec:** what people can do that they cannot do today.
- **Main decisions:** three to five bullets.
- **Not included:** the most likely misunderstandings.
- **Depends on:** specs or tickets that must land first.

---

## Technical detail

Problem statement, solution, user stories, implementation and testing decisions, out of scope, further notes.
```

Rules for the **In short** section:

- **Words:** use plain words, avoid internal type or function names, and explain a domain term in a few words the first time it appears.
- **Length:** stay under about 120 words.
- **Keep it true:** when the scope or a decision changes, update this section in the same edit.

## Wayfinding operations

Use an OpenBoard thread for the decision map. Keep notes, decisions and open questions in that thread.

- Create a task for each research, prototype, discussion or implementation decision, and link it from the map. Use `--needs <id>` for prerequisites.
- Choose a ready task in map order and claim it before work. Record the result and evidence in the task thread and link the decision from the map. Tasks with PRs follow the fleet hand-off.
- Keep the map open until a human decides to close it.
