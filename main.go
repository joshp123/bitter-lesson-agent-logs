// bitter-lesson-agent-logs keeps a readable, secret-masked copy of every machine's
// raw AI agent logs, for agents to search with rg.
//
//	bitter-lesson-agent-logs [-human-label human] [-timezone ""] [-reproject] <raw logs folder> <projection folder>
package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata"
)

// The copy of T3's thread and message tables that each machine ships.
const t3DatabaseFileName = "t3-threads-and-messages.sqlite"

// version is set by the release script.
var version = "dev"

func main() {
	defaultHumanLabel := firstNonEmpty(os.Getenv("BITTER_LESSON_AGENT_LOGS_HUMAN_LABEL"), "human")
	defaultTimeZone := os.Getenv("BITTER_LESSON_AGENT_LOGS_TIMEZONE")
	humanLabel := flag.String("human-label", defaultHumanLabel, "role label for human-authored T3 messages")
	timeZoneName := flag.String("timezone", defaultTimeZone, "IANA timezone for timestamps (default: local time)")
	reproject := flag.Bool("reproject", false, "rebuild every file from its raw log, to apply new rules, a new label or time zone, or new gitleaks rules to old text")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: bitter-lesson-agent-logs [-human-label human] [-timezone IANA] [-reproject] <raw logs folder> <projection folder>")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	if flag.NArg() != 2 {
		flag.Usage()
		os.Exit(2)
	}
	if strings.TrimSpace(*humanLabel) == "" || strings.ContainsAny(strings.TrimSpace(*humanLabel), " \t\n") {
		log.Fatalf("invalid -human-label %q: must be one word", *humanLabel)
	}
	t3HumanLabel = strings.TrimSpace(*humanLabel)
	if *timeZoneName != "" {
		location, err := time.LoadLocation(*timeZoneName)
		if err != nil {
			log.Fatalf("load timezone %q: %v", *timeZoneName, err)
		}
		localTimeZone = location
	}
	rawLogsRoot, projectionRoot := flag.Arg(0), flag.Arg(1)
	started := time.Now()
	folders := projectionFolders{projectionRoot: projectionRoot, reproject: *reproject}
	unlock, err := lockProjection(projectionRoot, *reproject)
	if err != nil {
		log.Fatalf("lock %s: %v", projectionRoot, err)
	}
	if unlock == nil {
		log.Printf("another run is updating %s; leaving it to that run", projectionRoot)
		return
	}
	defer unlock()
	statusPath := filepath.Join(projectionRoot, "status.txt")
	if _, err := os.Stat(statusPath); os.IsNotExist(err) {
		firstBuild := fmt.Sprintf("bitter-lesson-agent-logs: first full build running since %s. Results are incomplete until it finishes.\n",
			started.In(localTimeZone).Format("2006-01-02 15:04:05-07:00"))
		if err := writeFileAtomically(statusPath, []byte(firstBuild)); err != nil {
			log.Fatalf("write status: %v", err)
		}
	}
	inventory, err := takeRawLogInventory(rawLogsRoot)
	if err != nil {
		log.Fatalf("list raw logs in %s: %v", rawLogsRoot, err)
	}

	type failedFile struct{ path, reason string }
	var (
		failures []failedFile
		// Raw logs holding a line the app wrote badly. That is a fact about the
		// source, not a failure of this run: the rest of the log is projected.
		rawLogsWithUnreadableLines []failedFile
		skippedDuringSync          = inventory.skippedDuringScan
		updatedFiles               int
		finishedFiles              int
		mutex                      sync.Mutex
	)
	work := make(chan func(*secretMasker) (bool, string, error))
	go func() {
		for _, job := range inventory.sessionJobs {
			job := job
			work <- func(masker *secretMasker) (bool, string, error) {
				updated, err := projectSession(folders, job, masker)
				return updated, job.rawSessionPath, err
			}
		}
		for _, copied := range inventory.copiedFiles {
			copied := copied
			work <- func(masker *secretMasker) (bool, string, error) {
				updated, err := projectCopiedFile(folders, copied, masker)
				return updated, copied.rawSessionPath, err
			}
		}
		for machine, databasePath := range inventory.t3DatabaseByMachine {
			machine, databasePath := machine, databasePath
			work <- func(masker *secretMasker) (bool, string, error) {
				updated, err := projectT3IfChanged(folders, machine, databasePath, masker)
				return updated, databasePath, err
			}
		}
		close(work)
	}()

	// gitleaks builds a detector from shared global configuration, so the
	// workers' detectors are built one at a time, before any worker starts.
	workers := max(1, runtime.NumCPU()-1)
	maskers := make([]*secretMasker, workers)
	for index := range maskers {
		if maskers[index], err = newSecretMasker(); err != nil {
			log.Fatalf("load gitleaks rules: %v", err)
		}
	}
	var waitGroup sync.WaitGroup
	for _, masker := range maskers {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			for task := range work {
				updated, path, err := task(masker)
				mutex.Lock()
				finishedFiles++
				var unreadable *unreadableRawLinesError
				switch {
				case errors.As(err, &unreadable):
					rawLogsWithUnreadableLines = append(rawLogsWithUnreadableLines, failedFile{path, err.Error()})
				case isTransientRawSyncError(rawLogsRoot, err):
					skippedDuringSync++
					log.Printf("skipped (changed during sync): %s: %v", path, err)
				case err != nil:
					failures = append(failures, failedFile{path, err.Error()})
					log.Printf("failed: %s: %v", path, err)
				}
				if updated && (err == nil || unreadable != nil) {
					updatedFiles++
				}
				if finishedFiles%1000 == 0 {
					log.Printf("%d of %d files checked, %d updated", finishedFiles, inventory.fileCount(), updatedFiles)
				}
				mutex.Unlock()
			}
		}()
	}
	waitGroup.Wait()

	var status strings.Builder
	fmt.Fprintf(&status, "bitter-lesson-agent-logs: last run finished %s, took %s.\n",
		time.Now().In(localTimeZone).Format("2006-01-02 15:04:05-07:00"), time.Since(started).Round(time.Second))
	machines := make([]string, 0, len(inventory.newestRawLogByMachine))
	for machine := range inventory.newestRawLogByMachine {
		machines = append(machines, machine)
	}
	for machine := range inventory.t3DatabaseByMachine {
		if _, ok := inventory.newestRawLogByMachine[machine]; !ok {
			machines = append(machines, machine)
		}
	}
	sort.Strings(machines)
	for _, machine := range machines {
		fmt.Fprintf(&status, "%s:", machine)
		if newest, ok := inventory.newestRawLogByMachine[machine]; ok {
			fmt.Fprintf(&status, " newest session log written %s", newest.In(localTimeZone).Format("2006-01-02 15:04:05-07:00"))
		}
		if databasePath, ok := inventory.t3DatabaseByMachine[machine]; ok {
			if info, err := os.Stat(databasePath); err == nil {
				fmt.Fprintf(&status, " T3 copy written %s", info.ModTime().In(localTimeZone).Format("2006-01-02 15:04:05-07:00"))
			}
		}
		status.WriteString("\n")
	}
	fmt.Fprintf(&status, "Files updated in the last run: %d of %d.\n", updatedFiles, inventory.fileCount())
	if skippedDuringSync > 0 {
		fmt.Fprintf(&status, "Files skipped during sync (retried next run): %d.\n", skippedDuringSync)
	}
	sort.Slice(rawLogsWithUnreadableLines, func(i, j int) bool {
		return rawLogsWithUnreadableLines[i].path < rawLogsWithUnreadableLines[j].path
	})
	for _, rawLog := range rawLogsWithUnreadableLines {
		fmt.Fprintf(&status, "Raw log with unreadable lines: %s: %s\n", rawLog.path, rawLog.reason)
	}
	if len(failures) == 0 {
		status.WriteString("Failed files: none.\n")
	} else {
		fmt.Fprintf(&status, "Failed files: %d.\n", len(failures))
		for _, failure := range failures {
			fmt.Fprintf(&status, "  %s: %s\n", failure.path, failure.reason)
		}
	}
	if err := writeFileAtomically(statusPath, []byte(status.String())); err != nil {
		log.Fatalf("write status: %v", err)
	}
	log.Printf("%d of %d files updated, %d skipped during sync, %d failed, in %s", updatedFiles, inventory.fileCount(), skippedDuringSync, len(failures), time.Since(started).Round(time.Second))
	if len(failures) > 0 {
		os.Exit(1)
	}
}

type rawLogInventory struct {
	sessionJobs           []sessionProjectionJob
	copiedFiles           []sessionProjectionJob
	t3DatabaseByMachine   map[string]string
	newestRawLogByMachine map[string]time.Time
	skippedDuringScan     int
}

// isTransientRawSyncError reports whether err is a transient ENOENT or ESTALE
// on a file inside rawLogsRoot, which happens over NFSv3 when rsync replaces a
// live log file mid-scan. Skipped files keep their previous state on disk so
// the next run picks them up automatically. Errors on rawLogsRoot itself still
// fail the run so a broken mount is never masked.
func isTransientRawSyncError(rawLogsRoot string, err error) bool {
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ESTALE) {
		return false
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		return false
	}
	cleanRoot := filepath.Clean(rawLogsRoot)
	cleanPath := filepath.Clean(pathErr.Path)
	return cleanPath != cleanRoot && strings.HasPrefix(cleanPath, cleanRoot+string(filepath.Separator))
}

func (inventory rawLogInventory) fileCount() int {
	return len(inventory.sessionJobs) + len(inventory.copiedFiles) + len(inventory.t3DatabaseByMachine)
}

// takeRawLogInventory finds what to project under <raw logs>/<machine>/:
// session logs (.jsonl, and Codex's compressed .jsonl.zst, the newer of the two
// when both exist), tool-output files copied as they are, and T3's database.
func takeRawLogInventory(rawLogsRoot string) (rawLogInventory, error) {
	inventory := rawLogInventory{t3DatabaseByMachine: map[string]string{}, newestRawLogByMachine: map[string]time.Time{}}
	type sessionCandidate struct {
		path     string
		modified time.Time
	}
	newestSessionByProjectionPath := map[string]sessionCandidate{}
	err := filepath.WalkDir(rawLogsRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if isTransientRawSyncError(rawLogsRoot, err) {
				inventory.skippedDuringScan++
				log.Printf("skipped during scan (changed during sync): %s: %v", path, err)
				return nil
			}
			return err
		}
		name := entry.Name()
		if entry.IsDir() {
			// Synology's metadata folders and git internals hold no logs.
			if path != rawLogsRoot && (strings.HasPrefix(name, "@") || strings.HasPrefix(name, "#") || name == ".git") {
				return filepath.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		relative, _ := filepath.Rel(rawLogsRoot, path)
		parts := strings.Split(relative, string(filepath.Separator))
		if len(parts) < 2 {
			return nil
		}
		machine := parts[0]
		info, err := entry.Info()
		if err != nil {
			if isTransientRawSyncError(rawLogsRoot, err) {
				inventory.skippedDuringScan++
				log.Printf("skipped during scan (changed during sync): %s: %v", path, err)
				return nil
			}
			return err
		}
		switch {
		case len(parts) == 2 && name == t3DatabaseFileName:
			inventory.t3DatabaseByMachine[machine] = path
		case strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".jsonl.zst"):
			projectionPath := visibleRelativePath(relative[:strings.LastIndex(relative, ".jsonl")])
			if current, ok := newestSessionByProjectionPath[projectionPath]; !ok || info.ModTime().After(current.modified) {
				newestSessionByProjectionPath[projectionPath] = sessionCandidate{path, info.ModTime()}
			}
			if info.ModTime().After(inventory.newestRawLogByMachine[machine]) {
				inventory.newestRawLogByMachine[machine] = info.ModTime()
			}
		case isToolOutputFileCopiedAsItIs(relative, name):
			inventory.copiedFiles = append(inventory.copiedFiles, sessionProjectionJob{rawSessionPath: path, rawRelativePath: filepath.ToSlash(relative), relativeProjectionPath: visibleRelativePath(relative)})
		}
		return nil
	})
	for projectionPath, candidate := range newestSessionByProjectionPath {
		rawRelativePath, _ := filepath.Rel(rawLogsRoot, candidate.path)
		inventory.sessionJobs = append(inventory.sessionJobs, sessionProjectionJob{rawSessionPath: candidate.path, rawRelativePath: filepath.ToSlash(rawRelativePath), relativeProjectionPath: projectionPath})
	}
	// A fixed order, so runs are repeatable.
	sort.Slice(inventory.sessionJobs, func(i, j int) bool {
		return inventory.sessionJobs[i].rawSessionPath < inventory.sessionJobs[j].rawSessionPath
	})
	return inventory, err
}

// visibleRelativePath drops the leading dots of hidden folders (Claude desktop's
// embedded .claude, pi's .pi-agent-browser-artifacts), because rg skips hidden
// folders by default and agents search with plain rg.
func visibleRelativePath(relative string) string {
	parts := strings.Split(relative, string(filepath.Separator))
	for index, part := range parts {
		parts[index] = strings.TrimLeft(part, ".")
	}
	return strings.Join(parts, string(filepath.Separator))
}

// isToolOutputFileCopiedAsItIs: Claude Code's tool-results files, pi's saved
// browser output, and Claude desktop's JSON session and task files.
func isToolOutputFileCopiedAsItIs(relative, name string) bool {
	slashed := "/" + filepath.ToSlash(relative)
	switch {
	case strings.Contains(slashed, "/tool-results/"):
		return strings.HasSuffix(name, ".txt") || strings.HasSuffix(name, ".json")
	case strings.Contains(slashed, "/.pi-agent-browser-artifacts/"),
		strings.Contains(slashed, "/claude-desktop-claude-code-sessions/"),
		strings.Contains(slashed, "/claude-desktop-local-agent-mode-sessions/") && strings.Contains(slashed, "/.claude/tasks/"):
		return strings.HasSuffix(name, ".json")
	}
	return false
}

// projectCopiedFile copies a tool-output file, masked, into tool-output-and-context,
// whenever its size or time changes.
func projectCopiedFile(folders projectionFolders, copied sessionProjectionJob, masker *secretMasker) (bool, error) {
	info, err := os.Stat(copied.rawSessionPath)
	if err != nil {
		return false, err
	}
	statePath := folders.statePath(copied.relativeProjectionPath)
	state, _ := readProjectedSessionState(statePath)
	if !folders.reproject && state.isOf(copied.rawRelativePath, info) {
		return false, nil
	}
	content, err := os.ReadFile(copied.rawSessionPath)
	if err != nil {
		return false, err
	}
	text := string(content)
	// A JSON file (saved browser results, task records) reads as labelled lines;
	// other files are copied as they are.
	if strings.HasSuffix(copied.rawSessionPath, ".json") {
		if parsed, err := parseOrderedJSON(content); err == nil {
			var lines strings.Builder
			walkJSONFile(parsed, func(line string) {
				lines.WriteString(cleanBlockText(line))
				lines.WriteString("\n")
			})
			text = lines.String()
		}
	}
	masked := masker.maskSecrets(removeControlCharacters(text))
	if err := writeFileAtomically(filepath.Join(folders.projectionRoot, toolOutputAndContextFolderName, copied.relativeProjectionPath), []byte(masked)); err != nil {
		return false, err
	}
	return true, writeProjectedSessionState(statePath, &projectedSessionState{
		RawSessionPath:                  copied.rawRelativePath,
		RawSessionSizeBytes:             info.Size(),
		RawSessionModificationUnixNanos: info.ModTime().UnixNano(),
	})
}

func projectT3IfChanged(folders projectionFolders, machine, databasePath string, masker *secretMasker) (bool, error) {
	info, err := os.Stat(databasePath)
	if err != nil {
		return false, err
	}
	statePath := folders.statePath(filepath.Join(machine, "t3"))
	state, _ := readProjectedSessionState(statePath)
	rawRelativePath := machine + "/" + t3DatabaseFileName
	if !folders.reproject && state.isOf(rawRelativePath, info) {
		return false, nil
	}
	if err := projectT3Threads(folders, machine, databasePath, masker); err != nil {
		return false, err
	}
	return true, writeProjectedSessionState(statePath, &projectedSessionState{
		RawSessionPath:                  rawRelativePath,
		RawSessionSizeBytes:             info.Size(),
		RawSessionModificationUnixNanos: info.ModTime().UnixNano(),
	})
}

// lockProjection keeps a -reproject run started by hand and the timer's runs
// from writing the same files at once. A -reproject run waits for the lock;
// a routine run that finds it taken returns a nil unlock and does nothing.
func lockProjection(projectionRoot string, wait bool) (func(), error) {
	if err := os.MkdirAll(projectionRoot, 0o755); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(projectionRoot, ".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX | syscall.LOCK_NB
	if wait {
		how = syscall.LOCK_EX
	}
	if err := syscall.Flock(int(file.Fd()), how); err != nil {
		file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, nil
		}
		return nil, err
	}
	return func() { file.Close() }, nil
}
