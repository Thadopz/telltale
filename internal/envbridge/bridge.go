package envbridge

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/Thadopz/telltale/internal/env"
	"github.com/Thadopz/telltale/internal/env/codeintel"
	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/knowledge/documentpolicy"
	"github.com/Thadopz/telltale/internal/env/sandbox"
	"github.com/Thadopz/telltale/internal/env/sqlobserve"
	"github.com/Thadopz/telltale/internal/env/telemetry"
	"github.com/Thadopz/telltale/internal/env/verifier"
	"github.com/invopop/jsonschema"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const maxArtifactReadBytes = 64 << 10
const maxObservations = 48

var claimIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

type Options struct {
	Question        string
	IncidentService string
	DatabaseProbe   bool
}

type Observation struct {
	ToolName      string
	Status        string
	Summary       string
	DataStatus    string
	EvidenceID    string
	FailedQueryID string
	SourceKind    evidence.EvidenceSourceKind
	Metadata      evidence.ResultMetadata
}

type Result struct {
	Answer       string
	Replay       *env.ReplayReport
	Verification verifier.VerificationResult
	Observations []Observation
}

type Bridge struct {
	server  *server.MCPServer
	session *env.Session
	options Options

	mu           sync.Mutex
	observations []Observation
	result       *Result
}

func New(session *env.Session, options Options) *Bridge {
	b := &Bridge{
		server:  server.NewMCPServer("telltale-environment", "1.0.0", server.WithToolCapabilities(false)),
		session: session,
		options: options,
	}
	b.register()
	return b
}

func (b *Bridge) Server() *server.MCPServer {
	return b.server
}

func (b *Bridge) ServeStdio(ctx context.Context, input io.Reader, output io.Writer) error {
	return server.NewStdioServer(b.server).Listen(ctx, input, output)
}

func (b *Bridge) Result() (Result, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.result == nil {
		return Result{}, false
	}
	return *b.result, true
}

type databaseArgs struct {
	Kind        sqlobserve.QueryKind `json:"kind" jsonschema:"enum=server_health,enum=active_queries,enum=wait_events,enum=locks,enum=slow_sql"`
	Target      string               `json:"target,omitempty"`
	StartTime   string               `json:"start_time,omitempty"`
	EndTime     string               `json:"end_time,omitempty"`
	Window      string               `json:"window,omitempty"`
	SortBy      string               `json:"sort_by,omitempty"`
	Limit       int                  `json:"limit,omitempty"`
	Materialize bool                 `json:"materialize,omitempty"`
}

type codeSearchArgs struct {
	Query       string               `json:"query"`
	Mode        codeintel.SearchMode `json:"mode,omitempty"`
	PathScope   codeintel.PathScope  `json:"path_scope,omitempty"`
	Limit       int                  `json:"limit,omitempty"`
	AnchorID    string               `json:"anchor_id,omitempty"`
	Materialize bool                 `json:"materialize,omitempty"`
}

type codeReadArgs struct {
	Handle      string `json:"handle"`
	Mode        string `json:"mode,omitempty"`
	Materialize bool   `json:"materialize,omitempty"`
}

type docsArgs struct {
	Query       string `json:"query"`
	Mode        string `json:"mode,omitempty"`
	Version     string `json:"version,omitempty"`
	AsOf        string `json:"as_of,omitempty"`
	Materialize bool   `json:"materialize,omitempty"`
}

type alertsArgs struct {
	env.AlertsQuery
	Materialize bool `json:"materialize,omitempty"`
}

type telemetryQueryArgs struct {
	telemetry.Query
}

type metricBatchArgs struct {
	Queries     []telemetry.Query `json:"queries"`
	Materialize bool              `json:"materialize,omitempty"`
}

type metricDiscoverArgs struct {
	telemetry.MetricDiscoverRequest
	Materialize bool `json:"materialize,omitempty"`
}

type describeMetricsArgs struct {
	telemetry.DescribeMetricsRequest
	Materialize bool `json:"materialize,omitempty"`
}

type entityArgs struct {
	telemetry.EntityRequest
	Materialize bool `json:"materialize,omitempty"`
}

type scanArgs struct {
	env.ScanRequest
	Materialize bool `json:"materialize,omitempty"`
}

type windowArgs struct {
	env.WindowRequest
	Materialize bool `json:"materialize,omitempty"`
}

type inspectArgs windowArgs

// Keep decoding unexpected source fields so InspectService can reject them explicitly.
func (inspectArgs) JSONSchemaExtend(schema *jsonschema.Schema) {
	schema.Properties.Delete("log_source")
	schema.Properties.Delete("trace_source")
}

type propagationArgs struct {
	env.PropagationRequest
	Materialize bool `json:"materialize,omitempty"`
}

type dependencyArgs struct {
	telemetry.DependencyRequest
	Materialize bool `json:"materialize,omitempty"`
}

type readEvidenceArgs struct {
	telemetry.ReadReferenceRequest
	Materialize bool `json:"materialize,omitempty"`
}

type artifactArgs struct {
	RelativePath string `json:"relative_path"`
	MaxBytes     int64  `json:"max_bytes"`
	Offset       int64  `json:"offset,omitempty"`
}

type artifactResult struct {
	Content       string `json:"content,omitempty"`
	ContentBase64 string `json:"content_base64,omitempty"`
	NextOffset    *int64 `json:"next_offset,omitempty"`
}

type preflightArgs struct {
	Question string `json:"question"`
}

type preflightResult struct {
	env.Preflight
	Explanation string `json:"explanation"`
}

type submissionArgs struct {
	ClaimSet evidence.ClaimSet     `json:"claim_set,omitempty"`
	Draft    string                `json:"draft,omitempty"`
	Replay   *env.ReplayAssessment `json:"replay,omitempty"`
}

type submissionResult struct {
	verifier.VerificationResult
	Replay *env.ReplayReport `json:"replay,omitempty"`
	Answer string            `json:"answer,omitempty"`
}

func registerTool[A, R any](b *Bridge, name string, description string, fn func(A) (R, error)) {
	b.server.AddTool(mcp.NewTool(name, mcp.WithDescription(description), mcp.WithInputSchema[A](),
		mcp.WithReadOnlyHintAnnotation(name != "submit_diagnosis")),
		mcp.NewStructuredToolHandler(func(ctx context.Context, _ mcp.CallToolRequest, args A) (R, error) {
			b.mu.Lock()
			defer b.mu.Unlock()
			if err := ctx.Err(); err != nil {
				var zero R
				return zero, err
			}
			return fn(args)
		}))
}

func (b *Bridge) register() {
	if b.options.IncidentService == "" || b.options.DatabaseProbe {
		registerTool(b, "query_database", "Query fixed read-only database observations. Materialize optionally stores the full bounded payload.", b.queryDatabase)
	}
	if b.options.IncidentService == "" {
		registerTool(b, "describe_metrics", "Check type, unit, layer, provenance and calculation for 1-8 exact names in metrics. Give query with source, environment, service, RFC3339 start/end and any filters. Omit query.metric. Definitions alone cannot establish runtime behavior.", func(args describeMetricsArgs) (evidence.Envelope, error) {
			return b.observe("describe_metrics", func() (evidence.Envelope, error) {
				return b.session.DescribeMetrics(args.DescribeMetricsRequest, observationOptions(args.Materialize)...)
			})
		})
		registerTool(b, "resolve_entities", "Follow one configured Prometheus mapping hop. Give query with source, environment, service, RFC3339 start/end and filters, without metric. Preserve next_query labels and instance on subsequent reads. Missing, partial or ambiguous results cannot establish unique placement.", func(args entityArgs) (evidence.Envelope, error) {
			return b.observe("resolve_entities", func() (evidence.Envelope, error) {
				return b.session.ResolveEntities(args.EntityRequest, observationOptions(args.Materialize)...)
			})
		})
		registerTool(b, "inspect_service", "Summarize authorized service metrics for source, environment, service and RFC3339 start/end. Optional metrics, Prometheus instance and labels, or replay case_id. Use compare_windows for logs or traces.", func(args inspectArgs) (evidence.Envelope, error) {
			return b.observe("inspect_service", func() (evidence.Envelope, error) {
				return b.session.InspectService(args.WindowRequest, observationOptions(args.Materialize)...)
			})
		})
		registerTool(b, "compare_windows", "Compare baseline_start/baseline_end to later start/end (RFC3339). Prometheus filters apply to both windows and exclude log_source and trace_source. Check gaps. Gauge calibration uses a median/MAD band with a configured minimum change. within_noise_band means ordinary variation for that metric. Check independent evidence before inferring a fault.", func(args windowArgs) (evidence.Envelope, error) {
			return b.observe("compare_windows", func() (evidence.Envelope, error) {
				return b.session.CompareWindows(args.WindowRequest, observationOptions(args.Materialize)...)
			})
		})
		registerTool(b, "analyze_propagation", "Compare incoming and outgoing dependencies for one service on a trace source between baseline_start/baseline_end and later start/end (RFC3339). Follow adjacent services outside the scan ranking. Timing and caller waits alone do not establish causation.", func(args propagationArgs) (evidence.Envelope, error) {
			return b.observe("analyze_propagation", func() (evidence.Envelope, error) {
				return b.session.AnalyzePropagation(args.PropagationRequest, observationOptions(args.Materialize)...)
			})
		})
		registerTool(b, "scan_anomalies", "Scan authorized metrics for sustained increases. Supply source and RFC3339 start/end (195s to under 30000s by default), plus case_id for multi-case Replay. Optional services and metrics narrow discovery. Defaults: experimental threshold 14.61, 120s baseline and persistence of 5 consecutive 15s buckets (75s). Follow up with query_metrics using service, metric and onset. Candidates do not prove cause.", func(args scanArgs) (evidence.Envelope, error) {
			return b.observe("scan_anomalies", func() (evidence.Envelope, error) {
				return b.session.ScanAnomalies(args.ScanRequest, observationOptions(args.Materialize)...)
			})
		})
		registerTool(b, "code_search", "Search the configured sanitized code snapshot for an exact anchor.", func(args codeSearchArgs) (evidence.Envelope, error) {
			return b.observe("code_search", func() (evidence.Envelope, error) {
				return b.session.SearchCode(codeintel.SearchRequest{
					Query: args.Query, Mode: args.Mode, PathScope: args.PathScope,
					Limit: args.Limit, AnchorID: args.AnchorID,
				}, observationOptions(args.Materialize)...)
			})
		})
		registerTool(b, "code_read", "Read a sanitized code snippet through a handle from code_search.", func(args codeReadArgs) (evidence.Envelope, error) {
			return b.observe("code_read", func() (evidence.Envelope, error) {
				return b.session.ReadCode(codeintel.ReadRequest{Handle: args.Handle, Mode: args.Mode}, observationOptions(args.Materialize)...)
			})
		})
		registerTool(b, "query_internal_docs", "Search governed documentation and return source-scoped citations.", func(args docsArgs) (evidence.Envelope, error) {
			return b.observe("query_internal_docs", func() (evidence.Envelope, error) {
				return b.session.SearchKnowledge(args.Query, documentpolicy.Options{
					Mode: args.Mode, Version: args.Version, AsOf: args.AsOf,
				}, observationOptions(args.Materialize)...)
			})
		})
	}
	registerTool(b, "query_prometheus_alerts", "Read alert counts and observations under exact label and state filters.", b.queryAlerts)
	if b.options.IncidentService == "" {
		registerTool(b, "discover_telemetry", "List configured authorized telemetry sources and service scopes.", func(_ struct{}) (evidence.Envelope, error) {
			return b.observe("discover_telemetry", func() (evidence.Envelope, error) {
				return b.session.DiscoverTelemetry(env.DelegateRead)
			})
		})
	}
	registerTool(b, "discover_metrics", "Discover scoped metric names (mode names), label keys (labels) or values (values with label). Keep entity filters in query.labels.", func(args metricDiscoverArgs) (evidence.Envelope, error) {
		return b.observe("discover_metrics", func() (evidence.Envelope, error) {
			return b.session.DiscoverMetrics(args.MetricDiscoverRequest, observationOptions(args.Materialize)...)
		})
	})
	registerTool(b, "query_metrics", "Query scoped time-series metrics with optional baseline. Prometheus requires explicit step_seconds, for example 15. Keep points times series limit within 2000. Prefer compare_windows for compact rate comparisons.", func(args telemetryQueryArgs) (evidence.Envelope, error) {
		return b.observe("query_metrics", func() (evidence.Envelope, error) {
			return b.session.QueryMetrics(args.Query, observationOptions(args.Materialize)...)
		})
	})
	registerTool(b, "query_metric_batch", "Query a bounded batch of scoped time-series metrics sharing the same source and time range.", func(args metricBatchArgs) (evidence.Envelope, error) {
		return b.observe("query_metric_batch", func() (evidence.Envelope, error) {
			return b.session.QueryMetricBatch(args.Queries, observationOptions(args.Materialize)...)
		})
	})
	registerTool(b, "search_changes", "Read deployment and configuration events from a configured change stream.", func(args telemetryQueryArgs) (evidence.Envelope, error) {
		return b.observe("search_changes", func() (evidence.Envelope, error) {
			return b.session.SearchChanges(args.Query, observationOptions(args.Materialize)...)
		})
	})
	registerTool(b, "search_logs", "Search scoped Loki or Replay logs with indexed label equality, literal substring filter, and snapshot pagination.", func(args telemetryQueryArgs) (evidence.Envelope, error) {
		return b.observe("search_logs", func() (evidence.Envelope, error) {
			return b.session.SearchLogs(args.Query, observationOptions(args.Materialize)...)
		})
	})
	registerTool(b, "search_traces", "Search scoped Tempo or Replay traces by service, operation, status, and duration bounds.", func(args telemetryQueryArgs) (evidence.Envelope, error) {
		return b.observe("search_traces", func() (evidence.Envelope, error) {
			return b.session.SearchTraces(args.Query, observationOptions(args.Materialize)...)
		})
	})
	registerTool(b, "get_dependencies", "Inspect service call dependency edges and latency quantiles over a time range.", func(args dependencyArgs) (evidence.Envelope, error) {
		return b.observe("get_dependencies", func() (evidence.Envelope, error) {
			return b.session.GetDependencies(args.DependencyRequest, observationOptions(args.Materialize)...)
		})
	})
	registerTool(b, "read_evidence", "Read an authenticated telemetry locator reference for log context or paged trace fragments.", func(args readEvidenceArgs) (evidence.Envelope, error) {
		return b.observe("read_evidence", func() (evidence.Envelope, error) {
			return b.session.ReadTelemetryReference(args.ReadReferenceRequest, observationOptions(args.Materialize)...)
		})
	})
	registerTool(b, "list_artifacts", "List the current run's published artifact manifest.", func(_ struct{}) (sandbox.Manifest, error) {
		return b.session.Artifacts(), nil
	})
	registerTool(b, "read_artifact", "Read an integrity-checked artifact page by registered relative path, byte offset and byte limit.", b.readArtifact)
	registerTool(b, "preflight", "Classify change risk and describe the independent approval requirement.", func(args preflightArgs) (preflightResult, error) {
		result := preflightResult{Preflight: b.session.Preflight(args.Question)}
		if result.RequiresApproval {
			result.Explanation = "High-risk changes require explicit approval through the independent actions workflow."
		}
		return result, nil
	})
	registerTool(b, "submit_diagnosis", "Live: schema_version 1 claim_set and draft. Offline: send replay only. Use the first default scan evidence ID as scan_id. For hypothesis include service, fault and one support_id from inspect_service, compare_windows or a related analyze_propagation edge. For not_detected or insufficient omit all three.", b.submit)
}

func (b *Bridge) readArtifact(args artifactArgs) (artifactResult, error) {
	if args.MaxBytes <= 0 || args.MaxBytes > maxArtifactReadBytes || args.Offset < 0 {
		return artifactResult{}, fmt.Errorf("max_bytes must be between 1 and %d and offset must be nonnegative", maxArtifactReadBytes)
	}
	data, err := b.session.ReadArtifact(args.RelativePath, sandbox.DefaultMaxArtifactBytes)
	if err != nil {
		return artifactResult{}, err
	}
	size := int64(len(data))
	if args.Offset > size {
		return artifactResult{}, fmt.Errorf("offset exceeds artifact size")
	}
	end := min(args.Offset+args.MaxBytes, size)
	page := data[args.Offset:end]
	if end < size {
		for len(page) > 0 && !utf8.RuneStart(data[end]) {
			end--
			page = page[:len(page)-1]
		}
	}
	result := artifactResult{}
	if len(page) > 0 && utf8.Valid(page) {
		result.Content = string(page)
	} else if args.Offset < size {
		end = min(args.Offset+args.MaxBytes, size)
		result.ContentBase64 = base64.StdEncoding.EncodeToString(data[args.Offset:end])
	}
	if end < size {
		result.NextOffset = &end
	}
	return result, nil
}

func (b *Bridge) queryDatabase(args databaseArgs) (evidence.Envelope, error) {
	if b.options.IncidentService != "" {
		if args.Kind != sqlobserve.QuerySlowSQL || len(b.observations) != 1 ||
			b.observations[0].ToolName != "query_prometheus_alerts" {
			return evidence.Envelope{}, fmt.Errorf("incident scope permits one pinned slow SQL query after the alert check")
		}
	}
	return b.observe("query_database", func() (evidence.Envelope, error) {
		return b.session.QueryDatabase(env.DatabaseQuery{
			Kind: args.Kind, Target: args.Target, StartTime: args.StartTime,
			EndTime: args.EndTime, Window: args.Window, SortBy: args.SortBy, Limit: args.Limit,
		}, observationOptions(args.Materialize)...)
	})
}

func (b *Bridge) queryAlerts(args alertsArgs) (evidence.Envelope, error) {
	query := args.AlertsQuery
	if service := b.options.IncidentService; service != "" {
		if len(b.observations) != 0 {
			return evidence.Envelope{}, fmt.Errorf("incident scope permits one initial alert check")
		}
		query.MatchLabels = map[string]string{"service": service}
		query.State = "firing"
	}
	return b.observe("query_prometheus_alerts", func() (evidence.Envelope, error) {
		return b.session.QueryAlerts(query, observationOptions(args.Materialize)...)
	})
}

func (b *Bridge) observe(tool string, fn func() (evidence.Envelope, error)) (evidence.Envelope, error) {
	if b.result != nil {
		return evidence.Envelope{}, fmt.Errorf("diagnosis has already been submitted")
	}
	if len(b.observations) >= maxObservations {
		return evidence.Envelope{}, fmt.Errorf("diagnosis observation limit reached")
	}
	envelope, err := fn()
	observation := Observation{ToolName: tool, Status: envelope.Status, Summary: envelope.Summary, DataStatus: envelope.DataStatus}
	if record, ok := envelope.UsableEvidence(); ok {
		observation.EvidenceID = record.EvidenceID
		observation.SourceKind = record.Provenance.SourceKind
		observation.Metadata = record.ResultMetadata
	}
	if envelope.Failure != nil {
		observation.FailedQueryID = envelope.Failure.QueryID
	}
	b.observations = append(b.observations, observation)
	return envelope, err
}

func (b *Bridge) submit(args submissionArgs) (submissionResult, error) {
	if b.result != nil {
		return submissionResult{}, fmt.Errorf("diagnosis has already been submitted")
	}
	if args.Replay != nil {
		if b.options.IncidentService != "" || args.Draft != "" || args.ClaimSet.SchemaVersion != 0 || len(args.ClaimSet.Claims) != 0 {
			return submissionResult{}, fmt.Errorf("replay cannot be mixed with live submissions or incidents")
		}
		report, err := b.session.VerifyReplay(*args.Replay)
		if err != nil {
			return submissionResult{}, err
		}
		answer := renderReplay(report, strings.ContainsFunc(b.options.Question, func(r rune) bool { return unicode.Is(unicode.Han, r) }))
		b.result = &Result{Answer: answer, Replay: &report, Observations: b.observations}
		return submissionResult{
			VerificationResult: verifier.VerificationResult{Accepted: true},
			Replay:             &report, Answer: answer,
		}, nil
	}
	if strings.TrimSpace(args.Draft) == "" || len(args.Draft) > 32<<10 {
		return submissionResult{}, fmt.Errorf("draft must contain between 1 and 32768 bytes")
	}
	checked := b.session.VerifySubmission(args.ClaimSet)
	for _, claim := range checked.ClaimSet.Claims {
		if !claimIDPattern.MatchString(claim.ClaimID) {
			checked.Accepted = false
			checked.Gaps = append(checked.Gaps, verifier.Gap{
				Code:    verifier.InvalidClaimSet,
				ClaimID: claim.ClaimID,
				Detail:  "claim_id must be a short identifier",
			})
		}
	}
	response := submissionResult{VerificationResult: checked}
	if checked.Accepted {
		locale := "en"
		if strings.ContainsFunc(b.options.Question, func(r rune) bool {
			return unicode.Is(unicode.Han, r)
		}) {
			locale = "zh"
		}
		answer := evidence.ComposeAnswerForLocale(checked.CoverageReports, locale)
		if answer == "" {
			answer = "No verifiable findings were submitted."
		}
		response.Answer = answer
		b.result = &Result{Answer: answer, Verification: checked, Observations: b.observations}
	}
	return response, nil
}

func renderReplay(r env.ReplayReport, zh bool) string {
	message := "Replay only. Evidence is insufficient to diagnose the window."
	if zh {
		message = "仅限历史回放。当前证据不足，无法判断。"
	}
	switch r.Outcome {
	case "not_detected":
		message = "Replay only. No sustained increase detected in the scanned series. This does not establish health."
		if zh {
			message = "仅限历史回放。已扫描序列未检出持续上升，不能据此确认系统健康。"
		}
	case "hypothesis":
		message = fmt.Sprintf("Replay hypothesis for %s: %s. Cause unverified.", r.Service, r.Fault)
		if zh {
			message = fmt.Sprintf("历史回放中疑似异常服务为 %s，故障类型假设为 %s，根因未证实。", r.Service, r.Fault)
		}
	}
	if r.Incomplete {
		if zh {
			message += " 证据覆盖不完整。"
		} else {
			message += " Coverage is incomplete."
		}
	}
	return strings.TrimSpace(strings.Join([]string{message, r.Scope.StartTime, "–", r.Scope.EndTime, r.ScanID, r.SupportID, strings.Join(r.FailedQueries, ", ")}, " "))
}

func observationOptions(materialize bool) []env.ObservationOption {
	options := []env.ObservationOption{env.DelegateRead}
	if materialize {
		options = append(options, env.MaterializePayload)
	}
	return options
}
