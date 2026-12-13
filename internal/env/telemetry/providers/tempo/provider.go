package tempo

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/Thadopz/telltale/internal/env/telemetry"
)

type Provider struct{}

func New() *Provider {
	return &Provider{}
}

func (p *Provider) Kind() telemetry.SourceKind {
	return telemetry.KindTempo
}

func (p *Provider) DiscoverMetrics(context.Context, telemetry.SourceConfig, telemetry.MetricDiscoverRequest) (telemetry.MetricDiscoverResult, error) {
	return telemetry.MetricDiscoverResult{Status: telemetry.StatusFailed}, fmt.Errorf("tempo provider does not support metric discovery")
}

func (p *Provider) QueryMetrics(context.Context, telemetry.SourceConfig, telemetry.Query, telemetry.TimeRange) (telemetry.MetricDataset, error) {
	return telemetry.MetricDataset{Status: telemetry.StatusFailed}, fmt.Errorf("tempo provider does not support metric queries")
}

func (p *Provider) SearchLogs(context.Context, telemetry.SourceConfig, telemetry.Query, telemetry.TimeRange, bool) (telemetry.LogDataset, error) {
	return telemetry.LogDataset{Status: telemetry.StatusFailed}, fmt.Errorf("tempo provider does not support log search")
}

func (p *Provider) SearchTraces(ctx context.Context, source telemetry.SourceConfig, q telemetry.Query, window telemetry.TimeRange) (telemetry.TraceDataset, error) {
	if err := telemetry.HasLocatorKey(); err != nil {
		return telemetry.TraceDataset{Status: telemetry.StatusFailed}, err
	}
	if q.Cursor != "" || q.MinDurationMS < 0 || q.MaxDurationMS < 0 || (q.MaxDurationMS > 0 && q.MaxDurationMS < q.MinDurationMS) {
		return telemetry.TraceDataset{Status: telemetry.StatusFailed}, fmt.Errorf("invalid duration bounds; Tempo search cursor unsupported")
	}
	conditions := []string{
		"resource.service.name = " + strconv.Quote(q.Service),
		"resource.deployment.environment = " + strconv.Quote(q.Environment),
	}
	if q.Instance != "" {
		conditions = append(conditions, "resource.service.instance.id = "+strconv.Quote(q.Instance))
	}
	if q.Operation != "" {
		conditions = append(conditions, "name = "+strconv.Quote(q.Operation))
	}
	if q.Status != "" {
		if q.Status != "ok" && q.Status != "error" {
			return telemetry.TraceDataset{Status: telemetry.StatusFailed}, fmt.Errorf("status must be ok or error")
		}
		conditions = append(conditions, "status = "+q.Status)
	}
	if q.MinDurationMS > 0 {
		conditions = append(conditions, "duration >= "+strconv.Itoa(q.MinDurationMS)+"ms")
	}
	if q.MaxDurationMS > 0 {
		conditions = append(conditions, "duration <= "+strconv.Itoa(q.MaxDurationMS)+"ms")
	}
	traceQL := "{" + strings.Join(conditions, " && ") + "}"

	var result struct {
		Traces  []map[string]any `json:"traces"`
		Metrics map[string]any   `json:"metrics"`
	}
	values := url.Values{
		"q":     {traceQL},
		"start": {strconv.FormatInt(window.Start.Unix(), 10)},
		"end":   {strconv.FormatInt(window.End.Unix()+1, 10)},
		"limit": {strconv.Itoa(q.Limit)},
	}
	if err := telemetry.HTTPGetJSON(ctx, source, "/api/search", values, &result, telemetry.DefaultMaxResponseBytes); err != nil {
		return telemetry.TraceDataset{Status: telemetry.StatusFailed}, err
	}
	if result.Metrics == nil {
		return telemetry.TraceDataset{Status: telemetry.StatusFailed}, fmt.Errorf("Tempo search response missing completeness metrics")
	}
	if len(result.Traces) > q.Limit {
		result.Traces = result.Traces[:q.Limit]
	}
	for _, trace := range result.Traces {
		id, _ := trace["traceID"].(string)
		if _, err := hex.DecodeString(id); err != nil || len(id) != 32 {
			return telemetry.TraceDataset{Status: telemetry.StatusFailed}, fmt.Errorf("invalid Tempo trace ID")
		}
		ref, err := telemetry.SealLocator(ctx, source, telemetry.Locator{
			Query:   q,
			Kind:    telemetry.KindTempo,
			TraceID: id,
		})
		if err != nil {
			return telemetry.TraceDataset{Status: telemetry.StatusFailed}, err
		}
		trace["evidence_ref"] = ref
	}
	truncated := len(result.Traces) >= q.Limit
	status := telemetry.StatusOK
	if len(result.Traces) == 0 {
		status = telemetry.StatusEmpty
	}
	return telemetry.TraceDataset{
		Status: status,
		Quality: telemetry.DataQuality{
			SampleCount:      len(result.Traces),
			Truncated:        truncated,
			TruncationReason: "Tempo search limit and ingestion sampling; narrow range for additional searches",
			WindowStart:      window.Start,
			WindowEnd:        window.End,
		},
		Metadata: map[string]any{
			"scope":           q,
			"backend":         "tempo",
			"query":           traceQL,
			"query_status":    "success",
			"representation":  "trace_search_metadata",
			"actual_start":    window.Start.Unix(),
			"actual_end":      window.End.Unix() + 1,
			"matched":         "unknown",
			"returned":        len(result.Traces),
			"truncated":       truncated,
			"sampling":        "unknown",
			"missing_spans":   "unknown",
			"reason":          "Tempo search limit and ingestion sampling; narrow range for additional searches",
			"backend_metrics": result.Metrics,
		},
		Traces: result.Traces,
	}, nil
}

func (p *Provider) ReadTrace(ctx context.Context, source telemetry.SourceConfig, loc telemetry.Locator) (map[string]any, error) {
	traceID := loc.TraceID
	if _, err := hex.DecodeString(traceID); err != nil || len(traceID) != 32 {
		return nil, fmt.Errorf("invalid Tempo trace ID")
	}
	var trace map[string]any
	if err := telemetry.HTTPGetJSON(ctx, source, "/api/traces/"+traceID, nil, &trace, telemetry.DefaultTraceMaxBytes); err != nil {
		return nil, err
	}
	return trace, nil
}

func (p *Provider) GetDependencies(ctx context.Context, source telemetry.SourceConfig, req telemetry.DependencyRequest, window telemetry.TimeRange) (telemetry.DependencyGraph, error) {
	limit := req.Limit
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	traces, err := p.SearchTraces(ctx, source, telemetry.Query{
		Source:      req.Source,
		Environment: req.Environment,
		Service:     req.Service,
		Start:       req.Start,
		End:         req.End,
		Limit:       limit,
	}, window)
	if err != nil {
		return telemetry.DependencyGraph{Status: telemetry.StatusFailed}, err
	}

	type edgeAgg struct {
		caller    string
		callee    string
		calls     int
		errors    int
		latencies []float64
	}
	agg := map[string]*edgeAgg{}
	for _, tr := range traces.Traces {
		rootSvc, _ := tr["rootServiceName"].(string)
		spanSet, _ := tr["spanSet"].(map[string]any)
		spans, _ := spanSet["spans"].([]any)
		durationMS := numericFloat(tr["durationMs"])
		for _, rawSpan := range spans {
			sp, _ := rawSpan.(map[string]any)
			callee := extractSpanService(sp)
			if callee == "" {
				callee = rootSvc
			}
			caller := rootSvc
			if caller == "" {
				caller = req.Service
			}
			if caller == "" || callee == "" || caller == callee {
				continue
			}
			key := caller + "->" + callee
			entry, ok := agg[key]
			if !ok {
				entry = &edgeAgg{caller: caller, callee: callee}
				agg[key] = entry
			}
			entry.calls++
			if status, _ := sp["status"].(string); strings.EqualFold(status, "error") {
				entry.errors++
			}
			spDur := numericFloat(sp["durationNanos"]) / 1e6
			if spDur <= 0 {
				spDur = durationMS
			}
			if spDur > 0 {
				entry.latencies = append(entry.latencies, spDur)
			}
		}
	}

	edges := make([]telemetry.DependencyEdge, 0, len(agg))
	for _, entry := range agg {
		edges = append(edges, telemetry.DependencyEdge{
			Caller:       entry.caller,
			Callee:       entry.callee,
			CallCount:    entry.calls,
			ErrorCount:   entry.errors,
			P50LatencyMS: percentile(entry.latencies, 0.50),
			P95LatencyMS: percentile(entry.latencies, 0.95),
		})
	}
	slices.SortFunc(edges, func(a, b telemetry.DependencyEdge) int {
		if a.CallCount != b.CallCount {
			if a.CallCount > b.CallCount {
				return -1
			}
			return 1
		}
		if a.Caller != b.Caller {
			return strings.Compare(a.Caller, b.Caller)
		}
		return strings.Compare(a.Callee, b.Callee)
	})

	status := telemetry.StatusOK
	if len(edges) == 0 {
		status = telemetry.StatusEmpty
	}
	return telemetry.DependencyGraph{
		Status: status,
		Quality: telemetry.DataQuality{
			SampleCount: len(traces.Traces),
			Truncated:   traces.Quality.Truncated,
			WindowStart: window.Start,
			WindowEnd:   window.End,
		},
		Service: req.Service,
		Window:  window,
		Edges:   edges,
		Metadata: map[string]any{
			"backend":        "tempo",
			"traces_scanned": len(traces.Traces),
		},
	}, nil
}

func extractSpanService(span map[string]any) string {
	attrs, _ := span["attributes"].([]any)
	for _, raw := range attrs {
		attr, _ := raw.(map[string]any)
		key, _ := attr["key"].(string)
		if key == "peer.service" || key == "service.name" {
			if val, _ := attr["value"].(map[string]any); val != nil {
				if s, _ := val["stringValue"].(string); s != "" {
					return s
				}
			}
		}
	}
	return ""
}

func numericFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case string:
		f, _ := strconv.ParseFloat(n, 64)
		return f
	default:
		return 0
	}
}

func percentile(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	cp := slices.Clone(values)
	slices.Sort(cp)
	idx := int(float64(len(cp)-1) * p)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}
