# Configuration Contract (`.captain/config.json`, Schema v3)

One declarative, secret-free config file covers **single-repo and multi-project workspaces**, **semantic & weighted model routing**, and **event-driven automations** (`after_pr`, `periodic`, `post_merge`).

Where it lives:
- **Single-repo session:** `<repo-root>/.captain/config.json` (git-excluded via `.git/info/exclude`, or committed with `.captain/.gitignore` ignoring runtime files).
- **Multi-project session:** `<workspace-root>/.captain/config.json` (coordinating multiple repos/channels from one thread; changing a worker, weight, or policy updates every project at once).

---

## Full Schema (`schema_version: 3`)

```json
{
  "schema_version": 3,
  "defaults": {
    "base_branch": "main",
    "branch_prefix": "captain/",
    "openboard": {
      "board_url": "https://openboard.example.com/api/<org>/<board>",
      "worker_profile_prefix": "worker"
    },
    "armada": {
      "cli": "npx -y @the-vibe-company/armada@latest",
      "org": "<org-uuid>",
      "provider": "modal",
      "connections": [],
      "max_inflight": 6,
      "default_ttl": "4h"
    },
    "delivery": {
      "review_tool": "builtin:isolated-review",
      "merge_mode": "review-gate",
      "max_open_prs": 5
    },
    "cadence": {
      "wakeup_seconds": 120
    },
    "circuit_breakers": {
      "max_ttl_extensions": 3,
      "max_ci_fail_rounds": 3,
      "max_rebase_rounds": 3,
      "max_nudges": 2
    }
  },
  "projects": {
    "api": {
      "repo": "acme/api",
      "local_path": "../api",
      "base_branch": "main",
      "topology": "solo",
      "is_monorepo": true,
      "openboard": {
        "channel": "api",
        "area_labels": ["area=backend", "area=migrations", "area=web"]
      },
      "armada": {
        "provider": "modal",
        "snapshot": "api-modal",
        "templates": {
          "codex-backend": "api-codex-sol",
          "neon-fullstack": "api-neon4",
          "opus-design": "api-opus",
          "morph-flash": "api-morph-dsv41flash"
        }
      },
      "delivery": {
        "review_tool": "ship-pr-dev",
        "merge_mode": "auto-merge"
      }
    },
    "deployments": {
      "repo": "acme/deployments",
      "local_path": "../deployments",
      "topology": "solo",
      "is_monorepo": false,
      "openboard": {
        "channel": "deployments",
        "area_labels": ["area=infra", "area=modal"]
      },
      "armada": {
        "snapshot": "deployments-modal",
        "templates": {
          "neon-fullstack": "deployments-neon4",
          "opus-design": "deployments-opus",
          "morph-flash": "deployments-morph-dsv41flash"
        }
      }
    }
  },
  "workers": {
    "codex-backend": {
      "harness": "codex",
      "model": "gpt-6.2-sol",
      "reasoning_effort": "medium",
      "cost_tier": "standard",
      "max_inflight": 3,
      "when": "Simple to medium backend work, CLI tasks, unit tests, and mechanical fixes",
      "fallback": ["neon-fullstack"]
    },
    "neon-fullstack": {
      "harness": "antigravity",
      "model": "gemini-4-neon",
      "reasoning_effort": "default",
      "cost_tier": "standard",
      "max_inflight": 4,
      "when": "Complex backend + frontend full-stack tasks and cross-module debugging",
      "fallback": ["opus-design", "codex-backend"]
    },
    "opus-design": {
      "harness": "claude",
      "model": "claude-opus-5-5",
      "reasoning_effort": "high",
      "cost_tier": "premium",
      "max_inflight": 2,
      "when": "UI/UX design, design systems, architecture specs, and high-stakes reviews",
      "fallback": ["neon-fullstack"]
    },
    "morph-flash": {
      "harness": "opencode",
      "model": "morph-dsv41flash",
      "account_kind": "morph",
      "cost_tier": "free",
      "max_inflight": 6,
      "when": "Free high-throughput passes: post-PR security audits, fast read-only checks, docs/lint",
      "fallback": ["codex-backend"]
    }
  },
  "routing": {
    "default": [
      { "worker": "neon-fullstack", "weight": 2 },
      { "worker": "codex-backend", "weight": 1 }
    ],
    "rules": [
      {
        "when": "UI, visual design, landing pages, or design-system changes",
        "areas": ["area=ui", "area=design"],
        "verify": ["ui"],
        "worker": "opus-design"
      },
      {
        "when": "Simple backend endpoints, scripts, or straightforward leaf fixes",
        "tier": "leaf",
        "areas": ["area=backend"],
        "worker": "codex-backend"
      },
      {
        "when": "Complex backend + frontend features, auth, tenancy, or migrations",
        "tier": "core",
        "pool": [
          { "worker": "neon-fullstack", "weight": 2 },
          { "worker": "opus-design", "weight": 1 }
        ]
      }
    ],
    "escalate_on_failure_to": "opus-design"
  },
  "automations": {
    "after_pr": [
      {
        "name": "security-audit",
        "worker": "morph-flash",
        "enabled": true,
        "blocking": false,
        "projects": ["*"],
        "prompt": "Audit the PR diff for security bugs (auth, tenancy, injection, SSRF, secrets, unsafe defaults). Post concrete file:line findings on the PR or confirm clean."
      }
    ],
    "periodic": [
      {
        "name": "challenger",
        "mode": "challenge",
        "every_n_merged_prs": 10,
        "worker": "opus-design",
        "enabled": true
      }
    ],
    "post_merge": []
  },
  "autoresearch": {
    "default_exploration": "hybrid",
    "default_deliverable": "winning-pr",
    "max_waves": 3,
    "plateau_waves": 2,
    "require_held_out": true
  }
}
```

---

## Core Design Rules

1. **Single project = 1 entry in `projects`.** Keep the exact same schema for 1 or N projects so adding a second repo mid-session never requires migrating config format.
2. **Zero split-brain between `workers` and Armada Launch Templates:**
   - Armada `template launch` cannot override a template's pinned `harness`, `model`, `reasoningEffort`, or pinned `modelAccount`.
   - Therefore, every worker key in `workers` that runs on Modal maps by **identical key name** in `projects.<slug>.armada.templates.<worker-key>` to an immutable Launch Template (e.g. `workers.morph-flash` → `projects.api.armada.templates["morph-flash"]`).
   - Never use singular `"template": "..."` or disconnected `builder_models` lists that silently bypass the real template.
   - Before a run, Captain checks `armada template get <tpl> --org <org> --json` to confirm the template's pinned `harness`, `model`, `variables` (`BOARD_URL`), `secrets` (`OPENBOARD_SECRET`), and `connections` match `workers.<key>`.
3. **Semantic + weighted routing (`routing`):**
   - Rules evaluate top-to-bottom. A rule matches when its semantic `when` description fits the OpenBoard task **and** any declared structured filters (`projects`, `areas`, `tier`, `verify`) match (`areas` entries normalize `"area=<name>"` and bare `"<name>"` interchangeably against OpenBoard `labels.area`).
   - A rule picks either one `worker` or a weighted `pool` (`[{"worker": "a", "weight": 2}, {"worker": "b", "weight": 1}]`) distributed proportionally across launches while respecting each worker's `max_inflight` and live Armada account `modelLimits`.
   - Set `"enabled": false` on a worker (or remove it from `routing`) to globally pause/ban a model across **every** project in one edit.
   - On launch refusal (`invalid_request`, quota exhausted) or worker stall/failure, walk `workers.<key>.fallback[]` (always using a valid Launch Template — never falling back to bare `armada new` + `armada exec` secrets).
4. **Event-driven automations (`automations`):**
   - **`after_pr[]`**: triggered automatically whenever a Captain worker opens (or pushes a new ready head to) a PR. Ideal for free/cheap specialized passes (e.g. `morph-flash` security audit, doc-consistency check, visual diff check). If `"blocking": true`, merge waits until the automation reports clean; if `"blocking": false`, findings are posted as PR comments and surfaced on wakeup.
   - **`periodic[]`**: triggered per project every `every_n_merged_prs` newly merged PRs (e.g. `challenger`). Watermarks (`last_challenger_sha`, `merged_since_challenger`) are persisted per project in gitignored `.captain/state.json`.
   - **`post_merge[]`**: off (`[]`) by default. When enabled by the user (e.g. release-promotion / deploy non-`SKIPPED` verification), always delegated to a worker/subagent.
5. **Runtime state & `.captain/.gitignore`:**
   - Never store secrets, tokens, or credentials in `.captain/config.json`, `.captain/state.json`, or `.captain/HANDOFF.md`.
   - Runtime files belong in `.captain/` and MUST be ignored (via `.git/info/exclude` in local mode or `.captain/.gitignore` in shared mode):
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
6. **Backward compatibility with v2 single-repo configs:**
   - If a repo already has a v2 `.captain/config.json` (top-level `repo` + `openboard.channel` + `routing.builder_models`), `scripts/watchdog.sh` still reads it cleanly, and Captain offers a one-step non-destructive upgrade to `schema_version: 3` on the next `init` or `run`.
