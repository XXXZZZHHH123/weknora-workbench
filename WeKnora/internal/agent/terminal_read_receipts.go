package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/Tencent/WeKnora/internal/types"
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
		return fmt.Sprintf(d.text("“%s”（%s）。", "“%s” (%s)."), terminalEvidenceText(excerpt), location)
	}
	label := terminalCoverageLabel(coverageEvidence{Sheet: item.Sheet, Metric: item.Metric})
	period := terminalEvidenceText(firstNonEmptyAgent(item.Date, terminalCoveragePeriod(item.PeriodFrom, item.PeriodTo, item.Period)))
	return fmt.Sprintf(d.text("%s（%s）。", "%s (%s)."), strings.TrimSpace(strings.Join([]string{period, label, d.observedValue(item)}, " ")), location)
}
