package env

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/Thadopz/telltale/internal/detection"
	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/telemetry"
)

const (
	maxScanServices = 32
	maxScanQueries  = 128
)

type ScanRequest struct {
	Source      string   `json:"source"`
	Environment string   `json:"environment,omitempty"`
	Start       string   `json:"start"`
	End         string   `json:"end"`
	CaseID      string   `json:"case_id,omitempty"`
	Services    []string `json:"services,omitempty"`
	Metrics     []string `json:"metrics,omitempty"`
	Persistence int      `json:"persistence,omitempty"`
	Threshold   float64  `json:"threshold,omitempty"`
}

type scanQuality struct {
	Exploratory      bool   `json:"exploratory"`
	Backend          string `json:"backend"`
	FloorsConfigured bool   `json:"floors_configured"`

	Queries           int `json:"queries"`
	Samples           int `json:"samples"`
	ServicesOmitted   int `json:"services_omitted"`
	NamesTruncated    int `json:"name_lists_truncated"`
	ServicesNoMetrics int `json:"services_without_metrics"`
	QueriesOmitted    int `json:"queries_omitted"`
	Partial           int `json:"partial_queries"`
	Empty             int `json:"empty_queries"`
	StepSeconds       int `json:"step_seconds"`
	SeriesLimit       int `json:"series_limit"`
}

func (s *Session) ScanAnomalies(req ScanRequest, options ...ObservationOption) (evidence.Envelope, error) {
	return s.observe("scan_anomalies", func(ctx context.Context) (evidence.Envelope, error) {
		window, err := telemetry.ValidateRange(req.Start, req.End, nil, "", "")
		if err != nil {
			return evidence.Envelope{}, err
		}
		if req.Persistence == 0 {
			req.Persistence = detection.DefaultPersistence
		}
		if req.Threshold == 0 {
			req.Threshold = detection.DefaultThreshold
		}
		if req.Persistence < 1 || req.Threshold <= 0 || math.IsNaN(req.Threshold) || math.IsInf(req.Threshold, 0) {
			return evidence.Envelope{}, fmt.Errorf("invalid persistence or threshold")
		}
		seconds := int(window.End.Sub(window.Start) / time.Second)
		if seconds >= 30000 || seconds/15-8 < req.Persistence {
			return evidence.Envelope{}, fmt.Errorf("scan requires 8 baseline buckets and persistence consecutive 15s buckets, under 30000 seconds")
		}
		service := s.backends.Telemetry
		catalog, err := service.Discover(ctx)
		if err != nil {
			return evidence.Envelope{}, err
		}
		quality := scanQuality{
			Exploratory: req.Threshold != detection.DefaultThreshold || req.Persistence != detection.DefaultPersistence ||
				len(req.Services) > 0 || len(req.Metrics) > 0,
		}
		if err := req.resolve(catalog, seconds, &quality); err != nil {
			return evidence.Envelope{}, err
		}
		queries, err := req.queries(ctx, service, &quality)
		if err != nil {
			return evidence.Envelope{}, err
		}
		if len(queries) == 0 {
			return evidence.Envelope{}, fmt.Errorf("scan inconclusive: no metrics discovered in authorized scope")
		}
		floors, err := service.DetectionFloors(ctx, queries[0])
		if err != nil {
			return evidence.Envelope{}, err
		}
		quality.FloorsConfigured = len(floors) > 0
		var data []telemetry.MetricDataset
		for batch := range slices.Chunk(queries, telemetry.MaxBatchMetrics) {
			datasets, err := service.QueryMetricBatch(ctx, batch)
			if err != nil {
				return evidence.Envelope{}, fmt.Errorf("scan coverage unavailable: %w", err)
			}
			for i, ds := range datasets {
				quality.Samples += ds.Quality.SampleCount
				if ds.Status == telemetry.StatusEmpty || len(ds.Series) == 0 {
					quality.Empty++
				} else if ds.Status != telemetry.StatusOK || ds.Quality.Truncated || len(ds.Warnings) > 0 {
					quality.Partial++
				}
				// Prometheus 的服务标签可配置，使用已授权查询中的规范名称。
				for j := range ds.Series {
					ds.Series[j].Metric = map[string]string{
						"service":  batch[i].Service,
						"__name__": batch[i].Metric,
					}
				}
			}
			data = append(data, datasets...)
		}
		result, err := detection.Scan(data, detection.Config{
			Persistence: req.Persistence,
			Threshold:   req.Threshold,
			Floors:      floors,
		})
		if err != nil {
			return evidence.Envelope{}, fmt.Errorf("scan inconclusive (%d queries, %d skipped): %w", len(data), result.Skipped, err)
		}
		return req.envelope(result, quality), nil
	}, options)
}

func (req *ScanRequest) resolve(catalog telemetry.Catalog, seconds int, quality *scanQuality) error {
	var available []string
	var kind telemetry.SourceKind
	for _, entry := range catalog.Entries {
		if entry.Source == req.Source && (req.Environment == "" || entry.Environment == req.Environment) &&
			(entry.Kind == telemetry.KindReplay || entry.Kind == telemetry.KindPrometheus) {
			req.Environment = entry.Environment
			kind = entry.Kind
			available = append(available, entry.Service)
		}
	}
	if len(available) == 0 {
		return fmt.Errorf("metric source or requested scope unavailable to principal")
	}
	quality.Backend = kind
	if kind == telemetry.KindPrometheus && req.CaseID != "" {
		return fmt.Errorf("case_id only applies to Replay")
	}
	if len(req.Services) == 0 {
		req.Services = available
	} else {
		for _, name := range req.Services {
			if !slices.Contains(available, name) {
				return fmt.Errorf("requested service unavailable to principal")
			}
		}
		req.Services = slices.Compact(slices.Sorted(slices.Values(req.Services)))
	}
	if len(req.Services) > maxScanServices {
		quality.ServicesOmitted = len(req.Services) - maxScanServices
		req.Services = req.Services[:maxScanServices]
	}
	req.Metrics = slices.Compact(slices.Sorted(slices.Values(req.Metrics)))
	if len(req.Metrics) > maxScanQueries {
		return fmt.Errorf("at most %d explicit metric names; narrow the scan", maxScanQueries)
	}
	for _, metric := range req.Metrics {
		if strings.TrimSpace(metric) == "" {
			return fmt.Errorf("metric names cannot be empty")
		}
	}
	// Replay 短窗口保留原始周期。线上限制每次查询总点数不超过 2000。
	if kind == telemetry.KindReplay && seconds < 2000 {
		quality.SeriesLimit = 1
	} else {
		quality.StepSeconds = 15
		quality.SeriesLimit = min(8, 2000/(seconds/15+1))
	}
	return nil
}

func (req ScanRequest) queries(ctx context.Context, service *telemetry.Service, quality *scanQuality) ([]telemetry.Query, error) {
	base := telemetry.Query{
		Source:      req.Source,
		Environment: req.Environment,
		Start:       req.Start,
		End:         req.End,
		CaseID:      req.CaseID,
		Limit:       100,
	}
	names := make([][]string, len(req.Services))
	for i, name := range req.Services {
		names[i] = req.Metrics
		if len(req.Metrics) == 0 {
			base.Service = name
			found, err := service.DiscoverMetrics(ctx, telemetry.MetricDiscoverRequest{
				Query: base,
				Mode:  "names",
			})
			if err != nil {
				return nil, fmt.Errorf("metric discovery failed: %w", err)
			}
			if found.Quality.Truncated {
				quality.NamesTruncated++
			}
			names[i] = found.Records
			if len(names[i]) == 0 {
				quality.ServicesNoMetrics++
			}
		}
		quality.Queries += len(names[i])
	}
	// 各服务轮流取一个指标，防止首个服务耗尽预算。
	quality.QueriesOmitted = max(0, quality.Queries-maxScanQueries)
	quality.Queries -= quality.QueriesOmitted
	base.StepSeconds = quality.StepSeconds
	base.Limit = quality.SeriesLimit
	queries := make([]telemetry.Query, 0, quality.Queries)
	for index := 0; len(queries) < quality.Queries; index++ {
		for i, metrics := range names {
			if index < len(metrics) && len(queries) < quality.Queries {
				base.Service = req.Services[i]
				base.Metric = metrics[index]
				queries = append(queries, base)
			}
		}
	}
	return queries, nil
}

func (req ScanRequest) envelope(result detection.Result, quality scanQuality) evidence.Envelope {
	result.Incomplete = result.Incomplete || quality.ServicesOmitted+quality.NamesTruncated+
		quality.ServicesNoMetrics+quality.QueriesOmitted+quality.Partial+quality.Empty > 0
	summary := fmt.Sprintf("%d sustained increase candidates from %d queries. Experimental threshold %g, no production calibration. Candidates do not establish cause; absence does not establish health.", len(result.Candidates), quality.Queries, req.Threshold)
	metadata := evidence.ResultMetadata{ReturnedRows: len(result.Candidates)}
	if result.Incomplete {
		metadata.Truncated = true
		metadata.TruncationReason = "incomplete coverage; inspect quality and skipped series, narrow services or metrics"
		summary += " Incomplete coverage."
	}
	scope := evidence.EvidenceScope{
		StartTime: req.Start,
		EndTime:   req.End,
		Fields: map[string]string{
			"source":      req.Source,
			"backend":     quality.Backend,
			"environment": req.Environment,
			"case_id":     req.CaseID,
		},
	}
	if quality.Exploratory {
		scope.Fields["scan_mode"] = "exploratory"
		summary += " Exploratory scan only. Do not promote its findings without a default scan."
	} else {
		scope.Fields["scan_mode"] = "default"
	}
	var observations []evidence.Observation
	for _, c := range result.Candidates {
		observations = append(observations, evidence.Observation{
			Kind:    evidence.ObservationMetricAnomaly,
			Subject: evidence.SubjectRef{Service: c.Service},
			Scope:   scope,
			Fields: map[string]any{
				"metric":       c.Metric,
				"onset":        c.Onset.Format(time.RFC3339Nano),
				"triggered_at": c.TriggeredAt.Format(time.RFC3339Nano),
				"peak_at":      c.PeakAt.Format(time.RFC3339Nano),
				"score":        c.Score,
				"baseline":     c.Baseline,
				"current":      c.Current,
				"query_digest": c.QueryDigest,
			},
		})
	}
	if len(observations) == 0 {
		observations = append(observations, evidence.Observation{
			Kind:    evidence.ObservationMCPToolResult,
			Scope:   scope,
			Summary: summary,
		})
	}
	envelope := evidence.NewDataWithResultMetadata(map[string]any{
		"scope":            req,
		"quality":          quality,
		"bucket_seconds":   15,
		"baseline_buckets": 8,
		"calibration":      "experimental, not production calibrated",
		"result":           result,
	}, summary, observations, metadata)
	if quality.Backend == telemetry.KindReplay && envelope.Evidence != nil {
		envelope.Evidence.Provenance.SourceKind = "replay"
		envelope.Evidence.Provenance.RuntimeVerified = false
	}
	return envelope
}
