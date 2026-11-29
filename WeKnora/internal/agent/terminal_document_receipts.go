package agent

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/types"
)

func (e *AgentEngine) terminalDocumentReceiptFindings(ctx context.Context, state *types.AgentState, record coverageRecord, attempts []coverageAttempt) []coverageEvidence {
	if state == nil {
		return nil
	}
	native := make(map[string]coverageAttempt)
	for _, attempt := range attempts {
		if attempt.Operation == agenttools.ToolReadDocument && attempt.Success {
			native[attempt.ToolCallID] = attempt
		}
	}
	var reads []types.ToolCall
	currentFiles := make(map[[2]string]string)
	for _, step := range state.RoundSteps[min(e.turnReview.TerminalStartStep, len(state.RoundSteps)):] {
		for _, call := range step.ToolCalls {
			attempt := native[call.ID]
			if call.Target == nil && attempt.EvidenceID != "" && attempt.result == call.Result &&
				call.ExecutionName() == agenttools.ToolReadDocument && agenttools.IsCurrentDocumentRead(e.toolRegistry, call.Result) {
				reads = append(reads, call)
				data := call.Result.Data
				if hash := documentReceiptFileHash(data); hash != "" {
					currentFiles[[2]string{sourceNavigationString(data, "knowledge_base_id"), sourceNavigationString(data, "knowledge_id")}] = hash
				}
			}
		}
	}
	var facts []coverageEvidence
	for _, read := range reads {
		for _, receipt := range documentReceiptObservations(read, reads) {
			item := receipt.Fact
			item.Revision, item.AuthScope = record.Revision, record.AuthScope
			item.EvidenceID = native[read.ID].EvidenceID
			currentHash := currentFiles[comparisonPhysicalSource(item)]
			if (currentHash == "" || currentHash == receipt.Source.FileHash) &&
				e.coverageEvidenceAllowed(ctx, nil, item) && coverageCurrentEvidence(record, item) {
				facts = append(facts, item)
			}
		}
	}
	return facts
}

type documentReceiptChunk struct {
	evidence coverageEvidence
	source   InterruptedSource
	text     string
}

// Keep the actual passage and an independently recheckable chunk snapshot.
// A vision description is a reading of a selected image, never the chunk body.
func documentReceiptObservations(call types.ToolCall, reads []types.ToolCall) []interruptedObservation {
	if call.ID == "" || call.Target != nil || call.ExecutionName() != agenttools.ToolReadDocument ||
		call.Result == nil || !call.Result.Success || call.Result.PreflightRejected {
		return nil
	}
	data := call.Result.Data
	base := coverageEvidence{Kind: "body", Operation: call.ExecutionName(), SourceDomain: "knowledge",
		SourceID: sourceNavigationString(data, "knowledge_id"), KnowledgeBaseID: sourceNavigationString(data, "knowledge_base_id"),
		SourceTitle: sourceNavigationString(data, "knowledge_title"), Bound: true, ToolCallID: call.ID}
	base.KnowledgeID = base.SourceID
	base.EvidenceID = reviewDigest([]string{base.ToolCallID, base.SourceID, base.Operation})
	if base.SourceID == "" || base.KnowledgeBaseID == "" || base.SourceTitle == "" || citationInt(data["fetched_chunks"]) == 0 {
		return nil
	}
	fileHash := documentReceiptFileHash(data)
	if data["offset_space"] == "physical_page_chunks" {
		base.Page = citationInt(data["page"])
	}

	chunks := make(map[string]documentReceiptChunk)
	var order []string
	add := func(id, text, pointer, digest, snapshot string, page, prefixBytes int) {
		if _, exists := chunks[id]; exists {
			return
		}
		item := base
		item.ChunkID, item.Page, item.JSONPointer = id, page, pointer
		item.SnapshotHash = snapshot
		source := interruptedDocumentObservation(item).Source
		source.FileHash, source.ContentSHA256, source.ContentPrefixBytes = fileHash, digest, prefixBytes
		item.ContentHash = digest
		chunks[id] = documentReceiptChunk{evidence: item, source: source, text: text}
		order = append(order, id)
	}
	for index, row := range sourceNavigationRows(data["chunks"]) {
		id, body := sourceNavigationString(row, "chunk_id"), sourceNavigationString(row, "content")
		if id == "" || body == "" || row["knowledge_id"] != base.SourceID {
			continue
		}
		page := citationInt(row["page"])
		if page == 0 {
			page = base.Page
		}
		digest := sourceNavigationString(reviewAsMap(row["content_source_view"]), "origin_sha256")
		if digest == "" {
			digest = candidateTextDigest(body)
		}
		add(id, body, fmt.Sprintf("/data/chunks/%d/content", index), digest, coverageDocumentSnapshot(reviewAsMap(row), data), page, 0)
	}
	// The native catalog is a typed slice. Archived/SSE payloads contain
	// ordinary JSON objects, with the same selectors and indexes.
	catalog := documentReceiptRows(data["image_catalog"])
	for index, image := range catalog {
		id, page := sourceNavigationString(image, "chunk_id"), citationInt(image["page"])
		body := sourceNavigationString(image, "source_context")
		if image["knowledge_id"] != base.SourceID || body == "" || page <= 0 || !coverageContainsString(data["chunk_ids"], id) ||
			base.Page != page && image["page_verified"] != true {
			continue
		}
		// A pruned stored result can retain the native catalog's chunk prefix.
		add(id, body, fmt.Sprintf("/data/image_catalog/%d/source_context", index), candidateTextDigest(body), "", page, len(body))
	}
	var result []interruptedObservation
	for _, id := range order {
		chunk := chunks[id]
		if chunk.source.ContentPrefixBytes > 0 && coverageReadPage(map[string]any{"page": chunk.evidence.Page}, data) == 0 {
			continue // Outside a performed page read, catalog context is navigation.
		}
		body := terminalDocumentComment.ReplaceAllString(documentFakeToolEnvelope.ReplaceAllString(documentCodeFence.ReplaceAllString(chunk.text, ""), ""), "")
		for _, line := range strings.Split(body, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "#") || strings.HasPrefix(line, "![") {
				continue
			}
			text := strings.TrimSpace(documentSourceProse(line))
			numeric := maskCitedPageLocator(documentNumericProse(line), chunk.evidence.Page)
			if documentReceiptNoiseLine(text) || !documentReceiptHasReading(numeric) {
				continue
			}
			if !strings.ContainsFunc(text, unicode.IsLetter) && !documentReceiptDataTableLine(text) {
				continue
			}
			item := chunk.evidence
			if label, _, found := strings.Cut(strings.Replace(text, "：", ":", 1), ":"); found {
				item.Metric = strings.Trim(label, "-*# ")
			}
			item.ReportedValue, item.Raw = text, text
			result = append(result, interruptedObservation{Source: chunk.source, Fact: item, ReadReceipt: true})
		}
	}

	descriptions := reviewAsSlice(data["image_descriptions"])
	for _, read := range sourceNavigationRows(data["image_evidence"]) {
		index := coverageOffset(read["returned_image_index"])
		ref, id, page := sourceNavigationString(read, "reference"), sourceNavigationString(read, "chunk_id"), citationInt(read["page"])
		if read["read_success"] != true || index == nil || *index < 0 || *index >= len(descriptions) ||
			ref == "" || page <= 0 || read["knowledge_id"] != base.SourceID || !coverageContainsString(data["chunk_ids"], id) {
			continue
		}
		if _, stored := types.ParseResourcePath(ref); !stored {
			if _, valid := reviewOriginalMediaCatalogReference(data, read, ref); !valid {
				continue
			}
		}
		if base.Page != page && !slices.ContainsFunc(catalog, func(image map[string]any) bool {
			return image["page_verified"] == true && reviewImageIdentityMatches(read, image)
		}) {
			continue
		}
		description, _ := descriptions[*index].(string)
		if description == "" {
			continue
		}
		item := base
		item.Object, item.ChunkID, item.Page = ref, id, page
		item.JSONPointer = fmt.Sprintf("/data/image_descriptions/%d", *index)
		item.ContentHash = candidateTextDigest(description)
		source := interruptedDocumentObservation(item).Source
		source.FileHash = fileHash
		if chunk, exists := chunks[id]; exists {
			source.ContentSHA256, source.ContentPrefixBytes = chunk.source.ContentSHA256, chunk.source.ContentPrefixBytes
			item.SnapshotHash = chunk.evidence.SnapshotHash
		}
		source.ImageReference, source.ImageSHA256 = ref, sourceNavigationString(read, "sha256")
		table, rows, fields := documentReceiptTable(item, fileHash, reads)
		item.Sheet = table
		for _, observation := range documentImageReceiptValues(item, source, description, rows) {
			// Focus is the model's read locator. Only a verbatim real header
			// corroborated by a peer receipt can prioritize that pairing.
			observation.Focused = slices.Contains(fields, any(observation.Fact.Metric)) &&
				strings.Contains(sourceNavigationString(call.ExecutionArgs(), "focus"), observation.Fact.Metric)
			result = append(result, observation)
		}
	}
	return result
}

// A stored page can include chart chrome and image-file captions beside the
// sentence that actually states a reading. Keep the sentence and a labeled
// measurement. Drop separator grids and path-shaped asset captions by shape,
// without naming a source, a question, or a value.
func documentReceiptNoiseLine(text string) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return true
	}
	if documentReceiptAssetPath.MatchString(text) {
		return true
	}
	return documentReceiptSeparatorDump(text)
}

var documentReceiptAssetPath = regexp.MustCompile(`(?:^|[\s·:：,，;；()（）\[\]"'“”])(?:[A-Za-z0-9_.-]+/)+[A-Za-z0-9_.-]+\.[A-Za-z0-9]{2,5}\b`)

func documentReceiptSeparatorDump(text string) bool {
	pipes := strings.Count(text, "|") + strings.Count(text, "｜")
	var fields []string
	if pipes >= 2 {
		fields = strings.FieldsFunc(text, func(r rune) bool { return r == '|' || r == '｜' || r == '\t' })
	} else {
		fields = strings.Fields(text)
		if len(fields) < 8 {
			return false
		}
	}
	fields = slices.DeleteFunc(fields, func(field string) bool { return strings.TrimSpace(field) == "" })
	if len(fields) < 2 {
		return false
	}
	// Most cells on an axis or legend are a monotone integer scale, months,
	// season labels, or a unit in parentheses. A data row is a label plus
	// measured values, often with a decimal, and is kept.
	if documentReceiptAxisLegend(fields) {
		return true
	}
	if documentReceiptLabeledRow(fields) || documentReceiptHasMeasuredValues(fields) {
		return false
	}
	if pipes >= 3 {
		return true
	}
	return documentReceiptMostlyTicks(fields)
}

func documentReceiptAxisLegend(fields []string) bool {
	if len(fields) < 3 {
		return false
	}
	var ints []int
	axis, measurements := 0, 0
	for _, field := range fields {
		field = strings.TrimSpace(field)
		switch {
		case documentReceiptUnitParen(field), documentReceiptMonthLabel(field), documentReceiptSeasonLabel(field):
			axis++
		case documentReceiptPureInteger(field):
			n, _ := strconv.Atoi(strings.TrimLeft(strings.TrimSpace(field), "+"))
			ints = append(ints, n)
		case documentReceiptDecimalValue(field):
			measurements++
		}
	}
	if documentReceiptMonotonicScale(ints) {
		axis += len(ints)
	} else {
		measurements += len(ints)
	}
	if measurements >= 2 && measurements >= axis {
		return false
	}
	return axis*2 > len(fields) && measurements < 2
}

var (
	documentReceiptSeasonPattern  = regexp.MustCompile(`^(\d{2,4})/(\d{2})$`)
	documentReceiptMonthPattern   = regexp.MustCompile(`^(\d{1,2})月$`)
	documentReceiptUnitPattern    = regexp.MustCompile(`^[（(][^0-9|｜]{0,12}[)）]$`)
	documentReceiptIntegerPattern = regexp.MustCompile(`^[+-]?\d+$`)
)

func documentReceiptUnitParen(field string) bool {
	return documentReceiptUnitPattern.MatchString(strings.TrimSpace(field))
}

func documentReceiptMonthLabel(field string) bool {
	match := documentReceiptMonthPattern.FindStringSubmatch(strings.TrimSpace(field))
	if match == nil {
		return false
	}
	month, _ := strconv.Atoi(match[1])
	return month >= 1 && month <= 12
}

func documentReceiptSeasonLabel(field string) bool {
	return documentReceiptSeasonPattern.MatchString(strings.TrimSpace(field))
}

func documentReceiptPureInteger(field string) bool {
	return documentReceiptIntegerPattern.MatchString(strings.TrimSpace(field))
}

func documentReceiptDecimalValue(field string) bool {
	field = strings.Trim(strings.TrimSpace(field), " *`")
	if field == "" || documentReceiptSeasonLabel(field) || documentReceiptPureInteger(field) {
		return false
	}
	if !strings.ContainsAny(field, ".．") {
		return false
	}
	number := proseNumber.FindString(strings.ReplaceAll(field, "．", "."))
	if number == "" || !strings.Contains(number, ".") {
		return false
	}
	rest := strings.Trim(strings.Replace(field, number, "", 1), " *`%％")
	return utf8.RuneCountInString(rest) <= 6
}

func documentReceiptMonotonicScale(values []int) bool {
	if len(values) < 3 {
		return false
	}
	up, down := true, true
	for i := 1; i < len(values); i++ {
		switch {
		case values[i] > values[i-1]:
			down = false
		case values[i] < values[i-1]:
			up = false
		default:
			return false
		}
	}
	return up || down
}

func documentReceiptHasMeasuredValues(fields []string) bool {
	measured := 0
	for _, field := range fields {
		if documentReceiptDecimalValue(strings.TrimSpace(field)) {
			measured++
		}
	}
	return measured >= 2
}

func documentReceiptLabeledRow(fields []string) bool {
	label, value := false, false
	for _, field := range fields {
		field = strings.TrimSpace(field)
		if documentReceiptValueField(field) {
			value = true
			continue
		}
		if documentReceiptLabelField(field) {
			label = true
		}
	}
	return label && value
}

func documentReceiptValueField(field string) bool {
	field = strings.Trim(field, " *`")
	if field == "" {
		return false
	}
	if documentTableNumber.MatchString(field) || coverageAnalysisDay(field) {
		return true
	}
	number := proseNumber.FindString(field)
	if number == "" {
		return false
	}
	rest := strings.Trim(strings.Replace(field, number, "", 1), " *`")
	return rest == "" || utf8.RuneCountInString(rest) <= 4
}

func documentReceiptLabelField(field string) bool {
	if documentReceiptTick(field) {
		return false
	}
	letters := 0
	for _, r := range field {
		if unicode.IsLetter(r) {
			letters++
		}
	}
	return letters >= 2
}

func documentReceiptMostlyTicks(fields []string) bool {
	if len(fields) == 0 {
		return false
	}
	ticks := 0
	for _, field := range fields {
		if documentReceiptTick(field) {
			ticks++
		}
	}
	return ticks*5 >= len(fields)*4
}

func documentReceiptTick(field string) bool {
	field = strings.Trim(field, "()（）[]【】*%％·,，:：")
	if field == "" {
		return false
	}
	if documentTableNumber.MatchString(field) || coverageAnalysisDay(field) {
		return true
	}
	trimmed := strings.TrimRight(field, "月年日")
	if trimmed != field && trimmed != "" && documentTableNumber.MatchString(trimmed) {
		return true
	}
	if utf8.RuneCountInString(field) > 16 || strings.ContainsFunc(field, func(r rune) bool { return unicode.Is(unicode.Han, r) }) {
		return false
	}
	return proseNumber.MatchString(field)
}

func documentReceiptHasReading(text string) bool {
	for _, match := range proseNumber.FindAllStringIndex(text, -1) {
		// Do not promote digits inside a source part, resource label or id.
		if match[0] == 0 {
			return true
		}
		previous := text[match[0]-1]
		if (previous < 'a' || previous > 'z') && (previous < 'A' || previous > 'Z') && previous != '_' {
			return true
		}
	}
	return false
}

func documentReceiptFileHash(data map[string]any) string {
	metadata := coverageObject(coverageObject(data["document"])["metadata"])
	return sourceNavigationString(coverageObject(metadata["_content_processing_v1"]), "source_hash")
}

func documentReceiptRows(value any) []map[string]any {
	if rows := sourceNavigationRows(value); rows != nil {
		return rows
	}
	return sourceNavigationRows(reviewAsSlice(value))
}

func documentReceiptTable(item coverageEvidence, fileHash string, reads []types.ToolCall) (title string, rows, fields []any) {
	for _, call := range reads {
		if call.Target != nil || call.ExecutionName() != agenttools.ToolReadDocument || call.Result == nil ||
			!call.Result.Success || call.Result.PreflightRejected {
			continue
		}
		data := call.Result.Data
		if data["knowledge_id"] != item.SourceID || data["knowledge_base_id"] != item.KnowledgeBaseID ||
			fileHash != documentReceiptFileHash(data) {
			continue
		}
		for _, table := range documentReceiptRows(data["table_candidates"]) {
			if table["figure_id"] != item.Object || table["body_chunk_id"] != item.ChunkID || citationInt(table["page"]) != item.Page {
				continue
			}
			if label := sourceNavigationString(table, "title"); title == "" || title == label {
				title, rows, fields = label, reviewAsSlice(table["row_labels"]), reviewAsSlice(table["column_headers"])
			}
		}
	}
	return title, rows, fields
}

func documentImageReceiptValues(base coverageEvidence, source InterruptedSource, description string, rows []any) []interruptedObservation {
	var values []interruptedObservation
	period, observed := "", false
	for _, line := range strings.Split(documentSourceProse(description), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		label, value, found := strings.Cut(strings.Replace(strings.TrimLeft(line, "-* "), "：", ":", 1), ":")
		label, value = strings.Trim(label, "*` "), strings.Trim(value, "*` ")
		if found && label != "" && strings.ContainsFunc(label, unicode.IsLetter) && documentTableNumber.MatchString(value) {
			item := base
			item.Metric, item.Column, item.ReportedValue, item.Raw = label, label, value, value
			item.Date, item.RowLabel, item.Period = period, period, period
			values = append(values, interruptedObservation{Source: source, Fact: item, ReadReceipt: true})
			observed = true
		} else if row := documentReceiptPeriod(line, rows); row != "" {
			period = row
		} else if observed {
			break // The first block is the labeled readings, later prose may give guesses or mappings.
		}
	}
	return values
}

func documentReceiptPeriod(line string, rows []any) string {
	// An exact row label may be quoted in the visual reading's heading.
	// A date elsewhere in the description never becomes the row's period.
	label := strings.Trim(line, " #:：*")
	if slices.Contains(rows, any(label)) || documentReceiptCalendarLabel(label) {
		return label
	}
	match := ""
	for _, raw := range rows {
		row, _ := raw.(string)
		if row == "" || !slices.ContainsFunc([][2]string{{"\"", "\""}, {"“", "”"}, {"‘", "’"}, {"`", "`"}}, func(pair [2]string) bool {
			return strings.Contains(line, pair[0]+row+pair[1])
		}) {
			continue
		}
		if match != "" && match != row {
			return ""
		}
		match = row
	}
	return match
}

func documentReceiptCalendarLabel(label string) bool {
	if coverageAnalysisDay(label) {
		return true
	}
	period, err := time.Parse("2006-01", label)
	return err == nil && period.Format("2006-01") == label
}
