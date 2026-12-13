package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"strconv"
	"time"

	"github.com/Thadopz/telltale/internal/env/telemetry"
	"github.com/Thadopz/telltale/internal/runner/eino/contextbudget"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
)

type DiscoverMetricsInput = telemetry.MetricDiscoverRequest

func NewDiscoverMetricsTool() (tool.InvokableTool, error) {
	return utils.InferTool("discover_metrics", "Discover Prometheus metric names, label names or label values within an authorized source/environment/service/instance and explicit time range. Limit 1 to 100. Optional query.metric restricts discovery to one exact metric. Results describe metadata, not proof of samples in range.", func(ctx context.Context, input *DiscoverMetricsInput) (string, error) {
		out, err := discoverMetrics(ctx, *input)
		if err != nil {
			return marshalToolError(err, "metric discovery unavailable"), nil
		}
		return marshalTelemetryData(ctx, out, "Scoped Prometheus metadata discovery; bounded results."), nil
	})
}

func metricDiscoveryRequest(s telemetrySource, input *DiscoverMetricsInput) (string, url.Values, error) {
	q := &input.Query
	window, err := telemetry.ValidateRange(q.Start, q.End, &q.Limit, q.Keyword, q.Operation)
	if err != nil {
		return "", nil, err
	}
	q.Labels = maps.Clone(q.Labels)
	if q.Metric != "" {
		if !telemetry.MetricNamePattern.MatchString(q.Metric) {
			return "", nil, fmt.Errorf("invalid metric name")
		}
		if q.Labels == nil {
			q.Labels = map[string]string{}
		}
		if name, ok := q.Labels["__name__"]; ok && name != q.Metric {
			return "", nil, fmt.Errorf("conflicting metric name filter")
		}
		q.Labels["__name__"] = q.Metric
	}
	selector, err := telemetrySelector(s, *q)
	if err != nil {
		return "", nil, err
	}
	path := "/api/v1/labels"
	switch input.Mode {
	case "names":
		path = "/api/v1/label/__name__/values"
	case "labels":
	case "values":
		if !telemetry.LabelNamePattern.MatchString(input.Label) {
			return "", nil, fmt.Errorf("invalid label name")
		}
		path = "/api/v1/label/" + input.Label + "/values"
	default:
		return "", nil, fmt.Errorf("mode must be names, labels or values")
	}
	return path, url.Values{
		"match[]": {selector},
		"start":   {window.Start.Format(time.RFC3339Nano)},
		"end":     {window.End.Format(time.RFC3339Nano)},
		"limit":   {strconv.Itoa(q.Limit + 1)},
	}, nil
}

func discoverMetrics(ctx context.Context, input DiscoverMetricsInput) (any, error) {
	canonical, _ := json.Marshal(input)
	if !contextbudget.BeginLogCheck(ctx, "discover_metrics\n"+string(canonical)) {
		return nil, fmt.Errorf("duplicate discovery or investigation call budget exhausted")
	}
	result, err := telemetryService(ctx).DiscoverMetrics(ctx, input)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"telemetry": result.Metadata, "records": result.Records,
		"status": result.Status, "quality": result.Quality,
	}, nil
}
