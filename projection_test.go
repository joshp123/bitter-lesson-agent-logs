package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	logsv1 "github.com/joshp123/bitter-lesson-agent-logs/gen/bitter_lesson_agent_logs/v1"
)

const (
	claudeFixture = "testdata/raw/host-a/claude-code-projects/-work-demo/s1.jsonl"
	codexFixture  = "testdata/raw/host-a/codex-sessions/2026/12/01/rollout-a.jsonl"
)

func testMasker(t *testing.T) *secretMasker {
	t.Helper()
	masker, err := newSecretMasker()
	if err != nil {
		t.Fatal(err)
	}
	return masker
}

// sessionUnderTest is one raw session file and its projection, in temporary folders.
type sessionUnderTest struct {
	folders projectionFolders
	job     sessionProjectionJob
}

func newSessionUnderTest(t *testing.T, name string) sessionUnderTest {
	rawRoot := t.TempDir()
	return sessionUnderTest{
		folders: projectionFolders{projectionRoot: t.TempDir()},
		job: sessionProjectionJob{
			rawSessionPath:         filepath.Join(rawRoot, "host-a", "codex-sessions", name+".jsonl"),
			rawRelativePath:        "host-a/codex-sessions/" + name + ".jsonl",
			relativeProjectionPath: filepath.Join("host-a", "codex-sessions", name),
		},
	}
}

func (s sessionUnderTest) writeRaw(t *testing.T, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(s.job.rawSessionPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.job.rawSessionPath, content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func (s sessionUnderTest) project(t *testing.T, masker *secretMasker) bool {
	t.Helper()
	updated, err := projectSession(s.folders, s.job, masker)
	if err != nil {
		t.Fatal(err)
	}
	return updated
}

// output returns the session's two projection files.
func (s sessionUnderTest) output(t *testing.T) (string, string) {
	t.Helper()
	read := func(path string) string {
		content, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(content)
	}
	return read(s.folders.conversationPath(s.job.relativeProjectionPath)), read(s.folders.toolOutputAndContextPath(s.job.relativeProjectionPath))
}

var rawLineNumber = regexp.MustCompile(` L(\d+): `)

// linesAround keeps the lines of projection text whose raw line is above k
// (after is true) or at most k (after is false).
func linesAround(t *testing.T, text string, k uint32, after bool) string {
	t.Helper()
	var kept strings.Builder
	for _, line := range strings.SplitAfter(text, "\n") {
		if line == "" {
			continue
		}
		match := rawLineNumber.FindStringSubmatch(line)
		if match == nil {
			t.Fatalf("no raw line number in %q", line)
		}
		number, _ := strconv.ParseUint(match[1], 10, 32)
		if (uint32(number) > k) == after {
			kept.WriteString(line)
		}
	}
	return kept.String()
}

// changeRules stands in for a new version of this program: it changes how
// records become lines, and the test's cleanup restores the rules.
func changeRules(t *testing.T) {
	t.Helper()
	// Assistant messages are now labelled "agent".
	roleNamedDifferentlyByApp["assistant"] = "agent"
	// Tool output moves from tool-output-and-context into the conversation.
	rolesInTheConversationFolder["tool-output"] = true
	// Tool names and reasoning summaries are dropped: records give fewer lines.
	keysSkippedAtAnyDepth["name"] = true
	keysSkippedAtAnyDepth["summary"] = true
	t.Cleanup(func() {
		delete(roleNamedDifferentlyByApp, "assistant")
		delete(rolesInTheConversationFolder, "tool-output")
		delete(keysSkippedAtAnyDepth, "name")
		delete(keysSkippedAtAnyDepth, "summary")
	})
}

func rawLines(t *testing.T, path string) [][]byte {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.SplitAfter(content, []byte("\n"))
}

// An append after a new program version must resume at the raw position the
// last run reached: the old lines stay exactly as the old version wrote them,
// and every later record appears once, as the new version writes it.
func TestAppendAcrossARulesChangeResumesAtTheRawPosition(t *testing.T) {
	masker := testMasker(t)
	lines := rawLines(t, codexFixture)
	full := bytes.Join(lines, nil)
	// Run 1 sees eight complete records (the Codex progress event for the
	// assistant's answer is the last) and half of the ninth (its response item).
	const k = 8
	prefix := append(bytes.Join(lines[:k], nil), lines[k][:len(lines[k])/2]...)

	appended := newSessionUnderTest(t, "rollout")
	appended.writeRaw(t, prefix)
	appended.project(t, masker)
	oldConversation, oldContext := appended.output(t)

	changeRules(t)
	appended.writeRaw(t, full)
	if !appended.project(t, masker) {
		t.Fatal("expected the append to write new lines")
	}
	gotConversation, gotContext := appended.output(t)

	// Expected: the old rules' lines for records 1..k, then a full rebuild
	// under the new rules, filtered to records after k. Under the new rules
	// the progress event in record 8 still cancels its response item in
	// record 9, and the compaction in record 10 still replays earlier text.
	rebuilt := newSessionUnderTest(t, "rollout")
	rebuilt.writeRaw(t, full)
	rebuilt.project(t, masker)
	newConversation, newContext := rebuilt.output(t)

	wantConversation := oldConversation + linesAround(t, newConversation, k, true)
	wantContext := oldContext + linesAround(t, newContext, k, true)
	if gotConversation != wantConversation {
		t.Errorf("conversation after append:\n%s\nwant:\n%s", gotConversation, wantConversation)
	}
	if gotContext != wantContext {
		t.Errorf("tool-output-and-context after append:\n%s\nwant:\n%s", gotContext, wantContext)
	}
	if linesAround(t, gotConversation, k, false) != oldConversation {
		t.Error("the append changed lines an earlier run wrote")
	}
	// The response item of record 9 duplicates record 8's progress event, and
	// the compaction in record 10 only replays earlier text: it leaves its marker.
	if strings.Contains(gotConversation, " L9: ") || strings.Count(gotConversation, " L10: ") != 1 || !strings.Contains(gotConversation, " compaction L10: [compaction]\n") {
		t.Errorf("records 9 and 10 should be dropped as copies of earlier text, record 10 leaving its marker:\n%s", gotConversation)
	}
	// "agent" is not a conversation role, so record 15 now lands in tool-output-and-context.
	if !strings.Contains(gotContext, " agent L15: ") {
		t.Errorf("record 15 should use the new rules:\n%s", gotContext)
	}
	// Sanity: the rules change really did change the output.
	if oldConversation == linesAround(t, newConversation, k, false) {
		t.Fatal("changeRules did not change the projection; the test proves nothing")
	}
}

// A new program version, with state files written by the old one, rebuilds nothing.
func TestNewProgramVersionRebuildsNothing(t *testing.T) {
	masker := testMasker(t)
	session := newSessionUnderTest(t, "rollout")
	content, err := os.ReadFile(codexFixture)
	if err != nil {
		t.Fatal(err)
	}
	session.writeRaw(t, content)
	session.project(t, masker)
	// The state as today's production binary writes it, with its rules hash.
	statePath := session.folders.statePath(session.job.relativeProjectionPath)
	var state map[string]any
	stateBytes, _ := os.ReadFile(statePath)
	decoder := json.NewDecoder(bytes.NewReader(stateBytes))
	decoder.UseNumber()
	if err := decoder.Decode(&state); err != nil {
		t.Fatal(err)
	}
	state["projection_rules_hash"] = "hash-of-the-old-binary"
	stateBytes, _ = json.Marshal(state)
	os.WriteFile(statePath, stateBytes, 0o644)
	beforeConversation, beforeContext := session.output(t)

	changeRules(t)
	if session.project(t, masker) {
		t.Fatal("a new program version rebuilt an unchanged session")
	}
	afterConversation, afterContext := session.output(t)
	if afterConversation != beforeConversation || afterContext != beforeContext {
		t.Fatal("projection changed without new raw data")
	}
	if after, _ := os.ReadFile(statePath); !bytes.Equal(after, stateBytes) {
		t.Fatal("state file was rewritten")
	}

	session.folders.reproject = true
	if !session.project(t, masker) {
		t.Fatal("-reproject did not rebuild")
	}
	rebuilt := newSessionUnderTest(t, "rollout")
	rebuilt.writeRaw(t, content)
	rebuilt.project(t, masker)
	gotConversation, gotContext := session.output(t)
	wantConversation, wantContext := rebuilt.output(t)
	if gotConversation != wantConversation || gotContext != wantContext {
		t.Fatal("-reproject output differs from a fresh build under the new rules")
	}
}

// Raw data that is not a plain append still forces a rebuild.
func TestRawChangesThatForceARebuild(t *testing.T) {
	masker := testMasker(t)
	full, err := os.ReadFile(codexFixture)
	if err != nil {
		t.Fatal(err)
	}
	lines := rawLines(t, codexFixture)
	expectRebuildOf := func(t *testing.T, session sessionUnderTest, content []byte) {
		t.Helper()
		session.project(t, masker)
		fresh := newSessionUnderTest(t, "rollout")
		fresh.job.rawSessionPath = filepath.Join(filepath.Dir(fresh.job.rawSessionPath), filepath.Base(session.job.rawSessionPath))
		fresh.job.rawRelativePath = session.job.rawRelativePath
		fresh.writeRaw(t, content)
		fresh.project(t, masker)
		gotConversation, gotContext := session.output(t)
		wantConversation, wantContext := fresh.output(t)
		if gotConversation != wantConversation || gotContext != wantContext {
			t.Errorf("got:\n%s%s\nwant a rebuild:\n%s%s", gotConversation, gotContext, wantConversation, wantContext)
		}
	}

	t.Run("shrunk", func(t *testing.T) {
		session := newSessionUnderTest(t, "rollout")
		session.writeRaw(t, full)
		session.project(t, masker)
		shorter := bytes.Join(lines[:5], nil)
		session.writeRaw(t, shorter)
		expectRebuildOf(t, session, shorter)
	})
	t.Run("rewritten at the same size", func(t *testing.T) {
		session := newSessionUnderTest(t, "rollout")
		session.writeRaw(t, full)
		session.project(t, masker)
		rewritten := bytes.Replace(full, []byte("Why is checkout slow?"), []byte("Why is checkout late?"), -1)
		session.writeRaw(t, rewritten)
		expectRebuildOf(t, session, rewritten)
	})
	t.Run("compressed by Codex", func(t *testing.T) {
		session := newSessionUnderTest(t, "rollout")
		session.writeRaw(t, bytes.Join(lines[:5], nil))
		session.project(t, masker)
		var compressed bytes.Buffer
		encoder, _ := zstd.NewWriter(&compressed)
		encoder.Write(full)
		encoder.Close()
		session.job.rawSessionPath += ".zst"
		session.job.rawRelativePath += ".zst"
		session.writeRaw(t, compressed.Bytes())
		expectRebuildOf(t, session, compressed.Bytes())
	})
}

func TestLinesRenderInTheSearchedFormat(t *testing.T) {
	for _, c := range []struct {
		line *logsv1.ProjectedLine
		want string
	}{
		{sessionLine("2026-12-01 11:00:00+01:00", "assistant", 12, "Checkout spends 110 ms: L3: in tax"), "2026-12-01 11:00:00+01:00 assistant L12: Checkout spends 110 ms: L3: in tax\n"},
		{sessionLine("", "user", 1, "a line before the session's first timestamp"), " user L1: a line before the session's first timestamp\n"},
		{t3Line("not-a-time", "assistant", 5, "Changelog written."), "not-a-time assistant R5: Changelog written.\n"},
		{t3Line("2026-12-01 10:00:01+01:00", "thread-title", 0, "Release\nnotes"), "2026-12-01 10:00:01+01:00 thread-title R0: Release\n2026-12-01 10:00:01+01:00 thread-title R0: notes\n"},
	} {
		var rendered strings.Builder
		writeLine(&rendered, c.line)
		if rendered.String() != c.want {
			t.Errorf("rendered %q, want %q", rendered.String(), c.want)
		}
	}
}

// buildFixtureProjection projects testdata/raw plus the shipper's copy of a
// T3 database built from testdata/t3.sql, as one routine run of the program would.
func buildFixtureProjection(t *testing.T, masker *secretMasker) (string, string) {
	t.Helper()
	rawRoot, projectionRoot := t.TempDir(), t.TempDir()
	if err := os.CopyFS(rawRoot, os.DirFS("testdata/raw")); err != nil {
		t.Fatal(err)
	}
	shipT3(t, newT3Source(t), rawRoot, filepath.Join(t.TempDir(), "t3-copy.sqlite"))
	inventory, err := takeRawLogInventory(rawRoot)
	if err != nil {
		t.Fatal(err)
	}
	folders := projectionFolders{projectionRoot: projectionRoot}
	for _, job := range inventory.sessionJobs {
		if _, err := projectSession(folders, job, masker); err != nil {
			t.Fatal(err)
		}
	}
	for _, copied := range inventory.copiedFiles {
		if _, err := projectCopiedFile(folders, copied, masker); err != nil {
			t.Fatal(err)
		}
	}
	for machine, databasePath := range inventory.t3DatabaseByMachine {
		if _, err := projectT3IfChanged(folders, machine, databasePath, masker); err != nil {
			t.Fatal(err)
		}
	}
	return rawRoot, projectionRoot
}

// Every line lands in the right file and folder with the right label, and T3
// threads carry their lineage in header lines.
func TestFixtureProjection(t *testing.T) {
	_, projectionRoot := buildFixtureProjection(t, testMasker(t))
	read := func(folder, path string) string {
		t.Helper()
		content, err := os.ReadFile(filepath.Join(projectionRoot, folder, "host-a", path))
		if err != nil {
			t.Fatal(err)
		}
		return string(content)
	}
	const conversation, context = conversationFolderName, toolOutputAndContextFolderName
	expect := func(folder, path string, pattern string) {
		t.Helper()
		if text := read(folder, path); !regexp.MustCompile(`(?m)` + pattern).MatchString(text) {
			t.Errorf("%s/%s has no line matching %s:\n%s", folder, path, pattern, text)
		}
	}
	const claude, codex = "claude-code-projects/-work-demo/s1.txt", "codex-sessions/2026/12/01/rollout-a.txt"

	// Only typed input is "user"; the rest carries the app's own label.
	expect(conversation, claude, ` compaction-summary L\d+: This session is being continued`)
	expect(context, claude, ` injected L\d+: \[Image: original`)
	expect(context, claude, ` injected L\d+: <task-notification>`)
	expect(context, claude, ` injected L\d+: \[SYSTEM NOTIFICATION`)
	expect(conversation, claude, ` user L\d+: Now update the changelog`)
	expect(context, codex, ` injected L\d+: # AGENTS\.md instructions`)
	expect(context, codex, ` injected L\d+: <environment_context>`)
	expect(conversation, codex, ` user L\d+: Cache it per region\.`)
	expect(conversation, codex, ` compaction-summary L\d+: Summary so far:`)
	expect(conversation, codex, ` compaction L10: \[compaction\]$`)
	expect(conversation, claude, ` compaction L7: \[compaction\]$`)
	expect(conversation, claude, ` tool-call L2: command: go test \./parser/\.\.\.$`)
	// Codex's progress event for injected context came before its response
	// item (records 18 and 19): the one copy kept is labelled injected all the same.
	both := read(conversation, codex) + read(context, codex)
	if strings.Count(both, "/work/shop/tax</cwd>") != 1 || !strings.Contains(both, " injected L18: ") {
		t.Errorf("Codex context sent as a progress event first:\n%s", both)
	}
	// Tool-output files are copied as they are.
	if !strings.HasPrefix(read(context, "claude-code-projects/-work-demo/s1/tool-results/toolu_01.txt"), "ok") {
		t.Error("tool-results text file not copied")
	}
	read(context, "claude-code-projects/-work-demo/s1/tool-results/toolu_02.json")

	expect(conversation, "t3/shop/thread-parent-1.txt", ` human R\d+: Ship the release notes today\.$`)
	expect(conversation, "t3/shop/thread-review-4.txt", ` thread-title R0: Review the list$`)
	expect(conversation, "t3/shop/thread-review-4.txt", ` parent-thread-id R0: thread-sub-3$`)
	expect(conversation, "t3/shop/thread-review-4.txt", ` relationship-to-parent R0: subagent$`)
	expect(conversation, "t3/shop/thread-review-4.txt", ` root-thread-id R0: thread-parent-1$`)
	expect(conversation, "t3/shop/thread-review-4.txt", ` environment-id R0: 00000000-0000-4000-8000-00000000000a$`)
	expect(conversation, "t3/shop/thread-review-4.txt", ` R\d+: Complete\.$`)
	expect(conversation, "t3/release-docs/thread-child-2.txt", ` delegated-from R0: thread-remote-9$`)
	expect(conversation, "t3/release-docs/thread-child-2.txt", ` delegated-from-environment-id R0: 00000000-0000-4000-8000-00000000000b$`)
	expect(conversation, "t3/release-docs/thread-child-2.txt", `^not-a-time \S+ R\d+: Changelog written\.$`)
	if strings.Contains(read(conversation, "t3/release-docs/thread-child-2.txt"), "parent-thread-id") {
		t.Error("a delegated thread with no T3 parent has a parent-thread-id line")
	}
	expect(conversation, "t3/shop/thread-fork-5.txt", ` parent-thread-id R0: thread-parent-1$`)
	expect(conversation, "t3/shop/thread-fork-5.txt", ` relationship-to-parent R0: fork$`)
	expect(conversation, "t3/shop/thread-fork-5.txt", ` human R\d+: Make it shorter\.$`)
	read(conversation, "t3/shop/thread-sub-3.txt")
}

func TestWhichToolOutputFilesAreCopied(t *testing.T) {
	for path, want := range map[string]bool{
		"host-a/claude-desktop-claude-code-sessions/a/b.json":                    true,
		"host-a/claude-desktop-local-agent-mode-sessions/a/.claude/tasks/t.json": true,
		"host-a/claude-desktop-local-agent-mode-sessions/a/.claude/other/t.json": false,
		"host-a/codex-sessions/2026/12/01/meta.json":                             false,
		"host-a/claude-code-projects/-work-demo/s1/tool-results/toolu_02.json":   true,
	} {
		if got := isToolOutputFileCopiedAsItIs(path, filepath.Base(path)); got != want {
			t.Errorf("%s copied: %v, want %v", path, got, want)
		}
	}
}

// While a -reproject run holds the projection, the timer's routine runs leave it alone.
func TestRoutineRunSkipsWhileAReprojectRuns(t *testing.T) {
	root := t.TempDir()
	unlockReproject, err := lockProjection(root, true)
	if err != nil || unlockReproject == nil {
		t.Fatalf("reproject lock: %v", err)
	}
	if unlock, err := lockProjection(root, false); err != nil || unlock != nil {
		t.Fatalf("routine run got the lock while a reproject held it (err %v)", err)
	}
	unlockReproject()
	unlock, err := lockProjection(root, false)
	if err != nil || unlock == nil {
		t.Fatalf("routine run could not lock after the reproject finished: %v", err)
	}
	unlock()
}
