package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestAf9TerminalKeepsUncheckedDraftInsteadOfReceiptDump(t *testing.T) {
	configureTerminalReadReceiptTest(t, "true")
	ctx := context.WithValue(t.Context(), types.LanguageContextKey, "zh-CN")
	e, state := newAf9ReceiptEngine(t)
	const draft = "截至该周库存已经下降，仍高于去年同期。"
	e.turnReview.Last = candidateDecision{
		Candidate: draft, Disposition: candidateRevise, ReasonCode: "answer_evidence_missing",
	}
	delivery := terminalCoverageDelivery{
		chinese: true, substantive: true, finalRead: true,
		requested: []taskCoverageTarget{{StructuredTaskGoal: &StructuredTaskGoal{
			Metric: "库存", SourceTime: "observed_period", Required: []string{"scoped_value"},
		}}},
	}
	baseline := terminalCoveragePublication{answer: "本轮未读到原始记录。", notice: "本轮未读到原始记录。", partial: true}
	kept := e.terminalReadReceiptPublication(ctx, state, delivery, baseline, terminalAnswerEvidence)
	require.Contains(t, kept.answer, draft)
	require.NotContains(t, kept.answer, "folder/media")
	require.NotContains(t, kept.answer, "0 | 10 | 20")
	require.LessOrEqual(t, strings.Count(kept.answer, "“"), 1)
	require.NotContains(t, kept.answer, "<evidence")

	e.turnReview.Last.Candidate = "库存是 41.2。<evidence evidence_id=\"ev_internal\" />"
	marked := e.terminalReadReceiptPublication(ctx, state, delivery, baseline, terminalAnswerEvidence)
	require.NotContains(t, marked.answer, "<evidence")
	require.NotContains(t, marked.answer, "folder/media")

	e.turnReview.Last = candidateDecision{
		Candidate: "未在来源中出现的数字是 99999。", Disposition: candidateNumericFailure, ReasonCode: "numeric_tokens_unmatched",
	}
	rejected := e.terminalReadReceiptPublication(ctx, state, delivery, baseline, terminalAnswerEvidence)
	require.NotContains(t, rejected.answer, "99999")

	t.Setenv("WEKNORA_AGENT_TERMINAL_READ_RECEIPTS_ANSWER", "false")
	e.turnReview.Last = candidateDecision{Candidate: draft, Disposition: candidateRevise, ReasonCode: "answer_evidence_missing"}
	rolled := e.terminalReadReceiptPublication(ctx, state, delivery, baseline, terminalAnswerEvidence)
	require.Empty(t, rolled.answer)
}

func TestAf9DocumentReceiptSkipsAxisAndAssetLines(t *testing.T) {
	read := af9PageRead("Field notes", 3, strings.Join([]string{
		"截至该周库存为 41.2。",
		"0 | 10 | 20 | 30 | 40 | 9月 | 10月 | 11月",
		"来源：第3页 · folder/media/image12.emf（缓存预览）。",
		"第3页原图文字 · folder/media/image12.emf（缓存文本记录，刻度不是观察值）：",
	}, "\n"))
	observations := documentReceiptObservations(read, []types.ToolCall{read})
	require.NotEmpty(t, observations)
	var joined strings.Builder
	for _, observation := range observations {
		joined.WriteString(observation.Fact.ReportedValue)
		joined.WriteByte('\n')
	}
	text := joined.String()
	require.Contains(t, text, "41.2")
	require.NotContains(t, text, "folder/media")
	require.NotContains(t, text, "0 | 10 | 20")
	require.NotContains(t, text, "缓存文本记录")
}

func TestAf9InterruptedReceiptStaysShortWithoutADraft(t *testing.T) {
	configureTerminalReadReceiptTest(t, "true")
	ctx := context.WithValue(t.Context(), types.LanguageContextKey, "zh-CN")
	var receipts []json.RawMessage
	for i := 1; i <= 8; i++ {
		text := strings.Repeat("补充说明。", 30) + "读数 " + strings.Repeat("1", i) + ".5。"
		raw, err := json.Marshal(interruptedObservation{
			ReadReceipt: true,
			Source:      InterruptedSource{KnowledgeBaseID: "kb", KnowledgeID: "doc", ChunkID: "chunk"},
			Fact: coverageEvidence{
				Kind: "body", SourceDomain: "knowledge", SourceID: "doc", KnowledgeBaseID: "kb",
				SourceTitle: "Field notes", ChunkID: "chunk", Page: 4, ToolCallID: "read", Bound: true,
				ReportedValue: text, Raw: text, JSONPointer: "/data/chunks/0/content", EvidenceID: text,
			},
		})
		require.NoError(t, err)
		receipts = append(receipts, raw)
	}
	answer := RenderInterruptedEvidence(ctx, receipts, func(InterruptedSource) bool { return true }, false, InterruptedProgress{Known: true})
	require.LessOrEqual(t, utf8.RuneCountInString(answer), 1500)
	require.Contains(t, answer, "已读到的内容包括")
	require.LessOrEqual(t, strings.Count(answer, "“"), terminalReceiptPassageLimit)
	require.NotContains(t, answer, "查证未完成")

	t.Setenv("WEKNORA_AGENT_TERMINAL_READ_RECEIPTS_ANSWER", "false")
	older := RenderInterruptedEvidence(ctx, receipts, func(InterruptedSource) bool { return true }, false, InterruptedProgress{Known: true})
	require.NotContains(t, older, "已读到的内容包括")
	require.NotContains(t, older, "读数 ")
	require.Contains(t, older, "查证未完成")
}

func newAf9ReceiptEngine(t *testing.T) (*AgentEngine, *types.AgentState) {
	t.Helper()
	e := newTestEngine(t, &mockChat{})
	e.config.AnswerReviewMode, e.config.WorkbenchDefault = "standard", true
	e.toolRegistry = agenttools.NewToolRegistry()
	e.toolRegistry.RegisterTool(agenttools.NewReadDocumentTool(nil, nil, nil))
	e.turnReview.Query = "截至该周库存怎么样？"
	var lines []string
	for i := 1; i <= 6; i++ {
		lines = append(lines, fmt.Sprintf("第%d条已读说明里给出读数 %d.5，并附了一句来源解释。", i, 10+i))
	}
	lines = append(lines,
		"0 | 10 | 20 | 30 | 40 | 9月 | 10月 | 11月",
		"来源：第3页 · folder/media/image12.emf（缓存预览）。",
	)
	state := &types.AgentState{RoundSteps: []types.AgentStep{{ToolCalls: []types.ToolCall{
		af9PageRead("Field notes", 3, strings.Join(lines, "\n")),
	}}}}
	return e, state
}

func af9PageRead(title string, page int, content string) types.ToolCall {
	return types.ToolCall{ID: "page-read", Name: agenttools.ToolReadDocument, Result: &types.ToolResult{Success: true, Data: map[string]any{
		"knowledge_id": "doc", "knowledge_base_id": "kb", "knowledge_title": title,
		"offset_space": "physical_page_chunks", "page": page, "fetched_chunks": 1,
		"source_chunk_id": "chunk", "chunk_ids": []string{"chunk"},
		"chunks": []any{map[string]any{
			"chunk_id": "chunk", "knowledge_id": "doc", "page": page, "content": content,
		}},
	}}}
}
