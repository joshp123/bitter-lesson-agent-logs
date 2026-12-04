package main

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
)

// The rules that turn one raw session record into text blocks: every text
// field except named metadata, with each app's echo and replay copies marked.

// recordTypesWithNoTextAModelSawOrWrote are skipped whole.
var recordTypesWithNoTextAModelSawOrWrote = map[string]bool{
	"api-request": true, "token_count": true, "token_usage_record": true, "mode": true, "atis-latch": true,
}

// recordTypesThatReplayEarlierText repeat text the session already showed:
// Codex compactions and session headers, Claude Code request copies.
var recordTypesThatReplayEarlierText = map[string]bool{
	"compacted": true, "api-request-blob": true, "session_meta": true,
}

// codexEventTypesThatEchoAResponseItem repeat a message Codex also records as a response item.
var codexEventTypesThatEchoAResponseItem = map[string]bool{
	"item_completed": true, "agent_message": true, "user_message": true, "agent_reasoning": true,
}

// keysSkippedAtAnyDepth hold ids, hashes, signatures and display copies, never text.
var keysSkippedAtAnyDepth = map[string]bool{
	"type": true, "id": true, "uuid": true, "parentUuid": true, "parentId": true, "signature": true,
	"encrypted_content": true, "thinkingSignature": true, "partialJson": true, "call_id": true,
	"tool_use_id": true, "hash": true, "digests": true, "betas": true, "cacheControl": true,
	"toolUseResult": true, "tool_use_result": true, "wireToolInputs": true, "mcpMeta": true, "refSnapshot": true,
	// pi's page outline references; Codex item timings and process ids
	"ref": true, "wireRef": true, "started_at_ms": true, "completed_at_ms": true, "process_id": true, "ordinal": true,
}

// envelopeMetadataKeys are each app's bookkeeping on a record and on its
// message or payload: settings, model names, times, folders, attribution. They
// are skipped only there, so a field of the same name inside real content stays.
var envelopeMetadataKeys = map[string]bool{
	"requestId": true, "requestRef": true, "tail": true, "timestamp": true, "sessionId": true, "cwd": true,
	"version": true, "gitBranch": true, "userType": true, "entrypoint": true, "promptId": true,
	"isSidechain": true, "requestedModel": true, "model": true, "usage": true, "stop_reason": true,
	"stop_sequence": true, "sourceToolAssistantUUID": true, "leafUuid": true, "originator": true,
	"cli_version": true, "instructions_hash": true, "agentId": true, "shapeHash": true, "requestDigest": true,
	"role": true, "effort": true, "perTurnEffort": true, "advisorModel": true, "service_tier": true,
	"inference_geo": true, "speed": true, "ttl": true, "promptCacheRequested": true, "attributionAgent": true,
	"attributionMcpServer": true, "attributionMcpTool": true, "attributionSkill": true,
	"permissionDecision": true, "serverClassifierContext": true, "serverClassifierRequest": true,
	"madeBy": true, "input_transformations": true, "apiBlockIndex": true, "slug": true, "renderedRole": true,
	"thinkingDisplay": true, "thinkingDurationMs": true, "toolInputStreamMs": true, "responseId": true,
	"sandboxed": true, "isMeta": true, "isCompactSummary": true, "isVisibleInTranscriptOnly": true,
	// pi
	"toolCallId": true,
	"stopReason": true, "api": true, "provider": true,
	// Claude desktop's audit log
	"_audit_hmac": true, "_audit_timestamp": true, "session_id": true, "parent_tool_use_id": true,
}

// proseKeys hold running text, written as it is. Any other field's value is
// written as "field: value", so short values, numbers and flags keep their meaning.
var proseKeys = map[string]bool{
	"text": true, "content": true, "message": true, "output": true, "aggregated_output": true,
	"stdout": true, "stderr": true, "result": true, "summary": true, "summary_text": true, "thinking": true,
	"reasoning": true, "raw_content": true, "description": true, "prompt": true, "lastPrompt": true,
	"arguments": true, "input": true, "rendered": true, "payload": true, "item": true, "details": true,
	"attachment": true, "data": true, "error": true,
}

// roleOfContentType names the role of a content block by its type.
var roleOfContentType = map[string]string{
	"tool_use": "tool-call", "toolCall": "tool-call", "function_call": "tool-call", "custom_tool_call": "tool-call",
	"tool_result": "tool-output", "function_call_output": "tool-output", "custom_tool_call_output": "tool-output",
	"thinking": "reasoning", "reasoning": "reasoning",
	// Codex item_completed events
	"CommandExecution": "tool-output", "McpToolCall": "tool-output", "FileChange": "tool-output",
	"Reasoning": "reasoning", "AgentMessage": "assistant", "UserMessage": "user",
}

// roleNamedDifferentlyByApp maps an app's own role name to the shared one.
var roleNamedDifferentlyByApp = map[string]string{
	"toolResult": "tool-output",
	// Codex's progress events for a message it also records as a response item.
	"agent_message": "assistant", "user_message": "user", "agent_reasoning": "reasoning",
}

// Roles for text the apps record as "user" although nobody typed it, so that
// "user" means typed input.
const (
	// A summary of the conversation so far, written at a compaction.
	compactionSummaryRole = "compaction-summary"
	// Text the app or another agent added to the conversation: skill bodies,
	// system reminders, notes about attached images, sub-agent notifications,
	// messages from other sessions, AGENTS.md and environment context.
	injectedRole = "injected"
)

// codexContextualMessagePrefixes start the user messages Codex writes itself
// at the start of a session or turn; Codex tells them from typed input the same way.
var codexContextualMessagePrefixes = []string{"<environment_context>", "<user_instructions>", "# AGENTS.md instructions", "<skill>"}

// roleOfTextAPersonDidNotType relabels a "user" record by the app's own
// marker: Claude Code's isCompactSummary, isMeta and origin, its request
// copies (api-request-blob), and Codex's contextual message prefixes. Without
// a marker it stays "user".
func roleOfTextAPersonDidNotType(record, payload *orderedJSONValue) string {
	// What survives the replay rule in a request copy is text Claude Code
	// wrapped around the messages it sent, such as system notifications.
	if record.fieldString("type") == "api-request-blob" {
		return injectedRole
	}
	if record.fieldString("type") == "user" {
		switch origin := record.field("origin").fieldString("kind"); {
		case isTrue(record.field("isCompactSummary")):
			return compactionSummaryRole
		case isTrue(record.field("isMeta")), origin != "" && origin != "human":
			return injectedRole
		}
	}
	// Codex writes these twice, as a response item and as a progress event, in
	// either order; both copies get the same label, so either may be kept.
	var codexText string
	switch {
	case record.fieldString("type") == "response_item" && payload.fieldString("type") == "message":
		if content := payload.field("content"); content != nil && content.kind == orderedJSONArray && len(content.arrayItems) > 0 {
			codexText = content.arrayItems[0].fieldString("text")
		}
	case record.fieldString("type") == "event_msg" && payload.fieldString("type") == "user_message":
		codexText = payload.fieldString("message")
	}
	for _, prefix := range codexContextualMessagePrefixes {
		if strings.HasPrefix(strings.TrimSpace(codexText), prefix) {
			return injectedRole
		}
	}
	return "user"
}

func isTrue(value *orderedJSONValue) bool {
	return value != nil && value.kind == orderedJSONOther && value.otherLiteral == "true"
}

// isCodexEventThatEchoesAResponseItem: Codex writes most messages twice, once
// as a progress event and once as a response item, in either order.
func isCodexEventThatEchoesAResponseItem(record *orderedJSONValue) bool {
	return record.fieldString("type") == "event_msg" && codexEventTypesThatEchoAResponseItem[record.field("payload").fieldString("type")]
}

var stringThatIsOnlyAnIdentifier = regexp.MustCompile(`^(?:[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|[0-9a-fA-F]{16,})$`)

// t3QuotationLink is T3's quote comment: a markdown link whose URL carries the
// quoted assistant text ("text") and the person's comment on it ("comment").
var t3QuotationLink = regexp.MustCompile(`\[[^\]]*\]\((t3-citation://[^)\s]+)\)`)

type recordTextBlock struct {
	role string
	text string
	// isEchoOfEarlierText marks a block from an app's echo copy, skipped when
	// the session already showed the same text.
	isEchoOfEarlierText bool
}

// textBlocksOfRecord returns every distinct text block in one raw record.
func textBlocksOfRecord(record *orderedJSONValue) []recordTextBlock {
	message := record.field("message")
	payload := record.field("payload")
	role := firstNonEmpty(message.fieldString("role"), payload.fieldString("role"), payload.fieldString("type"), record.fieldString("type"), "?")
	if sharedRole, ok := roleNamedDifferentlyByApp[role]; ok {
		role = sharedRole
	}
	if role == "user" {
		role = roleOfTextAPersonDidNotType(record, payload)
	}
	isCodexEcho := isCodexEventThatEchoesAResponseItem(record)

	type part struct {
		value  *orderedJSONValue
		role   string
		isEcho bool
	}
	body := record
	var echoParts []part
	// pi's display copy of a tool's result.
	if details := message.field("details"); message.isObject() && details != nil && (details.kind == orderedJSONObject || details.kind == orderedJSONArray) {
		body = replaceField(record, "message", message.withoutKeys(map[string]bool{"details": true}))
		echoParts = append(echoParts, part{details, "tool-output", true})
	}
	// Claude Code's (toolUseResult) and Claude desktop's (tool_use_result) second
	// copy of a tool's result, kept for their own display.
	for _, key := range []string{"toolUseResult", "tool_use_result"} {
		if copyOfResult := record.field(key); copyOfResult != nil {
			echoParts = append(echoParts, part{copyOfResult, "tool-output", true})
		}
	}
	parts := append([]part{{body, role, isCodexEcho}}, echoParts...)
	// Codex's compacted record: the summary, when it is not encrypted, is in
	// payload.message; the rest replays earlier messages.
	if record.fieldString("type") == "compacted" && payload.isObject() {
		if summary := payload.field("message"); summary != nil {
			parts[0].value = replaceField(record, "payload", payload.withoutKeys(map[string]bool{"message": true}))
			parts = append(parts, part{summary, compactionSummaryRole, false})
		}
	}

	var blocks []recordTextBlock
	alreadyInThisRecord := map[string]bool{}
	for index, part := range parts {
		emit := func(blockRole, text string) {
			trimmed := strings.TrimSpace(text)
			if trimmed == "" || alreadyInThisRecord[trimmed] {
				return
			}
			alreadyInThisRecord[trimmed] = true
			blocks = append(blocks, recordTextBlock{role: blockRole, text: text, isEchoOfEarlierText: part.isEcho})
		}
		walkTextFields(part.value, part.role, "", index == 0, emit)
	}
	return blocks
}

func replaceField(value *orderedJSONValue, key string, replacement *orderedJSONValue) *orderedJSONValue {
	copied := &orderedJSONValue{kind: orderedJSONObject, objectKeys: value.objectKeys, objectValues: append([]*orderedJSONValue{}, value.objectValues...)}
	for index, objectKey := range copied.objectKeys {
		if objectKey == key {
			copied.objectValues[index] = replacement
		}
	}
	return copied
}

// walkTextFields emits the text of value. fieldName is the key it sits under;
// isEnvelope is true for a record and its message or payload, where the apps'
// bookkeeping fields live.
func walkTextFields(value *orderedJSONValue, role, fieldName string, isEnvelope bool, emit func(role, text string)) {
	if value == nil {
		return
	}
	switch value.kind {
	case orderedJSONString:
		text := value.stringValue
		if strings.HasPrefix(text, "data:") && strings.Contains(prefixOf(text, 80), ";base64,") {
			emit(role, "[image]")
		} else if !stringThatIsOnlyAnIdentifier.MatchString(strings.TrimSpace(text)) {
			if fieldName != "" && !proseKeys[fieldName] {
				text = fieldName + ": " + text
			}
			emit(role, text)
		}
	case orderedJSONOther:
		// A false flag or an empty value says nothing worth finding.
		if fieldName != "" && value.otherLiteral != "null" && value.otherLiteral != "false" {
			emit(role, fieldName+": "+value.otherLiteral)
		}
	case orderedJSONArray:
		for _, item := range value.arrayItems {
			walkTextFields(item, role, fieldName, false, emit)
		}
	case orderedJSONObject:
		contentType := value.fieldString("type")
		source := value.field("source")
		if contentType == "image" || contentType == "input_image" || source.fieldString("type") == "base64" ||
			(source != nil && source.kind == orderedJSONString && strings.Contains(prefixOf(source.stringValue, 60), "base64")) {
			emit(role, "[image]")
			return
		}
		blockRole := role
		if named, ok := roleOfContentType[contentType]; ok {
			blockRole = named
		}
		objectValue := value
		// A tool's inputs (Claude Code's "input", pi's "arguments") read as
		// "field: value", every value kept.
		for _, inputKey := range []string{"input", "arguments"} {
			input := value.field(inputKey)
			if blockRole != "tool-call" || !input.isObject() {
				continue
			}
			for index, key := range input.objectKeys {
				inputValue := input.objectValues[index]
				if inputValue.kind == orderedJSONString {
					emit(blockRole, key+": "+inputValue.stringValue)
				} else {
					emit(blockRole, key+": "+inputValue.compactJSONText())
				}
			}
			objectValue = objectValue.withoutKeys(map[string]bool{inputKey: true})
		}
		for index, key := range objectValue.objectKeys {
			if keysSkippedAtAnyDepth[key] || (isEnvelope && envelopeMetadataKeys[key]) {
				continue
			}
			childIsEnvelope := isEnvelope && (key == "message" || key == "payload")
			walkTextFields(objectValue.objectValues[index], blockRole, key, childIsEnvelope, emit)
		}
	}
}

// walkJSONFile emits a whole JSON file as labelled text, and reads strings
// that are themselves JSON (saved browser results) the same way.
func walkJSONFile(value *orderedJSONValue, emit func(text string)) {
	var walk func(value *orderedJSONValue, fieldName string)
	walk = func(value *orderedJSONValue, fieldName string) {
		if value.kind == orderedJSONString {
			trimmed := strings.TrimSpace(value.stringValue)
			if (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) && json.Valid([]byte(trimmed)) {
				if nested, err := parseOrderedJSON([]byte(trimmed)); err == nil {
					walk(nested, fieldName)
					return
				}
			}
		}
		switch value.kind {
		case orderedJSONObject:
			for index, key := range value.objectKeys {
				walk(value.objectValues[index], key)
			}
		case orderedJSONArray:
			for _, item := range value.arrayItems {
				walk(item, fieldName)
			}
		default:
			walkTextFields(value, "tool-output", fieldName, false, func(_, text string) { emit(text) })
		}
	}
	walk(value, "")
}

// textSegment is part of a block: running text, or text a person quoted.
type textSegment struct {
	text        string
	isQuotation bool
}

// splitT3Quotations separates T3 quote comments into the quoted assistant text
// and the person's own comment, so a search for the human's words does not return
// the proposal they were answering as if they had written it.
func splitT3Quotations(text string) []textSegment {
	if !strings.Contains(text, "t3-citation://") {
		return []textSegment{{text: text}}
	}
	var segments []textSegment
	position := 0
	for _, match := range t3QuotationLink.FindAllStringSubmatchIndex(text, -1) {
		segments = append(segments, textSegment{text: text[position:match[0]]})
		position = match[1]
		parsed, err := url.Parse(text[match[2]:match[3]])
		if err != nil {
			segments = append(segments, textSegment{text: text[match[0]:match[1]]})
			continue
		}
		query := parsed.Query()
		segments = append(segments, textSegment{text: query.Get("text"), isQuotation: true}, textSegment{text: query.Get("comment")})
	}
	return append(segments, textSegment{text: text[position:]})
}

// cleanBlockText removes control characters: a NUL byte makes rg treat the
// whole file as binary and hide its matches.
func cleanBlockText(text string) string {
	return strings.TrimSpace(removeControlCharacters(text))
}

func isControlCharacter(character rune) bool {
	return character < 0x20 && character != '\t' && character != '\n' || character == 0x7f
}

func removeControlCharacters(text string) string {
	if strings.IndexFunc(text, isControlCharacter) < 0 {
		return text
	}
	return strings.Map(func(character rune) rune {
		if isControlCharacter(character) {
			return -1
		}
		return character
	}, text)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func prefixOf(text string, length int) string {
	if len(text) < length {
		return text
	}
	return text[:length]
}
