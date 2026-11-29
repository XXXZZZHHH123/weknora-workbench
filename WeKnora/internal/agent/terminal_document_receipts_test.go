package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/agent/collaboration"
	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func setAf8DocumentReceiptFlags(t *testing.T) {
	t.Helper()
	for key, value := range map[string]string{
		"WEKNORA_AGENT_VERIFIED_PUBLICATION":          "true",
		"WEKNORA_AGENT_RELAXED_TERMINAL_EVIDENCE":     "true",
		"WEKNORA_AGENT_FINAL_READ_ANSWER":             "true",
		"WEKNORA_AGENT_SCOPED_READ_RECOVERY":          "true",
		"WEKNORA_AGENT_SUBSTANTIVE_FINAL_ANSWER":      "true",
		"WEKNORA_AGENT_GAP_KNOWLEDGE_RECALL":          "false",
		"WEKNORA_AGENT_EVIDENCE_COMPLETION":           "false",
		"WEKNORA_AGENT_TERMINAL_READ_RECEIPTS_ANSWER": "true",
	} {
		t.Setenv(key, value)
	}
}

func TestAf8DocumentReceiptFindingsUseNativeCurrentReadSnapshots(t *testing.T) {
	setAf8DocumentReceiptFlags(t)
	ref := "resource://" + strings.Repeat("Q", types.ResourceHandleLength)
	// The shared chunk repository only returns rows for this document id.
	// A parser page boundary is what a physical read uses; a locator alone is not a page.
	doc := &types.Knowledge{ID: "contract-document", KnowledgeBaseID: "library", TenantID: 7,
		Title: "Measurement handbook", FileType: "pdf", ParseStatus: types.ParseStatusCompleted,
		Metadata: types.JSON(`{"_content_processing_v1":{"source_hash":"file-version"}}`), FileHash: "file-version"}
	chunk := &types.Chunk{ID: "chapter", KnowledgeID: doc.ID, KnowledgeBaseID: doc.KnowledgeBaseID, TenantID: doc.TenantID,
		Content:   "<!-- Slide number: 9 -->\nCeiling: 97.2 units.\n\n![Measurement chart](" + ref + ")",
		ChunkType: types.ChunkTypeText, IsEnabled: true, ContentRevision: 4,
		SourceLocators: types.SourceLocators{{Type: types.SourceLocatorPDF, Page: 9, Mapping: "exact", SourceHash: doc.FileHash}}}
	targets := types.SearchTargets{{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: doc.KnowledgeBaseID, TenantID: doc.TenantID}}
	reader := agenttools.NewReadDocumentTool(&plannedDocumentKnowledge{document: doc},
		&citationContractChunkService{repo: &citationContractChunkRepository{rows: []*types.Chunk{chunk}}}, targets).
		WithImageReader(func(context.Context, *types.Knowledge, string) ([]byte, error) {
			var pixels bytes.Buffer
			err := png.Encode(&pixels, image.NewRGBA(image.Rect(0, 0, 3, 3)))
			return pixels.Bytes(), err
		})
	engine := &AgentEngine{toolRegistry: agenttools.NewToolRegistry(), config: &types.AgentConfig{SearchTargets: targets}}
	engine.toolRegistry.RegisterTool(reader)
	ctx := types.WithCaller(t.Context(), types.Caller{TenantID: 7, UserID: "reader", Role: types.TenantRoleViewer})
	args, err := json.Marshal(map[string]any{"id": doc.ID, "page": 9, "images": []string{ref}})
	require.NoError(t, err)
	read := func(visual string) *types.ToolResult {
		result, err := reader.Execute(ctx, args)
		require.NoError(t, err)
		require.True(t, result.Success, result.Error)
		result.Data["image_descriptions"] = []string{visual}
		return result
	}
	old := read("- Reported measurement: 84.9")
	require.IsType(t, []map[string]any{}, old.Data["chunks"])
	require.Nil(t, sourceNavigationRows(old.Data["image_catalog"]), "native image catalog entries are typed")
	find := func(state *types.AgentState) []coverageEvidence {
		record, attempts := engine.projectCurrentTaskCoverage(state, 0, coverageRecord{})
		return engine.terminalDocumentReceiptFindings(ctx, state, record, attempts)
	}
	state := citationViewState(old)
	facts := find(state)
	require.Len(t, facts, 2)
	require.Equal(t, "Ceiling: 97.2 units.", facts[0].ReportedValue)
	require.Equal(t, "84.9", facts[1].ReportedValue)
	require.Equal(t, facts[0].SnapshotHash, facts[1].SnapshotHash)
	require.NotEqual(t, doc.FileHash, facts[0].SnapshotHash)
	require.Empty(t, engine.terminalDocumentReceiptFindings(ctx, state, coverageRecord{}, nil))

	// The stored history omits raw chunks but still contains the exact catalog
	// text of the page read and the selected vision observation.
	prunedData := agenttools.SanitizeToolDataForClient(agenttools.ToolReadDocument, old.Data)
	require.NotContains(t, prunedData, "chunks")
	pruned := &types.ToolResult{Success: true, Data: prunedData}
	facts = find(citationViewState(pruned))
	require.Len(t, facts, 2)
	require.Equal(t, "Ceiling: 97.2 units.", facts[0].ReportedValue)
	require.Equal(t, "84.9", facts[1].ReportedValue)

	chunk.Content = strings.Replace(chunk.Content, "97.2", "26.4", 1)
	chunk.ContentRevision++
	newChunk := read("- Reported measurement: 12.8")
	for _, result := range []*types.ToolResult{old, pruned} {
		facts = find(citationViewState(result, newChunk))
		require.Len(t, facts, 2)
		require.Equal(t, "Ceiling: 26.4 units.", facts[0].ReportedValue)
		require.Equal(t, "12.8", facts[1].ReportedValue)
	}
	doc.FileHash = "replaced-file"
	doc.Metadata = types.JSON(`{"_content_processing_v1":{"source_hash":"replaced-file"}}`)
	chunk.SourceLocators[0].SourceHash = doc.FileHash
	newFile := read("- Reported measurement: 41.1")
	facts = find(citationViewState(old, newFile))
	require.Len(t, facts, 2)
	require.Equal(t, "41.1", facts[1].ReportedValue)

	old.Data["execution_started"] = false
	require.Empty(t, find(citationViewState(old)))
}

func TestAf8DocumentReadingCheckpointPrecedesToolResult(t *testing.T) {
	setAf8DocumentReceiptFlags(t)
	ctx := context.WithValue(t.Context(), types.LanguageContextKey, "en-US")
	db, binding := af3CollaborationReplayStore(t)
	require.NoError(t, binding.Runtime.Store.Change(ctx, binding.Scope, func(group *collaboration.Group) error {
		group.ParentMessageID = binding.Scope.ID
		return nil
	}))
	engine := &AgentEngine{toolRegistry: agenttools.NewToolRegistry(), eventBus: event.NewEventBus()}
	engine.toolRegistry.RegisterTool(agenttools.NewReadDocumentTool(nil, nil, nil))
	engine.SetCollaboration(binding)

	const passage = "Inventory: a total of 60.6 units, including 11.4 held in reserve."
	reference := "resource://" + strings.Repeat("s", types.ResourceHandleLength)
	const description = "The source row is “2040-02”, following 2040-01.\n\n- Opening balance: 25.0\n- Closing balance: 37.2\n\nUnits were unclear.\n- Guessed count: 999.9"
	read := types.ToolCall{ID: "document-read", Name: agenttools.ToolReadDocument, Result: &types.ToolResult{Success: true, Data: map[string]any{
		"knowledge_id": "doc", "knowledge_base_id": "kb", "knowledge_title": "Inventory release",
		"offset_space": "physical_page_chunks", "page": 7, "fetched_chunks": 1, "source_chunk_id": "chunk", "chunk_ids": []string{"chunk"},
		"document": map[string]any{"metadata": map[string]any{"_content_processing_v1": map[string]any{"source_hash": "file-revision"}}},
		"image_catalog": []map[string]any{
			{"reference": reference, "knowledge_id": "doc", "chunk_id": "chunk", "page": 7, "source_context": passage, "page_verified": true},
			{"reference": "resource://unread", "knowledge_id": "doc", "chunk_id": "unread", "page": 7, "source_context": "Never fetched: 888.8", "page_verified": true},
		},
		"image_evidence": []map[string]any{{"reference": reference, "knowledge_id": "doc", "chunk_id": "chunk", "page": 7,
			"read_success": true, "returned_image_index": 0, "sha256": candidateTextDigest("actual image bytes")}},
		"image_descriptions": []string{description, "- Unselected image value: 777.7"},
		"table_candidates": []map[string]any{{"figure_id": reference, "body_chunk_id": "chunk", "page": 7,
			"title": "Stock account", "row_labels": []string{"2040-01", "2040-02"}}},
	}}}

	var durable []json.RawMessage
	engine.eventBus.On(event.EventAgentToolResult, func(ctx context.Context, _ event.Event) error {
		group, err := collaboration.NewStore(db).Read(ctx, binding.Scope)
		require.NoError(t, err)
		require.True(t, group.ParentEvidenceCurrent)
		durable = group.ParentEvidence
		return nil
	})
	step := types.AgentStep{}
	engine.appendToolOutcomes(ctx, &step, []types.ToolCall{read}, 0, binding.Scope.SessionID, binding.Scope.ID)
	current := func(source InterruptedSource) bool {
		return source.KnowledgeBaseID == "kb" && source.KnowledgeID == "doc" && source.ChunkID == "chunk"
	}
	durableAnswer := RenderInterruptedEvidence(ctx, durable, current, false, InterruptedProgress{})
	require.Contains(t, durableAnswer, passage)
	require.Contains(t, durableAnswer, "2040-02 Stock account / Closing balance 37.2")
	require.Contains(t, durableAnswer, "Inventory release page 7 image description")
	for _, unobserved := range []string{"999.9", "888.8", "777.7"} {
		require.NotContains(t, durableAnswer, unobserved)
	}
	var imageBound bool
	for _, raw := range durable {
		var receipt interruptedObservation
		require.NoError(t, json.Unmarshal(raw, &receipt))
		if receipt.Fact.ReportedValue == "37.2" {
			imageBound = true
			require.Equal(t, reference, receipt.Source.ImageReference)
			require.Equal(t, "file-revision", receipt.Source.FileHash)
			require.Equal(t, candidateTextDigest(passage), receipt.Source.ContentSHA256)
			require.Equal(t, candidateTextDigest(description), receipt.Fact.ContentHash)
		}
	}
	require.True(t, imageBound)
	steps := []types.AgentStep{step}
	require.Equal(t, durableAnswer, RenderInterruptedEvidence(ctx, InterruptedEvidenceFromSteps(steps), current, false, InterruptedProgress{}))
	require.NotContains(t, RenderInterruptedEvidence(ctx, durable, func(InterruptedSource) bool { return false }, false, InterruptedProgress{}), "37.2")

	t.Setenv("WEKNORA_AGENT_TERMINAL_READ_RECEIPTS_ANSWER", "false")
	older := RenderInterruptedEvidence(ctx, InterruptedEvidenceFromSteps(steps), current, false, InterruptedProgress{})
	require.Equal(t, older, RenderInterruptedEvidence(ctx, durable, current, false, InterruptedProgress{}))
	require.Contains(t, older, "Read page 7 of Inventory release")
	require.NotContains(t, older, "37.2")
	require.NotContains(t, older, "60.6")
}
