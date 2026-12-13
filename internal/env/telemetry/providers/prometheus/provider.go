package prometheus

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Thadopz/telltale/internal/env/telemetry"
)

type Provider struct{}

func New() *Provider {
	return &Provider{}
}

func (p *Provider) Kind() telemetry.SourceKind {
	return telemetry.KindPrometheus
}

func (p *Provider) DiscoverMetrics(ctx context.Context, source telemetry.SourceConfig, req telemetry.MetricDiscoverRequest) (telemetry.MetricDiscoverResult, error) {
	q := req.Query
	window, err := telemetry.ValidateRange(q.Start, q.End, &q.Limit, q.Keyword, q.Operation)
	if err != nil {
		return telemetry.MetricDiscoverResult{Status: telemetry.StatusFailed}, err
	}
	labels := maps.Clone(q.Labels)
	if q.Metric != "" {
		if !telemetry.MetricNamePattern.MatchString(q.Metric) {
			return telemetry.MetricDiscoverResult{Status: telemetry.StatusFailed}, fmt.Errorf("invalid metric name")
		}
		if labels == nil {
			labels = map[string]string{}
		}
		if name, ok := labels["__name__"]; ok && name != q.Metric {
			return telemetry.MetricDiscoverResult{Status: telemetry.StatusFailed}, fmt.Errorf("conflicting metric name filter")
		}
		labels["__name__"] = q.Metric
	}
	selector, err := telemetry.BuildSelector(source, q.Service, q.Environment, q.Instance, labels)
	if err != nil {
		return telemetry.MetricDiscoverResult{Status: telemetry.StatusFailed}, err
	}
	path := "/api/v1/labels"
	switch req.Mode {
	case "names":
		path = "/api/v1/label/__name__/values"
	case "labels":
	case "values":
		if !telemetry.LabelNamePattern.MatchString(req.Label) {
			return telemetry.MetricDiscoverResult{Status: telemetry.StatusFailed}, fmt.Errorf("invalid label name")
		}
		path = "/api/v1/label/" + req.Label + "/values"
	default:
		return telemetry.MetricDiscoverResult{Status: telemetry.StatusFailed}, fmt.Errorf("mode must be names, labels or values")
	}
	values := url.Values{
		"match[]": {selector},
		"start":   {window.Start.Format(time.RFC3339Nano)},
		"end":     {window.End.Format(time.RFC3339Nano)},
		"limit":   {strconv.Itoa(q.Limit + 1)},
	}
	var result struct {
		Status   string   `json:"status"`
		Data     []string `json:"data"`
		Warnings []string `json:"warnings"`
	}
	if err := telemetry.HTTPGetJSON(ctx, source, path, values, &result, telemetry.DefaultMaxResponseBytes); err != nil {
		return telemetry.MetricDiscoverResult{Status: telemetry.StatusFailed}, err
	}
	if result.Status != "success" || result.Data == nil {
		return telemetry.MetricDiscoverResult{Status: telemetry.StatusFailed}, fmt.Errorf("Prometheus metadata query failed or malformed response")
	}
	slices.Sort(result.Data)
	truncated := len(result.Data) > q.Limit || len(result.Warnings) > 0
	records := result.Data[:min(len(result.Data), q.Limit)]
	status := telemetry.StatusOK
	if len(records) == 0 {
		status = telemetry.StatusEmpty
	}
	return telemetry.MetricDiscoverResult{
		Status: status,
		Quality: telemetry.DataQuality{
			SampleCount:      len(records),
			Truncated:        truncated,
			TruncationReason: "metadata may include series without samples in range; narrow metric, label filters or time when truncated",
			WindowStart:      window.Start,
			WindowEnd:        window.End,
		},
		Metadata: map[string]any{
			"scope":               q,
			"backend":             "prometheus",
			"query":               selector,
			"query_status":        "success",
			"representation":      "metadata_" + req.Mode,
			"label":               req.Label,
			"matched":             "unknown",
			"returned":            len(records),
			"truncated":           truncated,
			"warnings":            result.Warnings,
			"reason":              "metadata may include series without samples in range; narrow metric, label filters or time when truncated",
			"backend_byte_budget": telemetry.DefaultMaxResponseBytes,
		},
		Records:  records,
		Warnings: result.Warnings,
	}, nil
}

func (p *Provider) QueryMetrics(ctx context.Context, source telemetry.SourceConfig, q telemetry.Query, window telemetry.TimeRange) (telemetry.MetricDataset, error) {
	if !telemetry.MetricNamePattern.MatchString(q.Metric) || q.StepSeconds < 1 || int(window.End.Sub(window.Start)/time.Second)/q.StepSeconds+1 > 2000/q.Limit {
		return telemetry.MetricDataset{Status: telemetry.StatusFailed}, fmt.Errorf("invalid metric/step or requested point budget exceeds 2000; choose explicit step or fewer series")
	}
	selector, err := telemetry.BuildSelector(source, q.Service, q.Environment, q.Instance, q.Labels)
	if err != nil {
		return telemetry.MetricDataset{Status: telemetry.StatusFailed}, err
	}
	promQL := q.Metric + selector
	var result struct {
		Status string `json:"status"`
		Data   struct {
			ResultType string            `json:"resultType"`
			Result     []json.RawMessage `json:"result"`
		} `json:"data"`
		Warnings []string `json:"warnings"`
	}
	values := url.Values{
		"query": {promQL},
		"start": {window.Start.Format(time.RFC3339Nano)},
		"end":   {window.End.Format(time.RFC3339Nano)},
		"step":  {strconv.Itoa(q.StepSeconds)},
		"limit": {strconv.Itoa(q.Limit + 1)},
	}
	if err := telemetry.HTTPGetJSON(ctx, source, "/api/v1/query_range", values, &result, telemetry.DefaultMaxResponseBytes); err != nil {
		return telemetry.MetricDataset{Status: telemetry.StatusFailed}, err
	}
	if result.Status != "success" || result.Data.ResultType != "matrix" {
		return telemetry.MetricDataset{Status: telemetry.StatusFailed}, fmt.Errorf("Prometheus query failed or unsupported result type")
	}
	truncated := len(result.Data.Result) > q.Limit
	rawSeries := result.Data.Result[:min(q.Limit, len(result.Data.Result))]

	pointsTotal := 0
	resetCount := 0
	metricType := inferMetricType(q.Metric)
	parsedSeries := make([]telemetry.MetricSeries, 0, len(rawSeries))
	for _, raw := range rawSeries {
		var matrix struct {
			Metric     map[string]string   `json:"metric"`
			Values     [][]json.RawMessage `json:"values"`
			Histograms []json.RawMessage   `json:"histograms"`
		}
		if json.Unmarshal(raw, &matrix) != nil {
			return telemetry.MetricDataset{Status: telemetry.StatusFailed}, fmt.Errorf("invalid Prometheus series")
		}
		pointsTotal += len(matrix.Values) + len(matrix.Histograms)
		if pointsTotal > 2000 {
			return telemetry.MetricDataset{Status: telemetry.StatusFailed}, fmt.Errorf("Prometheus returned more than 2000 points; narrow query")
		}
		pts := make([]telemetry.MetricPoint, 0, len(matrix.Values))
		var prevVal float64
		hasPrev := false
		for _, pair := range matrix.Values {
			if len(pair) < 2 {
				continue
			}
			var tsFloat float64
			var valStr string
			if json.Unmarshal(pair[0], &tsFloat) != nil || json.Unmarshal(pair[1], &valStr) != nil {
				continue
			}
			val, err := strconv.ParseFloat(valStr, 64)
			if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
				continue
			}
			if metricType == telemetry.MetricTypeCounter && hasPrev && val < prevVal {
				resetCount++
			}
			prevVal = val
			hasPrev = true
			sec, frac := math.Modf(tsFloat)
			pts = append(pts, telemetry.MetricPoint{
				Timestamp: time.Unix(int64(sec), int64(frac*1e9)).UTC(),
				Value:     val,
			})
		}
		parsedSeries = append(parsedSeries, telemetry.MetricSeries{
			Metric: matrix.Metric,
			Points: pts,
		})
	}

	status := telemetry.StatusOK
	if len(rawSeries) == 0 {
		status = telemetry.StatusEmpty
	} else if truncated {
		status = telemetry.StatusPartial
	}
	return telemetry.MetricDataset{
		Status: status,
		Quality: telemetry.DataQuality{
			SampleCount:           pointsTotal,
			ResetCount:            resetCount,
			Truncated:             truncated,
			TruncationReason:      "series limit; narrow labels if truncated",
			WindowStart:           window.Start,
			WindowEnd:             window.End,
			MetricType:            metricType,
			SampleIntervalSeconds: q.StepSeconds,
		},
		Metadata: map[string]any{
			"scope":                q,
			"backend":              "prometheus",
			"query":                promQL,
			"query_status":         "success",
			"representation":       "step_evaluations_not_raw_scrapes",
			"spikes_may_be_missed": true,
			"matched":              "unknown",
			"returned":             len(rawSeries),
			"truncated":            truncated,
			"reason":               "series limit; narrow labels if truncated",
			"warnings":             result.Warnings,
			"point_budget":         2000,
			"returned_points":      pointsTotal,
			"backend_byte_budget":  telemetry.DefaultMaxResponseBytes,
		},
		Series:     parsedSeries,
		RawRecords: rawSeries,
		Warnings:   result.Warnings,
	}, nil
}

func (p *Provider) SearchLogs(context.Context, telemetry.SourceConfig, telemetry.Query, telemetry.TimeRange, bool) (telemetry.LogDataset, error) {
	return telemetry.LogDataset{Status: telemetry.StatusFailed}, fmt.Errorf("prometheus provider does not support log search")
}

func (p *Provider) SearchTraces(context.Context, telemetry.SourceConfig, telemetry.Query, telemetry.TimeRange) (telemetry.TraceDataset, error) {
	return telemetry.TraceDataset{Status: telemetry.StatusFailed}, fmt.Errorf("prometheus provider does not support trace search")
}

func (p *Provider) ReadTrace(context.Context, telemetry.SourceConfig, telemetry.Locator) (map[string]any, error) {
	return nil, fmt.Errorf("prometheus provider does not support trace read")
}

func (p *Provider) GetDependencies(context.Context, telemetry.SourceConfig, telemetry.DependencyRequest, telemetry.TimeRange) (telemetry.DependencyGraph, error) {
	return telemetry.DependencyGraph{Status: telemetry.StatusFailed}, fmt.Errorf("prometheus provider does not support dependency graph")
}

func (p *Provider) QueryAlerts(ctx context.Context, source telemetry.SourceConfig, req telemetry.AlertsRequest) (telemetry.AlertDataset, error) {
	matchLabels, err := telemetry.NormalizeLabelMap(req.MatchLabels, telemetry.MaxAlertMatchLabels)
	if err != nil {
		return telemetry.AlertDataset{Status: telemetry.StatusFailed, Error: err.Error()}, err
	}
	allowedStates := map[string]bool{}
	for _, raw := range req.States {
		state := strings.ToLower(strings.TrimSpace(raw))
		if state == "" {
			continue
		}
		if state != "firing" && state != "pending" {
			return telemetry.AlertDataset{Status: telemetry.StatusFailed}, fmt.Errorf("unsupported alert state %q", raw)
		}
		allowedStates[state] = true
	}

	var parsed struct {
		Status string `json:"status"`
		Data   struct {
			Alerts []struct {
				Labels      map[string]string `json:"labels"`
				Annotations map[string]string `json:"annotations"`
				State       string            `json:"state"`
				ActiveAt    string            `json:"activeAt"`
				Value       string            `json:"value"`
			} `json:"alerts"`
		} `json:"data"`
		Error     string `json:"error,omitempty"`
		ErrorType string `json:"errorType,omitempty"`
	}
	if err := telemetry.HTTPGetJSON(ctx, source, "/api/v1/alerts", nil, &parsed, telemetry.DefaultMaxResponseBytes); err != nil {
		return telemetry.AlertDataset{Status: telemetry.StatusFailed}, err
	}
	if parsed.Status != "success" {
		return telemetry.AlertDataset{Status: telemetry.StatusFailed}, fmt.Errorf("prometheus alerts error (%s): %s", parsed.ErrorType, parsed.Error)
	}

	now := time.Now().UTC()
	matched := make([]telemetry.AlertItem, 0, len(parsed.Data.Alerts))
	for _, alert := range parsed.Data.Alerts {
		state := strings.ToLower(strings.TrimSpace(alert.State))
		if len(allowedStates) > 0 && !allowedStates[state] {
			continue
		}
		if !labelsMatch(alert.Labels, matchLabels) {
			continue
		}
		alertName := alert.Labels["alertname"]
		desc := alert.Annotations["description"]
		if desc == "" {
			desc = alert.Annotations["summary"]
		}
		desc = telemetry.BoundedText(desc, telemetry.MaxAlertDescRunes)

		activeAtStr := strings.TrimSpace(alert.ActiveAt)
		durationStr := "unknown"
		if t, err := time.Parse(time.RFC3339Nano, activeAtStr); err == nil {
			d := now.Sub(t).Round(time.Second)
			if d < 0 {
				d = 0
			}
			durationStr = d.String()
			activeAtStr = t.UTC().Format(time.RFC3339)
		}
		retained := retainAlertLabels(alert.Labels, matchLabels)
		matched = append(matched, telemetry.AlertItem{
			AlertName:   alertName,
			Description: desc,
			State:       state,
			ActiveAt:    activeAtStr,
			Duration:    durationStr,
			Labels:      retained,
		})
	}
	sort.Slice(matched, func(i, j int) bool {
		if matched[i].State != matched[j].State {
			return matched[i].State < matched[j].State
		}
		if matched[i].AlertName != matched[j].AlertName {
			return matched[i].AlertName < matched[j].AlertName
		}
		return matched[i].ActiveAt < matched[j].ActiveAt
	})

	totalMatched := len(matched)
	truncated := totalMatched > telemetry.MaxAlertResults
	returned := matched[:min(totalMatched, telemetry.MaxAlertResults)]
	status := telemetry.StatusOK
	msg := fmt.Sprintf("Found %d active Prometheus alerts.", totalMatched)
	if totalMatched == 0 {
		status = telemetry.StatusEmpty
		msg = "No active Prometheus alerts matched."
	}
	return telemetry.AlertDataset{
		Status: status,
		Quality: telemetry.DataQuality{
			SampleCount: len(returned),
			Truncated:   truncated,
		},
		Matched:   totalMatched,
		Returned:  len(returned),
		Truncated: truncated,
		Alerts:    returned,
		Message:   msg,
	}, nil
}

func labelsMatch(actual map[string]string, required map[string]string) bool {
	for k, v := range required {
		if actual[k] != v {
			return false
		}
	}
	return true
}

func retainAlertLabels(actual map[string]string, matched map[string]string) map[string]string {
	retained := map[string]string{}
	for _, key := range []string{"service", "env", "environment", "severity", "instance", "namespace", "pod", "job"} {
		if val := strings.TrimSpace(actual[key]); val != "" {
			retained[key] = telemetry.BoundedText(val, telemetry.MaxLabelValueRunes)
		}
	}
	for key := range matched {
		if val := strings.TrimSpace(actual[key]); val != "" {
			retained[key] = telemetry.BoundedText(val, telemetry.MaxLabelValueRunes)
		}
	}
	if len(retained) == 0 {
		return nil
	}
	return retained
}

func inferMetricType(metric string) telemetry.MetricType {
	switch {
	case strings.HasSuffix(metric, "_total") || strings.HasSuffix(metric, "_count"):
		return telemetry.MetricTypeCounter
	case strings.HasSuffix(metric, "_bucket") || strings.HasSuffix(metric, "_sum"):
		return telemetry.MetricTypeHistogram
	case metric != "":
		return telemetry.MetricTypeGauge
	default:
		return telemetry.MetricTypeUnknown
	}
}
