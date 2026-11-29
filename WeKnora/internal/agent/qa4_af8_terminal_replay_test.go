package agent

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/agent/collaboration"
	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

const af8ReceiptAnswerFlag = "WEKNORA_AGENT_TERMINAL_READ_RECEIPTS_ANSWER"

type af8TerminalArchive struct {
	Manifest map[string]any
	Traces   []af8TerminalTrace
}

type af8TerminalTrace struct {
	ID, Question, Final, Origin string
	SessionID                   string              `json:"session_id"`
	MessageID                   string              `json:"message_id"`
	SSEHash                     string              `json:"sse_sha256"`
	StepsHash                   string              `json:"sqlite_steps_sha256"`
	Targets                     types.SearchTargets `json:"search_targets"`
	PlanIssues                  []string            `json:"plan_issues"`
	Plan                        *taskEvidencePlan
	PlanLogLine                 int `json:"plan_log_line"`
	Failure                     terminalFailure
	Documents                   []*types.Knowledge
	ChunkRefs                   []map[string]any `json:"chunk_refs"`
	CitationSelectors           []struct {
		ID         string
		CallID     string `json:"call_id"`
		ResultHash string `json:"result_hash"`
		Selector   map[string]any
	} `json:"citation_selectors"`
	Steps []types.AgentStep
	Check struct {
		Candidate        string
		Hash             string `json:"candidate_hash"`
		Reason           string `json:"reason_code"`
		Disposition      candidateDisposition
		UnsupportedCount string `json:"unsupported_count"`
	}
	Commit struct {
		Outcome string
		Hash    string `json:"candidate_hash"`
	}
}

// Completed turns use their own SQLite message steps, checked against the
// corresponding SSE call IDs, arguments and execution descriptors. KB-28 r1
// has no persisted steps or surviving collaboration row. Its steps come from
// its SSE results and log round boundaries. No read or value comes from
// another run. The service manifest was reconstructed offline from Af7 code
// and matches the native receipts' manifest SHA.
func loadAf8TerminalArchive(t *testing.T) af8TerminalArchive {
	t.Helper()
	file, err := os.Open("testdata/qa4/replay/qa4_af8_terminal.json.gz")
	require.NoError(t, err)
	defer file.Close()
	reader, err := gzip.NewReader(file)
	require.NoError(t, err)
	defer reader.Close()
	decoder := json.NewDecoder(reader)
	decoder.UseNumber()
	var archive af8TerminalArchive
	require.NoError(t, decoder.Decode(&archive))
	require.Len(t, archive.Traces, 11)
	return archive
}

func setAf8ReplayFlags(t *testing.T, terminal string) {
	t.Helper()
	setAf7StructuredReplayFlags(t, true)
	t.Setenv(af8ReceiptAnswerFlag, terminal)
}

type af8NoModel struct {
	mockChat
	t *testing.T
}

func (m *af8NoModel) Chat(context.Context, []chat.Message, *chat.ChatOptions) (*types.ChatResponse, error) {
	m.t.Error("terminal receipt replay called the model")
	return nil, fmt.Errorf("offline receipt replay has no model")
}

func (m *af8NoModel) ChatStream(context.Context, []chat.Message, *chat.ChatOptions) (<-chan types.StreamResponse, error) {
	m.t.Error("terminal receipt replay streamed from the model")
	return nil, fmt.Errorf("offline receipt replay has no model")
}

func prepareAf8TerminalReplay(t *testing.T, manifest map[string]any, trace af8TerminalTrace) (*AgentEngine, *types.AgentState, context.Context, []chat.Message) {
	t.Helper()
	registry := agenttools.NewToolRegistry()
	registry.RegisterTool(agenttools.NewStructuredDataTool().WithSearchTargets(trace.Targets))
	for range 2 {
		installed, err := registry.InstallStructuredManifest(manifest)
		require.NoError(t, err)
		require.True(t, installed.Success, installed.Error)
	}
	available := &sourceTimeDocumentStore{byID: map[string]*types.Knowledge{}}
	for _, doc := range trace.Documents {
		available.byID[doc.ID] = doc
	}
	registry.RegisterTool(agenttools.NewReadDocumentTool(available, nil, trace.Targets))
	registry.RegisterTool(agenttools.NewSearchKnowledgeTool(nil, available, nil, trace.Targets, nil, nil))
	registry.RegisterTool(agenttools.NewListDocumentsTool(available, trace.Targets))
	agenttools.PrepareDocumentScope(registry, trace.Question)
	ctx := withAgentExecutionStart(types.WithCaller(t.Context(), types.Caller{TenantID: trace.Targets[0].TenantID, UserID: "replay", Role: types.TenantRoleOwner}))
	ctx = context.WithValue(ctx, types.LanguageContextKey, "zh-CN")
	restoreAf8DocumentScope(t, ctx, registry, trace, available.byID)

	engine := newTestEngine(t, &af8NoModel{t: t}, withCitationsEnabled(true))
	engine.config.WorkbenchDefault, engine.config.EvidenceReferencesEnabled = true, true
	engine.config.AnswerReviewMode, engine.config.MaxIterations = "standard", 20
	engine.config.SearchTargets, engine.toolRegistry = trace.Targets, registry
	engine.syncStructuredToolSourceContracts()
	// Five full advisory plans survive in the request log. The other plans
	// preserve the logged goals and only the observable scope of the question
	// and same-turn calls. Neither kind includes synthesized source approval.
	engine.taskPlan = trace.Plan
	for i := range engine.taskPlan.CoverageTargets {
		engine.taskPlan.CoverageTargets[i].PlanIssues = trace.PlanIssues
	}
	messages := []chat.Message{{Role: "user", Content: trace.Question}}
	engine.turnReview.Query = trace.Question
	engine.turnReview.TaskConversation = conversationThroughLastHuman(messages)
	engine.turnReview.TaskConversationCaptured, engine.turnReview.DeferTerminalClose = true, true
	engine.reviewConversation, engine.reviewConversationReady = engine.turnReview.TaskConversation, true
	state := &types.AgentState{RoundSteps: trace.Steps}
	for _, step := range trace.Steps {
		state.CurrentRound = max(state.CurrentRound, step.Iteration)
		for _, call := range step.ToolCalls {
			if execution := coverageObject(call.Result.Data["_structured_execution"]); len(execution) > 0 {
				args, err := json.Marshal(call.ExecutionArgs())
				require.NoError(t, err)
				descriptor, _, native := registry.StructuredInvocation(call.ExecutionName(), args)
				require.True(t, native, call.ID)
				require.Equal(t, execution["canonical_operation"], descriptor.Operation, call.ID)
				require.Equal(t, execution["schema_sha256"], descriptor.SchemaSHA256, call.ID)
				require.Equal(t, execution["manifest_sha256"], descriptor.ManifestSHA256, call.ID)
			}
		}
		restoreAf8ToolResultOutput(t, trace, step)
		messages = engine.appendToolResults(messages, step)
	}
	engine.turnReview.Conversation = messages
	engine.refreshEvidenceCompletion(ctx, trace.Question, state, messages)
	return engine, state, ctx, messages
}

func restoreAf8ToolResultOutput(t *testing.T, trace af8TerminalTrace, step types.AgentStep) {
	t.Helper()
	for _, call := range step.ToolCalls {
		data := call.Result.Data
		if call.Result.Output == "" && (data["_structured_execution"] != nil || call.Name == agenttools.ToolStructuredCapabilities) {
			output, err := json.Marshal(data)
			require.NoError(t, err)
			call.Result.Output = string(output)
		}
		// Message history omits read_document chunks. Reattach the portion
		// the same turn cited durably, only to reads with matching IDs.
		// Search-result content already remains in its own receipt.
		if call.Name == agenttools.ToolReadDocument && call.Result.Success && data["chunks"] == nil {
			var chunks []any
			for _, ref := range trace.ChunkRefs {
				if ref["knowledge_id"] != data["knowledge_id"] || !coverageContainsString(data["chunk_ids"], sourceNavigationString(ref, "id")) {
					continue
				}
				row := make(map[string]any, len(ref)+1)
				for key, value := range ref {
					row[key] = value
				}
				row["chunk_id"] = ref["id"]
				row["knowledge_base"] = ref["knowledge_base_id"]
				for _, image := range sourceNavigationRows(data["image_catalog"]) {
					if image["chunk_id"] == ref["id"] && image["page_verified"] == true {
						row["page"] = image["page"]
						break
					}
				}
				chunks = append(chunks, row)
			}
			if len(chunks) > 0 {
				data["chunks"] = chunks
			}
		}
	}
}

func restoreAf8DocumentScope(t *testing.T, ctx context.Context, registry *agenttools.ToolRegistry, trace af8TerminalTrace, docs map[string]*types.Knowledge) {
	t.Helper()
	tool, err := registry.GetTool(agenttools.ToolBindDocumentScope)
	require.NoError(t, err)
	var selection json.RawMessage
	for _, step := range trace.Steps {
		for _, call := range step.ToolCalls {
			if call.Result == nil || !call.Result.Success {
				continue
			}
			switch call.ExecutionName() {
			case agenttools.ToolBindDocumentScope:
				selection, err = json.Marshal(call.ExecutionArgs())
			case agenttools.ToolReadDocument:
				// A successful explicit read can establish the initial scope
				// implicitly. Restore only an identity the read actually bound.
				scope := coverageObject(call.Result.Data["document_scope"])
				if selection != nil || scope["matched"] != true || scope["plan_validated"] != true {
					continue
				}
				doc := docs[sourceNavigationString(scope, "knowledge_id")]
				require.NotNil(t, doc, call.ID)
				selection, err = json.Marshal(agenttools.DocumentScopePlan{
					Reason: "Replay the archived read's verified source identity.",
					Sources: []agenttools.DocumentSourceSelection{
						{KnowledgeID: doc.ID, Title: doc.Title, FileName: doc.FileName},
					},
				})
			}
			require.NoError(t, err)
		}
	}
	if selection != nil {
		bound, err := tool.Execute(ctx, selection)
		require.NoError(t, err)
		require.True(t, bound.Success, bound.Error)
	}
}

func af8RestoreCheck(t *testing.T, engine *AgentEngine, state *types.AgentState, ctx context.Context, trace af8TerminalTrace) {
	t.Helper()
	saved := trace.Check
	if saved.Candidate != "" {
		require.Equal(t, saved.Hash, candidateTextDigest(saved.Candidate), "same-turn candidate matches the logged review")
	}
	candidate := saved.Candidate
	for _, cite := range trace.CitationSelectors {
		tag := `<evidence evidence_id="` + cite.ID + `" />`
		if !strings.Contains(candidate, tag) {
			continue
		}
		var rebound string
		for id, observation := range engine.turnReview.StructuredCitations {
			if observation.CallID == cite.CallID && observation.Reference.ResultHash == cite.ResultHash &&
				reviewDigest(observation.Directory["selector"]) == reviewDigest(cite.Selector) {
				require.Empty(t, rebound, "recorded selector must resolve to one current receipt")
				rebound = id
			}
		}
		require.NotEmpty(t, rebound, "replay could not regenerate the archived selector for %s", cite.ID)
		candidate = strings.ReplaceAll(candidate, tag, `<evidence evidence_id="`+rebound+`" />`)
	}
	engine.turnReview.Last = candidateDecision{
		Disposition: saved.Disposition, ReasonCode: saved.Reason, Candidate: candidate, CandidateHash: candidateTextDigest(candidate),
		TaskHash:            engine.candidateTaskDigest(trace.Question, engine.turnReview.TaskConversation),
		EvidenceHash:        reviewDigest(engine.sourceConsistencyMessages(state, engine.turnReview.Conversation)),
		PublicationEvidence: engine.terminalEvidenceRevision(ctx, state), SourceScopeHash: engine.unverifiedSourceScopeDigest(ctx),
		StandardReview: engine.standardAnswerReview(), StructuredResultReview: engine.structuredResultReviewEnabled(),
	}
}

func noAf8TerminalToolCalls(t *testing.T, engine *AgentEngine, state *types.AgentState) {
	t.Helper()
	var calls atomic.Int32
	engine.eventBus.On(event.EventAgentToolCall, func(_ context.Context, _ event.Event) error {
		calls.Add(1)
		return nil
	})
	prior := countTotalToolCalls(state.RoundSteps)
	transport := http.DefaultTransport
	http.DefaultTransport = af5StructuredTransport(func(req *http.Request) (*http.Response, error) {
		t.Error("terminal receipt replay contacted an external data service", req.URL)
		return nil, fmt.Errorf("offline receipt replay has no data transport")
	})
	t.Cleanup(func() {
		http.DefaultTransport = transport
		require.Zero(t, calls.Load())
		require.Equal(t, prior, countTotalToolCalls(state.RoundSteps))
	})
}

func TestQA4Af8TerminalReceiptReplay(t *testing.T) {
	for _, setting := range []string{"false", "", "true"} {
		name := "default"
		if setting != "" {
			name = setting
		}
		t.Run(name, func(t *testing.T) {
			setAf8ReplayFlags(t, setting)
			archive := loadAf8TerminalArchive(t)
			for _, trace := range archive.Traces {
				t.Run(trace.ID, func(t *testing.T) {
					engine, state, ctx, messages := prepareAf8TerminalReplay(t, archive.Manifest, trace)
					noAf8TerminalToolCalls(t, engine, state)
					answer := ""
					if trace.Failure == "agent_run_interrupted" {
						answer = af8ReplayInterruptedPublication(t, engine, state, ctx, trace, setting != "false")
					} else {
						af8RestoreCheck(t, engine, state, ctx, trace)
						answer, _ = publishAf5StructuredTurn(t, ctx, engine, state, func() {
							switch trace.Failure {
							case terminalBudget:
								finishAf8ExpiredBudget(t, ctx, engine, state, trace, &messages)
							case terminalNoFailure:
								af8PublishControl(t, ctx, engine, state, trace)
							default:
								engine.commitTerminalResult(ctx, state, trace.SessionID, trace.Check.Candidate, "", "failed", false, trace.Failure)
							}
						})
					}
					t.Logf("Af7 source=%s SSE SHA=%s steps SHA=%s plan log=%d\n%s", trace.Origin, trace.SSEHash, trace.StepsHash, trace.PlanLogLine, answer)
					if trace.Failure == terminalNoFailure || setting == "false" {
						require.Equal(t, trace.Final, answer)
						if trace.Failure == terminalNoFailure {
							require.False(t, terminalCandidateFallback(answer))
							require.False(t, types.HasAgentAnswerMarkup(answer))
						}
						return
					}
					assertAf8ReceiptAnswer(t, trace.ID, answer)
				})
			}
		})
	}
}

func finishAf8ExpiredBudget(t *testing.T, ctx context.Context, engine *AgentEngine, state *types.AgentState, trace af8TerminalTrace, messages *[]chat.Message) {
	t.Helper()
	// The model's budget has elapsed at the completed tool barrier. The
	// parent execution context can still publish the terminal answer.
	ctx = context.WithValue(ctx, standardAnswerFinalDeadlineKey{}, time.Now().Add(-time.Second))
	require.Equal(t, "tool_rounds", engine.standardAnswerBudgetReason(ctx, state, agentExecutionStart(ctx)))
	finished, err := engine.finishStandardAnswerBudget(ctx, state, trace.Question, trace.SessionID, trace.MessageID, messages, nil)
	require.True(t, finished)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestQA4Af8BudgetReplayRestrictedToOriginalWorkbook(t *testing.T) {
	setAf8ReplayFlags(t, "")
	archive := loadAf8TerminalArchive(t)
	var trace af8TerminalTrace
	for _, sample := range archive.Traces {
		if sample.Failure == terminalBudget {
			trace = sample
			break
		}
	}
	require.Equal(t, "1/KB-22", trace.ID)
	engine, state, ctx, messages := prepareAf8TerminalReplay(t, archive.Manifest, trace)

	// The full planner output is missing, including the source-mode enum.
	// Repeat this regression with an explicit user-selected workbook: the
	// exact identity and version come from the turn's original directory and
	// executed native result, never from the expected assertions.
	var dataset, source map[string]any
	for _, step := range state.RoundSteps {
		for _, call := range step.ToolCalls {
			if !call.Result.Success {
				continue
			}
			data := call.Result.Data
			switch call.ExecutionName() {
			case "structured_list_datasets":
				rows := sourceNavigationRows(data["datasets"])
				require.Len(t, rows, 1)
				dataset = rows[0]
			case "structured_analyze_table":
				if data["status"] == "ok" && data["dataset_id"] == dataset["dataset_id"] {
					source = coverageObject(data["source"])
				}
			}
		}
	}
	require.NotEmpty(t, source)
	require.Equal(t, dataset["sha256"], source["sha256"])
	require.Equal(t, dataset["source_file"], source["file"])
	book := &SelectedDocumentInfo{
		KnowledgeID: sourceNavigationString(source, "knowledge_id"), KnowledgeBaseID: sourceNavigationString(source, "knowledge_base_id"),
		Title: sourceNavigationString(source, "file"),
	}
	require.True(t, trace.Targets.ContainsKB(book.KnowledgeBaseID))
	engine.selectedDocs = []*SelectedDocumentInfo{book}
	goal := engine.taskPlan.CoverageTargets[0].StructuredTaskGoal
	goal.SourceMode = "only"
	goal.RestrictionBasis = engine.modelContext.RegisterDocument(book.KnowledgeID)
	goal.PrimaryRef = goal.RestrictionBasis
	engine.evidenceCompletion = evidenceCompletionTurn{}
	engine.refreshEvidenceCompletion(ctx, trace.Question, state, messages)
	pins := engine.verifiedCoverageScopePins(ctx, engine.taskPlan.CoverageTargets[0])
	require.True(t, pins.pinned)
	require.Len(t, pins.sources, 1)
	require.Equal(t, book.KnowledgeID, pins.sources[0].knowledge)
	noAf8TerminalToolCalls(t, engine, state)
	answer, _ := publishAf5StructuredTurn(t, ctx, engine, state, func() {
		finishAf8ExpiredBudget(t, ctx, engine, state, trace, &messages)
	})
	t.Log(answer)
	assertAf8ReceiptAnswer(t, trace.ID, answer)
}

func af8PublishControl(t *testing.T, ctx context.Context, engine *AgentEngine, state *types.AgentState, trace af8TerminalTrace) {
	t.Helper()
	last := engine.turnReview.Last
	switch trace.Commit.Outcome {
	case "numeric_unverified":
		evidence := engine.answerNumericEvidenceInScope(ctx, last.Candidate, state.RoundSteps, engine.turnReview.Conversation)
		last.Unsupported = ungroundedStructuredNumbers(last.Candidate, evidence, state.RoundSteps)
		require.Equal(t, trace.Check.UnsupportedCount, fmt.Sprint(len(last.Unsupported)))
		engine.rememberNumericUnverifiedCandidate(ctx, last, state)
		engine.commitTerminalResult(ctx, state, trace.SessionID, last.Candidate, "", "stalled", false, terminalNumeric)
	case "answer":
		if trace.Check.Disposition == candidateAccepted {
			engine.commitTerminalResult(ctx, state, trace.SessionID, last.Candidate, "", "answer", false)
			return
		}
		// The last candidate in this run needed attribution repair. The
		// successful terminal body was rendered from the two read operands.
		engine.commitTerminalResult(ctx, state, trace.SessionID, last.Candidate, "", "failed", false, terminalTableEvidence)
	default:
		t.Fatalf("unexpected recorded successful outcome %q", trace.Commit.Outcome)
	}

}

func af8ReplayInterruptedPublication(t *testing.T, engine *AgentEngine, state *types.AgentState, ctx context.Context, trace af8TerminalTrace, enabled bool) string {
	t.Helper()
	db, binding := af3CollaborationReplayStore(t)
	require.NoError(t, binding.Runtime.Store.Change(ctx, binding.Scope, func(group *collaboration.Group) error {
		group.ParentMessageID = binding.Scope.ID
		return nil
	}))
	engine.SetCollaboration(binding)
	for _, step := range state.RoundSteps {
		engine.checkpointInterruptedEvidence(ctx, step.ToolCalls, binding.Scope.ID)
	}
	// Read the durable SQLite checkpoint through a fresh Store. The recovery
	// renderer receives no engine, transcript, candidate, model or tool registry.
	group, err := collaboration.NewStore(db).Read(ctx, binding.Scope)
	require.NoError(t, err)
	require.True(t, group.ParentEvidenceCurrent)
	require.NotEmpty(t, group.ParentEvidence)
	// Recovery takes an authorization callback from the session service.
	// Supply the original granted library, exact workbook snapshot and the
	// allowed document/page identities observed by the archived reads.
	bookVersions := map[string]InterruptedSource{}
	docChunks := map[string]string{}
	for _, step := range state.RoundSteps {
		for _, call := range step.ToolCalls {
			data := call.Result.Data
			snapshot := coverageObject(coverageObject(data["result_contract"])["source_snapshot"])
			if id := sourceNavigationString(snapshot, "knowledge_id"); id != "" {
				bookVersions[id] = InterruptedSource{KnowledgeBaseID: trace.Targets[0].KnowledgeBaseID,
					FileHash: sourceNavigationString(snapshot, "source_file_hash"), SHA256: sourceNavigationString(snapshot, "source_sha256")}
			}
			if call.Name == agenttools.ToolReadDocument && call.Result.Success {
				for _, chunk := range reviewAsSlice(data["chunk_ids"]) {
					docChunks[fmt.Sprint(chunk)] = sourceNavigationString(data, "knowledge_id")
				}
			}
		}
	}
	authorized := func(source InterruptedSource) bool {
		if !trace.Targets.ContainsKB(source.KnowledgeBaseID) {
			return false
		}
		if source.Structured {
			version := bookVersions[source.KnowledgeID]
			return version.KnowledgeBaseID == source.KnowledgeBaseID && version.SHA256 == source.SHA256 &&
				(version.FileHash == "" || source.FileHash == version.FileHash)
		}
		return docChunks[source.ChunkID] == source.KnowledgeID
	}
	answer := RenderInterruptedEvidence(ctx, group.ParentEvidence, authorized, false, InterruptedProgress{Known: true})
	if enabled && strings.Contains(answer, "331.2") {
		withoutReport := RenderInterruptedEvidence(ctx, group.ParentEvidence, func(source InterruptedSource) bool {
			return source.Structured && authorized(source)
		}, false, InterruptedProgress{Known: true})
		require.Contains(t, withoutReport, "298.93")
		require.NotContains(t, withoutReport, "331.2")
		require.NotContains(t, withoutReport, "棉花周报20240331")
	}
	return answer
}

func assertAf8ReceiptAnswer(t *testing.T, id, answer string) {
	t.Helper()
	require.NotEmpty(t, strings.TrimSpace(answer))
	for _, forbidden := range []string{
		"<evidence", "<kb", "<ref", "<coverage", "<runtime", "resource://", "doc://", "structured_", "tool_call_id",
		"不能回答", "无法回答", "拒绝回答", "查证未完成", "本轮未读到", "尚无法确定",
		"这些结果未给出可对应所问范围的读数", "需要补充信息才能继续",
	} {
		require.NotContains(t, answer, forbidden)
	}
	require.False(t, terminalCandidateFallback(answer))
	var expected, competing []string
	switch id {
	case "1/KB-22":
		expected = []string{"17790", "2023-09-01", "13830", "2023-03-16", "棉花数据库.xlsx", "郑棉期货", "收盘价", "最高", "最低"}
	case "2/KB-16":
		expected = []string{"17110", "2023-09-22", "B4705", "棉花数据库.xlsx", "郑棉期货", "收盘价"}
	case "3/KB-31":
		expected = []string{"5160", "2023-09-21", "B3340", "棉花数据库.xlsx", "郑棉仓单", "60.6", "万吨", "棉花周报20240310", "18"}
		competing = []string{"冲突测试版"}
	case "1/KB-28":
		expected = []string{"298.93", "331.2", "2023-10-31", "棉花数据库.xlsx", "棉花周报20240331", "G87", "工商业期末库存"}

	default:
		t.Fatalf("unexpected failed sample %s", id)
	}
	for _, value := range expected {
		require.Contains(t, answer, value)
	}
	for _, value := range competing {
		require.NotContains(t, answer, value)
	}
}
