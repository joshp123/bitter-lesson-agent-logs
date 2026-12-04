#!/usr/bin/env bash
# Ships this machine's raw AI agent logs to <dest>/<machine>/, byte for byte.
#
#   bitter-lesson-agent-logs-ship       each agent app's session folder
#   bitter-lesson-agent-logs-ship t3    T3 Code's threads and messages
#
# No --delete: a log removed on this machine stays in the archive.
set -euo pipefail
# The archive's files are never readable by other users, nor writable by the
# group: folders 0750 and files 0640 at most. GNU rsync, told not to copy the
# apps' own permissions, gives new files this umask (on a remote host too,
# through --rsync-path). macOS's own rsync (openrsync) copies the apps'
# permissions whatever it is told, so with it a local archive is corrected
# after each run.
umask 027

mode=${1:-sessions}
case "$mode" in
  sessions|t3) ;;
  *) echo "usage: bitter-lesson-agent-logs-ship [t3]" >&2; exit 2 ;;
esac
t3_database="${BITTER_LESSON_AGENT_LOGS_T3_DB:-$HOME/.t3/userdata/statev2.sqlite}"
[ "$mode" = sessions ] || [ -f "$t3_database" ] || exit 0

dest="${BITTER_LESSON_AGENT_LOGS_DEST:?set BITTER_LESSON_AGENT_LOGS_DEST to a local directory or user@host:/path}"
default_machine() {
  # On macOS the network can rename the host; the local host name stays put.
  { [ -x /usr/sbin/scutil ] && /usr/sbin/scutil --get LocalHostName 2>/dev/null; } || uname -n | cut -d. -f1
}
machine="${BITTER_LESSON_AGENT_LOGS_MACHINE:-$(default_machine)}"
ssh_rsh="${BITTER_LESSON_AGENT_LOGS_SSH_RSH:-ssh -o BatchMode=yes -o ConnectTimeout=10}"
destination="${dest%/}/${machine}"

rsync_args=(--archive --no-perms)
if rsync --help 2>&1 | grep -q -- '--protect-args'; then
  rsync_args+=(--protect-args)
fi
is_remote=0
case "$dest" in
  *:*)
    is_remote=1
    # The rsync on the other end, started through the remote shell, first
    # makes the machine's folder (rsync itself makes only the last folder of a
    # path) and gives new files the archive's umask. macOS's own rsync splits
    # this command at spaces, so with it the remote path must have none.
    remote_folder=${destination#*:}
    case "$remote_folder" in \~/*) remote_folder=${remote_folder#\~/} ;; esac
    remote_folder=$(printf '%s' "$remote_folder" | sed "s/'/'\\\\''/g")
    rsync_args+=("--rsh=$ssh_rsh" "--rsync-path=umask 027 && mkdir -p '$remote_folder' && rsync")
    ;;
  *) mkdir -p "$destination" ;;
esac

ship_folder() {
  [ -d "$1" ] || return 0
  # --no-links: the links in these folders point outside them, and following
  # them can make macOS ask for removable-drive access. --quiet stops a line
  # for every skipped link; errors are still logged.
  rsync "${rsync_args[@]}" --no-links --quiet "$1/" "$destination/$2/"
}

ship_sessions() {
  ship_folder "$HOME/.claude/projects" claude-code-projects
  ship_folder "$HOME/.codex/sessions" codex-sessions
  ship_folder "$HOME/.codex/archived_sessions" codex-archived-sessions
  ship_folder "$HOME/.pi/agent/sessions" pi-sessions
  if [ "$(uname -s)" = Darwin ]; then
    ship_folder "$HOME/Library/Application Support/Claude/local-agent-mode-sessions" claude-desktop-local-agent-mode-sessions
    ship_folder "$HOME/Library/Application Support/Claude/claude-code-sessions" claude-desktop-claude-code-sessions
  fi
  # More folders, one name=/path per line.
  while IFS='=' read -r name path; do
    if [ -n "$name" ] && [ -n "$path" ]; then
      ship_folder "$path" "$name"
    fi
  done <<< "${BITTER_LESSON_AGENT_LOGS_EXTRA_SOURCES:-}"
  if [ "$is_remote" -eq 0 ] && rsync --version 2>&1 | grep -q openrsync; then
    find "$destination" \( -perm -004 -o -perm -002 -o -perm -001 -o -perm -020 \) -exec chmod g-w,o-rwx {} +
  fi
}

# T3's statev2 orchestration_v2_projection_* tables, and its projects' names
# and folders (projection_projects), as a small SQLite copy.
# The copy is kept on this machine and merged into on every run: rows T3 adds
# or changes are written into it, and rows T3 deletes stay, so the archive
# only ever gains threads and messages. The umask creates it 0640, so the
# archive's copy is never readable by other users, whichever rsync copies it.
ship_t3() {
  local copy="${BITTER_LESSON_AGENT_LOGS_T3_COPY:-${XDG_STATE_HOME:-$HOME/.local/state}/bitter-lesson-agent-logs/t3-threads-and-messages.sqlite}"
  local archived_copy="$destination/t3-threads-and-messages.sqlite"
  local expected_schema="select count(*) from sqlite_master where type='table' and name in ('orchestration_v2_projection_threads','orchestration_v2_projection_messages');
select count(*) from pragma_table_info('orchestration_v2_projection_messages') where name = 'message_id';"
  if [ "$(sqlite3 "$t3_database" "$expected_schema" | tr '\n' ' ')" != "2 1 " ]; then
    echo "bitter-lesson-agent-logs-ship: T3 schema mismatch in $t3_database (expected orchestration_v2_projection_threads and orchestration_v2_projection_messages with message_id)" >&2
    exit 1
  fi

  local copy_folder
  copy_folder="$(dirname "$copy")"
  mkdir -p "$copy_folder"
  if [ ! -f "$copy" ]; then
    # Without a copy here, carry on from the archive's, so that losing this
    # machine's copy loses nothing. rsync exits 23 when there is none yet. It
    # copies into the folder: given a file name, macOS's rsync makes a folder
    # of that name when there is nothing to copy.
    local pull_status=0
    rsync "${rsync_args[@]}" "$archived_copy" "$copy_folder/" || pull_status=$?
    if [ "$pull_status" -ne 0 ] && [ "$pull_status" -ne 23 ]; then
      echo "bitter-lesson-agent-logs-ship: could not read the archive's copy at $archived_copy (rsync exit $pull_status)" >&2
      exit 1
    fi
    local pulled
    pulled="$copy_folder/$(basename "$archived_copy")"
    if [ "$pulled" != "$copy" ] && [ -f "$pulled" ]; then
      mv "$pulled" "$copy"
    fi
  fi
  # A copy written before the shipper kept T3's message ids cannot be merged
  # into by id; it held only what T3 had then, so start again from T3.
  if [ -f "$copy" ] && [ "$(sqlite3 "$copy" "select count(*) from pragma_table_info('orchestration_v2_projection_messages') where name = 'message_id';")" != "1" ]; then
    rm "$copy"
  fi

  local escaped_db="${t3_database//\'/\'\'}"
  # T3's id for this install, which other machines' threads use in delegatedFrom.
  local environment_id="" environment_id_file
  environment_id_file="$(dirname "$t3_database")/environment-id"
  if [ -f "$environment_id_file" ]; then
    environment_id="$(tr -d '[:space:]' < "$environment_id_file")"
  fi
  local escaped_environment_id="${environment_id//\'/\'\'}"
  # Projects, when this T3 has them, so thread files can sit in project folders.
  local projects_sql=""
  if [ "$(sqlite3 "$t3_database" "select count(*) from sqlite_master where type='table' and name='projection_projects'")" = 1 ]; then
    projects_sql="insert into projection_projects (project_id, title, workspace_root)
  select project_id, title, workspace_root from t3.projection_projects where true
  on conflict (project_id) do update set title = excluded.title, workspace_root = excluded.workspace_root
  where title is not excluded.title or workspace_root is not excluded.workspace_root;"
  fi
  # Rows are written only when they are new or changed, so a run with nothing
  # new leaves the copy's bytes alone.
  sqlite3 "$copy" <<SQL
.timeout 30000
attach database '$escaped_db' as t3;
begin;
create table if not exists orchestration_v2_projection_threads (
  thread_id text primary key, payload_json text);
create table if not exists orchestration_v2_projection_messages (
  message_id text primary key, message_rowid_in_t3_database integer,
  thread_id text, role text, created_at text, payload_json text);
create table if not exists t3_environment (environment_id text);
create table if not exists projection_projects (
  project_id text primary key, title text, workspace_root text);
insert into orchestration_v2_projection_threads (thread_id, payload_json)
  select thread_id, payload_json from t3.orchestration_v2_projection_threads where true
  on conflict (thread_id) do update set payload_json = excluded.payload_json
  where payload_json is not excluded.payload_json;
insert into orchestration_v2_projection_messages
  (message_id, message_rowid_in_t3_database, thread_id, role, created_at, payload_json)
  select message_id, rowid, thread_id, role, created_at, payload_json
  from t3.orchestration_v2_projection_messages where true
  on conflict (message_id) do update set
    message_rowid_in_t3_database = excluded.message_rowid_in_t3_database,
    thread_id = excluded.thread_id, role = excluded.role,
    created_at = excluded.created_at, payload_json = excluded.payload_json
  where message_rowid_in_t3_database is not excluded.message_rowid_in_t3_database
    or thread_id is not excluded.thread_id or role is not excluded.role
    or created_at is not excluded.created_at or payload_json is not excluded.payload_json;
$projects_sql
delete from t3_environment where '$escaped_environment_id' != '' and environment_id != '$escaped_environment_id';
insert into t3_environment select '$escaped_environment_id'
  where '$escaped_environment_id' != '' and not exists (select 1 from t3_environment);
commit;
SQL

  rsync "${rsync_args[@]}" "$copy" "$archived_copy"
}

"ship_$mode"
