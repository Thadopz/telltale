package eino

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/Thadopz/telltale/internal/appconfig"
	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/memory"
	"github.com/Thadopz/telltale/internal/observability"
	"github.com/Thadopz/telltale/internal/runner"
	chatanswer "github.com/Thadopz/telltale/internal/runner/eino/chat_pipeline/answer"
	"github.com/Thadopz/telltale/internal/runner/eino/chat_pipeline/diagnostic"
	"github.com/Thadopz/telltale/internal/runner/eino/chat_pipeline/execution"
	"github.com/Thadopz/telltale/internal/runner/eino/log_call_back"
	"github.com/Thadopz/telltale/internal/runner/eino/runstate"
	aitools "github.com/Thadopz/telltale/internal/runner/eino/tools"
	"github.com/Thadopz/telltale/internal/runner/eino/trace"
	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/gogf/gf/v2/frame/g"
)

type Runner struct{}

var _ runner.DiagnoseRunner = Runner{}

func (Runner) Run(ctx context.Context, request runner.Request) (runner.Result, error) {
	ctx = prepareContext(ctx, request.Question)
	input := userMessage(ctx, request)
	agent, err := buildAgent(ctx, request.Incident)
	if err != nil {
		return runner.Result{}, err
	}

	recorder := trace.NewRecorder()
	options := callbackOptions(ctx, trace.Callback("chat_agent", recorder), request.UserID, request.StorageConversationID)
	state := diagnosticState(request)
	output, state, err := diagnostic.RunDiagnosticLoopWithPreparedState(ctx, agent, input, recorder, state, options)
	if err != nil {
		return runner.Result{}, err
	}
	if output == nil {
		return runner.Result{}, fmt.Errorf("diagnostic loop returned no answer")
	}
	return finish(ctx, request, output.Content, state, recorder)
}

func (Runner) Stream(ctx context.Context, request runner.Request, sink runner.EventSink) (runner.Result, error) {
	ctx = prepareContext(ctx, request.Question)
	input := userMessage(ctx, request)
	agent, err := buildAgent(ctx, request.Incident)
	if err != nil {
		return runner.Result{}, err
	}

	recorder := trace.NewRecorder()
	startedAt := time.Now()
	if err := emit(sink, "thinking", `{"message":"analyzing request"}`); err != nil {
		return runner.Result{}, err
	}
	state := diagnosticState(request)
	diagnostic.SyncDiagnosticHypotheses(ctx, &state)
	diagnosticTurn := diagnostic.PrepareDiagnosticTurn(input, state)
	handler := trace.StreamingCallback("chat_stream_agent", recorder, func(event string, step trace.AgentStep) {
		data, err := json.Marshal(step)
		if err == nil {
			_ = emit(sink, event, string(data))
		}
	})
	// Preserve the conversation key used by the streaming tool-result callback.
	options := callbackOptions(ctx, handler, request.UserID, request.ConversationID)
	stream, err := agent.Stream(ctx, diagnosticTurn, options)
	if err != nil {
		return runner.Result{}, err
	}
	defer stream.Close()

	var response strings.Builder
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return runner.Result{}, err
		}
		if chunk.Content == "" {
			continue
		}
		if response.Len() == 0 {
			observability.RecordFirstToken(ctx, time.Since(startedAt))
		}
		response.WriteString(chunk.Content)
		if err := emit(sink, "draft_message", chunk.Content); err != nil {
			return runner.Result{}, err
		}
	}
	draft := response.String()
	diagnostic.UpdateDiagnosticState(&state, recorder.ToolEvidence())
	diagnostic.SyncDiagnosticHypotheses(ctx, &state)
	if !runstate.Completed(ctx) && diagnostic.NeedsDiagnosticFollowUp(state) {
		followUpTurn := diagnostic.PrepareDiagnosticFollowUp(input, &state, recorder.ToolEvidence())
		followUp, err := agent.Invoke(ctx, followUpTurn, options)
		if err != nil {
			g.Log().Warningf(ctx, "diagnostic follow-up failed; keep first answer: %v", err)
		} else if followUp != nil && strings.TrimSpace(followUp.Content) != "" {
			draft = followUp.Content
			data, err := json.Marshal(map[string]string{"content": draft})
			if err != nil {
				return runner.Result{}, err
			}
			if err := emit(sink, "replace_message", string(data)); err != nil {
				return runner.Result{}, err
			}
		}
	}
	return finish(ctx, request, draft, state, recorder)
}

func prepareContext(ctx context.Context, question string) context.Context {
	ctx = runstate.WithQuestion(runstate.WithState(ctx), question)
	if g.Cfg().MustGet(ctx, "agent.diagnostic_hypotheses", true).Bool() {
		runstate.EnableDiagnostic(ctx)
	}
	return ctx
}

func userMessage(ctx context.Context, request runner.Request) *execution.UserMessage {
	memory := mem.GetConversationMemory(request.UserID, request.StorageConversationID)
	return &execution.UserMessage{
		ID:             request.ConversationID,
		UserID:         request.UserID,
		ConversationID: request.ConversationID,
		Query:          request.Question,
		History:        memory.GetContextMessages(execution.DynamicContextPolicy(ctx)),
		Summary:        memory.GetContextSummary(mem.ContextSummaryMaxChars),
		SessionState:   request.SessionState,
		DurableMemory:  request.DurableMemory,
		ToolResults:    request.ToolResults,
	}
}

func buildAgent(ctx context.Context, incident *runner.Incident) (compose.Runnable[*execution.UserMessage, *schema.Message], error) {
	var agent compose.Runnable[*execution.UserMessage, *schema.Message]
	var err error
	if incident != nil {
		agent, err = execution.BuildChatAgentWithOptions(ctx, incidentOptions(incident))
	} else {
		mode, modeErr := appconfig.EvaluationEvidenceMode(ctx)
		if modeErr != nil {
			return nil, modeErr
		}
		if mode == "raw_unenforced" {
			agent, err = execution.BuildChatAgentWithOptions(ctx, execution.ChatAgentOptions{
				EvalEvidenceMode: mode,
			})
		} else {
			agent, err = execution.BuildChatAgent(ctx)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("build chat agent: %w", err)
	}
	return agent, nil
}

func incidentOptions(incident *runner.Incident) execution.ChatAgentOptions {
	options := execution.ChatAgentOptions{
		AgentScope:        authz.AgentScopeObservability,
		MaxIterations:     12,
		DisableToolSearch: true,
		AllowedDomains:    []aitools.Domain{aitools.DomainObservability},
	}
	if incident.DatabaseProbe {
		options.AgentScope = authz.AgentScopeCoordinator
		options.AllowedDomains = append(options.AllowedDomains, aitools.DomainDatabase)
		options.AllowedToolNames = map[aitools.Domain][]string{
			aitools.DomainDatabase: {"db_slow_queries"},
		}
	}
	return options
}

func diagnosticState(request runner.Request) diagnostic.DiagnosticState {
	if request.Incident == nil {
		return diagnostic.BuildDiagnosticState(request.Question)
	}
	incident := request.Incident
	state := diagnostic.BuildDiagnosticStateForIncident(request.Question, incident.Domain, incident.DatabaseProbe)
	state.ExpectedStartTime = incident.Start.UTC().Format(time.RFC3339)
	state.ExpectedEndTime = incident.End.UTC().Format(time.RFC3339)
	state.ExpectedDatabaseTarget = incident.DatabaseTarget
	return state
}

func callbackOptions(ctx context.Context, traceHandler callbacks.Handler, userID string, conversationID string) compose.Option {
	var handlers []callbacks.Handler
	if !authz.QuietLogging(ctx) {
		handlers = append(handlers, log_call_back.LogCallback(nil))
	}
	handlers = append(handlers, traceHandler, mem.ToolResultCallback(userID, conversationID))
	return compose.WithCallbacks(handlers...)
}

func finish(ctx context.Context, request runner.Request, draft string, state diagnostic.DiagnosticState, recorder *trace.Recorder) (runner.Result, error) {
	diagnostic.SyncDiagnosticHypotheses(ctx, &state)
	answer := draft
	pipeline := chatanswer.ClaimPipelineResult{}
	if runstate.Completed(ctx) {
		answer = runstate.CompletionMessage
		pipeline.ClaimSet.SchemaVersion = evidence.ClaimSchemaVersion
		pipeline.Hypotheses = state.Hypotheses
	} else {
		mode, err := appconfig.EvaluationEvidenceMode(ctx)
		if err != nil {
			return runner.Result{}, err
		}
		if mode != "visible_unenforced" && mode != "raw_unenforced" {
			answer, err = chatanswer.ConvergeAnswer(ctx, chatanswer.AnswerConvergeInput{
				Question:                request.Question,
				Answer:                  draft,
				Mode:                    chatanswer.ResponseModeDiagnostic,
				DiagnosticState:         &state,
				Steps:                   recorder.Steps(),
				ToolEvidence:            recorder.ToolEvidence(),
				Recorder:                recorder,
				PipelineResult:          &pipeline,
				AllowExtractionFallback: request.Incident != nil,
			})
			if err != nil {
				return runner.Result{}, err
			}
		}
	}
	result := runner.Result{
		Answer:             answer,
		DraftAnswer:        draft,
		ClaimSet:           pipeline.ClaimSet,
		CoverageReports:    slices.Clone(pipeline.CoverageReports),
		Hypotheses:         slices.Clone(state.Hypotheses),
		RetainedHypotheses: pipeline.Hypotheses,
		TraceSummary:       summarizeTrace(recorder),
	}
	if runstate.DiagnosticAblation(ctx) == "no_retention" {
		result.RetainedHypotheses = nil
	} else if snapshot := runstate.DiagnosticSnapshot(ctx); snapshot != nil {
		encoded, err := json.Marshal(snapshot)
		if err != nil {
			return runner.Result{}, err
		}
		result.DiagnosticSnapshot = string(encoded)
	}
	for _, item := range recorder.ToolEvidence() {
		result.EvidenceIDs = appendUnique(result.EvidenceIDs, item.EvidenceID())
		result.FailedQueryIDs = appendUnique(result.FailedQueryIDs, item.FailedQueryID())
	}
	return result, nil
}

func appendUnique(values []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" || slices.Contains(values, value) {
		return values
	}
	return append(values, value)
}

func emit(sink runner.EventSink, name string, data string) error {
	if sink == nil {
		return nil
	}
	return sink(runner.StreamEvent{
		Name: name,
		Data: data,
	})
}
