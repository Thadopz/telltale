package tools

import (
	"context"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/Thadopz/telltale/internal/env/telemetry"
	telemetryproviders "github.com/Thadopz/telltale/internal/env/telemetry/providers"
	"github.com/Thadopz/telltale/internal/runner/eino/contextbudget"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/gogf/gf/v2/frame/g"
)

type telemetrySource = telemetry.SourceConfig
type TelemetryQuery = telemetry.Query
type telemetryLocator = telemetry.Locator

func telemetryService(ctx context.Context) *telemetry.Service {
	if svc := telemetry.FromContext(ctx); svc != nil {
		return svc
	}
	// 独立调用工具时没有 Runtime，不跨请求共享配置。
	return telemetryproviders.NewDefaultService()
}

func telemetrySources(ctx context.Context) (map[string]telemetrySource, error) {
	return telemetryService(ctx).LoadSources(ctx)
}

func resolveTelemetry(ctx context.Context, q TelemetryQuery, kind string) (telemetrySource, error) {
	sources, err := telemetrySources(ctx)
	if err != nil {
		return telemetrySource{}, err
	}
	return telemetry.ResolveSource(ctx, sources, q.Source, q.Service, q.Environment, q.Instance, telemetry.SourceKind(kind))
}

func telemetryRange(q *TelemetryQuery) (any, any, error) {
	window, err := telemetry.ValidateRange(q.Start, q.End, &q.Limit, q.Keyword, q.Operation)
	return window.Start, window.End, err
}

func telemetryAEAD() (cipher.AEAD, error) {
	return telemetry.NewAEAD()
}

func sealTelemetry(ctx context.Context, s telemetrySource, loc telemetryLocator) (string, error) {
	return telemetry.SealLocator(ctx, s, loc)
}

func openTelemetry(ctx context.Context, ref string) (telemetryLocator, telemetrySource, error) {
	sources, err := telemetrySources(ctx)
	if err != nil {
		return telemetryLocator{}, telemetrySource{}, err
	}
	return telemetry.OpenLocator(ctx, sources, ref)
}

func telemetrySelector(s telemetrySource, q TelemetryQuery) (string, error) {
	return telemetry.BuildSelector(s, q.Service, q.Environment, q.Instance, q.Labels)
}

func redactTelemetryData(ctx context.Context, original any) any {
	sources, _ := telemetrySources(ctx)
	return telemetry.RedactPreservingLocators(ctx, sources, original)
}

func NewDiscoverTelemetryTool() (tool.InvokableTool, error) {
	return utils.InferTool("discover_telemetry", "List configured authorized telemetry source/service scopes; configuration does not prove backend readiness. Legacy diagnostic logs remain available through analyze_log_window.", func(ctx context.Context, _ *struct{}) (string, error) {
		catalog, err := telemetryService(ctx).Discover(ctx)
		if err != nil {
			return marshalToolError(err, "discovery failed"), nil
		}
		rows := make([]any, 0, len(catalog.Entries))
		for _, entry := range catalog.Entries {
			if !slices.Contains([]telemetry.SourceKind{telemetry.KindPrometheus, telemetry.KindLoki, telemetry.KindTempo, telemetry.KindReplay}, entry.Kind) {
				continue
			}
			rows = append(rows, map[string]any{
				"source":       entry.Source,
				"kind":         string(entry.Kind),
				"service":      entry.Service,
				"environment":  entry.Environment,
				"readiness":    entry.Readiness,
				"capabilities": entry.Capabilities,
			})
		}
		var legacy map[string]logSource
		if value, err := g.Cfg().Get(ctx, "tools.logs.sources"); err == nil && value != nil {
			if err := value.Scan(&legacy); err != nil {
				return marshalToolError(err, "diagnostic log discovery configuration invalid"), nil
			}
			for id, source := range legacy {
				for service := range source.Services {
					_, resolved, err := resolveLogSource(ctx, id, service)
					if err == nil {
						rows = append(rows, map[string]any{
							"source":       id,
							"kind":         "diagnostic_http",
							"service":      service,
							"capabilities": resolved.Capabilities,
							"tools":        []string{"analyze_log_window", "read_log_evidence"},
							"readiness":    "not_probed",
						})
					}
				}
			}
		}
		return marshalToolData(rows, "Configured authorized scopes; empty means no accessible configured source."), nil
	})
}

func NewQueryMetricsTool() (tool.InvokableTool, error) {
	return utils.InferTool("query_metrics", "Query an exact scoped Prometheus metric over an explicit range. Step evaluations may miss spikes; repeat with smaller step or baseline timestamps. Maximum 2000 total points and 100 series.", func(ctx context.Context, q *TelemetryQuery) (string, error) {
		out, err := queryTelemetryMetrics(ctx, *q)
		if err != nil {
			return marshalToolError(err, "metric evidence unavailable"), nil
		}
		return marshalTelemetryData(ctx, out, "Prometheus range evaluation; no implicit averaging."), nil
	})
}

func queryTelemetryMetrics(ctx context.Context, q TelemetryQuery) (any, error) {
	canonical, _ := json.Marshal(q)
	if !contextbudget.BeginLogCheck(ctx, "query_metrics\n"+string(canonical)) {
		return nil, fmt.Errorf("duplicate query or investigation call budget exhausted")
	}
	dataset, err := telemetryService(ctx).QueryMetrics(ctx, q)
	if err != nil {
		return nil, err
	}
	records := any(dataset.RawRecords)
	if len(dataset.RawRecords) == 0 && len(dataset.Series) > 0 {
		records = dataset.Series
	}
	if dataset.Status == telemetry.StatusUnavailable {
		return nil, fmt.Errorf("metric data unavailable for requested window")
	}
	return map[string]any{
		"telemetry": dataset.Metadata, "records": records,
		"status": dataset.Status, "quality": dataset.Quality,
		"baseline_series": dataset.BaselineSeries, "baseline_quality": dataset.BaselineQuality,
		"baseline_status": dataset.BaselineStatus,
	}, nil
}

func NewSearchChangesTool() (tool.InvokableTool, error) {
	return utils.InferTool("search_changes", "Search configured deployment and config_change events by source, environment, service and time. Follow next_cursor; timing alone does not prove causation.", func(ctx context.Context, q *TelemetryQuery) (string, error) {
		if !contextbudget.BeginLogCheck(ctx, "search_changes\n"+telemetry.QueryDigest(q)) {
			return marshalToolError(fmt.Errorf("duplicate query or budget exhausted"), "change evidence unavailable"), nil
		}
		data, err := telemetryService(ctx).SearchChanges(ctx, *q)
		if err == nil && data.Status == telemetry.StatusUnavailable {
			err = fmt.Errorf("change stream unavailable")
		}
		if err != nil {
			return marshalToolError(err, "change evidence unavailable"), nil
		}
		return marshalToolData(data, "Scoped change events."), nil
	})
}

func NewSearchLogsTool() (tool.InvokableTool, error) {
	return utils.InferTool("search_logs", "Search authorized Loki indexed labels and literal line substring. Stable bounded snapshot pagination; changed snapshots fail explicitly. Maximum 5000 matches per range; narrow saturated ranges. Cursor must be supplied with identical query.", func(ctx context.Context, q *TelemetryQuery) (string, error) {
		out, err := searchTelemetryLogs(ctx, *q)
		if err != nil {
			return marshalToolError(err, "log evidence unavailable"), nil
		}
		return marshalTelemetryData(ctx, out, "Loki search; indexed label equality and case-sensitive substring semantics."), nil
	})
}

func searchTelemetryLogs(ctx context.Context, q TelemetryQuery, raw ...bool) (any, error) {
	check, _ := json.Marshal(q)
	if !contextbudget.BeginLogCheck(ctx, "search_logs\n"+string(check)) {
		return nil, fmt.Errorf("duplicate page or investigation call budget exhausted")
	}
	rawFlag := len(raw) > 0 && raw[0]
	dataset, err := telemetryService(ctx).SearchLogs(ctx, q, rawFlag)
	if err != nil {
		return nil, err
	}
	if dataset.Status == telemetry.StatusUnavailable {
		return nil, fmt.Errorf("log data unavailable for requested window")
	}
	return map[string]any{
		"telemetry": dataset.Metadata, "records": dataset.Entries,
		"status": dataset.Status, "quality": dataset.Quality,
	}, nil
}

func NewSearchTracesTool() (tool.InvokableTool, error) {
	return utils.InferTool("search_traces", "Search scoped Tempo traces using typed service, instance, operation, status and duration filters. Sampling and missing spans unknown; searches may be incomplete. Query normal status for controls.", func(ctx context.Context, q *TelemetryQuery) (string, error) {
		out, err := searchTelemetryTraces(ctx, *q)
		if err != nil {
			return marshalToolError(err, "trace evidence unavailable"), nil
		}
		return marshalTelemetryData(ctx, out, "Tempo trace search; absence cannot establish health."), nil
	})
}

func searchTelemetryTraces(ctx context.Context, q TelemetryQuery) (any, error) {
	canonical, _ := json.Marshal(q)
	if !contextbudget.BeginLogCheck(ctx, "search_traces\n"+string(canonical)) {
		return nil, fmt.Errorf("duplicate query or investigation call budget exhausted")
	}
	dataset, err := telemetryService(ctx).SearchTraces(ctx, q)
	if err != nil {
		return nil, err
	}
	if dataset.Status == telemetry.StatusUnavailable {
		return nil, fmt.Errorf("trace data unavailable for requested window")
	}
	return map[string]any{
		"telemetry": dataset.Metadata, "records": dataset.Traces,
		"status": dataset.Status, "quality": dataset.Quality,
	}, nil
}

type ReadTelemetryInput = telemetry.ReadReferenceRequest

func NewReadEvidenceTool() (tool.InvokableTool, error) {
	return utils.InferTool("read_evidence", "Read authenticated telemetry locator. Loki supports timestamp/stream context. Tempo requires source-wide permission and returns paged redacted JSON fragments; pass next_cursor as reference and reduce page_runes after output truncation. Missing spans remain unknown.", func(ctx context.Context, input *ReadTelemetryInput) (string, error) {
		loc, _, err := openTelemetry(ctx, input.Reference)
		if err != nil {
			return marshalToolError(err, "evidence reference rejected"), nil
		}
		if loc.Kind == telemetry.KindTempo {
			pageRunes := input.PageRunes
			if pageRunes == 0 {
				pageRunes = 512
			}
			check, _ := json.Marshal(struct {
				Trace  string
				Scope  TelemetryQuery
				Offset int
				Size   int
			}{loc.TraceID, loc.Query, loc.Offset, pageRunes})
			if !contextbudget.BeginLogCheck(ctx, "read_trace\n"+string(check)) {
				return marshalToolError(nil, "duplicate read or investigation call budget exhausted"), nil
			}
		}
		result, err := telemetryService(ctx).ReadReference(ctx, *input)
		if err != nil {
			return marshalToolError(err, "evidence read failed"), nil
		}
		msg := "Log timestamp and stream context; original lines subject to redaction and output budget."
		if result.Kind == telemetry.KindTempo {
			msg = "Canonical redacted trace JSON fragment; concatenate ordered fragments before JSON decoding. Backend span completeness unknown."
		}
		out := map[string]any{"telemetry": result.Metadata, "records": result.Records}
		return marshalTelemetryData(ctx, out, msg), nil
	})
}

func traceTelemetryPage(ctx context.Context, s telemetrySource, loc telemetryLocator, trace map[string]any, size int) (any, error) {
	result, err := telemetry.PageRedactedTrace(ctx, s, loc, trace, size)
	if err != nil {
		return nil, err
	}
	return map[string]any{"telemetry": result.Metadata, "records": result.Records}, nil
}

func marshalTelemetryData(ctx context.Context, out any, message string) string {
	if data, ok := out.(map[string]any); ok {
		if metadata, ok := data["telemetry"].(map[string]any); ok {
			metadata = maps.Clone(metadata)
			if metadata == nil {
				metadata = make(map[string]any)
			}
			data["telemetry"] = metadata
			query, _ := json.Marshal(metadata["scope"])
			digest := sha256.Sum256(query)
			metadata["query_id"] = hex.EncodeToString(digest[:])
			if quality, ok := data["quality"].(telemetry.DataQuality); ok && quality.QueryDigest != "" {
				metadata["query_id"] = quality.QueryDigest
			}
			records, _ := json.Marshal(data["records"])
			metadata["record_bytes_before_redaction"] = len(records)
			metadata["model_output_token_budget"] = contextbudget.ToolLimits(ctx).OutputTokens
		}
	}
	return marshalToolData(out, message)
}
