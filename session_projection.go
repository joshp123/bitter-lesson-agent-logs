package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

// The two folders of the projection. A session's lines are split between
// them by role and carry the same raw line numbers.
const (
	conversationFolderName         = "conversation"
	toolOutputAndContextFolderName = "tool-output-and-context"
)

// rolesInTheConversationFolder are what people and agents said and did.
var rolesInTheConversationFolder = map[string]bool{
	"user": true, "assistant": true, "reasoning": true, "tool-call": true, "queue-operation": true,
	"working-folder": true, compactionRole: true, compactionSummaryRole: true,
}

// compactionRole marks a record where the app compacted its context: one
// "compaction L<n>: [compaction]" line, even when every word of the record
// replays earlier text and is dropped, so compactions can be found and counted.
const compactionRole = "compaction"

// isCompaction: Codex's compacted record, Claude Code's compact boundary.
func isCompaction(record *orderedJSONValue) bool {
	return record.fieldString("type") == "compacted" || (record.fieldString("type") == "system" && record.fieldString("subtype") == "compact_boundary")
}

// quotedByRole labels text a person quoted from an earlier message, such as
// the assistant text in T3's quote comments, apart from their own words.
func quotedByRole(role string) string {
	return "quoted-by-" + role
}

func isConversationRole(role string) bool {
	return rolesInTheConversationFolder[strings.TrimPrefix(role, "quoted-by-")]
}

var localTimeZone = time.Local

// projectedSessionState is kept beside each projected session so the next run
// can append only new records, and knows when it must rebuild instead.
//
// Appends resume from a position in the raw file, RawBytesConsumedUpToLastRecord,
// never from a count of projected lines: a new version of this program may
// turn the same records into different lines, and the next append must neither
// repeat nor skip a record. Older state files also hold a projection_rules_hash;
// it is no longer read, so a new program version rebuilds nothing.
type projectedSessionState struct {
	// RawSessionPath is the raw file's path inside the raw logs folder,
	// <machine>/<app>/..., so the raw folder can be renamed or mounted elsewhere
	// without a rebuild. State files from older versions hold an absolute path
	// that ends in it.
	RawSessionPath                    string `json:"raw_session_path"`
	RawSessionSizeBytes               int64  `json:"raw_session_size_bytes"`
	RawSessionModificationUnixNanos   int64  `json:"raw_session_modification_unix_nanos"`
	RawBytesConsumedUpToLastRecord    int64  `json:"raw_bytes_consumed_up_to_last_record"`
	RawBytesConsumedSHA256            string `json:"raw_bytes_consumed_sha256"`
	ConversationFileSizeBytes         int64  `json:"conversation_file_size_bytes"`
	ToolOutputAndContextFileSizeBytes int64  `json:"tool_output_and_context_file_size_bytes"`
	// RawLineNumbersThatAreNotValidJSON are complete records the program could not
	// read. The rest of the session is projected; the file is reported as failed.
	RawLineNumbersThatAreNotValidJSON []int `json:"raw_line_numbers_that_are_not_valid_json,omitempty"`
}

// unreadableRawLinesError reports complete records the app wrote as invalid JSON.
type unreadableRawLinesError struct {
	rawLineNumbers []int
}

func (err *unreadableRawLinesError) Error() string {
	return fmt.Sprintf("raw lines %v are not valid JSON and are missing from the projection", err.rawLineNumbers)
}

// isOf reports whether the state was written for this raw file as it is now.
func (state *projectedSessionState) isOf(rawRelativePath string, info os.FileInfo) bool {
	return state.isFor(rawRelativePath) && state.RawSessionSizeBytes == info.Size() && state.RawSessionModificationUnixNanos == info.ModTime().UnixNano()
}

// isFor reports whether the state was written for this raw file, wherever the
// raw logs folder was at the time.
func (state *projectedSessionState) isFor(rawRelativePath string) bool {
	return state != nil && (state.RawSessionPath == rawRelativePath || strings.HasSuffix(state.RawSessionPath, "/"+rawRelativePath))
}

func (state *projectedSessionState) unreadableRecordsError() error {
	if len(state.RawLineNumbersThatAreNotValidJSON) == 0 {
		return nil
	}
	return &unreadableRawLinesError{rawLineNumbers: state.RawLineNumbersThatAreNotValidJSON}
}

// sessionProjectionJob is one raw session file and where its projection goes.
type sessionProjectionJob struct {
	rawSessionPath string
	// rawRelativePath is rawSessionPath inside the raw logs folder, with slashes.
	rawRelativePath string
	// relativeProjectionPath is <machine>/<app>/<the app's own path> without the .jsonl or .jsonl.zst ending.
	relativeProjectionPath string
}

type projectionFolders struct {
	projectionRoot string
	// reproject rebuilds every file once, as -reproject asks.
	reproject bool
}

func (folders projectionFolders) conversationPath(relative string) string {
	return filepath.Join(folders.projectionRoot, conversationFolderName, relative+".txt")
}

func (folders projectionFolders) toolOutputAndContextPath(relative string) string {
	return filepath.Join(folders.projectionRoot, toolOutputAndContextFolderName, relative+".txt")
}

func (folders projectionFolders) statePath(relative string) string {
	return filepath.Join(folders.projectionRoot, ".state", relative+".json")
}

// projectSession brings one session's projection up to date: nothing, an append of
// new records, or a rebuild. It reports whether anything was written. Only the
// raw data forces a rebuild: a file that shrank or was rewritten, or a Codex
// session that Codex compressed (its raw path changes to .jsonl.zst). A new
// version of this program never does; -reproject does.
func projectSession(folders projectionFolders, job sessionProjectionJob, masker *secretMasker) (bool, error) {
	info, err := os.Stat(job.rawSessionPath)
	if err != nil {
		return false, err
	}
	state, _ := readProjectedSessionState(folders.statePath(job.relativeProjectionPath))
	sameSource := !folders.reproject && state.isFor(job.rawRelativePath)
	if sameSource && state.isOf(job.rawRelativePath, info) {
		return false, state.unreadableRecordsError()
	}
	if sameSource && !strings.HasSuffix(job.rawSessionPath, ".zst") && info.Size() >= state.RawBytesConsumedUpToLastRecord {
		appended, err := appendNewRecords(folders, job, info, state, masker)
		var unreadable *unreadableRawLinesError
		if err == nil || errors.As(err, &unreadable) {
			return appended, err
		}
		if !errors.Is(err, errConsumedRawBytesChanged) {
			return false, err
		}
	}
	return true, rebuildSessionProjection(folders, job, info, masker)
}

var errConsumedRawBytesChanged = errors.New("raw bytes already projected have changed")

// projectedLines holds a run's new output for a session's two files.
type projectedLines struct {
	conversation         bytes.Buffer
	toolOutputAndContext bytes.Buffer
}

// readSessionRecords walks every complete record of a raw session file and writes
// the lines of records that start at or after emitFromRawOffset into output. It
// returns the raw offset after the last complete record and the SHA-256 of the
// bytes up to it. When checkPrefix is set, it fails with errConsumedRawBytesChanged
// if the first emitFromRawOffset bytes no longer hash to expectedPrefixSHA256.
func readSessionRecords(rawSessionPath string, emitFromRawOffset int64, expectedPrefixSHA256 string, checkPrefix bool, masker *secretMasker, write func(conversation, toolOutputAndContext []byte) error) (int64, string, []int, error) {
	file, err := os.Open(rawSessionPath)
	if err != nil {
		return 0, "", nil, err
	}
	defer file.Close()
	var reader io.Reader = file
	if strings.HasSuffix(rawSessionPath, ".zst") {
		decoder, err := zstd.NewReader(file)
		if err != nil {
			return 0, "", nil, err
		}
		defer decoder.Close()
		reader = decoder
	}
	buffered := bufio.NewReaderSize(reader, 1<<20)
	hasher := sha256.New()
	seenBlockHashes := map[[32]byte]bool{}
	codexEventBlocksAwaitingTheirResponseItem := map[[32]byte]int{}
	var rawOffset int64
	lineNumber := 0
	when := ""
	workingFolder := ""
	var unreadableLineNumbers []int
	prefixChecked := !checkPrefix
	verifyPrefix := func() error {
		prefixChecked = true
		if rawOffset != emitFromRawOffset || hex.EncodeToString(hasher.Sum(nil)) != expectedPrefixSHA256 {
			return errConsumedRawBytesChanged
		}
		return nil
	}
	for {
		line, readErr := buffered.ReadBytes('\n')
		if len(line) == 0 || line[len(line)-1] != '\n' {
			// End of file, or an incomplete last record the app is still writing.
			if readErr != nil && readErr != io.EOF {
				return 0, "", nil, readErr
			}
			break
		}
		if !prefixChecked && rawOffset >= emitFromRawOffset {
			if err := verifyPrefix(); err != nil {
				return 0, "", nil, err
			}
		}
		recordStart := rawOffset
		rawOffset += int64(len(line))
		hasher.Write(line)
		lineNumber++
		emit := recordStart >= emitFromRawOffset
		record, err := parseOrderedJSON(line)
		if err != nil || !record.isObject() {
			if emit {
				unreadableLineNumbers = append(unreadableLineNumbers, lineNumber)
			}
			continue
		}
		var conversation, context bytes.Buffer
		if timestamp := firstNonEmpty(record.fieldString("timestamp"), record.fieldString("_audit_timestamp")); timestamp != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, timestamp); err == nil {
				when = parsed.In(localTimeZone).Format("2006-01-02 15:04:05-07:00")
			}
		}
		payload := record.field("payload")
		if folder := firstNonEmpty(record.fieldString("cwd"), payload.fieldString("cwd")); folder != "" && folder != workingFolder {
			workingFolder = folder
			if emit {
				writeLine(&conversation, sessionLine(when, "working-folder", lineNumber, masker.maskSecrets(cleanBlockText(folder))))
			}
		}
		if emit && isCompaction(record) {
			writeLine(&conversation, sessionLine(when, compactionRole, lineNumber, "[compaction]"))
		}
		recordType := record.fieldString("type")
		if recordTypesWithNoTextAModelSawOrWrote[recordType] || recordTypesWithNoTextAModelSawOrWrote[payload.fieldString("type")] {
			if conversation.Len() > 0 {
				if err := write(conversation.Bytes(), nil); err != nil {
					return 0, "", nil, err
				}
			}
			continue
		}
		isReplay := recordTypesThatReplayEarlierText[recordType]
		isCodexEvent := isCodexEventThatEchoesAResponseItem(record)
		isCodexResponseItem := recordType == "response_item"
		for _, block := range textBlocksOfRecord(record) {
			for _, segment := range splitT3Quotations(block.text) {
				text := cleanBlockText(segment.text)
				if text == "" {
					continue
				}
				role := block.role
				if segment.isQuotation {
					role = quotedByRole(role)
				}
				blockHash := sha256.Sum256([]byte(text))
				if (isReplay || block.isEchoOfEarlierText) && seenBlockHashes[blockHash] {
					continue
				}
				// A Codex response item whose progress event came first is the
				// second copy; each event cancels one response item, so a message
				// genuinely sent twice still appears twice.
				if isCodexResponseItem && codexEventBlocksAwaitingTheirResponseItem[blockHash] > 0 {
					codexEventBlocksAwaitingTheirResponseItem[blockHash]--
					continue
				}
				if isCodexEvent {
					codexEventBlocksAwaitingTheirResponseItem[blockHash]++
				}
				seenBlockHashes[blockHash] = true
				if !emit {
					continue
				}
				if text != "[image]" {
					text = masker.maskSecrets(text)
				}
				destination := &context
				if isConversationRole(role) {
					destination = &conversation
				}
				for _, textLine := range strings.Split(text, "\n") {
					if strings.TrimSpace(textLine) != "" {
						writeLine(destination, sessionLine(when, role, lineNumber, textLine))
					}
				}
			}
		}
		if conversation.Len() > 0 || context.Len() > 0 {
			if err := write(conversation.Bytes(), context.Bytes()); err != nil {
				return 0, "", nil, err
			}
		}
		if readErr != nil {
			break
		}
	}
	if !prefixChecked {
		if err := verifyPrefix(); err != nil {
			return 0, "", nil, err
		}
	}
	return rawOffset, hex.EncodeToString(hasher.Sum(nil)), unreadableLineNumbers, nil
}

func appendNewRecords(folders projectionFolders, job sessionProjectionJob, info os.FileInfo, state *projectedSessionState, masker *secretMasker) (bool, error) {
	var lines projectedLines
	consumed, prefixHash, unreadable, err := readSessionRecords(job.rawSessionPath, state.RawBytesConsumedUpToLastRecord, state.RawBytesConsumedSHA256, true, masker,
		func(conversation, context []byte) error {
			lines.conversation.Write(conversation)
			lines.toolOutputAndContext.Write(context)
			return nil
		})
	if err != nil {
		return false, err
	}
	conversationSize, err := appendAfterKnownSize(folders.conversationPath(job.relativeProjectionPath), state.ConversationFileSizeBytes, lines.conversation.Bytes())
	if err != nil {
		return false, err
	}
	contextSize, err := appendAfterKnownSize(folders.toolOutputAndContextPath(job.relativeProjectionPath), state.ToolOutputAndContextFileSizeBytes, lines.toolOutputAndContext.Bytes())
	if err != nil {
		return false, err
	}
	newState := *state
	newState.RawSessionSizeBytes = info.Size()
	newState.RawSessionModificationUnixNanos = info.ModTime().UnixNano()
	newState.RawBytesConsumedUpToLastRecord = consumed
	newState.RawBytesConsumedSHA256 = prefixHash
	newState.ConversationFileSizeBytes = conversationSize
	newState.ToolOutputAndContextFileSizeBytes = contextSize
	newState.RawLineNumbersThatAreNotValidJSON = append(append([]int{}, state.RawLineNumbersThatAreNotValidJSON...), unreadable...)
	if err := writeProjectedSessionState(folders.statePath(job.relativeProjectionPath), &newState); err != nil {
		return false, err
	}
	return lines.conversation.Len()+lines.toolOutputAndContext.Len() > 0, newState.unreadableRecordsError()
}

// appendAfterKnownSize first cuts the file back to the size the state recorded, so
// a run that died between writing lines and saving its state cannot duplicate them.
func appendAfterKnownSize(path string, knownSize int64, newLines []byte) (int64, error) {
	if len(newLines) == 0 {
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		if info.Size() != knownSize {
			return knownSize, os.Truncate(path, knownSize)
		}
		return knownSize, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return 0, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	if err := file.Truncate(knownSize); err != nil {
		return 0, err
	}
	if _, err := file.WriteAt(newLines, knownSize); err != nil {
		return 0, err
	}
	return knownSize + int64(len(newLines)), file.Close()
}

func rebuildSessionProjection(folders projectionFolders, job sessionProjectionJob, info os.FileInfo, masker *secretMasker) error {
	conversationOutput := newReplacementFile(folders.conversationPath(job.relativeProjectionPath))
	contextOutput := newReplacementFile(folders.toolOutputAndContextPath(job.relativeProjectionPath))
	defer conversationOutput.discard()
	defer contextOutput.discard()
	consumed, prefixHash, unreadable, err := readSessionRecords(job.rawSessionPath, 0, "", false, masker,
		func(conversation, context []byte) error {
			if err := conversationOutput.write(conversation); err != nil {
				return err
			}
			return contextOutput.write(context)
		})
	if err != nil {
		return err
	}
	conversationSize, err := conversationOutput.replace()
	if err != nil {
		return err
	}
	contextSize, err := contextOutput.replace()
	if err != nil {
		return err
	}
	newState := &projectedSessionState{
		RawSessionPath:                    job.rawRelativePath,
		RawSessionSizeBytes:               info.Size(),
		RawSessionModificationUnixNanos:   info.ModTime().UnixNano(),
		RawBytesConsumedUpToLastRecord:    consumed,
		RawBytesConsumedSHA256:            prefixHash,
		ConversationFileSizeBytes:         conversationSize,
		ToolOutputAndContextFileSizeBytes: contextSize,
		RawLineNumbersThatAreNotValidJSON: unreadable,
	}
	if err := writeProjectedSessionState(folders.statePath(job.relativeProjectionPath), newState); err != nil {
		return err
	}
	return newState.unreadableRecordsError()
}

// replacementFile is written beside its final path and renamed into place, so
// rg never reads a half-written file. It is only created once it has content.
type replacementFile struct {
	finalPath string
	temporary *os.File
	buffered  *bufio.Writer
}

func newReplacementFile(finalPath string) *replacementFile {
	return &replacementFile{finalPath: finalPath}
}

func (file *replacementFile) write(content []byte) error {
	if len(content) == 0 {
		return nil
	}
	if file.temporary == nil {
		if err := os.MkdirAll(filepath.Dir(file.finalPath), 0o755); err != nil {
			return err
		}
		temporary, err := os.CreateTemp(filepath.Dir(file.finalPath), ".building-*")
		if err != nil {
			return err
		}
		file.temporary = temporary
		file.buffered = bufio.NewWriterSize(temporary, 1<<20)
	}
	_, err := file.buffered.Write(content)
	return err
}

// replace renames the new content into place, or removes an old file when there is
// no new content, and returns the final size.
func (file *replacementFile) replace() (int64, error) {
	if file.temporary == nil {
		if err := os.Remove(file.finalPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
		return 0, nil
	}
	if err := file.buffered.Flush(); err != nil {
		return 0, err
	}
	info, err := file.temporary.Stat()
	if err != nil {
		return 0, err
	}
	if err := file.temporary.Chmod(0o644); err != nil {
		return 0, err
	}
	if err := file.temporary.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(file.temporary.Name(), file.finalPath); err != nil {
		return 0, err
	}
	file.temporary = nil
	return info.Size(), nil
}

func (file *replacementFile) discard() {
	if file.temporary != nil {
		file.temporary.Close()
		os.Remove(file.temporary.Name())
	}
}

func readProjectedSessionState(path string) (*projectedSessionState, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var state projectedSessionState
	if err := json.Unmarshal(content, &state); err != nil {
		return nil, err
	}
	return &state, nil
}

func writeProjectedSessionState(path string, state *projectedSessionState) error {
	content, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return writeFileAtomically(path, content)
}

func writeFileAtomically(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".building-*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	if _, err := temporary.Write(content); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Chmod(0o644); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}
