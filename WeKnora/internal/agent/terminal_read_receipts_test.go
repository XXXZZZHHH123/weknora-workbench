package agent

import (
	"context"
	"strings"
	"testing"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestTerminalReadReceiptsPublicationControls(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*AgentEngine, *types.AgentState) *types.AgentState
		want   []string
		omit   []string
	}{
		{name: "ambiguous native fields", want: []string{"47.25", "52.75", "B15", "C15", "Equipment.xlsx"}},
		{name: "authorized alternate with unversioned original row", change: func(_ *AgentEngine, state *types.AgentState) *types.AgentState {
			delete(state.RoundSteps[0].ToolCalls[1].Result.Data["source"].(map[string]any), "sha256")
			return state
		}, want: []string{"52.75", "C15"}},
		{name: "rejected execution stays out", change: func(_ *AgentEngine, state *types.AgentState) *types.AgentState {
			state.RoundSteps[0].ToolCalls[1].Result.PreflightRejected = true
			return state
		}, want: []string{"47.25"}, omit: []string{"52.75", "C15"}},
		{name: "later workbook replaces older version", change: func(_ *AgentEngine, state *types.AgentState) *types.AgentState {
			state.RoundSteps[0].ToolCalls[1].Result.Data["source"].(map[string]any)["sha256"] = strings.Repeat("b", 64)
			return state
		}, want: []string{"52.75", "C15"}, omit: []string{"47.25", "B15"}},
		{name: "source recheck removes changed receipt", change: func(_ *AgentEngine, state *types.AgentState) *types.AgentState {
			return terminalCurrentState(state, map[string]bool{"second-field": true})
		}, want: []string{"47.25"}, omit: []string{"52.75", "C15"}},
		{name: "current library access removed", change: func(e *AgentEngine, state *types.AgentState) *types.AgentState {
			e.config.SearchTargets = types.SearchTargets{{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "different-library"}}
			return state
		}, omit: []string{"47.25", "52.75", "Equipment.xlsx"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			configureTerminalReadReceiptTest(t, "true")
			e, state := newTerminalReadReceiptTestEngine(t)
			if test.change != nil {
				state = test.change(e, state)
			}
			ctx := context.WithValue(t.Context(), types.LanguageContextKey, "en-US")
			selected := e.selectFinalReadPublication(ctx, state, "", terminalBudget, "failed")
			fallback := e.terminalCoveragePublication(ctx, state, terminalBudget)
			for _, publication := range []terminalCoveragePublication{selected.terminalCoveragePublication, fallback} {
				for _, want := range test.want {
					require.Contains(t, publication.answer, want)
				}
				for _, omit := range test.omit {
					require.NotContains(t, publication.answer, omit)
				}
			}
			if len(test.want) > 0 {
				require.NotContains(t, selected.answer, "No original records")
			}
		})
	}
}

func TestTerminalReadReceiptsPublicationRollback(t *testing.T) {
	for _, parent := range []string{"", "WEKNORA_AGENT_VERIFIED_PUBLICATION", "WEKNORA_AGENT_RELAXED_TERMINAL_EVIDENCE", "WEKNORA_AGENT_FINAL_READ_ANSWER", "WEKNORA_AGENT_SUBSTANTIVE_FINAL_ANSWER"} {
		name := parent
		if name == "" {
			name = "new switch"
		}
		t.Run(name, func(t *testing.T) {
			configureTerminalReadReceiptTest(t, "true")
			if parent != "" {
				t.Setenv(parent, "false")
			} else {
				t.Setenv("WEKNORA_AGENT_TERMINAL_READ_RECEIPTS_ANSWER", "false")
			}
			e, state := newTerminalReadReceiptTestEngine(t)
			require.False(t, terminalReadReceiptsAnswerEnabled())
			result := e.selectFinalReadPublication(t.Context(), state, "", terminalTableEvidence, "failed")
			require.NotContains(t, result.answer, "52.75")
			require.NotContains(t, result.answer, "47.25")
		})
	}
	t.Run("default enabled", func(t *testing.T) {
		configureTerminalReadReceiptTest(t, "")
		require.True(t, terminalReadReceiptsAnswerEnabled())
	})
}

func TestTerminalReadReceiptsPublicationKeepsCompetingReadingsFromMissingSide(t *testing.T) {
	configureTerminalReadReceiptTest(t, "true")
	t.Setenv("WEKNORA_AGENT_DOCUMENT_TABLE_EVIDENCE", "true")
	e, state := newTerminalReadReceiptTestEngine(t)
	target := e.taskPlan.CoverageTargets[0]
	target.Table, target.Metric, target.VersionTask = "Operating hours", "Elapsed time", "compare_sources"
	target.Period = map[string]any{"from": "2021-06-03", "to": "2021-06-03", "grain": "day"}
	e.toolRegistry.RegisterTool(agenttools.NewReadDocumentTool(nil, nil, nil))
	ref := types.ResourceScheme + strings.Repeat("r", types.ResourceHandleLength)
	read := types.ToolCall{ID: "read-report", Name: agenttools.ToolReadDocument, Result: &types.ToolResult{Success: true, Data: map[string]any{
		"knowledge_id": "report", "knowledge_base_id": "allowed-library", "knowledge_title": "Field report",
		"offset_space": "physical_page_chunks", "page": 4, "fetched_chunks": 1, "chunk_ids": []any{"report-chunk"},
		"image_catalog": []any{map[string]any{"reference": ref, "knowledge_id": "report", "chunk_id": "report-chunk", "page": 4, "page_verified": true}},
		"image_evidence": []any{map[string]any{"reference": ref, "knowledge_id": "report", "chunk_id": "report-chunk", "page": 4,
			"read_success": true, "returned_image_index": 0, "sha256": candidateTextDigest("image bytes")}},
		"image_descriptions": []any{"2021-06-03\n- Elapsed time: 49.25\n- Elapsed time: 50.5\n- Unrelated value: 99.25"},
		"table_candidates": []any{map[string]any{"figure_id": ref, "body_chunk_id": "report-chunk", "page": 4,
			"title": "Operating hours", "row_labels": []any{"2021-06-03"}, "column_headers": []any{"Elapsed time"}}},
	}}}
	state.RoundSteps[0].ToolCalls[1] = read
	ctx := context.WithValue(t.Context(), types.LanguageContextKey, "en-US")
	record, _ := e.terminalCoverageRecord(ctx, state, true)
	var accepted []terminalCoverageFact
	for _, item := range record.Evidence {
		if item.Kind == "cell" && item.Operation == "query_series" {
			accepted = append(accepted, terminalCoverageFact{coverageFact{"scoped_value", item}, true})
		}
	}
	require.Len(t, accepted, 1)
	delivery := terminalCoverageDelivery{
		facts: accepted, requested: []taskCoverageTarget{target}, record: record,
		relaxed: true, substantive: true, finalRead: true,
		comparisonGap: "The passages did not supply a matching reading.",
	}
	baseline := delivery.renderPublication(terminalTableEvidence)
	require.True(t, baseline.partial)
	require.Contains(t, baseline.answer, "47.25")
	result := e.terminalReadReceiptPublication(ctx, state, delivery, baseline, terminalTableEvidence)
	for _, value := range []string{"47.25", "49.25", "50.5", "Field report page 4"} {
		require.Contains(t, result.answer, value)
	}
	for _, unsupported := range []string{"99.25", "did not supply", "higher", "lower"} {
		require.NotContains(t, result.answer, unsupported)
	}
	require.True(t, result.partial)
	require.False(t, result.complete)
}

func configureTerminalReadReceiptTest(t *testing.T, enabled string) {
	t.Helper()
	t.Setenv("WEKNORA_AGENT_VERIFIED_PUBLICATION", "true")
	t.Setenv("WEKNORA_AGENT_RELAXED_TERMINAL_EVIDENCE", "true")
	t.Setenv("WEKNORA_AGENT_FINAL_READ_ANSWER", "true")
	t.Setenv("WEKNORA_AGENT_SCOPED_READ_RECOVERY", "true")
	t.Setenv("WEKNORA_AGENT_SUBSTANTIVE_FINAL_ANSWER", "true")
	t.Setenv("WEKNORA_AGENT_GAP_KNOWLEDGE_RECALL", "false")
	t.Setenv("WEKNORA_AGENT_EVIDENCE_COMPLETION", "false")
	t.Setenv("WEKNORA_AGENT_TERMINAL_READ_RECEIPTS_ANSWER", enabled)
}

func newTerminalReadReceiptTestEngine(t *testing.T) (*AgentEngine, *types.AgentState) {
	t.Helper()
	e := newTestEngine(t, &mockChat{})
	e.config.AnswerReviewMode, e.config.WorkbenchDefault = "standard", true
	e.toolRegistry = agenttools.NewToolRegistry()
	base := agenttools.NewStructuredDataTool()
	for _, tool := range agenttools.NewStructuredReadOperationTools(base, structuredCodecManifest()) {
		e.toolRegistry.RegisterTool(tool)
	}
	e.turnReview.Query = "What readings are available in the register?"
	e.taskPlan = &taskEvidencePlan{CoverageTargets: []taskCoverageTarget{{StructuredTaskGoal: &StructuredTaskGoal{
		Table: "Register", Metric: "Measured duration", SourceTime: "observed_period", Delivery: map[string]any{"kind": "text"},
	}}}}
	first, second := terminalLatestSeriesCall(), terminalLatestSeriesCall()
	second.ID = "second-field"
	second.Args["series_id"] = "alternate"
	second.Result.Data["filters"].(map[string]any)["series_id"] = "alternate"
	second.Result.Data["series"].(map[string]any)["series_id"] = "alternate"
	second.Result.Data["series"].(map[string]any)["column"] = "C"
	row := second.Result.Data["rows"].([]any)[0].(map[string]any)
	row["value"], row["source_cell"] = 52.75, "C15"
	state := &types.AgentState{RoundSteps: []types.AgentStep{{ToolCalls: []types.ToolCall{first, second}}}}
	return e, state
}
