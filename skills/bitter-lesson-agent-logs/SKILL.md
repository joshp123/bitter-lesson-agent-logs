---
name: bitter-lesson-agent-logs
description: Search everything the user's AI agents have seen, done and said, in every app (Claude Code, Codex, pi, Claude Desktop, T3 Code) and on every machine, with plain rg. Use whenever you need earlier work, a past decision, what the user said about something, how something was done before, or why it broke.
---

# Bitter Lesson Agent Logs

Every agent session is kept as plain text, with secrets masked, under
`@PROJECTION_DIR@`. It exists so that you can find what was actually said and
done before, instead of guessing or asking the user again. Search it with
`rg`, as you would search the web: try the words the answer would use, then
other words, then read around the hits.

```sh
@SEARCH_EXAMPLE@
```
@LOCAL_DROP_SSH_NOTE@
## When a search is finished

A search is finished when you have read every hit, or know how many there are
and have narrowed until you could read them all. `rg` prints hits in file
order, not by relevance, so the first twenty are not the best twenty. A list
cut with `head` tells you about the part you saw and nothing about the rest.
In the first week this was in use, 71% of searches were cut that way, and it
caused most of the wrong "not found" answers. So count first (`rg -c`, or
`rg -l ... | wc -l`), then narrow by folder, by date or with a second word
until the list is short enough to read whole.

## Where to search

`@PROJECTION_DIR@/<folder>/<machine>/<app>/<the app's own path>.txt`

- `conversation/`: what the user and the agents said and did: user, assistant,
  reasoning, tool calls, compactions and T3 threads. Start here.
- `tool-output-and-context/`: what commands and apps showed (screens, pages,
  file contents, printed values) and what the apps injected. If the thing you
  want was shown rather than said, it is here and not in `conversation/`. It
  is many times larger, so give it a machine, app and month:
  `tool-output-and-context/<machine>/codex-sessions/2026/11`.
- `status.txt`: when each machine's logs last arrived and anything that
  failed. If it says the first build is still running, results are incomplete.

What is not there: sessions an app deleted before this was installed, and
chats in web apps such as claude.ai and ChatGPT.

## Reading a line

```text
2026-11-10 14:22:08+00:00 assistant L1234: Running the staging migration first.
```

- The time is local, with its UTC offset. To filter by date, match the start
  of the line (`rg '^2026-11-1[0-7] .*refund'`); T3 file names carry no date.
- The role in `conversation/` is `user`, `assistant`, `reasoning`,
  `tool-call`, `working-folder`, `compaction` or `compaction-summary`. In
  `tool-output-and-context/` it is `tool-output` or `injected`.
- `L1234` is the line of the original record in the raw log. A record's lines
  can be in both folders; `rg ' L1234: ' <its file in each folder>` reads it
  whole, and `rg -C 20` reads around a hit.
- Secrets appear as `[secret]` and images as `[image]`.

## Who typed it

In Claude Code and Codex files, `user` is what a person typed. What the app
added in the user's name (system reminders, skill text, sub-agent
notifications) is `injected`, and a summary written at a compaction is
`compaction-summary`, so neither passes for the user's words. Two exceptions:
a message another agent sent into the session is still `user`, because the
app recorded it that way, and files written by an older version keep their
old labels until someone runs `bitter-lesson-agent-logs -reproject`.

T3 Code tells all of these apart. Its threads are in
`conversation/<machine>/t3/<project>/`, where `<project>` is the name of the
project's folder, so `conversation/*/t3/personal/` searches one project on
every machine. The user's
own messages are `@HUMAN_LABEL@`, text they quoted from an assistant is
`quoted-by-@HUMAN_LABEL@`, and messages other agents sent as the user are
`agent-as-user`. For what the user said, start there:

```sh
@T3_SEARCH_EXAMPLE@
```

Each T3 file opens with `R0:` lines naming the thread, its project
(`project`, `project-folder`) and its relations (`thread-id`,
`parent-thread-id`, `root-thread-id`, `delegated-from` and others). To walk a tree of sub-agents, search for a thread's id in those
lines.

## What returns nothing without an error

Each of these reads as "not found" when it is a mistake in the command:

- `rg -h` prints help. `-I` hides file names.
- `rg` with no path reads an empty input over ssh. Always give a path.
- `--glob '*/t3/*'` matches nothing: in a glob, `*` stops at `/`. Give the
  folder as the path, or use `--glob '**/t3/**'`.
- Over ssh the remote shell reads the command again. Quote patterns and globs.
- Your own session is in the logs, so your question matches itself.
@RAW_LOGS_SECTION@@EXTRA_NOTES@