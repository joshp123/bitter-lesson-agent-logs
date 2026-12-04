package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// T3 records who created each message: a human, or an agent sending as the user.
// The apps' own logs record both as "user", so T3 is where authorship comes from.
var t3HumanLabel = "human"

type t3MessagePayload struct {
	Text        string            `json:"text"`
	CreatedBy   string            `json:"createdBy"`
	CreatedAt   string            `json:"createdAt"`
	Attachments []t3AttachmentRef `json:"attachments"`
}

type t3AttachmentRef struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

type t3ThreadPayload struct {
	ProjectID     string          `json:"projectId"`
	Title         string          `json:"title"`
	WorktreePath  string          `json:"worktreePath"`
	Branch        string          `json:"branch"`
	CreatedAt     string          `json:"createdAt"`
	DelegatedFrom json.RawMessage `json:"delegatedFrom"`
	// Lineage is T3's own tree of threads on this machine: sub-agents and
	// forks. DelegatedFrom is separate: the thread, possibly on another
	// machine's T3, that handed this one its task.
	Lineage struct {
		ParentThreadID       string `json:"parentThreadId"`
		RelationshipToParent string `json:"relationshipToParent"`
		RootThreadID         string `json:"rootThreadId"`
	} `json:"lineage"`
}

// The header lines at the top of each thread file, all at R0, in this order.
// A thread's parent in T3's lineage is in the same T3 environment as the
// thread itself, environment-id.
const (
	t3HeaderTitle                      = "thread-title"
	t3HeaderThreadID                   = "thread-id"
	t3HeaderProject                    = "project"
	t3HeaderProjectFolder              = "project-folder"
	t3HeaderEnvironmentID              = "environment-id"
	t3HeaderParentThreadID             = "parent-thread-id"
	t3HeaderRelationshipToParent       = "relationship-to-parent"
	t3HeaderRootThreadID               = "root-thread-id"
	t3HeaderDelegatedFrom              = "delegated-from"
	t3HeaderDelegatedFromEnvironmentID = "delegated-from-environment-id"
)

var characterNotSafeInThreadFileName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

type t3Project struct{ title, folder string }

// t3UnknownProject holds new threads whose project the copy does not name.
const t3UnknownProject = "unknown-project"

// t3ProjectFolderName names a project's folder after its workspace folder, so
// the same repository gets the same name on every machine and a project's
// title can change without moving its threads.
func t3ProjectFolderName(project t3Project, projectID string) string {
	name := filepath.Base(strings.TrimRight(project.folder, "/"))
	for _, candidate := range []string{name, project.title, projectID} {
		if candidate = strings.Trim(characterNotSafeInThreadFileName.ReplaceAllString(candidate, "_"), "."); candidate != "" {
			return candidate
		}
	}
	return t3UnknownProject
}

func t3ThreadFileName(threadID string) string {
	name := characterNotSafeInThreadFileName.ReplaceAllString(threadID, "_")
	if len(name) > 120 {
		name = name[len(name)-120:]
	}
	return name + ".txt"
}

// t3ThreadFiles finds every thread file under folder, by file name: in its
// project's folder, or directly in folder, where thread files were before
// they had project folders.
func t3ThreadFiles(folder string) (map[string][]string, error) {
	files := map[string][]string{}
	err := filepath.WalkDir(folder, func(path string, entry os.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path == folder {
			return fs.SkipAll
		}
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() && strings.HasSuffix(entry.Name(), ".txt") {
			relative, _ := filepath.Rel(folder, path)
			files[entry.Name()] = append(files[entry.Name()], relative)
		}
		return nil
	})
	return files, err
}

// projectT3Threads writes one conversation file per T3 thread from a shipped
// copy of T3's database, into <machine>/t3/<project folder>, rewriting the
// files whose text changed. A thread whose project changed name or folder, or
// that sat directly in <machine>/t3, is moved, so no thread has two files.
func projectT3Threads(folders projectionFolders, machine, databasePath string, masker *secretMasker) error {
	database, err := sql.Open("sqlite", "file:"+databasePath+"?mode=ro&immutable=1")
	if err != nil {
		return err
	}
	defer database.Close()

	// The shipper adds the T3 environment's id; older copies do not have it.
	var environmentID string
	database.QueryRow("select environment_id from t3_environment").Scan(&environmentID)

	threads := map[string]t3ThreadPayload{}
	threadRows, err := database.Query("select thread_id, payload_json from orchestration_v2_projection_threads")
	if err != nil {
		return fmt.Errorf("read T3 threads (expected T3 statev2 schema orchestration_v2_projection_threads): %w", err)
	}
	for threadRows.Next() {
		var threadID, payloadJSON string
		if err := threadRows.Scan(&threadID, &payloadJSON); err != nil {
			threadRows.Close()
			return err
		}
		var payload t3ThreadPayload
		json.Unmarshal([]byte(payloadJSON), &payload)
		threads[threadID] = payload
	}
	threadRows.Close()

	// Older copies have no projects. Then a thread stays where its file
	// already is, so a copy from an older shipper moves nothing.
	projects := map[string]t3Project{}
	if projectRows, err := database.Query("select project_id, title, workspace_root from projection_projects"); err == nil {
		for projectRows.Next() {
			var projectID string
			var project t3Project
			if err := projectRows.Scan(&projectID, &project.title, &project.folder); err != nil {
				projectRows.Close()
				return err
			}
			projects[projectID] = project
		}
		projectRows.Close()
	}

	// Each thread file is replaced on its own, atomically, so rg never sees a
	// half-built file. A thread's file is never removed, even when its thread
	// is missing from the copy: history only grows.
	threadFolder := filepath.Join(folders.projectionRoot, conversationFolderName, machine, "t3")
	existingFiles, err := t3ThreadFiles(threadFolder)
	if err != nil {
		return err
	}
	seenFileNames := map[string]bool{}
	// placeFile moves a thread's existing file to relative and removes any
	// other copy of it, so the file is never missing or found twice.
	placeFile := func(fileName, relative string) error {
		existing := existingFiles[fileName]
		if len(existing) == 0 || existing[0] == relative && len(existing) == 1 {
			return nil
		}
		target := filepath.Join(threadFolder, relative)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		for index, path := range existing {
			if path == relative {
				continue
			}
			source := filepath.Join(threadFolder, path)
			if index == 0 && !slices.Contains(existing, relative) {
				if err := os.Rename(source, target); err != nil {
					return err
				}
			} else if err := os.Remove(source); err != nil {
				return err
			}
			// A project folder left empty goes too; Remove fails on one that is not.
			if folder := filepath.Dir(source); folder != threadFolder {
				os.Remove(folder)
			}
		}
		existingFiles[fileName] = []string{relative}
		return nil
	}
	messageRows, err := database.Query(`select message_rowid_in_t3_database, thread_id, role, payload_json
		from orchestration_v2_projection_messages order by thread_id, created_at, message_rowid_in_t3_database`)
	if err != nil {
		return fmt.Errorf("read T3 messages (expected T3 statev2 schema orchestration_v2_projection_messages): %w", err)
	}
	defer messageRows.Close()
	var currentThreadID, currentFileName, currentRelativePath string
	var currentContent strings.Builder
	publishCurrent := func() error {
		if currentFileName == "" {
			return nil
		}
		if err := placeFile(currentFileName, currentRelativePath); err != nil {
			return err
		}
		path := filepath.Join(threadFolder, currentRelativePath)
		// Most threads have not changed since the last copy; leave their files alone.
		if existing, err := os.ReadFile(path); err == nil && string(existing) == currentContent.String() {
			return nil
		}
		return writeFileAtomically(path, []byte(currentContent.String()))
	}
	for messageRows.Next() {
		var rowID int64
		var threadID, role, payloadJSON string
		if err := messageRows.Scan(&rowID, &threadID, &role, &payloadJSON); err != nil {
			return err
		}
		if threadID != currentThreadID {
			if err := publishCurrent(); err != nil {
				return err
			}
			currentThreadID = threadID
			currentContent.Reset()
			currentFileName = t3ThreadFileName(threadID)
			seenFileNames[currentFileName] = true
			thread := threads[threadID]
			project, projectKnown := projects[thread.ProjectID]
			switch existing := existingFiles[currentFileName]; {
			case projectKnown:
				currentRelativePath = filepath.Join(t3ProjectFolderName(project, thread.ProjectID), currentFileName)
			case len(existing) > 0:
				currentRelativePath = existing[0]
			default:
				currentRelativePath = filepath.Join(t3UnknownProject, currentFileName)
			}
			when := localTimeOfT3(thread.CreatedAt)
			delegatedFrom := delegatedFromOf(thread.DelegatedFrom)
			for _, header := range [][2]string{
				{t3HeaderTitle, thread.Title}, {t3HeaderThreadID, threadID},
				{t3HeaderProject, project.title}, {t3HeaderProjectFolder, project.folder}, {"worktree", thread.WorktreePath},
				{"branch", thread.Branch}, {t3HeaderEnvironmentID, environmentID},
				{t3HeaderParentThreadID, thread.Lineage.ParentThreadID}, {t3HeaderRelationshipToParent, thread.Lineage.RelationshipToParent},
				{t3HeaderRootThreadID, thread.Lineage.RootThreadID},
				{t3HeaderDelegatedFrom, delegatedFrom.ThreadID}, {t3HeaderDelegatedFromEnvironmentID, delegatedFrom.EnvironmentID},
			} {
				if header[1] != "" {
					writeLine(&currentContent, t3Line(when, header[0], 0, masker.maskSecrets(cleanBlockText(header[1]))))
				}
			}
		}
		var message t3MessagePayload
		json.Unmarshal([]byte(payloadJSON), &message)
		author := "assistant"
		if role != "assistant" {
			author = "agent-as-user"
			if message.CreatedBy == "user" {
				author = t3HumanLabel
			}
		}
		when := localTimeOfT3(message.CreatedAt)
		for _, segment := range splitT3Quotations(message.Text) {
			role := author
			if segment.isQuotation {
				role = quotedByRole(author)
			}
			text := masker.maskSecrets(cleanBlockText(segment.text))
			for _, line := range strings.Split(text, "\n") {
				if strings.TrimSpace(line) != "" {
					writeLine(&currentContent, t3Line(when, role, rowID, line))
				}
			}
		}
		for _, attachment := range message.Attachments {
			marker := "[attachment]"
			if attachment.Type == "image" {
				marker = "[image]"
			}
			writeLine(&currentContent, t3Line(when, author, rowID, marker+" "+masker.maskSecrets(cleanBlockText(attachment.Name))))
		}
	}
	if err := messageRows.Err(); err != nil {
		return err
	}
	if err := publishCurrent(); err != nil {
		return err
	}
	// A file directly in t3 whose thread is not in the copy (deleted in T3
	// before the copy kept deleted threads) joins the threads of unknown project.
	for fileName, paths := range existingFiles {
		if !seenFileNames[fileName] && len(paths) == 1 && filepath.Dir(paths[0]) == "." {
			if err := placeFile(fileName, filepath.Join(t3UnknownProject, fileName)); err != nil {
				return err
			}
		}
	}
	return nil
}

type t3DelegatedFrom struct {
	ThreadID      string `json:"threadId"`
	EnvironmentID string `json:"environmentId"`
}

// delegatedFromOf reads delegatedFrom, an object, or a bare thread id in
// older T3 versions.
func delegatedFromOf(raw json.RawMessage) t3DelegatedFrom {
	var asString string
	if json.Unmarshal(raw, &asString) == nil {
		return t3DelegatedFrom{ThreadID: asString}
	}
	var asObject t3DelegatedFrom
	json.Unmarshal(raw, &asObject)
	return asObject
}

func localTimeOfT3(timestamp string) string {
	parsed, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil {
		return timestamp
	}
	return parsed.In(localTimeZone).Format("2006-01-02 15:04:05-07:00")
}
