package telemetry

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Thadopz/telltale/internal/env/evidence"
)

func QueryDigest(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func BuildMetricEnvelope(query Query, dataset MetricDataset, summary string) evidence.Envelope {
	if dataset.Status == StatusUnavailable || dataset.Status == StatusFailed {
		return evidence.NewError(fmt.Errorf("metric query %s", dataset.Status), "Metric evidence unavailable")
	}
	scope := evidence.EvidenceScope{
		StartTime: formatTime(dataset.Quality.WindowStart),
		EndTime:   formatTime(dataset.Quality.WindowEnd),
		Fields: map[string]string{
			"source":      query.Source,
			"environment": query.Environment,
			"metric":      query.Metric,
		},
	}
	observations := []evidence.Observation{}
	if dataset.Status == StatusEmpty {
		observations = append(observations, evidence.Observation{
			Kind:    evidence.ObservationEmptyResult,
			Subject: evidence.SubjectRef{Service: query.Service},
			Scope:   scope,
			Fields: map[string]any{
				"metric": query.Metric,
				"source": query.Source,
			},
		})
	} else {
		observations = append(observations, evidence.Observation{
			Kind:    evidence.ObservationMetricValue,
			Subject: evidence.SubjectRef{Service: query.Service},
			Scope:   scope,
			Fields: map[string]any{
				"metric":       query.Metric,
				"series_count": len(dataset.Series),
				"sample_count": dataset.Quality.SampleCount,
				"metric_type":  string(dataset.Quality.MetricType),
			},
		})
	}
	return evidence.NewDataWithResultMetadata(dataset, summary, observations, evidence.ResultMetadata{
		ReturnedRows:     len(dataset.Series),
		Truncated:        dataset.Quality.Truncated,
		TruncationReason: dataset.Quality.TruncationReason,
	})
}

func BuildMetricBatchEnvelope(queries []Query, datasets []MetricDataset, summary string) evidence.Envelope {
	observations := make([]evidence.Observation, 0, len(datasets))
	totalRows := 0
	truncated := false
	for i, ds := range datasets {
		if ds.Status == StatusUnavailable || ds.Status == StatusFailed {
			return evidence.NewError(fmt.Errorf("metric batch item %d %s", i, ds.Status), "Metric batch evidence unavailable")
		}
		var q Query
		if i < len(queries) {
			q = queries[i]
		}
		scope := evidence.EvidenceScope{
			StartTime: formatTime(ds.Quality.WindowStart),
			EndTime:   formatTime(ds.Quality.WindowEnd),
			Fields: map[string]string{
				"source":      q.Source,
				"environment": q.Environment,
				"metric":      q.Metric,
			},
		}
		totalRows += len(ds.Series)
		if ds.Quality.Truncated {
			truncated = true
		}
		if ds.Status == StatusEmpty {
			observations = append(observations, evidence.Observation{
				Kind:    evidence.ObservationEmptyResult,
				Subject: evidence.SubjectRef{Service: q.Service},
				Scope:   scope,
				Fields:  map[string]any{"metric": q.Metric, "source": q.Source},
			})
			continue
		}
		observations = append(observations, evidence.Observation{
			Kind:    evidence.ObservationMetricValue,
			Subject: evidence.SubjectRef{Service: q.Service},
			Scope:   scope,
			Fields: map[string]any{
				"metric":       q.Metric,
				"series_count": len(ds.Series),
				"sample_count": ds.Quality.SampleCount,
				"metric_type":  string(ds.Quality.MetricType),
			},
		})
	}
	return evidence.NewDataWithResultMetadata(datasets, summary, observations, evidence.ResultMetadata{
		ReturnedRows: totalRows,
		Truncated:    truncated,
	})
}

func BuildAlertEnvelope(req AlertsRequest, dataset AlertDataset, summary string) evidence.Envelope {
	scopeFields := make(map[string]string, len(req.MatchLabels)+1)
	for k, v := range req.MatchLabels {
		scopeFields["label."+k] = v
	}
	if len(req.States) == 1 {
		scopeFields["alert_state"] = req.States[0]
	}
	return evidence.NewDataWithResultMetadata(dataset, summary, []evidence.Observation{{
		Kind:    evidence.ObservationMetricValue,
		Subject: evidence.SubjectRef{Service: req.MatchLabels["service"]},
		Scope:   evidence.EvidenceScope{Fields: scopeFields},
		Fields: map[string]any{
			"metric": "prometheus_active_alerts",
			"value":  dataset.Matched,
		},
	}}, evidence.ResultMetadata{
		ReturnedRows: dataset.Returned,
		Truncated:    dataset.Truncated,
	})
}

func BuildLogEnvelope(query Query, dataset LogDataset, summary string) evidence.Envelope {
	if dataset.Status == StatusUnavailable || dataset.Status == StatusFailed {
		return evidence.NewError(fmt.Errorf("log query %s", dataset.Status), "Log evidence unavailable")
	}
	scope := evidence.EvidenceScope{
		StartTime: formatTime(dataset.Quality.WindowStart),
		EndTime:   formatTime(dataset.Quality.WindowEnd),
		Fields: map[string]string{
			"source":      query.Source,
			"environment": query.Environment,
		},
	}
	kind := evidence.ObservationLogError
	if dataset.Status == StatusEmpty {
		kind = evidence.ObservationEmptyResult
	}
	return evidence.NewDataWithResultMetadata(dataset, summary, []evidence.Observation{{
		Kind:    kind,
		Subject: evidence.SubjectRef{Service: query.Service},
		Scope:   scope,
		Fields: map[string]any{
			"returned": len(dataset.Entries),
			"keyword":  query.Keyword,
		},
	}}, evidence.ResultMetadata{
		ReturnedRows:     len(dataset.Entries),
		Truncated:        dataset.Quality.Truncated,
		TruncationReason: dataset.Quality.TruncationReason,
	})
}

func BuildTraceEnvelope(query Query, dataset TraceDataset, summary string) evidence.Envelope {
	if dataset.Status == StatusUnavailable || dataset.Status == StatusFailed {
		return evidence.NewError(fmt.Errorf("trace query %s", dataset.Status), "Trace evidence unavailable")
	}
	scope := evidence.EvidenceScope{
		StartTime: formatTime(dataset.Quality.WindowStart),
		EndTime:   formatTime(dataset.Quality.WindowEnd),
		Fields: map[string]string{
			"source":      query.Source,
			"environment": query.Environment,
			"operation":   query.Operation,
		},
	}
	kind := evidence.ObservationTraceSpan
	if dataset.Status == StatusEmpty {
		kind = evidence.ObservationEmptyResult
	}
	out := evidence.NewDataWithResultMetadata(dataset, summary, []evidence.Observation{{
		Kind:    kind,
		Subject: evidence.SubjectRef{Service: query.Service},
		Scope:   scope,
		Fields: map[string]any{
			"returned": len(dataset.Traces),
		},
	}}, evidence.ResultMetadata{
		ReturnedRows:     len(dataset.Traces),
		Truncated:        dataset.Quality.Truncated,
		TruncationReason: dataset.Quality.TruncationReason,
	})
	return markReplay(out, dataset.Metadata)
}

func BuildDependencyEnvelope(req DependencyRequest, graph DependencyGraph, summary string) evidence.Envelope {
	if graph.Status == StatusUnavailable || graph.Status == StatusFailed {
		return evidence.NewError(fmt.Errorf("dependency query %s", graph.Status), "Dependency evidence unavailable")
	}
	scope := evidence.EvidenceScope{
		StartTime: formatTime(graph.Window.Start),
		EndTime:   formatTime(graph.Window.End),
		Fields: map[string]string{
			"source":      req.Source,
			"environment": req.Environment,
		},
	}
	kind := evidence.ObservationDependencyEdge
	if graph.Status == StatusEmpty {
		kind = evidence.ObservationEmptyResult
	}
	out := evidence.NewDataWithResultMetadata(graph, summary, []evidence.Observation{{
		Kind:    kind,
		Subject: evidence.SubjectRef{Service: req.Service},
		Scope:   scope,
		Fields: map[string]any{
			"edge_count": len(graph.Edges),
		},
	}}, evidence.ResultMetadata{
		ReturnedRows:     len(graph.Edges),
		Truncated:        graph.Quality.Truncated,
		TruncationReason: graph.Quality.TruncationReason,
	})
	return markReplay(out, graph.Metadata)
}

func markReplay(out evidence.Envelope, metadata map[string]any) evidence.Envelope {
	if metadata["backend"] == "replay" && out.Evidence != nil {
		out.Evidence.Provenance.SourceKind = "replay"
		out.Evidence.Provenance.RuntimeVerified = false
	}
	return out
}

func BuildCatalogEnvelope(catalog Catalog) evidence.Envelope {
	return evidence.NewDataWithResultMetadata(catalog, fmt.Sprintf("Discovered %d authorized telemetry scopes.", len(catalog.Entries)), nil, evidence.ResultMetadata{
		ReturnedRows: len(catalog.Entries),
	})
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}
