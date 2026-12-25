# Bitter Lesson Agent Logs

Search everything your agents have ever done. Every session from Claude Code, Codex, pi, Claude Desktop and T3 Code, on every machine you use, is kept for good as plain text with the secrets masked, and your agents search it with `rg`. MIT, for macOS and Linux.

Memory features, compaction summaries and wikis are a model's notes on what happened, and notes drop detail and go stale. The transcript is what happened. There is no model in this tool, only text and `rg`, so it gets better each time the models do: that is [the bitter lesson](http://www.incompleteideas.net/IncIdeas/BitterLesson.html). On the author's own logs, fresh agents with only `rg` were given 12 real questions about past work. They answered 11 from the original record either way: in 10 minutes in total on this text, against 31 on the apps' raw logs.

## What it does

A shipper copies each app's session folder to a folder you choose, once a minute, and never deletes from it (T3 Code only if you turn it on, and less often). One program turns those raw logs into text, and a skill tells your agents how to search it. Three records an app wrote, one with a token in it:

```json
{"type":"user","timestamp":"2026-11-10T14:22:03Z","cwd":"/srv/billing","message":{"role":"user","content":"Deploy staging using token ghp_aB9xK2mQ7pL4vR8nW3zY6cF1hJ5dS0tU9eG2"}}
{"type":"assistant","timestamp":"2026-11-10T14:22:08Z","message":{"role":"assistant","content":[{"type":"text","text":"Running the staging migration first."},{"type":"tool_use","name":"Bash","input":{"command":"./scripts/migrate.sh --env staging"}}]}}
{"type":"user","timestamp":"2026-11-10T14:22:11Z","message":{"role":"user","content":[{"type":"tool_result","content":"Applied 20261110_add_invoice_idx.sql in 42ms"}]}}
```

become two files. What was said and done goes in `conversation/`:

```text
2026-11-10 14:22:03+00:00 working-folder L1: /srv/billing
2026-11-10 14:22:03+00:00 user L1: Deploy staging using token [secret]
2026-11-10 14:22:08+00:00 assistant L2: Running the staging migration first.
2026-11-10 14:22:08+00:00 tool-call L2: command: ./scripts/migrate.sh --env staging
2026-11-10 14:22:08+00:00 tool-call L2: name: Bash
```

What the tools printed goes in `tool-output-and-context/`, so an ordinary search skips most of the bytes:

```text
2026-11-10 14:22:11+00:00 tool-output L3: Applied 20261110_add_invoice_idx.sql in 42ms
```

`L3` is the line of the raw record, so an agent can read a whole record across both files, or go back to the original.

## Install

Paste this into Claude Code, Codex or pi:

> Install Bitter Lesson Agent Logs using https://raw.githubusercontent.com/joshp123/bitter-lesson-agent-logs/main/website/llms.txt. Tell me what you plan to do and ask before changing anything.

Your agent installs two programs in `~/.local/bin`, schedules them once a minute with launchd or systemd, and links the skill into the agents you use. To do it by hand, follow the same steps in [website/llms.txt](website/llms.txt).

With Nix, add the flake to your inputs:

```nix
inputs.bitter-lesson-agent-logs.url = "github:joshp123/bitter-lesson-agent-logs";
```

Then add this module to a nix-darwin configuration that passes `inputs` to its modules:

```nix
{ inputs, ... }:
{
  imports = [ inputs.bitter-lesson-agent-logs.darwinModules.default ];

  services.bitter-lesson-agent-logs = {
    shipper.enable = true;
    projection.enable = true;
  };
}
```

On NixOS, import `nixosModules.default` instead and set `shipper.user` and `projection.user` to your user name. `lib.mkSkill` renders the skill for your paths. With several machines, each one ships to a server of yours and your agents search that over ssh: see [docs/examples/multi-machine-nas.md](docs/examples/multi-machine-nas.md).

## What it keeps

| App | What it copies |
| --- | --- |
| Claude Code | `~/.claude/projects` |
| Codex | `~/.codex/sessions` and `~/.codex/archived_sessions` |
| [pi](https://github.com/badlogic/pi-mono) | `~/.pi/agent/sessions` |
| Claude Desktop (macOS) | its agent-mode and Claude Code sessions under `~/Library/Application Support/Claude` |
| [T3 Code](https://github.com/pingdotgg/t3code) | threads and messages from its database, only when you turn it on: hourly on a Mac, every five minutes on NixOS |

Any other folder of JSONL logs can be added with `BITTER_LESSON_AGENT_LOGS_EXTRA_SOURCES`.

## Your secrets

The raw copy is exactly what the apps wrote, secrets included. Its folders are 0750 and its files 0640 at most, so you and your group can read it and nobody else. On a Mac that group is usually `staff`, which every account on the machine belongs to, so on a shared Mac run `chmod 700` on the folder. In the text your agents search, everything [gitleaks](https://github.com/gitleaks/gitleaks) recognises is replaced with `[secret]`. That is best effort and not a guarantee, so treat both folders as you treat the rest of your home directory.

## More

[docs/how-it-works.md](docs/how-it-works.md) has the layout, every role label, the settings, and what the shipper does about permissions and deleted sessions.

To work on it: `nix develop`, then `scripts/check.sh` runs every check. There is no CI; the pre-commit hook runs the same script. `scripts/release.sh v0.1.0` builds a release on your machine.

[OpenTrawl](https://github.com/opentrawl/opentrawl) searches what you said to people. This searches what you and your agents said and did.

---

[For AI agents](https://jjpcodes.com/agents/bitter-lesson-agent-logs/)
