package env

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Thadopz/telltale/internal/actions"
	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/authz/toolpolicy"
	"github.com/Thadopz/telltale/internal/env/artifacts"
	"github.com/Thadopz/telltale/internal/env/codeintel"
	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/evidence/redaction"
	"github.com/Thadopz/telltale/internal/env/knowledge/documentpolicy"
	"github.com/Thadopz/telltale/internal/env/preflight"
	"github.com/Thadopz/telltale/internal/env/sandbox"
	"github.com/Thadopz/telltale/internal/env/sqlobserve"
	"github.com/Thadopz/telltale/internal/env/telemetry"
	telemetryproviders "github.com/Thadopz/telltale/internal/env/telemetry/providers"
	"github.com/Thadopz/telltale/internal/env/verifier"
)

const evidenceLifetime = 10 * time.Minute

type Backends struct {
	Code            *codeintel.Service
	Telemetry       *telemetry.Service
	SearchKnowledge func(context.Context, string, documentpolicy.Options) (evidence.Envelope, error)
	QueryAlerts     func(context.Context, AlertsQuery) (evidence.Envelope, error)
}

// Session owns the principal, source scope and evidence collected by one diagnosis.
type Session struct {
	ctx            context.Context
	cancel         context.CancelFunc
	principal      authz.Principal
	conversationID string
	runID          string
	backends       Backends
	workspace      *sandbox.Workspace
	ownsWorkspace  bool

	mu       sync.Mutex
	items    []evidence.EvidenceItem
	failures []evidence.FailedQuery
}

func NewSession(ctx context.Context, conversationID string, backends Backends) (*Session, error) {
	principal := authz.PrincipalFromContext(ctx)
	if principal.UserID == "" {
		return nil, fmt.Errorf("diagnosis requires a configured principal")
	}
	principal.Roles = slices.Clone(principal.Roles)
	workspace := sandbox.FromContext(ctx)
	ownsWorkspace := workspace == nil
	runID := evidence.RunIDFromContext(ctx)
	if ownsWorkspace {
		runID = evidence.NewRunID()
		var err error
		ctx, workspace, err = OpenRunSandbox(ctx, runID)
		if err != nil {
			return nil, err
		}
	} else if runID != "" && runID != workspace.RunID() {
		return nil, fmt.Errorf("sandbox run ID does not match diagnosis context")
	} else {
		runID = workspace.RunID()
	}
	conversationID = strings.TrimSpace(conversationID)
	if !ownsWorkspace && conversationID == "" {
		conversationID, _ = ctx.Value("client_id").(string)
	}
	if conversationID == "" {
		conversationID = runID
	}
	ctx = authz.WithPrincipal(ctx, principal)
	ctx = context.WithValue(ctx, "client_id", conversationID)
	ctx = evidence.WithRunID(ctx, runID)
	ctx = evidence.WithAnchorStore(ctx, evidence.NewAnchorStore())
	ctx, cancel := context.WithCancel(ctx)
	if backends.Telemetry == nil {
		backends.Telemetry = telemetryproviders.NewDefaultService()
	}
	return &Session{
		ctx:            ctx,
		cancel:         cancel,
		principal:      principal,
		conversationID: conversationID,
		runID:          runID,
		backends:       backends,
		workspace:      workspace,
		ownsWorkspace:  ownsWorkspace,
	}, nil
}

func (s *Session) Close() error {
	s.cancel()
	if s.ownsWorkspace {
		return s.workspace.Close()
	}
	return nil
}

func (s *Session) Artifacts() sandbox.Manifest {
	return s.workspace.List()
}

func (s *Session) ReadArtifact(path string, maxBytes int64) ([]byte, error) {
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	return s.workspace.Read(path, maxBytes)
}

type ObservationOption uint8

// MaterializePayload stores the observation data and returns an artifact
// reference with the signed, bounded observations.
const MaterializePayload ObservationOption = 1

// DelegateRead selects the server-declared scope of a read tool.
const DelegateRead ObservationOption = 2

type ArtifactReference = artifacts.Reference

func (s *Session) Principal() authz.Principal {
	principal := s.principal
	principal.Roles = slices.Clone(principal.Roles)
	return principal
}

type Preflight struct {
	Risk             string `json:"risk"`
	RequiresApproval bool   `json:"requires_approval"`
}

func (s *Session) Preflight(question string) Preflight {
	risk := preflight.DetectRisk(question)
	return Preflight{
		Risk:             risk,
		RequiresApproval: risk == preflight.RiskHigh,
	}
}

// PrepareApproval starts the existing approval workflow for a human operator.
// Confirmation and execution belong to the separate actions workflow.
func (s *Session) PrepareApproval(toolName string, argumentsJSON string) (actions.PreparedAction, error) {
	if err := s.ctx.Err(); err != nil {
		return actions.PreparedAction{}, err
	}
	return actions.Prepare(s.ctx, toolName, argumentsJSON)
}

type DatabaseQuery struct {
	Kind      sqlobserve.QueryKind
	Target    string
	StartTime string
	EndTime   string
	Window    string
	SortBy    string
	Limit     int
}

func (s *Session) QueryDatabase(query DatabaseQuery, options ...ObservationOption) (evidence.Envelope, error) {
	var name string
	switch query.Kind {
	case sqlobserve.QueryServerHealth:
		name = "db_server_health"
	case sqlobserve.QueryActiveQueries:
		name = "db_active_queries"
	case sqlobserve.QueryWaitEvents:
		name = "db_wait_events"
	case sqlobserve.QueryLocks:
		name = "db_locks"
	case sqlobserve.QuerySlowSQL:
		name = "db_slow_queries"
	default:
		return evidence.Envelope{}, fmt.Errorf("unsupported database observation %q", query.Kind)
	}

	return s.observe(name, func(ctx context.Context) (evidence.Envelope, error) {
		observer, err := sqlobserve.NewConfiguredObserver(ctx)
		if err != nil {
			return evidence.Envelope{}, err
		}
		return observer.Query(ctx, sqlobserve.QueryRequest{
			Kind:             query.Kind,
			Target:           query.Target,
			Source:           "auto",
			StartTime:        query.StartTime,
			EndTime:          query.EndTime,
			Window:           query.Window,
			DefaultTimeRange: query.Kind == sqlobserve.QuerySlowSQL,
			SortBy:           query.SortBy,
			Limit:            observer.Budget.AgentLimit(query.Limit, 20),
			MaxBytes:         observer.Budget.AgentMaxBytes,
		})
	}, options)
}

func (s *Session) SearchCode(request codeintel.SearchRequest, options ...ObservationOption) (evidence.Envelope, error) {
	return s.observe("code_search", func(ctx context.Context) (evidence.Envelope, error) {
		return s.backends.Code.SearchEvidence(ctx, request)
	}, options)
}

func (s *Session) ReadCode(request codeintel.ReadRequest, options ...ObservationOption) (evidence.Envelope, error) {
	return s.observe("code_read", func(ctx context.Context) (evidence.Envelope, error) {
		return s.backends.Code.ReadEvidence(ctx, request)
	}, options)
}

func (s *Session) SearchKnowledge(query string, policy documentpolicy.Options, options ...ObservationOption) (evidence.Envelope, error) {
	return s.observe("query_internal_docs", func(ctx context.Context) (evidence.Envelope, error) {
		if _, err := policy.Resolve(time.Now()); err != nil {
			return evidence.Envelope{}, err
		}
		if s.backends.SearchKnowledge == nil {
			return evidence.Envelope{}, fmt.Errorf("knowledge source is unavailable")
		}
		return s.backends.SearchKnowledge(ctx, query, policy)
	}, options)
}

type AlertsQuery struct {
	MatchLabels map[string]string `json:"match_labels,omitempty"`
	State       string            `json:"state,omitempty"`
}

func (s *Session) QueryAlerts(query AlertsQuery, options ...ObservationOption) (evidence.Envelope, error) {
	return s.observe("query_prometheus_alerts", func(ctx context.Context) (evidence.Envelope, error) {
		if s.backends.QueryAlerts != nil {
			return s.backends.QueryAlerts(ctx, query)
		}
		if s.backends.Telemetry == nil {
			return evidence.Envelope{}, fmt.Errorf("Prometheus alerts source is unavailable")
		}
		req := telemetry.AlertsRequest{MatchLabels: query.MatchLabels}
		if query.State != "" {
			req.States = []string{query.State}
		}
		dataset, err := s.backends.Telemetry.QueryAlerts(ctx, req)
		if err != nil {
			return evidence.Envelope{}, err
		}
		return telemetry.BuildAlertEnvelope(req, dataset, dataset.Message), nil
	}, options)
}

func (s *Session) DiscoverTelemetry(options ...ObservationOption) (evidence.Envelope, error) {
	return s.observe("discover_telemetry", func(ctx context.Context) (evidence.Envelope, error) {
		catalog, err := s.backends.Telemetry.Discover(ctx)
		if err != nil {
			return evidence.Envelope{}, err
		}
		return telemetry.BuildCatalogEnvelope(catalog), nil
	}, options)
}

func (s *Session) DiscoverMetrics(req telemetry.MetricDiscoverRequest, options ...ObservationOption) (evidence.Envelope, error) {
	return s.observe("discover_metrics", func(ctx context.Context) (evidence.Envelope, error) {
		result, err := s.backends.Telemetry.DiscoverMetrics(ctx, req)
		if err != nil {
			return evidence.Envelope{}, err
		}
		return evidence.NewDataWithResultMetadata(result, "Scoped telemetry metric discovery.", nil, evidence.ResultMetadata{
			ReturnedRows:     len(result.Records),
			Truncated:        result.Quality.Truncated,
			TruncationReason: result.Quality.TruncationReason,
		}), nil
	}, options)
}

// Discovery guides follow-up reads. It cannot support a runtime claim on its own.
func discoveryEnvelope(data any, summary string, status telemetry.QueryStatus, meta evidence.ResultMetadata) evidence.Envelope {
	out := evidence.NewDataWithResultMetadata(data, summary, nil, meta)
	switch status {
	case telemetry.StatusPartial:
		out.DataStatus = evidence.DataPartial
	case telemetry.StatusEmpty:
		out.DataStatus = evidence.DataEmpty
	case telemetry.StatusUnavailable:
		out.DataStatus = evidence.DataUnknown
	}
	return out
}

func (s *Session) DescribeMetrics(req telemetry.DescribeMetricsRequest, options ...ObservationOption) (evidence.Envelope, error) {
	return s.observe("describe_metrics", func(ctx context.Context) (evidence.Envelope, error) {
		result, err := s.backends.Telemetry.DescribeMetrics(ctx, req)
		if err != nil {
			return evidence.Envelope{}, err
		}
		return discoveryEnvelope(result, "Scoped metric definitions.", result.Status, evidence.ResultMetadata{
			ReturnedRows:     len(result.Records),
			Truncated:        result.Quality.Truncated,
			TruncationReason: result.Quality.TruncationReason,
		}), nil
	}, options)
}

func (s *Session) ResolveEntities(req telemetry.EntityRequest, options ...ObservationOption) (evidence.Envelope, error) {
	return s.observe("resolve_entities", func(ctx context.Context) (evidence.Envelope, error) {
		result, err := s.backends.Telemetry.ResolveEntities(ctx, req)
		if err != nil {
			return evidence.Envelope{}, err
		}
		meta := evidence.ResultMetadata{ReturnedRows: len(result.Records), Truncated: result.Truncated}
		if result.Truncated {
			meta.TruncationReason = "mapping result limit"
		}
		return discoveryEnvelope(result, "Observed mapping candidates for follow-up.", result.Status, meta), nil
	}, options)
}

func (s *Session) QueryMetrics(query telemetry.Query, options ...ObservationOption) (evidence.Envelope, error) {
	return s.observe("query_metrics", func(ctx context.Context) (evidence.Envelope, error) {
		dataset, err := s.backends.Telemetry.QueryMetrics(ctx, query)
		if err != nil {
			return evidence.Envelope{}, err
		}
		return telemetry.BuildMetricEnvelope(query, dataset, "Scoped telemetry metric evaluation."), nil
	}, options)
}

func (s *Session) QueryMetricBatch(queries []telemetry.Query, options ...ObservationOption) (evidence.Envelope, error) {
	return s.observe("query_metric_batch", func(ctx context.Context) (evidence.Envelope, error) {
		datasets, err := s.backends.Telemetry.QueryMetricBatch(ctx, queries)
		if err != nil {
			return evidence.Envelope{}, err
		}
		return telemetry.BuildMetricBatchEnvelope(queries, datasets, "Scoped batch telemetry metric evaluation."), nil
	}, options)
}

func (s *Session) SearchChanges(query telemetry.Query, options ...ObservationOption) (evidence.Envelope, error) {
	return s.observe("search_changes", func(ctx context.Context) (evidence.Envelope, error) {
		data, err := s.backends.Telemetry.SearchChanges(ctx, query)
		if err != nil {
			return evidence.Envelope{}, err
		}
		if data.Status == telemetry.StatusUnavailable {
			return evidence.Envelope{}, fmt.Errorf("change stream unavailable")
		}
		return evidence.NewDataWithResultMetadata(data, "Observed changes; timing alone does not prove causation.", nil, evidence.ResultMetadata{
			ReturnedRows: len(data.Events), Truncated: data.Quality.Truncated,
		}), nil
	}, options)
}

func (s *Session) SearchLogs(query telemetry.Query, options ...ObservationOption) (evidence.Envelope, error) {
	return s.observe("search_logs", func(ctx context.Context) (evidence.Envelope, error) {
		dataset, err := s.backends.Telemetry.SearchLogs(ctx, query, false)
		if err != nil {
			return evidence.Envelope{}, err
		}
		return telemetry.BuildLogEnvelope(query, dataset, "Scoped telemetry log search."), nil
	}, options)
}

func (s *Session) SearchTraces(query telemetry.Query, options ...ObservationOption) (evidence.Envelope, error) {
	return s.observe("search_traces", func(ctx context.Context) (evidence.Envelope, error) {
		dataset, err := s.backends.Telemetry.SearchTraces(ctx, query)
		if err != nil {
			return evidence.Envelope{}, err
		}
		return telemetry.BuildTraceEnvelope(query, dataset, "Scoped telemetry trace search."), nil
	}, options)
}

func (s *Session) GetDependencies(req telemetry.DependencyRequest, options ...ObservationOption) (evidence.Envelope, error) {
	return s.observe("get_dependencies", func(ctx context.Context) (evidence.Envelope, error) {
		graph, err := s.backends.Telemetry.GetDependencies(ctx, req)
		if err != nil {
			return evidence.Envelope{}, err
		}
		return telemetry.BuildDependencyEnvelope(req, graph, "Scoped service dependency graph."), nil
	}, options)
}

func (s *Session) ReadTelemetryReference(req telemetry.ReadReferenceRequest, options ...ObservationOption) (evidence.Envelope, error) {
	return s.observe("read_evidence", func(ctx context.Context) (evidence.Envelope, error) {
		result, err := s.backends.Telemetry.ReadReference(ctx, req)
		if err != nil {
			return evidence.Envelope{}, err
		}
		return evidence.NewDataWithResultMetadata(result, "Authenticated telemetry reference read.", nil, evidence.ResultMetadata{
			ReturnedRows: result.Quality.SampleCount,
			Truncated:    result.Quality.Truncated,
		}), nil
	}, options)
}

func (s *Session) VerifySubmission(claims evidence.ClaimSet) verifier.VerificationResult {
	s.mu.Lock()
	items := slices.Clone(s.items)
	failures := slices.Clone(s.failures)
	at := time.Now()
	s.mu.Unlock()
	return verifier.VerifySubmission(items, failures, claims, at)
}

func (s *Session) observe(name string, query func(context.Context) (evidence.Envelope, error), options []ObservationOption) (evidence.Envelope, error) {
	if err := s.ctx.Err(); err != nil {
		return evidence.Envelope{}, err
	}
	ctx := s.ctx
	if slices.Contains(options, DelegateRead) {
		metadata, ok := toolpolicy.LookupMetadata(name)
		if ok && metadata.Risk == authz.RiskReadOnly && len(metadata.AllowedAgentScopes) == 1 {
			scope := metadata.AllowedAgentScopes[0]
			ctx = authz.WithAgentScope(ctx, scope)
			if metadata.RequiredCapability != "" {
				ctx = authz.WithAgentCapability(ctx, authz.NewAgentCapabilityWithCapabilities(scope, evidenceLifetime, metadata.RequiredCapability))
			}
		}
	}
	call, decision := toolpolicy.Describe(ctx, name, "")
	var envelope evidence.Envelope
	var source evidence.Envelope
	if !decision.Allowed || call.Risk != authz.RiskReadOnly {
		envelope = evidence.NewFailure(evidence.StatusPermissionDenied, "READ_DENIED", decision.Reason, "Read access denied.")
	} else {
		result, err := query(ctx)
		if err != nil {
			envelope = evidence.NewError(err, "Observation failed.")
		} else {
			if _, ok := result.UsableEvidence(); ok && result.Data != nil && slices.Contains(options, MaterializePayload) {
				source = result
				result.Data = nil
			}
			envelope = evidence.BoundOutput(result)
		}
	}

	if err := s.ctx.Err(); err != nil {
		return evidence.Envelope{}, err
	}
	if slices.Contains(options, DelegateRead) {
		if envelope.Data != nil {
			var err error
			envelope.Data, err = artifacts.RedactObservationPayload(name, envelope.Data)
			if err != nil {
				return evidence.Envelope{}, err
			}
		}
		envelope.Summary = redaction.Text(envelope.Summary)
		if envelope.Failure != nil {
			envelope.Failure.Reason = redaction.Text(envelope.Failure.Reason)
		}
		if envelope.Evidence != nil {
			for i := range envelope.Evidence.Observations {
				observation := &envelope.Evidence.Observations[i]
				observation.Summary = redaction.Text(observation.Summary)
				if observation.Kind == evidence.ObservationRunbookRule {
					observation.Fields = redaction.RedactKnowledgeFields(observation.Fields)
				} else {
					observation.Fields, _ = redaction.RedactToolPayload(observation.Fields).(map[string]any)
				}
			}
		}
		envelope = evidence.SanitizeUntrustedEnvelope(envelope)
	}
	issued, err := verifier.IssueEnvelope(envelope, evidence.IssueMetadata{
		Issuer:         "env:" + name,
		RunID:          s.runID,
		ConversationID: s.conversationID,
		TenantID:       s.principal.TenantID,
		ExpiresAfter:   evidenceLifetime,
	})
	if err != nil {
		return evidence.Envelope{}, err
	}
	if item, ok := issued.ToEvidenceItem(name); ok {
		// Keep an independent copy of nested observation fields after returning
		// the envelope to the caller. UseNumber preserves the signed bytes.
		data, err := json.Marshal(item)
		if err != nil {
			return evidence.Envelope{}, err
		}
		var captured evidence.EvidenceItem
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		if err := decoder.Decode(&captured); err != nil {
			return evidence.Envelope{}, err
		}
		if source.Data != nil {
			source.Data, err = artifacts.RedactObservationPayload(name, source.Data)
			if err != nil {
				return evidence.Envelope{}, err
			}
			ref, err := artifacts.MaterializeObservation(s.workspace, name, source, item.EvidenceID)
			if err != nil {
				return evidence.Envelope{}, fmt.Errorf("materialize %s: %w", name, err)
			}
			issued.Data = ref
		}
		s.mu.Lock()
		s.items = append(s.items, captured)
		s.mu.Unlock()
		evidence.RecordRuntimeAnchors(s.ctx, issued)
	}
	if failure, ok := issued.ToFailedQuery(name); ok {
		s.mu.Lock()
		s.failures = append(s.failures, failure)
		s.mu.Unlock()
	}
	return issued, nil
}
