package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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
	t3HeaderEnvironmentID              = "environment-id"
	t3HeaderParentThreadID             = "parent-thread-id"
	t3HeaderRelationshipToParent       = "relationship-to-parent"
	t3HeaderRootThreadID               = "root-thread-id"
	t3HeaderDelegatedFrom              = "delegated-from"
	t3HeaderDelegatedFromEnvironmentID = "delegated-from-environment-id"
)

var characterNotSafeInThreadFileName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// projectT3Threads writes one conversation file per T3 thread from a shipped copy
// of T3's database, into <machine>/t3, rewriting the files whose text changed.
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

	// Each thread file is replaced on its own, atomically, so rg never sees a
	// half-built file. A thread's file is never removed, even when its thread
	// is missing from the copy: history only grows.
	threadFolder := filepath.Join(folders.projectionRoot, conversationFolderName, machine, "t3")
	messageRows, err := database.Query(`select message_rowid_in_t3_database, thread_id, role, payload_json
		from orchestration_v2_projection_messages order by thread_id, created_at, message_rowid_in_t3_database`)
	if err != nil {
		return fmt.Errorf("read T3 messages (expected T3 statev2 schema orchestration_v2_projection_messages): %w", err)
	}
	defer messageRows.Close()
	var currentThreadID, currentFileName string
	var currentContent strings.Builder
	publishCurrent := func() error {
		if currentFileName == "" {
			return nil
		}
		path := filepath.Join(threadFolder, currentFileName)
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
			currentFileName = characterNotSafeInThreadFileName.ReplaceAllString(threadID, "_")
			if len(currentFileName) > 120 {
				currentFileName = currentFileName[len(currentFileName)-120:]
			}
			currentFileName += ".txt"
			thread := threads[threadID]
			when := localTimeOfT3(thread.CreatedAt)
			delegatedFrom := delegatedFromOf(thread.DelegatedFrom)
			for _, header := range [][2]string{
				{t3HeaderTitle, thread.Title}, {t3HeaderThreadID, threadID}, {"worktree", thread.WorktreePath},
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
	return publishCurrent()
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
