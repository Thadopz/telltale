package telemetry

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync/atomic"
	"time"
)

const MaxBatchMetrics = 64

type batchReader interface {
	QueryMetricBatch(context.Context, SourceConfig, []Query, TimeRange) ([]MetricDataset, error)
}

type serviceKey struct{}

func WithService(ctx context.Context, service *Service) context.Context {
	return context.WithValue(ctx, serviceKey{}, service)
}

func FromContext(ctx context.Context) *Service {
	s, _ := ctx.Value(serviceKey{}).(*Service)
	return s
}

type queryCounters struct {
	calls, hits, failures, nanos atomic.Uint64
}

type MetricStats struct {
	Calls, CacheHits, Failures uint64
	Elapsed                    time.Duration
}

// 调查方可能会原地排序、清洗采样点。缓存不能持有调用方可修改的数据。
func cloneMetrics(data MetricDataset) MetricDataset {
	cloneSeries := func(input []MetricSeries) []MetricSeries {
		out := slices.Clone(input)
		for i := range out {
			out[i].Metric = maps.Clone(input[i].Metric)
			out[i].Points = slices.Clone(input[i].Points)
		}
		return out
	}
	data.Series = cloneSeries(data.Series)
	data.BaselineSeries = cloneSeries(data.BaselineSeries)
	if data.BaselineQuality != nil {
		quality := *data.BaselineQuality
		data.BaselineQuality = &quality
	}
	data.RawRecords = slices.Clone(data.RawRecords)
	for i, record := range data.RawRecords {
		data.RawRecords[i] = slices.Clone(json.RawMessage(record))
	}
	data.Metadata = maps.Clone(data.Metadata)
	if scope, ok := data.Metadata["scope"].(Query); ok {
		scope.Labels = maps.Clone(scope.Labels)
		data.Metadata["scope"] = scope
	}
	data.Warnings = slices.Clone(data.Warnings)
	if warnings, ok := data.Metadata["warnings"].([]string); ok {
		data.Metadata["warnings"] = slices.Clone(warnings)
	}
	return data
}

func (s *Service) MetricStats() MetricStats {
	return MetricStats{
		Calls:     s.stats.calls.Load(),
		CacheHits: s.stats.hits.Load(),
		Failures:  s.stats.failures.Load(),
		Elapsed:   time.Duration(s.stats.nanos.Load()),
	}
}

// 同一批次共用数据源、案例和时间范围。先授权整批，再读取任何一列。
func (s *Service) QueryMetricBatch(ctx context.Context, input []Query) (out []MetricDataset, err error) {
	start := time.Now()
	s.stats.calls.Add(1)
	defer func() {
		s.stats.nanos.Add(uint64(time.Since(start)))
		if err != nil {
			s.stats.failures.Add(1)
		}
	}()
	if len(input) == 0 || len(input) > MaxBatchMetrics {
		return nil, fmt.Errorf("batch must include 1 to %d metrics", MaxBatchMetrics)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	queries := append([]Query(nil), input...)
	first := queries[0]
	sources, err := s.sourcesLoader(ctx)
	if err != nil {
		return nil, err
	}
	var src SourceConfig
	var window TimeRange
	seen := make(map[string]bool)
	for i := range queries {
		q := &queries[i]
		if q.Source != first.Source || q.Environment != first.Environment || q.CaseID != first.CaseID ||
			q.Start != first.Start || q.End != first.End || q.StepSeconds != first.StepSeconds ||
			q.BaselineStart != first.BaselineStart || q.BaselineEnd != first.BaselineEnd {
			return nil, fmt.Errorf("inconsistent metric batch scope or windows")
		}
		window, err = ValidateRange(q.Start, q.End, &q.Limit, q.Keyword, q.Operation)
		if err != nil {
			return nil, err
		}
		if digest := QueryDigest(q); seen[digest] {
			return nil, fmt.Errorf("duplicate batch query")
		} else {
			seen[digest] = true
		}
		src, err = ResolveSource(ctx, sources, q.Source, q.Service, q.Environment, q.Instance, KindPrometheus)
		if err != nil {
			return nil, err
		}
	}
	var baseline TimeRange
	if first.BaselineStart != "" || first.BaselineEnd != "" {
		baseline, err = ValidateRange(first.BaselineStart, first.BaselineEnd, nil, "", "")
		if err != nil {
			return nil, fmt.Errorf("invalid baseline range: %w", err)
		}
	}
	provider, err := s.providerFor(src.Kind)
	if err != nil {
		return nil, err
	}
	keys := make([]string, len(queries))
	out = make([]MetricDataset, len(queries))
	var missing []int
	for i, q := range queries {
		keys[i] = CacheKey(ctx, "query_metrics", src, q)
		cached, _ := s.cache.Get(keys[i])
		if dataset, ok := cached.(MetricDataset); ok {
			out[i] = cloneMetrics(dataset)
			s.stats.hits.Add(1)
		} else {
			missing = append(missing, i)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	read := func(w TimeRange, base bool) ([]MetricDataset, error) {
		part := make([]Query, len(missing))
		for j, i := range missing {
			part[j] = queries[i]
			if base {
				part[j].Start, part[j].End = first.BaselineStart, first.BaselineEnd
				part[j].BaselineStart, part[j].BaselineEnd = "", ""
			}
		}
		results := make([]MetricDataset, len(part))
		if batch, ok := provider.(batchReader); ok {
			data, err := batch.QueryMetricBatch(ctx, src, part, w)
			if err != nil {
				return nil, err
			}
			if len(data) != len(part) {
				return nil, fmt.Errorf("incomplete provider batch")
			}
			results = data
		} else {
			for j, q := range part {
				data, err := provider.QueryMetrics(ctx, src, q, w)
				if err != nil {
					return nil, err
				}
				results[j] = data
			}
		}
		for j := range results {
			quality := &results[j].Quality
			quality.SourceID = first.Source
			quality.WindowStart, quality.WindowEnd = w.Start, w.End
			quality.QueryDigest = QueryDigest(part[j])
		}
		return results, nil
	}
	data, err := read(window, false)
	if err != nil {
		return nil, err
	}
	if !baseline.Start.IsZero() {
		base, err := read(baseline, true)
		if err != nil {
			return nil, fmt.Errorf("baseline metric query failed: %w", err)
		}
		for j := range data {
			data[j].BaselineSeries = base[j].Series
			data[j].BaselineStatus = base[j].Status
			data[j].BaselineQuality = &base[j].Quality
			data[j].Warnings = append(data[j].Warnings, base[j].Warnings...)
		}
	}
	for j, i := range missing {
		out[i] = data[j]
		if s.cache != nil && out[i].Status == StatusOK && (out[i].BaselineStatus == "" || out[i].BaselineStatus == StatusOK) {
			s.cache.Set(keys[i], cloneMetrics(out[i]))
		}
	}
	return out, nil
}
