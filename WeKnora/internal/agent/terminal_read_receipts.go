package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/types"
)

const (
	terminalReceiptPassageLimit = 5
	terminalReceiptPassageRunes = 1200
	terminalReceiptExcerptRunes = 160
)

// The live ledger and interrupted history both check native execution before
// calling this projection. The underlying result contract binds SQL values to
// their loaded inputs and keeps catalog entries separate from measured values.
func terminalStructuredReceiptEvidence(base coverageEvidence, args, data map[string]any) []coverageEvidence {
	return coverageStructuredEvidence(base, args, data, base.Operation == "analyze_table", coverageProjectionOptions{finalRead: true, terminalReceipts: true})
}

func terminalStructuredReceiptValue(item coverageEvidence) bool {
	if !item.Bound || terminalCoverageLabel(item) == "" {
		return false
	}
	if item.Kind == "gap" {
		return item.Complete && coverageExactRange(item)
	}
	if item.Metric == "" || item.Kind != "cell" && item.Kind != "last_valid" && item.Kind != "derived" {
		return false
	}
	if coverageAnalysisEndpoint(item) {
		// A pre-SQL endpoint by itself does not authenticate a cell in the
		// executed row. The direct-cell projection checks value and date cell.
		return false
	}
	if item.Kind == "derived" && item.Extremum == "" && !coverageExactRange(item) {
		return false // SQL output has no transport period or field by default.
	}
	_, numeric := coverageComparisonNumber(item)
	return numeric && (item.Date != "" || item.Period != "" || coverageExactRange(item))
}

// Current task bindings take precedence over goal metadata. If neither aligns
// the actual receipts, each original field is still attributable as read.
func (e *AgentEngine) terminalSelectReceiptValues(ctx context.Context, record coverageRecord, targets []taskCoverageTarget, readings []coverageEvidence) []coverageEvidence {
	if len(targets) == 0 {
		return readings
	}
	selected := make([]bool, len(readings))
	for _, target := range targets {
		var bound, aligned, sameTable, authorized, extrema []int
		from, to, _ := coverageTargetDateRange(target)
		for i, item := range readings {
			if !e.coverageEvidenceAllowed(ctx, &target, item) || item.Kind != "last_valid" && item.Date != "" &&
				(from != "" && item.Date < from || to != "" && item.Date > to) {
				continue
			}
			authorized = append(authorized, i)
			if item.Extremum != "" && item.PeriodFrom == from && item.PeriodTo == to {
				extrema = append(extrema, i)
			}
			if _, matches := coveragePrimaryField(target, record, item); matches {
				bound = append(bound, i)
				continue
			}
			if target.Table != "" && target.Table != item.Sheet {
				continue
			}
			sameTable = append(sameTable, i)
			if target.Metric != "" && target.Metric == item.Metric {
				aligned = append(aligned, i)
			}
		}
		var choices []int
		switch {
		case len(bound) != 0:
			choices = bound
		case len(aligned) != 0:
			choices = aligned
		case target.Delivery["aggregation"] == "min_max" && len(extrema) != 0:
			choices = extrema
		case len(sameTable) != 0:
			choices = sameTable
		default:
			// An advisory table label or period may not match the actual
			// read. Keep each authorized source receipt attributable.
			choices = authorized
		}
		if target.Delivery["aggregation"] == "min_max" && slices.ContainsFunc(choices, func(i int) bool {
			return readings[i].Extremum == "min"
		}) && slices.ContainsFunc(choices, func(i int) bool {
			return readings[i].Extremum == "max"
		}) {
			choices = slices.DeleteFunc(slices.Clone(choices), func(i int) bool { return readings[i].Extremum == "" })
		}
		for _, i := range choices {
			selected[i] = true
		}
	}
	var result []coverageEvidence
	for i, item := range readings {
		if selected[i] {
			result = append(result, item)
		}
	}
	return result
}

func (e *AgentEngine) terminalReadReceiptPublication(ctx context.Context, state *types.AgentState, delivery terminalCoverageDelivery, baseline terminalCoveragePublication, failure terminalFailure) terminalCoveragePublication {
	if !terminalReadReceiptsAnswerEnabled() || !e.finalReadPublicationEligible(state) || baseline.complete {
		return terminalCoveragePublication{}
	}
	hasMeasurement := slices.ContainsFunc(delivery.facts, func(fact terminalCoverageFact) bool {
		return fact.Evidence.Kind != "gap" &&
			(fact.Evidence.Kind == "body" && fact.Evidence.ReportedValue != "" || terminalStructuredReceiptValue(fact.Evidence))
	})
	hasBoundary := slices.ContainsFunc(delivery.facts, func(fact terminalCoverageFact) bool {
		return fact.Evidence.Kind == "gap" && fact.Evidence.Complete
	})
	planned := coverageDraftReview{targets: delivery.requested, record: delivery.record, directory: delivery.hasDirectory}
	keepBaseline := baseline.answer != "" && (hasMeasurement || hasBoundary || !planned.requiresReading())
	missingSide := keepBaseline && baseline.partial && delivery.comparisonGap != ""
	missingEndpoint := keepBaseline && hasBoundary && !hasMeasurement
	if keepBaseline && !missingSide && !missingEndpoint {
		return terminalCoveragePublication{}
	}
	record, attempts := e.projectTerminalCoverage(ctx, state, terminalCoverageOptions{
		finalRead: true, useDirectoryIdentity: true, readReceipts: true,
	})
	record.Evidence = append(record.Evidence, inspectedPublishedLastValid(record)...)
	documentReadings := e.terminalDocumentReceiptFindings(ctx, state, record, attempts)
	var readings []coverageEvidence
	for _, item := range record.Evidence {
		if !terminalStructuredReceiptValue(item) || !coverageCurrentEvidence(record, item) ||
			item.WorkbookSnapshotHash != "" && item.WorkbookBound && !coverageCurrentAnalysisWorkbook(record, item) {
			continue
		}
		if item.SourceTitle == "" {
			_, item.SourceTitle = terminalDirectoryWorkbook(record, item)
		}
		readings = append(readings, item)
	}

	if failure == terminalSourceChanged {
		delivery.facts, delivery.conclusions, delivery.comparisonValues = nil, nil, nil
		delivery.comparisonUnit = ""
	}
	delivery.record = record
	delivery.receiptAnswer = true
	priorFacts := slices.Clone(delivery.facts)
	if missingSide {
		readings, documentReadings = e.terminalMissingSideReadings(ctx, delivery, readings, documentReadings)
		if len(readings) == 0 && len(documentReadings) == 0 {
			return terminalCoveragePublication{}
		}
	} else if missingEndpoint {
		readings = slices.DeleteFunc(readings, func(item coverageEvidence) bool {
			return !slices.ContainsFunc(priorFacts, func(fact terminalCoverageFact) bool {
				return fact.Evidence.Kind == "gap" && delivery.nearestValue(fact.Evidence, item)
			})
		})
		if len(readings) == 0 {
			return terminalCoveragePublication{}
		}
		documentReadings = nil
	}
	// A usable draft outranks a page of excerpts. Structured extrema, latest
	// values and aligned cells still answer on their own, so a draft that
	// omits them does not replace that short reading.
	if draft := e.terminalUncheckedDraft(ctx, state, failure); draft != "" &&
		!slices.ContainsFunc(readings, terminalStructuredShortReading) && stateReadDocument(state) {
		if sentence := delivery.receiptAnswerSentence(terminalSupplementReadings(e.turnReview.Query, delivery.requested, readings, documentReadings, draft)); sentence != "" {
			draft += "\n\n" + sentence
		}
		return terminalCoveragePublication{answer: draft, partial: true, notice: draft}
	}
	documentReadings = terminalFocusDocumentPassages(e.turnReview.Query, delivery.requested, readings, documentReadings)
	delivery.facts = nil
	var seen []coverageEvidence
	add := func(fact terminalCoverageFact) {
		item := fact.Evidence
		if item.Kind == "gap" && slices.ContainsFunc(readings, func(other coverageEvidence) bool {
			return other.Kind != "gap" && item.SeriesID != "" && item.SeriesID == other.SeriesID &&
				item.SourceID == other.SourceID && item.KnowledgeBaseID == other.KnowledgeBaseID && item.Sheet == other.Sheet &&
				coverageSameEndpointSnapshot(item, other) &&
				(item.Period != "" && item.Period == other.Period || item.PeriodFrom != "" && other.Date >= item.PeriodFrom && other.Date <= item.PeriodTo)
		}) {
			return // Keep observed readings when native coverage claims conflict.
		}
		if slices.ContainsFunc(seen, func(prior coverageEvidence) bool {
			if terminalCoverageFactKey(prior) == terminalCoverageFactKey(item) {
				return true
			}
			return item.Kind != "gap" && prior.Kind != "gap" && coverageSameOriginalCell(item, prior) &&
				(item.Extremum == "" || item.Extremum == prior.Extremum && item.PeriodFrom == prior.PeriodFrom && item.PeriodTo == prior.PeriodTo) &&
				coverageSameOriginalValue(item.Raw, prior.Raw)
		}) {
			return
		}
		seen = append(seen, item)
		delivery.facts = append(delivery.facts, fact)
	}
	for _, fact := range priorFacts {
		if fact.Evidence.Kind == "body" && fact.Evidence.ReportedValue != "" || terminalStructuredReceiptValue(fact.Evidence) {
			add(fact)
		}
	}
	for _, item := range e.terminalSelectReceiptValues(ctx, record, delivery.requested, readings) {
		role := "scoped_value"
		switch item.Kind {
		case "gap":
			role = "coverage_boundary"
		case "last_valid":
			role = "last_valid_value"
		}
		add(terminalCoverageFact{coverageFact{role, item}, true})
	}
	for _, item := range documentReadings {
		add(terminalCoverageFact{coverageFact{"source_passage", item}, true})
	}
	if len(delivery.facts) == 0 {
		if draft := e.terminalUncheckedDraft(ctx, state, failure); draft != "" && stateReadDocument(state) {
			return terminalCoveragePublication{answer: draft, partial: true, notice: draft}
		}
		return terminalCoveragePublication{}
	}
	// Findings from unpaired sources can be shown independently. The older
	// gap/status prose was based on draft admission, which says nothing about
	// the values that an independently attributed source actually returned.
	delivery.missing = nil
	if len(delivery.conclusions) == 0 && len(documentReadings) > 0 {
		for _, target := range delivery.requested {
			scoped := e.coverageRecordForTarget(ctx, target, record)
			observed := finalTableReadings{observations: slices.DeleteFunc(slices.Clone(documentReadings), func(item coverageEvidence) bool {
				return item.Metric == "" || !e.coverageEvidenceAllowed(ctx, &target, item)
			})}
			if pair, aligned := e.tableReceiptReadingsWithDraftAttribution(target, scoped, "", true, &observed); aligned && len(pair) == 2 {
				delivery.addComparison(pair, true)
				if missingSide && len(delivery.conclusions) > 0 {
					// Preserve the distinction between the checked comparison and
					// unrelated numbers on a page or in a wide structured row.
					delivery.facts, seen = nil, nil
					for _, fact := range pair {
						add(terminalCoverageFact{fact, true})
					}
					break
				}
			}
		}
	}
	if len(delivery.conclusions) == 0 && !missingSide {
		if sentence := delivery.receiptAnswerSentence(documentReadings); sentence != "" {
			delivery.conclusions = []string{sentence}
		}
	}
	if len(delivery.conclusions) > 0 || failure == terminalSourceChanged {
		delivery.comparisonGap = ""
	} else if delivery.comparisonGap != "" && terminalReceiptsHaveMultipleValueSources(delivery.facts) {
		delivery.comparisonGap = delivery.text("这些来源各自报告了读数，统计口径仍待核对。", "The sources each report a reading. Their measurement bases still need to be aligned.")
	}
	result := delivery.renderPublication(failure)
	if result.answer != "" && missingSide && len(delivery.conclusions) > 0 && failure != terminalSourceChanged && failure != terminalInterrupted {
		result.complete = true
	} else if result.answer != "" && missingEndpoint {
		result.notice, result.partial = baseline.notice, baseline.partial
	} else if result.answer != "" {
		result.partial, result.notice = true, result.answer
	}
	return result
}

func (e *AgentEngine) terminalMissingSideReadings(ctx context.Context, delivery terminalCoverageDelivery, structured, documents []coverageEvidence) ([]coverageEvidence, []coverageEvidence) {
	// Only fill a comparison side with a reading for the planned field and
	// period, from a source whose value is not already present in the answer.
	missingSide := func(item coverageEvidence) bool {
		_, numeric := coverageComparisonNumber(item)
		if !numeric || item.Metric == "" || slices.ContainsFunc(delivery.facts, func(fact terminalCoverageFact) bool {
			prior := fact.Evidence
			if comparisonPhysicalSource(prior) != comparisonPhysicalSource(item) {
				return false
			}
			_, hasValue := coverageComparisonNumber(prior)
			return hasValue && prior.Kind != "gap"
		}) {
			return false
		}
		for _, target := range delivery.requested {
			if !plannedTableComparison(target) || target.Table != "" && item.Sheet != target.Table || !e.coverageEvidenceAllowed(ctx, &target, item) {
				continue
			}
			from, to, grain := coverageTargetDateRange(target)
			if from == "" || to == "" || item.Date != to && !comparisonNativeRowPeriod(item.Period, from, to, grain) {
				continue
			}
			if item.Metric == target.Metric || slices.ContainsFunc(delivery.facts, func(fact terminalCoverageFact) bool {
				return fact.Role == "scoped_value" && fact.Evidence.Metric == item.Metric
			}) {
				return true
			}
		}
		return false
	}
	exclude := func(item coverageEvidence) bool { return !missingSide(item) }
	return slices.DeleteFunc(slices.Clone(structured), exclude), slices.DeleteFunc(slices.Clone(documents), exclude)
}

func terminalReceiptsHaveMultipleValueSources(facts []terminalCoverageFact) bool {
	var first [2]string
	for _, fact := range facts {
		if fact.Evidence.Kind == "gap" {
			continue
		}
		source := comparisonPhysicalSource(fact.Evidence)
		if first == ([2]string{}) {
			first = source
		} else if source != first {
			return true
		}
	}
	return false
}

func (e *AgentEngine) terminalUncheckedDraft(ctx context.Context, state *types.AgentState, failure terminalFailure) string {
	if !terminalReadReceiptsAnswerEnabled() || e == nil || state == nil || failure == terminalNoFailure ||
		failure == terminalSourceChanged || failure == terminalInterrupted {
		return ""
	}
	decision := e.turnReview.Last
	if decision.Disposition == candidateNumericFailure || decision.ReasonCode == "numeric_tokens_unmatched" {
		if len(decision.Unsupported) == 0 || !terminalTokensInReceipts(state, decision.Unsupported) {
			return ""
		}
	}
	draft := strings.TrimSpace(stripCoverageAnswer(decision.Candidate))
	if terminalCandidateFallback(draft) || types.HasAgentAnswerMarkup(draft) {
		return ""
	}
	unsupported := decision.Unsupported
	if len(unsupported) == 0 && proseNumber.MatchString(draft) {
		evidence := e.answerNumericEvidenceInScope(ctx, draft, state.RoundSteps, e.turnReview.Conversation)
		unsupported = ungroundedStructuredNumbers(draft, evidence, state.RoundSteps)
	}
	if len(unsupported) > 0 && !terminalTokensInReceipts(state, unsupported) {
		return ""
	}
	if decision.Disposition != "" && decision.Disposition != candidateAccepted {
		note := "部分出处未逐条核对。"
		if !strings.HasPrefix(types.LanguageFromContextOrDefault(ctx), "zh") {
			note = "Some citations were not checked line by line."
		}
		if !strings.Contains(draft, note) {
			draft += "\n\n" + note
		}
	}
	return draft
}

func terminalTokensInReceipts(state *types.AgentState, tokens []string) bool {
	if len(tokens) == 0 {
		return true
	}
	var blob strings.Builder
	if state != nil {
		for _, step := range state.RoundSteps {
			for _, call := range step.ToolCalls {
				if call.Result == nil {
					continue
				}
				raw, err := json.Marshal(call.Result.Data)
				if err != nil {
					continue
				}
				blob.Write(raw)
			}
		}
	}
	text := blob.String()
	for _, token := range tokens {
		if strings.TrimSpace(token) == "" || !strings.Contains(text, token) {
			return false
		}
	}
	return true
}

func stateReadDocument(state *types.AgentState) bool {
	if state == nil {
		return false
	}
	for _, step := range state.RoundSteps {
		for _, call := range step.ToolCalls {
			if call.Result != nil && call.Result.Success && call.ExecutionName() == agenttools.ToolReadDocument {
				return true
			}
		}
	}
	return false
}

func terminalStructuredShortReading(item coverageEvidence) bool {
	_, numeric := coverageComparisonNumber(item)
	if !numeric {
		return false
	}
	return item.Kind == "last_valid" || item.Kind == "cell" || item.Extremum != ""
}

func terminalFocusDocumentPassages(question string, targets []taskCoverageTarget, structured, passages []coverageEvidence) []coverageEvidence {
	if len(passages) == 0 {
		return nil
	}
	type scored struct {
		item    coverageEvidence
		score   int
		index   int
		labeled bool
		matched bool
	}
	seen := map[string]bool{}
	var rows []scored
	for i, item := range passages {
		key := strings.Join(strings.Fields(strings.TrimSpace(fmt.Sprint(item.Raw))), " ")
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		labeled := terminalPassageLabeledValue(item)
		rows = append(rows, scored{
			item: item, score: terminalPassageScore(question, targets, structured, item), index: i,
			labeled: labeled, matched: labeled && terminalPassageMatchesReading(question, targets, structured, item),
		})
	}
	slices.SortStableFunc(rows, func(a, b scored) int {
		if a.score != b.score {
			return b.score - a.score
		}
		return a.index - b.index
	})
	var chosen []coverageEvidence
	runes := 0
	for _, row := range rows {
		if len(chosen) >= terminalReceiptPassageLimit {
			break
		}
		size := utf8.RuneCountInString(terminalReceiptExcerpt(fmt.Sprint(row.item.Raw)))
		if size < 1 {
			size = 1
		}
		if len(chosen) > 0 && runes+size > terminalReceiptPassageRunes {
			continue
		}
		chosen = append(chosen, row.item)
		runes += size
	}
	if len(chosen) == 0 && len(rows) > 0 {
		chosen = append(chosen, rows[0].item)
	}
	return chosen
}

func terminalSupplementReadings(question string, targets []taskCoverageTarget, structured, passages []coverageEvidence, draft string) []coverageEvidence {
	focused := terminalFocusDocumentPassages(question, targets, structured, passages)
	for _, item := range focused {
		if item.Metric == "" && !terminalPassageLabeledValue(item) {
			continue
		}
		if terminalPassageScore(question, targets, structured, item) <= 0 {
			continue
		}
		value := strings.TrimSpace(item.ReportedValue)
		if value == "" {
			value = strings.TrimSpace(fmt.Sprint(item.Raw))
		}
		if value != "" && strings.Contains(draft, value) {
			continue
		}
		return []coverageEvidence{item}
	}
	return nil
}

func terminalPassageLabeledValue(item coverageEvidence) bool {
	if strings.TrimSpace(item.Metric) == "" {
		return false
	}
	if _, numeric := coverageComparisonNumber(item); numeric {
		return true
	}
	return documentTableNumber.MatchString(strings.TrimSpace(item.ReportedValue))
}

func terminalPassageMatchesReading(question string, targets []taskCoverageTarget, structured []coverageEvidence, item coverageEvidence) bool {
	metric := strings.TrimSpace(item.Metric)
	if metric == "" {
		return false
	}
	if utf8.RuneCountInString(metric) >= 2 && strings.Contains(question, metric) {
		return true
	}
	for _, target := range targets {
		if target.Metric != "" && target.Metric == metric {
			return true
		}
	}
	for _, other := range structured {
		if strings.TrimSpace(other.Metric) == metric && comparisonPhysicalSource(other) != comparisonPhysicalSource(item) {
			return true
		}
	}
	return false
}

func terminalPassageScore(question string, targets []taskCoverageTarget, structured []coverageEvidence, item coverageEvidence) int {
	subject := question
	for _, target := range targets {
		subject += " " + target.Metric + " " + target.Table
		from, to, _ := coverageTargetDateRange(target)
		subject += " " + from + " " + to
	}
	subjectTokens := terminalSubjectTokens(subject)
	lineTokens := terminalSubjectTokens(item.Metric + " " + item.Sheet + " " + fmt.Sprint(item.Raw))
	overlap := 0
	for token := range lineTokens {
		if subjectTokens[token] {
			overlap++
		}
	}
	if overlap > 4 {
		overlap = 4
	}
	score := overlap * 10
	if terminalPassageMatchesReading(question, targets, structured, item) {
		score += 20
	}
	if item.Date != "" && (strings.Contains(question, item.Date) || slices.ContainsFunc(targets, func(target taskCoverageTarget) bool {
		from, to, _ := coverageTargetDateRange(target)
		return from != "" && to != "" && item.Date >= from && item.Date <= to
	})) {
		score += 6
	}
	if overlap == 0 && !terminalPassageMatchesReading(question, targets, structured, item) {
		score -= 5
	}
	return score
}

func terminalSubjectTokens(text string) map[string]bool {
	tokens := map[string]bool{}
	var han, word []rune
	flushHan := func() {
		if len(han) >= 2 {
			tokens[string(han)] = true
			for i := 0; i+2 <= len(han); i++ {
				tokens[string(han[i:i+2])] = true
			}
		}
		han = han[:0]
	}
	flushWord := func() {
		if len(word) >= 2 && !terminalDigitsOnly(word) {
			tokens[strings.ToLower(string(word))] = true
		}
		word = word[:0]
	}
	for _, r := range text {
		switch {
		case unicode.Is(unicode.Han, r):
			flushWord()
			han = append(han, r)
		case unicode.IsLetter(r):
			flushHan()
			word = append(word, r)
		default:
			flushHan()
			flushWord()
		}
	}
	flushHan()
	flushWord()
	return tokens
}

func terminalDigitsOnly(text []rune) bool {
	if len(text) == 0 {
		return true
	}
	for _, r := range text {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func (d terminalCoverageDelivery) receiptAnswerSentence(items []coverageEvidence) string {
	if len(items) == 0 {
		return ""
	}
	item := items[0]
	for _, candidate := range items {
		if terminalPassageLabeledValue(candidate) || strings.TrimSpace(candidate.Metric) != "" {
			item = candidate
			break
		}
	}
	location := terminalEvidenceText(d.fallbackSourceTitle(item))
	if location == "" {
		return ""
	}
	if item.Page > 0 {
		location += fmt.Sprintf(d.text("第 %d 页", " page %d"), item.Page)
	}
	metric := strings.TrimSpace(item.Metric)
	date := strings.TrimSpace(firstNonEmptyAgent(item.Date, item.Period))
	value := ""
	if terminalPassageLabeledValue(item) {
		value = strings.TrimSpace(d.observedValue(item))
	}
	if value == "" {
		if text, ok := item.Raw.(string); ok {
			value = proseNumber.FindString(text)
		}
	}
	if value == "" {
		return ""
	}
	switch {
	case d.chinese && metric != "" && date != "":
		return fmt.Sprintf("%s记载，%s的%s为 %s。", location, date, metric, value)
	case d.chinese && metric != "":
		return fmt.Sprintf("%s记载的%s为 %s。", location, metric, value)
	case d.chinese:
		return fmt.Sprintf("%s记载的读数为 %s。", location, value)
	case metric != "" && date != "":
		return fmt.Sprintf("%s records %s as %s on %s.", location, metric, value, date)
	case metric != "":
		return fmt.Sprintf("%s records %s as %s.", location, metric, value)
	default:
		return fmt.Sprintf("%s records %s.", location, value)
	}
}

func terminalReceiptExcerpt(text string) string {
	return terminalReceiptClip(text, terminalReceiptExcerptRunes)
}

func terminalReceiptClip(text string, limit int) string {
	text = strings.TrimSpace(strings.Join(strings.Fields(text), " "))
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "…"
}

func (d terminalCoverageDelivery) documentReceiptFinding(item coverageEvidence) string {
	location := terminalEvidenceText(d.fallbackSourceTitle(item))
	if location == "" {
		return ""
	}
	if item.Page > 0 {
		location += fmt.Sprintf(d.text("第 %d 页", " page %d"), item.Page)
	}
	if item.SourceDate != "" && item.SourceDate != item.Date {
		location += fmt.Sprintf(d.text("（材料日期 %s）", " (source date %s)"), terminalEvidenceText(item.SourceDate))
	}
	if strings.HasPrefix(item.JSONPointer, "/data/image_descriptions/") {
		location += d.text("的图片描述", " image description")
	}
	if excerpt, ok := item.Raw.(string); ok && excerpt != "" && !documentTableNumber.MatchString(excerpt) {
		return fmt.Sprintf(d.text("“%s”（%s）。", "“%s” (%s)."), terminalEvidenceText(terminalReceiptExcerpt(excerpt)), location)
	}
	label := terminalCoverageLabel(coverageEvidence{Sheet: item.Sheet, Metric: item.Metric})
	period := terminalEvidenceText(firstNonEmptyAgent(item.Date, terminalCoveragePeriod(item.PeriodFrom, item.PeriodTo, item.Period)))
	return fmt.Sprintf(d.text("%s（%s）。", "%s (%s)."), strings.TrimSpace(strings.Join([]string{period, label, d.observedValue(item)}, " ")), location)
}
