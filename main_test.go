package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestIsTransientRawSyncError(t *testing.T) {
	root := "/srv/raw-logs"
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "missing raw session file",
			err:  &os.PathError{Op: "stat", Path: "/srv/raw-logs/host-a/claude-code-projects/a.jsonl", Err: syscall.ENOENT},
			want: true,
		},
		{
			name: "stale NFS handle on raw file",
			err:  &os.PathError{Op: "read", Path: "/srv/raw-logs/host-b/codex-sessions/a.jsonl", Err: syscall.ESTALE},
			want: true,
		},
		{
			name: "raw logs root itself missing must fail",
			err:  &os.PathError{Op: "lstat", Path: "/srv/raw-logs", Err: syscall.ENOENT},
			want: false,
		},
		{
			name: "prefix collision outside root must fail",
			err:  &os.PathError{Op: "stat", Path: "/srv/raw-logs-other/a.jsonl", Err: syscall.ENOENT},
			want: false,
		},
		{
			name: "projection destination error must fail",
			err:  &os.PathError{Op: "open", Path: "/var/lib/bitter-lesson-agent-logs/conversation/a.txt", Err: syscall.ENOENT},
			want: false,
		},
		{
			name: "permission denied on raw file must fail",
			err:  &os.PathError{Op: "open", Path: "/srv/raw-logs/host-a/a.jsonl", Err: syscall.EACCES},
			want: false,
		},
	}

	for _, tc := range cases {
		if got := isTransientRawSyncError(root, tc.err); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSkippedFileIsPickedUpOnNextRun(t *testing.T) {
	rawRoot := t.TempDir()
	projRoot := t.TempDir()
	sessionPath := filepath.Join(rawRoot, "host-a", "claude-code-projects", "proj", "session.jsonl")
	if err := os.MkdirAll(filepath.Dir(sessionPath), 0o755); err != nil {
		t.Fatal(err)
	}

	folders := projectionFolders{projectionRoot: projRoot}
	job := sessionProjectionJob{
		rawSessionPath:         sessionPath,
		rawRelativePath:        "host-a/claude-code-projects/proj/session.jsonl",
		relativeProjectionPath: filepath.Join("host-a", "claude-code-projects", "proj", "session"),
	}
	masker, err := newSecretMasker()
	if err != nil {
		t.Fatal(err)
	}

	// Simulate file vanishing mid-sync between WalkDir and worker Stat.
	updated, err := projectSession(folders, job, masker)
	if updated {
		t.Fatalf("expected updated=false when file vanished")
	}
	if !isTransientRawSyncError(rawRoot, err) {
		t.Fatalf("expected transient sync error, got %v", err)
	}
	if _, statErr := os.Stat(folders.statePath(job.relativeProjectionPath)); !os.IsNotExist(statErr) {
		t.Fatalf("expected state file not to be written on skipped run, stat err=%v", statErr)
	}

	// Next run: synced file is back and must be projected.
	record := `{"type":"user","timestamp":"2026-12-02T12:00:00Z","message":{"role":"user","content":"hello from next run"}}` + "\n"
	if err := os.WriteFile(sessionPath, []byte(record), 0o644); err != nil {
		t.Fatal(err)
	}
	updated, err = projectSession(folders, job, masker)
	if err != nil {
		t.Fatalf("next run failed: %v", err)
	}
	if !updated {
		t.Fatalf("expected next run to project the previously skipped file")
	}
	projected, err := os.ReadFile(folders.conversationPath(job.relativeProjectionPath))
	if err != nil {
		t.Fatalf("read projected file: %v", err)
	}
	if len(projected) == 0 {
		t.Fatalf("expected non-empty projected conversation")
	}
}
