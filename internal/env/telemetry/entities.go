package telemetry

import (
	"context"
	"errors"
	"maps"
	"math"
	"strings"
	"time"

	"github.com/Thadopz/telltale/internal/env/evidence/redaction"
)

// Labels 从实体名映射到当前序列的标签，TargetLabels 从下一跳的标签映射到实体名。
type EntityLink struct {
	Metric        string            `json:"metric"`
	Labels        map[string]string `json:"labels"`
	TargetSource  string            `json:"target_source,omitempty"`
	TargetService string            `json:"target_service,omitempty"`
	TargetLabels  map[string]string `json:"target_labels,omitempty"`
}

type EntityRequest struct {
	Query Query `json:"query"`
}

type EntityRecord struct {
	Metric      string            `json:"metric"`
	Entities    map[string]string `json:"entities"`
	NextQuery   Query             `json:"next_query"`
	QueryDigest string            `json:"query_digest"`
}

type EntityResult struct {
	Status    QueryStatus    `json:"status"`
	Records   []EntityRecord `json:"records"`
	Truncated bool           `json:"truncated"`
	Ambiguous bool           `json:"ambiguous"`
	Warnings  []string       `json:"warnings,omitempty"`
}

func safeEntityLabel(name string) bool {
	if len(name) > 128 || !LabelNamePattern.MatchString(name) || strings.HasPrefix(name, "__") {
		return false
	}
	probe := map[string]any{name: "value"}
	redaction.RedactToolPayload(probe)
	return probe[name] == "value"
}

func entityScopeValid(src SourceConfig) bool {
	return src.Kind == KindPrometheus && safeEntityLabel(src.ServiceLabel) &&
		safeEntityLabel(src.EnvironmentLabel) && src.ServiceLabel != src.EnvironmentLabel &&
		(src.InstanceLabel == "" || safeEntityLabel(src.InstanceLabel) &&
			src.InstanceLabel != src.ServiceLabel && src.InstanceLabel != src.EnvironmentLabel)
}

func entityFiltersValid(labels map[string]string) bool {
	normalized, err := NormalizeLabelMap(labels, MaxLabelsPerQuery)
	if err != nil || !maps.Equal(normalized, labels) {
		return false
	}
	for key, value := range labels {
		if !safeEntityLabel(key) || redaction.Text(value) != value {
			return false
		}
	}
	return true
}

// 同一范围内保留调用方筛选条件。跨范围只接受管理员明确指定的连接键。
func entityTarget(ctx context.Context, sources map[string]SourceConfig, q Query, link EntityLink) (Query, bool) {
	next := Query{
		Source: q.Source, Service: q.Service, Environment: q.Environment,
		Start: q.Start, End: q.End, StepSeconds: q.StepSeconds, Limit: q.Limit,
		Labels: make(map[string]string),
	}
	if link.TargetSource != "" {
		next.Source = link.TargetSource
	}
	if link.TargetService != "" {
		next.Service = link.TargetService
	}
	if next.Source == q.Source && next.Service == q.Service {
		next.Instance = q.Instance
		maps.Copy(next.Labels, q.Labels)
	} else if len(link.TargetLabels) == 0 {
		return Query{}, false
	}
	dst, err := ResolveSource(ctx, sources, next.Source, next.Service, next.Environment, next.Instance, KindPrometheus)
	if err != nil || !entityScopeValid(dst) || len(link.Labels) == 0 || len(link.Labels) > 8 ||
		len(link.TargetLabels) > 8 || len(link.Metric) > 128 || !MetricNamePattern.MatchString(link.Metric) {
		return Query{}, false
	}
	for entity, label := range link.Labels {
		if !safeEntityLabel(entity) || !safeEntityLabel(label) {
			return Query{}, false
		}
	}
	for label, entity := range link.TargetLabels {
		if !safeEntityLabel(label) || link.Labels[entity] == "" ||
			label == dst.ServiceLabel || label == dst.EnvironmentLabel {
			return Query{}, false
		}
	}
	return next, true
}

func entityRecord(series MetricSeries, link EntityLink, next Query, dst SourceConfig) (EntityRecord, bool) {
	entities := make(map[string]string, len(link.Labels))
	for entity, label := range link.Labels {
		entities[entity] = series.Metric[label]
	}
	if !entityFiltersValid(entities) {
		return EntityRecord{}, false
	}
	next.Labels = maps.Clone(next.Labels)
	for label, entity := range link.TargetLabels {
		value := entities[entity]
		if old, ok := next.Labels[label]; ok && old != value {
			return EntityRecord{}, false
		}
		next.Labels[label] = value
	}
	if len(link.TargetLabels) == 0 {
		for entity, label := range link.Labels {
			next.Labels[label] = entities[entity]
		}
	}
	if _, err := BuildSelector(dst, next.Service, next.Environment, next.Instance, next.Labels); err != nil {
		return EntityRecord{}, false
	}
	return EntityRecord{Metric: link.Metric, Entities: entities, NextQuery: next}, true
}

func hasMappingPoint(series MetricSeries, window TimeRange) bool {
	for _, p := range series.Points {
		if p.Value > 0 && !math.IsInf(p.Value, 0) && !p.Timestamp.Before(window.Start) && !p.Timestamp.After(window.End) {
			return true
		}
	}
	return false
}

func (s *Service) ResolveEntities(ctx context.Context, req EntityRequest) (EntityResult, error) {
	failed := EntityResult{Status: StatusFailed}
	q := req.Query
	window, err := ValidateRange(q.Start, q.End, &q.Limit, "", "")
	if err != nil {
		return failed, err
	}
	sources, err := s.LoadSources(ctx)
	if err != nil {
		return failed, err
	}
	src, err := ResolveSource(ctx, sources, q.Source, q.Service, q.Environment, q.Instance, KindPrometheus)
	if err != nil {
		return failed, err
	}
	result := EntityResult{Status: StatusUnavailable, Records: []EntityRecord{}, Ambiguous: true}
	if src.Kind == KindReplay {
		result.Warnings = []string{"Replay lacks mapping labels"}
		return result, nil
	}
	if !entityScopeValid(src) || q.Service == "" || q.Environment == "" || !entityFiltersValid(q.Labels) ||
		len(src.EntityLinks) > 8 || q.StepSeconds < 0 || q.Metric != "" || q.BaselineStart != "" || q.BaselineEnd != "" {
		return failed, errors.New("invalid entity query or mapping configuration")
	}
	if _, err := BuildSelector(src, q.Service, q.Environment, q.Instance, q.Labels); err != nil {
		return failed, err
	}
	required := map[string]string{src.ServiceLabel: q.Service, src.EnvironmentLabel: q.Environment}
	if q.Instance != "" {
		required[src.InstanceLabel] = q.Instance
	}
	if !entityFiltersValid(required) {
		return failed, errors.New("invalid entity scope")
	}
	maps.Copy(required, q.Labels)
	// Prometheus 每次查询最多 2000 个点，默认步长应覆盖完整时间窗口。
	seconds := int(window.End.Sub(window.Start) / time.Second)
	minStep := seconds/(2000/q.Limit) + 1
	if q.StepSeconds == 0 {
		q.StepSeconds = minStep
	} else if q.StepSeconds < minStep {
		return failed, errors.New("mapping query exceeds point budget")
	}
	seen := make(map[string]bool)
	incomplete := false
	for _, link := range src.EntityLinks {
		next, ok := entityTarget(ctx, sources, q, link)
		if !ok {
			continue
		}
		query := q
		query.Metric = link.Metric
		data, err := s.QueryMetrics(ctx, query)
		if err != nil {
			if ctx.Err() != nil {
				return failed, ctx.Err()
			}
			return failed, errors.New("entity mapping query failed")
		}
		result.Status = StatusEmpty
		result.Truncated = result.Truncated || data.Quality.Truncated
		if data.Status != StatusOK || len(data.Warnings) > 0 {
			incomplete = true
			if data.Status != StatusPartial && data.Status != StatusOK {
				continue
			}
		}
		required["__name__"] = link.Metric
		for _, series := range data.Series {
			if !hasMappingPoint(series, window) {
				incomplete = true
				continue
			}
			matched := true
			for key, value := range required {
				if series.Metric[key] != value {
					matched = false
					break
				}
			}
			if !matched {
				incomplete = true
				continue
			}
			record, ok := entityRecord(series, link, next, sources[next.Source])
			if !ok {
				incomplete = true
				continue
			}
			record.QueryDigest = data.Quality.QueryDigest
			key := QueryDigest(record)
			if seen[key] {
				continue
			}
			if len(result.Records) == q.Limit {
				result.Truncated = true
				break
			}
			seen[key] = true
			result.Records = append(result.Records, record)
		}
	}
	switch {
	case result.Status == StatusUnavailable:
		result.Warnings = []string{"No available entity mapping"}
	case result.Truncated || incomplete && len(result.Records) > 0:
		result.Status = StatusPartial
		result.Warnings = []string{"Incomplete mapping evidence; do not infer a unique binding"}
	case len(result.Records) > 0:
		result.Status = StatusOK
		result.Ambiguous = len(result.Records) != 1
	default:
		result.Warnings = []string{"No verified positive mapping samples in the window"}
	}
	return result, nil
}
