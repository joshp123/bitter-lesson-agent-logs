# How it works

> [!NOTE]
> This page documents the stable **v0.1 Go shipper and projector (`main`)**. For the composable Blood `v0.0.25` archive primitives on `blood-primitives`, see [DESIGN.md](../DESIGN.md) and [docs/blood-primitives.md](blood-primitives.md).

Two programs and a skill. `bitter-lesson-agent-logs-ship` copies raw logs, `bitter-lesson-agent-logs` turns them into text, and the skill tells agents how to search the text.

## The two folders

```text
<raw>/<machine>/<app>/<the app's own path>                      exact copies, secrets included
<projection>/conversation/<machine>/<app>/<same path>.txt       what was said and done
<projection>/tool-output-and-context/<machine>/<app>/<same>.txt what tools printed, what apps injected
<projection>/status.txt                                         last run, per machine, and anything that failed
```

By default both are under `~/.local/share/bitter-lesson-agent-logs` (`raw` and `projection`). With the NixOS module they are `/var/lib/bitter-lesson-agent-logs-raw` and `/var/lib/bitter-lesson-agent-logs`.

## A line

```text
2026-11-10 14:22:08+00:00 assistant L2: Running the staging migration first.
```

The time is local with its UTC offset, then the role, then `L<n>`, the line of the record in the raw log. One record can put lines in both folders under the same number. T3 Code files are in `conversation/<machine>/t3/<project>/`, named after the project's folder; a project that moves takes its files along. They use `R<n>`, the row in T3's database, and open with `R0:` lines naming the thread, its project's name and folder, its parent and root, and the thread and machine it was delegated from.

| Role | Folder | What it is |
| --- | --- | --- |
| `user` | conversation | what a person typed |
| `assistant`, `reasoning`, `tool-call` | conversation | what the agent said, thought and ran |
| `working-folder` | conversation | the folder the session ran in |
| `compaction`, `compaction-summary` | conversation | where the app compacted, and the summary it wrote |
| `tool-output` | tool-output-and-context | what a command or tool returned |
| `injected` | tool-output-and-context | text the app added as the user: system reminders, skill text, sub-agent notifications |
| `human`, `quoted-by-human`, `agent-as-user` | conversation, T3 only | what the user typed, what they quoted from an assistant, and what another agent sent as the user |

Claude Code and Codex record a message another agent sent into a session as `user`. Only T3 Code's own files tell those apart.

Secrets that [gitleaks](https://github.com/gitleaks/gitleaks)' rules recognise become `[secret]`, and each block is scanned again until it comes back clean. Images become `[image]`. Text an app repeats on every request is written once.

## What a run does

Each run reads only what is new and appends it. A finished file is never rewritten, so a run with nothing new costs almost nothing, and upgrading does not rebuild your archive. To rebuild every file from its raw log, after changing the time zone or the label, or to give old files a new version's roles and masking rules, run it once with `-reproject`. On NixOS that is `sudo systemctl start --no-block bitter-lesson-agent-logs-reproject`. T3 threads are the exception: they are small, and each is written again whenever T3's copy changes.

## What the shipper does

- It copies with rsync and never deletes, so a session an app prunes stays in the archive. A file an app rewrites in place is replaced by its new version.
- For T3 Code it keeps a small copy of T3's thread and message tables on the machine and merges into it, so threads deleted in T3 stay too. It reads T3's internal tables, skips quietly when T3 is not installed, and stops with an error if those tables change shape.
- Folders are 0750 and files 0640 at most: you and your group can read the raw logs, and nobody else. On a Mac that group is usually `staff`, which every account on the machine belongs to, so on a shared Mac run `chmod 700` on the folder; the shipper leaves that as it is. macOS's own rsync copies the apps' permissions whatever it is told: a local archive is corrected after each run, and on a remote one the folders the shipper creates are still 0750. With macOS's rsync as the sender, a remote path must not contain spaces.
- Nothing leaves the machine unless you set the destination to another host.

## Settings

`bitter-lesson-agent-logs [-human-label human] [-timezone IANA] [-reproject] <raw folder> <projection folder>`

| Flag | Environment | Default | |
| --- | --- | --- | --- |
| `-timezone` | `BITTER_LESSON_AGENT_LOGS_TIMEZONE` | the machine's | time zone of the times on each line |
| `-human-label` | `BITTER_LESSON_AGENT_LOGS_HUMAN_LABEL` | `human` | role of what the user typed in T3 Code |
| `-reproject` | | off | rebuild every file |

`bitter-lesson-agent-logs-ship` copies the apps' session folders, and `bitter-lesson-agent-logs-ship t3` copies T3 Code.

| Environment | Default | |
| --- | --- | --- |
| `BITTER_LESSON_AGENT_LOGS_DEST` | required | a local folder, or `user@host:/path` |
| `BITTER_LESSON_AGENT_LOGS_MACHINE` | the host name | this machine's folder in the archive |
| `BITTER_LESSON_AGENT_LOGS_EXTRA_SOURCES` | none | more folders to keep, one `name=/path` per line |
| `BITTER_LESSON_AGENT_LOGS_SSH_RSH` | `ssh -o BatchMode=yes -o ConnectTimeout=10` | the ssh command rsync uses |
| `BITTER_LESSON_AGENT_LOGS_T3_DB` | `~/.t3/userdata/statev2.sqlite` | T3 Code's database |
| `BITTER_LESSON_AGENT_LOGS_T3_COPY` | `~/.local/state/bitter-lesson-agent-logs/t3-threads-and-messages.sqlite` | the merged copy kept on this machine |

The Nix modules set the same things under `services.bitter-lesson-agent-logs.shipper` and `.projection`; the options are in [nix/darwin-module.nix](../nix/darwin-module.nix) and [nix/nixos-module.nix](../nix/nixos-module.nix).
