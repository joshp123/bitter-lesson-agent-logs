package main

import (
	"database/sql"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const testEnvironmentID = "00000000-0000-4000-8000-00000000000a"

// runShipper runs the shipper as its timer would ("sessions" or "t3"), with a scratch HOME unless environment sets one.
func runShipper(t *testing.T, mode string, environment ...string) {
	t.Helper()
	for _, tool := range []string{"bash", "rsync", "sqlite3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s not found: the shipper tests run the real scripts (use nix develop)", tool)
		}
	}
	command := exec.Command("bash", "scripts/ship.sh", mode)
	// A later HOME in environment replaces this one.
	command.Env = append(os.Environ(), "HOME="+t.TempDir())
	command.Env = append(command.Env, environment...)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("ship.sh %s: %v\n%s", mode, err, output)
	}
}

// newT3Source builds a T3 database from testdata/t3.sql, with T3's
// environment-id file beside it.
func newT3Source(t *testing.T) string {
	t.Helper()
	folder := t.TempDir()
	path := filepath.Join(folder, "statev2.sqlite")
	statements, err := os.ReadFile("testdata/t3.sql")
	if err != nil {
		t.Fatal(err)
	}
	execSQL(t, path, string(statements))
	if err := os.WriteFile(filepath.Join(folder, "environment-id"), []byte(testEnvironmentID+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func execSQL(t *testing.T, path, statements string) {
	t.Helper()
	database, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Exec(statements); err != nil {
		t.Fatal(err)
	}
}

// shipT3 runs the T3 shipper and says whether it wrote this machine's copy.
func shipT3(t *testing.T, source, rawRoot, copyPath string) (wroteCopy bool) {
	t.Helper()
	before, _ := os.Stat(copyPath)
	runShipper(t, "t3", "BITTER_LESSON_AGENT_LOGS_T3_DB="+source, "BITTER_LESSON_AGENT_LOGS_DEST="+rawRoot,
		"BITTER_LESSON_AGENT_LOGS_MACHINE=host-a", "BITTER_LESSON_AGENT_LOGS_T3_COPY="+copyPath)
	after, err := os.Stat(copyPath)
	if err != nil {
		t.Fatal(err)
	}
	// Runs are minutes apart, but rsync and the projector tell versions of a
	// file apart by size and modification time, to the second: date both
	// copies further back each run, as if the next run came much later.
	shippedAt = shippedAt.Add(time.Minute)
	for _, path := range []string{copyPath, filepath.Join(rawRoot, "host-a", t3DatabaseFileName)} {
		if err := os.Chtimes(path, shippedAt, shippedAt); err != nil {
			t.Fatal(err)
		}
	}
	return before == nil || !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size()
}

var shippedAt = time.Now().Add(-24 * time.Hour)

func countRows(t *testing.T, path, table string) int {
	t.Helper()
	database, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	var count int
	if err := database.QueryRow("select count(*) from " + table).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// nothingReadableByOthers fails for any file or folder under root that a
// user outside its group can read, or that its group can write.
func nothingReadableByOthers(t *testing.T, root string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().Perm()&0o027 != 0 {
			t.Errorf("%s is %v", path, info.Mode().Perm())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Threads and messages deleted in T3 stay in the archive and in the
// projection; changed messages are updated.
func TestShippedT3HistoryOnlyGrows(t *testing.T) {
	masker := testMasker(t)
	source := newT3Source(t)
	rawRoot, projectionRoot := t.TempDir(), t.TempDir()
	copyPath := filepath.Join(t.TempDir(), "state", "t3-threads-and-messages.sqlite")
	archived := filepath.Join(rawRoot, "host-a", t3DatabaseFileName)
	folders := projectionFolders{projectionRoot: projectionRoot}
	threadFile := func(threadID string) string {
		content, err := os.ReadFile(filepath.Join(projectionRoot, conversationFolderName, "host-a", "t3", "shop", threadID+".txt"))
		if err != nil {
			t.Fatal(err)
		}
		return string(content)
	}
	project := func() {
		t.Helper()
		if _, err := projectT3IfChanged(folders, "host-a", archived, masker); err != nil {
			t.Fatal(err)
		}
	}

	shipT3(t, source, rawRoot, copyPath)
	project()
	if shipT3(t, source, rawRoot, copyPath) {
		t.Error("a run with nothing new in T3 rewrote the copy")
	}

	execSQL(t, source, `delete from orchestration_v2_projection_threads where thread_id = 'thread-fork-5';
		delete from orchestration_v2_projection_messages where thread_id = 'thread-fork-5';
		update orchestration_v2_projection_messages set payload_json = replace(payload_json, 'today', 'tomorrow') where message_id = 'message-1';`)
	shipT3(t, source, rawRoot, copyPath)
	project()
	if threads, messages := countRows(t, archived, "orchestration_v2_projection_threads"), countRows(t, archived, "orchestration_v2_projection_messages"); threads != 5 || messages != 10 {
		t.Errorf("archive's copy has %d threads and %d messages, want all 5 and 10", threads, messages)
	}
	if !strings.Contains(threadFile("thread-fork-5"), " human R10: Make it shorter.\n") {
		t.Errorf("deleted thread's file lost its messages:\n%s", threadFile("thread-fork-5"))
	}
	if !strings.Contains(threadFile("thread-parent-1"), "Ship the release notes tomorrow.") {
		t.Errorf("changed message not updated:\n%s", threadFile("thread-parent-1"))
	}

	// This machine's copy is lost: the next run carries on from the archive's.
	if err := os.Remove(copyPath); err != nil {
		t.Fatal(err)
	}
	execSQL(t, source, `delete from orchestration_v2_projection_messages where thread_id = 'thread-review-4';`)
	shipT3(t, source, rawRoot, copyPath)
	if messages := countRows(t, archived, "orchestration_v2_projection_messages"); messages != 10 {
		t.Errorf("after losing the local copy the archive has %d messages, want 10", messages)
	}

	// The projector never removes a thread's file, whatever the copy holds.
	execSQL(t, archived, `delete from orchestration_v2_projection_messages where thread_id = 'thread-sub-3';`)
	folders.reproject = true
	project()
	if !strings.Contains(threadFile("thread-sub-3"), "Seven pull requests.") {
		t.Error("the projector removed or emptied a thread file missing from the copy")
	}

	nothingReadableByOthers(t, filepath.Dir(copyPath))
	nothingReadableByOthers(t, filepath.Join(rawRoot, "host-a"))
}

// T3 threads sit in their project's folder, named after the project's
// workspace folder. A project that moves takes its threads along, and the
// flat thread files of earlier versions move into project folders.
func TestT3ThreadsFollowTheirProject(t *testing.T) {
	masker := testMasker(t)
	source := newT3Source(t)
	rawRoot, projectionRoot := t.TempDir(), t.TempDir()
	copyPath := filepath.Join(t.TempDir(), "t3-copy.sqlite")
	archived := filepath.Join(rawRoot, "host-a", t3DatabaseFileName)
	folders := projectionFolders{projectionRoot: projectionRoot}
	t3Folder := filepath.Join(projectionRoot, conversationFolderName, "host-a", "t3")
	files := func() []string {
		t.Helper()
		var found []string
		filepath.WalkDir(t3Folder, func(path string, entry fs.DirEntry, err error) error {
			if err == nil && !entry.IsDir() {
				relative, _ := filepath.Rel(t3Folder, path)
				found = append(found, relative)
			}
			return err
		})
		return found
	}
	project := func() {
		t.Helper()
		if _, err := projectT3IfChanged(folders, "host-a", archived, masker); err != nil {
			t.Fatal(err)
		}
	}
	expectFiles := func(want ...string) {
		t.Helper()
		if got := files(); !slices.Equal(got, want) {
			t.Errorf("thread files %v, want %v", got, want)
		}
	}

	// An earlier version's flat files: one for a thread T3 still has, one
	// for a thread it has deleted.
	for _, name := range []string{"thread-parent-1.txt", "thread-gone-9.txt"} {
		if err := os.MkdirAll(t3Folder, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(t3Folder, name), []byte("flat\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	shipT3(t, source, rawRoot, copyPath)
	project()
	expectFiles("release-docs/thread-child-2.txt", "shop/thread-fork-5.txt", "shop/thread-parent-1.txt",
		"shop/thread-review-4.txt", "shop/thread-sub-3.txt", "unknown-project/thread-gone-9.txt")
	parent, _ := os.ReadFile(filepath.Join(t3Folder, "shop", "thread-parent-1.txt"))
	for _, header := range []string{" project R0: Shop\n", " project-folder R0: /work/shop\n", " human R1: Ship the release notes today.\n"} {
		if !strings.Contains(string(parent), header) {
			t.Errorf("no %q in:\n%s", header, parent)
		}
	}

	// Renamed in T3: the header changes, the folder does not.
	execSQL(t, source, `update projection_projects set title = 'Storefront' where project_id = 'project-shop'`)
	shipT3(t, source, rawRoot, copyPath)
	project()
	parent, _ = os.ReadFile(filepath.Join(t3Folder, "shop", "thread-parent-1.txt"))
	if !strings.Contains(string(parent), " project R0: Storefront\n") {
		t.Errorf("renamed project's header:\n%s", parent)
	}

	// Moved to another folder: its threads move, and nothing is left behind.
	execSQL(t, source, `update projection_projects set workspace_root = '/work/storefront' where project_id = 'project-shop'`)
	shipT3(t, source, rawRoot, copyPath)
	project()
	expectFiles("release-docs/thread-child-2.txt", "storefront/thread-fork-5.txt", "storefront/thread-parent-1.txt",
		"storefront/thread-review-4.txt", "storefront/thread-sub-3.txt", "unknown-project/thread-gone-9.txt")

	// A copy from an older shipper, without projects, moves nothing.
	execSQL(t, archived, `drop table projection_projects`)
	folders.reproject = true
	project()
	expectFiles("release-docs/thread-child-2.txt", "storefront/thread-fork-5.txt", "storefront/thread-parent-1.txt",
		"storefront/thread-review-4.txt", "storefront/thread-sub-3.txt", "unknown-project/thread-gone-9.txt")
}

// newHomeWithASession makes a home folder holding one Codex session, with
// the permissive modes the apps give their files.
func newHomeWithASession(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	session := filepath.Join(home, ".codex", "sessions", "2026", "12", "01", "rollout-a.jsonl")
	if err := os.MkdirAll(filepath.Dir(session), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(session, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for path := session; path != home; path = filepath.Dir(path) {
		mode := os.FileMode(0o755)
		if path == session {
			mode = 0o644
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

const shippedSession = "codex-sessions/2026/12/01/rollout-a.jsonl"

// The archive keeps the apps' files but never their permissive modes.
func TestShippedSessionsAreNotReadableByOthers(t *testing.T) {
	rawRoot := t.TempDir()
	runShipper(t, "sessions", "BITTER_LESSON_AGENT_LOGS_DEST="+rawRoot, "BITTER_LESSON_AGENT_LOGS_MACHINE=host-a",
		"HOME="+newHomeWithASession(t))
	if _, err := os.Stat(filepath.Join(rawRoot, "host-a", shippedSession)); err != nil {
		t.Fatal(err)
	}
	nothingReadableByOthers(t, filepath.Join(rawRoot, "host-a"))
}

// The first shipment to a remote host works when neither the archive's
// folder nor the machine's folder in it exists yet. The remote host is this
// one, reached through a stand-in for ssh that runs the command it is given.
func TestFirstShipmentToAFreshRemote(t *testing.T) {
	fakeSSH := filepath.Join(t.TempDir(), "ssh")
	if err := os.WriteFile(fakeSSH, []byte("#!/bin/sh\nshift\numask 022\nexec sh -c \"$*\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "agent-logs", "raw")
	remote := []string{"BITTER_LESSON_AGENT_LOGS_DEST=log-host:" + archive, "BITTER_LESSON_AGENT_LOGS_MACHINE=host-a", "BITTER_LESSON_AGENT_LOGS_SSH_RSH=" + fakeSSH}

	runShipper(t, "sessions", append(remote, "HOME="+newHomeWithASession(t))...)
	runShipper(t, "t3", append(remote, "BITTER_LESSON_AGENT_LOGS_T3_DB="+newT3Source(t),
		"BITTER_LESSON_AGENT_LOGS_T3_COPY="+filepath.Join(t.TempDir(), "t3-copy.sqlite"))...)
	if _, err := os.Stat(filepath.Join(archive, "host-a", shippedSession)); err != nil {
		t.Fatal(err)
	}
	if messages := countRows(t, filepath.Join(archive, "host-a", t3DatabaseFileName), "orchestration_v2_projection_messages"); messages != 10 {
		t.Errorf("remote T3 copy has %d messages, want 10", messages)
	}
	// macOS's own rsync as the receiving end keeps the apps' modes; the README
	// says to keep the destination folder private for it.
	version, _ := exec.Command("rsync", "--version").CombinedOutput()
	if !strings.Contains(string(version), "openrsync") {
		nothingReadableByOthers(t, filepath.Join(archive, "host-a"))
	}
}
