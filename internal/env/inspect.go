package env

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Thadopz/telltale/internal/env/artifacts"
	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/telemetry"
)

const inspectionLimit = 16

type WindowRequest struct {
	Source        string            `json:"source"`
	Environment   string            `json:"environment"`
	Service       string            `json:"service"`
	Instance      string            `json:"instance,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	CaseID        string            `json:"case_id,omitempty"`
	Start         string            `json:"start"`
	End           string            `json:"end"`
	BaselineStart string            `json:"baseline_start,omitempty"`
	BaselineEnd   string            `json:"baseline_end,omitempty"`
	Metrics       []string          `json:"metrics,omitempty"`
	LogSource     string            `json:"log_source,omitempty"`
	TraceSource   string            `json:"trace_source,omitempty"`
}

func (s *Session) InspectService(req WindowRequest, options ...ObservationOption) (evidence.Envelope, error) {
	return s.observe("inspect_service", func(ctx context.Context) (evidence.Envelope, error) {
		if req.LogSource != "" || req.TraceSource != "" {
			return evidence.Envelope{}, fmt.Errorf("use compare_windows for logs or traces")
		}
		return s.inspectWindows(ctx, req)
	}, options)
}

func (s *Session) CompareWindows(req WindowRequest, options ...ObservationOption) (evidence.Envelope, error) {
	return s.observe("compare_windows", func(ctx context.Context) (evidence.Envelope, error) {
		if req.BaselineStart == "" || req.BaselineEnd == "" {
			return evidence.Envelope{}, fmt.Errorf("baseline_start and baseline_end required")
		}
		return s.inspectWindows(ctx, req)
	}, options)
}

type windowSample struct {
	Skipped               string                `json:"skipped,omitempty"`
	Status                telemetry.QueryStatus `json:"status"`
	Samples               int                   `json:"samples"`
	Mean                  *float64              `json:"mean,omitempty"`
	P50                   *float64              `json:"p50,omitempty"`
	P95                   *float64              `json:"p95,omitempty"`
	ObservedRatePerSecond *float64              `json:"observed_rate_per_second,omitempty"`
	MissingRatio          float64               `json:"missing_ratio,omitempty"`
	Truncated             bool                  `json:"truncated"`
	Invalid               int                   `json:"invalid,omitempty"`
	Patterns              map[string]int        `json:"patterns,omitempty"`
}

func (w *windowSample) add(value float64) bool {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		w.Invalid++
		return false
	}
	if w.Mean == nil {
		w.Mean = new(float64)
	}
	w.Samples++
	n := float64(w.Samples)
	*w.Mean = *w.Mean*((n-1)/n) + value/n
	return true
}

func observedCounterRate(quality telemetry.DataQuality, series []telemetry.MetricSeries) *float64 {
	if len(series) != 1 || quality.Truncated || quality.MissingRatio != 0 || quality.ResetCount != 0 {
		return nil
	}
	points := series[0].Points
	if len(points) < 2 || (quality.SampleCount != 0 && quality.SampleCount != len(points)) {
		return nil
	}
	step := time.Duration(quality.SampleIntervalSeconds) * time.Second
	first, last := points[0], points[len(points)-1]
	if step > 0 && !quality.WindowStart.IsZero() && !quality.WindowEnd.IsZero() {
		if !first.Timestamp.Equal(quality.WindowStart) || last.Timestamp.After(quality.WindowEnd) ||
			quality.WindowEnd.Sub(last.Timestamp) >= step {
			return nil
		}
	}
	for i, point := range points {
		if point.Timestamp.IsZero() || point.Value < 0 || math.IsNaN(point.Value) || math.IsInf(point.Value, 0) {
			return nil
		}
		if i > 0 {
			previous := points[i-1]
			gap := point.Timestamp.Sub(previous.Timestamp)
			if gap <= 0 || (step > 0 && gap > step) || point.Value < previous.Value {
				return nil
			}
		}
	}
	rate := (last.Value - first.Value) / last.Timestamp.Sub(first.Timestamp).Seconds()
	if math.IsInf(rate, 0) {
		return nil
	}
	return &rate
}

func metricSample(status telemetry.QueryStatus, quality telemetry.DataQuality, series []telemetry.MetricSeries) windowSample {
	w := windowSample{
		Status:       status,
		Truncated:    quality.Truncated,
		MissingRatio: quality.MissingRatio,
	}
	if status == telemetry.StatusOK || status == telemetry.StatusPartial {
		if quality.MetricType == telemetry.MetricTypeCounter || quality.MetricType == telemetry.MetricTypeHistogram {
			w.Samples = quality.SampleCount
			if quality.MetricType == telemetry.MetricTypeCounter {
				if status == telemetry.StatusOK {
					w.ObservedRatePerSecond = observedCounterRate(quality, series)
				}
				if w.ObservedRatePerSecond == nil {
					w.Skipped = "raw counter requires one complete series with at least two valid points and no resets"
				}
			} else {
				w.Skipped = "raw histogram requires a distribution query"
			}
			return w
		}
		// 只统计单条时间序列的分位数，避免混合不同标签。
		var values []float64
		if len(series) == 1 {
			values = make([]float64, 0, len(series[0].Points))
		}
		for _, line := range series {
			for _, point := range line.Points {
				if w.add(point.Value) && values != nil {
					values = append(values, point.Value)
				}
			}
		}
		if n := len(values); n > 0 {
			slices.Sort(values)
			// nearest rank 的下标为 ceil(p*n)-1，复制结果以释放排序缓冲区。
			p50, p95 := values[(n-1)/2], values[n-1-n/20]
			w.P50, w.P95 = &p50, &p95
		}
	}
	return w
}

type windowComparison struct {
	Calibration *noiseComparison     `json:"calibration,omitempty"`
	Name        string               `json:"name"`
	Source      string               `json:"source"`
	Unit        string               `json:"unit,omitempty"`
	MetricType  telemetry.MetricType `json:"metric_type,omitempty"`
	Current     windowSample         `json:"current"`
	Baseline    *windowSample        `json:"baseline,omitempty"`
	Delta       *float64             `json:"mean_delta,omitempty"`
}

func (c *windowComparison) compare(base windowSample) {
	c.Baseline = &base
	if c.Current.Mean != nil && base.Mean != nil {
		delta := *c.Current.Mean - *base.Mean
		if !math.IsInf(delta, 0) {
			c.Delta = &delta
		}
	}
}

func inspectionStep(duration time.Duration, replay bool) int {
	seconds := int(duration / time.Second)
	if replay {
		if seconds < 2000 {
			return 0
		}
		return seconds/2000 + 1
	}
	return max(15, seconds/(2000/inspectionLimit)+1)
}

func (s *Session) inspectWindows(ctx context.Context, req WindowRequest) (evidence.Envelope, error) {
	current, err := telemetry.ValidateRange(req.Start, req.End, nil, "", "")
	if err != nil {
		return evidence.Envelope{}, err
	}
	duration := current.End.Sub(current.Start)
	if req.BaselineStart != "" || req.BaselineEnd != "" {
		base, err := telemetry.ValidateRange(req.BaselineStart, req.BaselineEnd, nil, "", "")
		// 查询包含两个端点，不能重复统计交界处的样本。
		if err != nil || !base.End.Before(current.Start) {
			return evidence.Envelope{}, fmt.Errorf("valid baseline ending strictly before start required")
		}
		duration = max(duration, base.End.Sub(base.Start))
	}
	if len(req.Metrics) > inspectionLimit {
		return evidence.Envelope{}, fmt.Errorf("at most %d metrics", inspectionLimit)
	}
	svc := s.backends.Telemetry
	sources, err := svc.LoadSources(ctx)
	if err != nil {
		return evidence.Envelope{}, err
	}
	for kind, source := range map[string]string{
		telemetry.KindPrometheus: req.Source,
		telemetry.KindLoki:       req.LogSource,
		telemetry.KindTempo:      req.TraceSource,
	} {
		if source == "" && kind != telemetry.KindPrometheus {
			continue
		}
		instance := ""
		if kind == telemetry.KindPrometheus {
			instance = req.Instance
		}
		if _, err := telemetry.ResolveSource(ctx, sources, source, req.Service, req.Environment, instance, kind); err != nil {
			return evidence.NewFailure(evidence.StatusPermissionDenied, "READ_DENIED", err.Error(), "Telemetry scope denied."), nil
		}
	}
	replay := sources[req.Source].Kind == telemetry.KindReplay
	if req.Instance != "" || len(req.Labels) > 0 {
		if replay {
			return evidence.Envelope{}, fmt.Errorf("replay does not support metric label filters")
		}
		if req.LogSource != "" || req.TraceSource != "" {
			return evidence.Envelope{}, fmt.Errorf("query logs and traces separately from filtered metrics")
		}
		labels, err := telemetry.NormalizeLabelMap(req.Labels, telemetry.MaxLabelsPerQuery)
		if err != nil {
			return evidence.Envelope{}, err
		}
		if len(labels) != len(req.Labels) || labels["__name__"] != "" {
			return evidence.Envelope{}, fmt.Errorf("use distinct label names and specify metric names in metrics")
		}
		req.Labels = labels
		if _, err := telemetry.BuildSelector(sources[req.Source], req.Service, req.Environment, req.Instance, req.Labels); err != nil {
			return evidence.Envelope{}, err
		}
	}
	if replay != (strings.TrimSpace(req.CaseID) != "") {
		return evidence.Envelope{}, fmt.Errorf("case_id is required only for replay")
	}
	for _, source := range []string{req.LogSource, req.TraceSource} {
		if source != "" && (sources[source].Kind == telemetry.KindReplay) != replay {
			return evidence.Envelope{}, fmt.Errorf("cannot combine replay and live sources")
		}
	}
	q := telemetry.Query{
		Source: req.Source, Service: req.Service, Environment: req.Environment,
		Instance: req.Instance, Labels: req.Labels,
		CaseID: req.CaseID, Start: req.Start, End: req.End, Limit: inspectionLimit,
	}
	names := req.Metrics
	metadata := evidence.ResultMetadata{}
	if len(names) == 0 {
		found, err := svc.DiscoverMetrics(ctx, telemetry.MetricDiscoverRequest{Query: q, Mode: "names"})
		if err != nil {
			return evidence.Envelope{}, err
		}
		if found.Status == telemetry.StatusUnavailable || found.Status == telemetry.StatusFailed {
			return evidence.Envelope{}, fmt.Errorf("metric discovery %s", found.Status)
		}
		names = found.Records[:min(len(found.Records), inspectionLimit)]
		metadata.Truncated = found.Quality.Truncated || len(found.Records) > len(names) || found.Status == telemetry.StatusPartial
	}
	rows := make([]windowComparison, 0, len(names)+2)
	step := inspectionStep(duration, replay)
	source := sources[req.Source]
	if !replay && req.BaselineStart != "" && source.ComparisonStepSeconds > 0 {
		// Respect the provider's point budget even for long comparisons.
		step = max(source.ComparisonStepSeconds, int(duration/time.Second)/(2000/inspectionLimit)+1)
	}
	queries := make([]telemetry.Query, len(names))
	for i, name := range names {
		if strings.TrimSpace(name) == "" {
			return evidence.Envelope{}, fmt.Errorf("empty metric name")
		}
		queries[i] = q
		queries[i].StepSeconds = step
		queries[i].Metric = name
		queries[i].BaselineStart, queries[i].BaselineEnd = req.BaselineStart, req.BaselineEnd
	}
	if len(queries) > 0 {
		results, err := svc.QueryMetricBatch(ctx, queries)
		if err != nil {
			return evidence.Envelope{}, err
		}
		for i, data := range results {
			row := windowComparison{
				Name: names[i], Source: q.Source,
				MetricType: data.Quality.MetricType, Unit: data.Quality.Unit,
				Current: metricSample(data.Status, data.Quality, data.Series),
			}
			if data.BaselineQuality != nil {
				row.compare(metricSample(data.BaselineStatus, *data.BaselineQuality, data.BaselineSeries))
			}
			if floor, ok := source.NoiseFloors[row.Name]; ok && !replay && req.BaselineStart != "" {
				row.Calibration = compareNoise(data, floor)
			}
			rows = append(rows, row)
		}
	}
	for _, row := range []windowComparison{
		{Name: "log_patterns", Source: req.LogSource},
		{Name: "trace_duration", Source: req.TraceSource, Unit: "ms"},
	} {
		if row.Source == "" {
			continue
		}
		query := q
		query.Source, query.Limit = row.Source, 100
		row.Current = sampleSignal(ctx, svc, query, row.Name)
		query.Start, query.End = req.BaselineStart, req.BaselineEnd
		row.compare(sampleSignal(ctx, svc, query, row.Name))
		rows = append(rows, row)
	}
	metadata.ReturnedRows = len(rows)
	partial := len(names) == 0
	for _, row := range rows {
		if row.Calibration != nil && row.Calibration.State == "insufficient" {
			partial = true
		}
		for _, sample := range []*windowSample{&row.Current, row.Baseline} {
			if sample != nil {
				metadata.Truncated = metadata.Truncated || sample.Truncated
				partial = partial || sample.Status != telemetry.StatusOK || sample.Invalid > 0 ||
					sample.Samples == 0 || sample.MissingRatio > 0 || sample.Skipped != ""
			}
		}
	}
	if metadata.Truncated {
		metadata.TruncationReason = "Discovery or telemetry sample limited."
	}
	// 签名前统一为 JSON 对象，确保跨进程解码后字段顺序和摘要稳定。
	payload, err := artifacts.RedactObservationPayload("inspect_service", map[string]any{
		"request":      req,
		"signals":      rows,
		"step_seconds": step,
		"backend":      sources[req.Source].Kind,
	})
	if err != nil {
		return evidence.Envelope{}, err
	}
	fields, ok := payload.(map[string]any)
	if !ok {
		return evidence.Envelope{}, fmt.Errorf("invalid window evidence payload")
	}
	observation := evidence.Observation{
		Kind:    evidence.ObservationMCPToolResult,
		Subject: evidence.SubjectRef{Service: req.Service},
		Scope: evidence.EvidenceScope{
			StartTime: req.Start, EndTime: req.End,
			Fields: map[string]string{"source": req.Source, "environment": req.Environment, "case_id": req.CaseID},
		},
		Fields: fields,
	}
	if req.BaselineStart != "" {
		observation.Scope.Fields["baseline_start"] = req.BaselineStart
		observation.Scope.Fields["baseline_end"] = req.BaselineEnd
	}
	for _, row := range rows {
		if row.Current.Mean != nil || row.Current.ObservedRatePerSecond != nil {
			observation.Scope.Fields["sampled"] = "true"
			break
		}
	}
	envelope := evidence.NewDataWithResultMetadata(
		fields,
		"Mean across finite returned points. Metric p50/p95 use nearest rank over a single series. "+
			"Observed counter rate is last minus first divided by elapsed seconds. "+
			"Delta is current minus baseline. Log patterns count the first match per snippet.",
		[]evidence.Observation{observation},
		metadata,
	)
	if partial {
		envelope.DataStatus = evidence.DataPartial
	}
	if replay && envelope.Evidence != nil {
		envelope.Evidence.Provenance.SourceKind = "replay"
		envelope.Evidence.Provenance.RuntimeVerified = false
	}
	return envelope, nil
}

var snippetPattern = regexp.MustCompile(`(?i)\b(error|warn|warning|fatal|panic|timeout|failed|failure|exception)\b`)

func sampleSignal(ctx context.Context, svc *telemetry.Service, q telemetry.Query, name string) windowSample {
	if name == "log_patterns" {
		logs, err := svc.SearchLogs(ctx, q, false)
		if err != nil {
			return windowSample{Status: telemetry.StatusFailed}
		}
		w := windowSample{
			Status: logs.Status, Samples: len(logs.Entries),
			Truncated: logs.Quality.Truncated || logs.NextCursor != "" || logs.RetryCursor != "",
			Patterns:  make(map[string]int),
		}
		for _, entry := range logs.Entries {
			pattern := strings.ToLower(snippetPattern.FindString(entry.Snippet))
			if pattern == "" {
				pattern = "other"
			}
			w.Patterns[pattern]++
		}
		return w
	}
	traces, err := svc.SearchTraces(ctx, q)
	if err != nil {
		return windowSample{Status: telemetry.StatusFailed}
	}
	w := windowSample{Status: traces.Status, Truncated: traces.Quality.Truncated}
	for _, trace := range traces.Traces {
		value, ok := trace["durationMs"].(float64)
		if !ok || value < 0 {
			w.Invalid++
			continue
		}
		w.add(value)
	}
	return w
}
