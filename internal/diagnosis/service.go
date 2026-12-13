package diagnosis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/env"
	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/preflight"
	"github.com/Thadopz/telltale/internal/env/sandbox"
	"github.com/Thadopz/telltale/internal/env/sqlobserve"
	"github.com/Thadopz/telltale/internal/memory"
	"github.com/Thadopz/telltale/internal/runner"
	"github.com/gogf/gf/v2/frame/g"
)

// DiagnoseRequest is the input shared by the CLI and HTTP adapters.
// Identity always comes from configuration.
type DiagnoseRequest struct {
	Question       string
	ConversationID string
}

type StreamEvent = runner.StreamEvent

type EventSink = runner.EventSink

// DiagnosticService is the application boundary used by all entrypoints.
type DiagnosticService interface {
	Diagnose(context.Context, DiagnoseRequest) (DiagnoseResult, error)
	DiagnoseStream(context.Context, DiagnoseRequest, EventSink) (DiagnoseResult, error)
	DiagnoseIncident(context.Context, IncidentDiagnoseRequest) (DiagnoseResult, error)
}

// IncidentDiagnoseRequest contains only bounded watcher metadata.
type IncidentDiagnoseRequest struct {
	JobID          string    `json:"job_id"`
	IncidentID     string    `json:"incident_id"`
	RuleID         string    `json:"rule_id"`
	Domain         string    `json:"domain"`
	Service        string    `json:"service"`
	Environment    string    `json:"environment"`
	Severity       string    `json:"severity"`
	CurrentStatus  string    `json:"current_status"`
	WindowMinutes  int       `json:"window_minutes"`
	Operator       string    `json:"operator"`
	Threshold      float64   `json:"threshold"`
	ObservedValue  float64   `json:"observed_value"`
	ObservedAt     time.Time `json:"observed_at"`
	EvidenceID     string    `json:"evidence_id"`
	DatabaseProbe  bool      `json:"database_probe"`
	DatabaseTarget string    `json:"database_target,omitempty"`
}

// DiagnoseResult contains structured, bounded output for a completed run.
type DiagnoseResult struct {
	Answer          string                    `json:"answer"`
	RunID           string                    `json:"run_id"`
	ConversationID  string                    `json:"conversation_id"`
	ClaimSet        evidence.ClaimSet         `json:"claim_set"`
	CoverageReports []evidence.CoverageReport `json:"coverage_reports,omitempty"`
	Hypotheses      []runner.Hypothesis       `json:"hypotheses,omitempty"`
	EvidenceIDs     []string                  `json:"evidence_ids,omitempty"`
	FailedQueryIDs  []string                  `json:"failed_query_ids,omitempty"`
	TraceSummary    TraceSummary              `json:"trace_summary"`
}

type TraceSummary = runner.TraceSummary

type ToolCallSummary = runner.ToolCallSummary

type BudgetSummary = runner.BudgetSummary

type service struct {
	runner runner.DiagnoseRunner
}

func NewService(executor runner.DiagnoseRunner) DiagnosticService {
	return &service{runner: executor}
}

func (s *service) Diagnose(ctx context.Context, request DiagnoseRequest) (DiagnoseResult, error) {
	return s.diagnose(ctx, request, nil)
}

func (s *service) DiagnoseIncident(ctx context.Context, request IncidentDiagnoseRequest) (DiagnoseResult, error) {
	if err := validateIncidentDiagnoseRequest(request); err != nil {
		return DiagnoseResult{}, err
	}
	start := request.ObservedAt.Add(-time.Duration(request.WindowMinutes) * time.Minute)
	if request.DatabaseProbe {
		ctx = sqlobserve.WithTrustedTimeRange(ctx, request.DatabaseTarget, start, request.ObservedAt)
	}
	return s.diagnose(ctx, DiagnoseRequest{
		Question:       incidentDiagnosisQuestion(request),
		ConversationID: "watch-" + request.JobID,
	}, &runner.Incident{
		Domain:         request.Domain,
		Service:        request.Service,
		Start:          start,
		End:            request.ObservedAt,
		DatabaseProbe:  request.DatabaseProbe,
		DatabaseTarget: request.DatabaseTarget,
	})
}

func (s *service) diagnose(ctx context.Context, request DiagnoseRequest, incident *runner.Incident) (DiagnoseResult, error) {
	ctx, turn, err := prepareTurn(ctx, request)
	if err != nil {
		return DiagnoseResult{}, err
	}
	turn.Request.Incident = incident
	result, err := executeTurn(ctx, turn, s.runner.Run)
	if err != nil {
		return DiagnoseResult{}, err
	}
	return finishTurn(ctx, turn, result)
}

func (s *service) DiagnoseStream(ctx context.Context, request DiagnoseRequest, sink EventSink) (DiagnoseResult, error) {
	ctx, turn, err := prepareTurn(ctx, request)
	if err != nil {
		return DiagnoseResult{}, err
	}
	execution, err := executeTurn(ctx, turn, func(ctx context.Context, request runner.Request) (runner.Result, error) {
		return s.runner.Stream(ctx, request, sink)
	})
	if err != nil {
		return DiagnoseResult{}, err
	}
	result, err := finishTurn(ctx, turn, execution)
	if err != nil || sink == nil {
		return result, err
	}
	data, err := json.Marshal(map[string]string{"content": result.Answer})
	if err != nil {
		return DiagnoseResult{}, err
	}
	if result.Answer != execution.DraftAnswer {
		if err := sink(StreamEvent{Name: "replace_message", Data: string(data)}); err != nil {
			return DiagnoseResult{}, err
		}
	}
	for _, event := range []StreamEvent{
		{Name: "final_message", Data: string(data)},
		{Name: "message", Data: result.Answer},
		{Name: "done", Data: "Stream completed"},
	} {
		if err := sink(event); err != nil {
			return DiagnoseResult{}, err
		}
	}
	return result, nil
}

type preparedTurn struct {
	Request   runner.Request
	Principal mem.MemoryPrincipal
	Memory    *mem.SimpleMemory
	Workspace *sandbox.Workspace
}

func executeTurn(ctx context.Context, turn *preparedTurn, execute func(context.Context, runner.Request) (runner.Result, error)) (result runner.Result, err error) {
	defer func() {
		if closeErr := turn.Workspace.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close diagnosis sandbox: %w", closeErr))
		}
	}()
	return execute(ctx, turn.Request)
}

func prepareTurn(ctx context.Context, request DiagnoseRequest) (context.Context, *preparedTurn, error) {
	request, err := validateDiagnoseRequest(request)
	if err != nil {
		return nil, nil, err
	}
	question := request.Question

	principal := authz.ConfiguredPrincipal(ctx)
	if strings.TrimSpace(principal.UserID) == "" {
		return nil, nil, fmt.Errorf("identity.user_id is required")
	}
	runID := evidence.NewRunID()
	conversationID := request.ConversationID
	if conversationID == "" {
		conversationID = "cli-" + runID
	}
	ctx = authz.WithPrincipal(ctx, principal)
	ctx = context.WithValue(ctx, "client_id", conversationID)
	ctx = evidence.WithRunID(ctx, runID)

	memoryPrincipal := mem.MemoryPrincipal{TenantID: principal.TenantID, UserID: principal.UserID}
	storageConversationID := mem.TenantConversationID(memoryPrincipal, conversationID)
	memory := mem.GetConversationMemory(principal.UserID, storageConversationID)
	memory.SetCompactionPolicy(mem.ConfiguredCompactionPolicy(ctx))
	layers, err := mem.LoadContextLayersForQuery(ctx, memoryPrincipal, conversationID, question)
	if err != nil {
		return nil, nil, fmt.Errorf("load chat context: %w", err)
	}
	if err := memory.Compact(ctx, layers.SessionState); err != nil {
		return nil, nil, fmt.Errorf("compact chat context: %w", err)
	}
	ctx, workspace, err := env.OpenRunSandbox(ctx, runID)
	if err != nil {
		return nil, nil, err
	}
	return ctx, &preparedTurn{
		Request: runner.Request{
			Question:              question,
			UserID:                principal.UserID,
			ConversationID:        conversationID,
			StorageConversationID: storageConversationID,
			SessionState:          layers.SessionState,
			DurableMemory:         layers.DurableMemory,
			ToolResults:           layers.ToolResults,
		},
		Principal: memoryPrincipal,
		Memory:    memory,
		Workspace: workspace,
	}, nil
}

func validateDiagnoseRequest(request DiagnoseRequest) (DiagnoseRequest, error) {
	question := strings.TrimSpace(request.Question)
	if question == "" {
		return DiagnoseRequest{}, fmt.Errorf("question is required")
	}
	if !utf8.ValidString(question) {
		return DiagnoseRequest{}, fmt.Errorf("question must be valid UTF-8")
	}
	if utf8.RuneCountInString(question) > preflight.DefaultMaxQueryChars {
		return DiagnoseRequest{}, fmt.Errorf("question exceeds the %d character limit", preflight.DefaultMaxQueryChars)
	}
	question = preflight.CleanQuery(question, preflight.DefaultMaxQueryChars)
	if question == "" {
		return DiagnoseRequest{}, fmt.Errorf("question is empty after removing control characters")
	}
	conversationID := strings.TrimSpace(request.ConversationID)
	if conversationID != "" {
		if utf8.RuneCountInString(conversationID) > 128 {
			return DiagnoseRequest{}, fmt.Errorf("conversation_id exceeds the 128 character limit")
		}
		for _, character := range conversationID {
			if unicode.IsLetter(character) || unicode.IsNumber(character) || strings.ContainsRune("-_.:@", character) {
				continue
			}
			return DiagnoseRequest{}, fmt.Errorf("conversation_id contains an invalid character")
		}
	}
	return DiagnoseRequest{
		Question:       question,
		ConversationID: conversationID,
	}, nil
}

func finishTurn(ctx context.Context, turn *preparedTurn, result runner.Result) (DiagnoseResult, error) {
	if err := saveCompletedTurn(ctx, turn, result); err != nil {
		return DiagnoseResult{}, err
	}
	return DiagnoseResult{
		Answer:          result.Answer,
		RunID:           evidence.RunIDFromContext(ctx),
		ConversationID:  turn.Request.ConversationID,
		ClaimSet:        result.ClaimSet,
		CoverageReports: result.CoverageReports,
		Hypotheses:      result.Hypotheses,
		EvidenceIDs:     result.EvidenceIDs,
		FailedQueryIDs:  result.FailedQueryIDs,
		TraceSummary:    result.TraceSummary,
	}, nil
}

func saveCompletedTurn(ctx context.Context, turn *preparedTurn, result runner.Result) error {
	request := turn.Request
	turn.Memory.AppendTurn(request.Question, result.Answer)
	turn.Memory.AddContextFacts(contextFactsFromResult(result))

	if err := mem.UpdateSessionState(ctx, request.UserID, request.StorageConversationID, request.Question, result.Answer, result.DiagnosticSnapshot); err != nil {
		return fmt.Errorf("update chat session state: %w", err)
	}
	memoryConfig := mem.ConfiguredMemory(ctx)
	explicitMemory := mem.HasExplicitMemoryIntent(request.Question)
	if memoryConfig.Mode != mem.MemoryModeOff {
		err := mem.EnqueueCompletedTurn(ctx, turn.Principal, request.ConversationID, turn.Memory.ID, explicitMemory)
		if err != nil {
			if explicitMemory {
				return fmt.Errorf("the conversation completed, but the requested memory was not saved: %w", err)
			}
			g.Log().Warningf(ctx, "enqueue memory buffer failed user_id=%s conversation_id=%s err=%v", request.UserID, request.ConversationID, err)
		} else if explicitMemory {
			if err = mem.NewMemoryWorker().FlushConversation(ctx, turn.Principal, request.ConversationID); err != nil {
				return fmt.Errorf("the conversation completed, but the requested memory was not saved: %w", err)
			}
		}
	}
	return nil
}

func contextFactsFromResult(result runner.Result) []mem.ContextFact {
	facts := make([]mem.ContextFact, 0)
	for _, claim := range result.ClaimSet.Claims {
		facts = append(facts,
			mem.ContextFact{Kind: "claim_id", Value: claim.ClaimID, SourceRole: "claim_pipeline"},
			mem.ContextFact{Kind: "claim_type", Value: claim.ClaimID + "=" + claim.ClaimType, SourceRole: "claim_pipeline"},
			mem.ContextFact{Kind: "assertion_kind", Value: claim.ClaimID + "=" + claim.AssertionKind, SourceRole: "claim_pipeline"},
		)
		for _, evidenceID := range claim.EvidenceIDs {
			facts = append(facts, mem.ContextFact{Kind: "evidence_id", Value: evidenceID, SourceRole: "claim_pipeline"})
		}
		for _, failedQueryID := range claim.FailedQueryIDs {
			facts = append(facts, mem.ContextFact{Kind: "failed_query_id", Value: failedQueryID, SourceRole: "claim_pipeline"})
		}
	}
	for _, report := range result.CoverageReports {
		facts = append(facts, mem.ContextFact{Kind: "coverage_status", Value: report.Claim.ClaimID + "=" + report.Status, SourceRole: "claim_matcher"})
		for _, evidenceID := range report.MatchedEvidenceIDs {
			facts = append(facts, mem.ContextFact{Kind: "evidence_id", Value: evidenceID, SourceRole: "claim_matcher"})
		}
		for _, failedQueryID := range report.FailedQueryIDs {
			facts = append(facts, mem.ContextFact{Kind: "failed_query_id", Value: failedQueryID, SourceRole: "claim_matcher"})
		}
	}
	for _, hypothesis := range result.RetainedHypotheses {
		if len(hypothesis.RetainedFacts) > 0 {
			encoded, _ := json.Marshal(hypothesis)
			facts = append(facts, mem.ContextFact{Kind: "hypothesis_state", Value: string(encoded), SourceRole: "diagnostic_state"})
		}
		facts = append(facts,
			mem.ContextFact{Kind: "hypothesis_id", Value: hypothesis.ID, SourceRole: "diagnostic_state"},
			mem.ContextFact{Kind: "hypothesis_status", Value: hypothesis.ID + "=" + string(hypothesis.Status), SourceRole: "diagnostic_state"},
		)
		for _, evidenceID := range hypothesis.EvidenceIDs {
			facts = append(facts, mem.ContextFact{Kind: "evidence_id", Value: evidenceID, SourceRole: "diagnostic_state"})
		}
		for _, ref := range hypothesis.LogReferences {
			facts = append(facts, mem.ContextFact{Kind: "log_reference", Value: ref, SourceRole: "diagnostic_state"})
		}
		for _, window := range hypothesis.LogWindows {
			facts = append(facts, mem.ContextFact{Kind: "log_window_state", Value: window, SourceRole: "diagnostic_state"})
		}
		for _, gap := range hypothesis.CoverageGaps {
			facts = append(facts, mem.ContextFact{Kind: "coverage_gap", Value: gap, SourceRole: "diagnostic_state"})
		}
		for _, check := range hypothesis.CompletedLogChecks {
			facts = append(facts, mem.ContextFact{Kind: "completed_log_check", Value: check, SourceRole: "diagnostic_state"})
		}
	}
	return facts
}
