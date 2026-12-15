package telemetry

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Thadopz/telltale/internal/authz"
)

type SourceKind = string

const (
	KindPrometheus SourceKind = "prometheus"
	KindLoki       SourceKind = "loki"
	KindTempo      SourceKind = "tempo"
	KindReplay     SourceKind = "replay"
)

type QueryStatus string

const (
	StatusOK          QueryStatus = "ok"
	StatusEmpty       QueryStatus = "empty"
	StatusPartial     QueryStatus = "partial"
	StatusUnavailable QueryStatus = "unavailable"
	StatusFailed      QueryStatus = "failed"
)

type MetricType string

const (
	MetricTypeCounter   MetricType = "counter"
	MetricTypeGauge     MetricType = "gauge"
	MetricTypeHistogram MetricType = "histogram"
	MetricTypeUnknown   MetricType = "unknown"
)

// SourceConfig defines one explicit telemetry security boundary.
// Backend tenant headers and credentials come only from server configuration.
type SourceConfig struct {
	// Only for Prometheus window comparisons. Floors are in the gauge's native unit.
	ComparisonStepSeconds int                       `json:"comparison_step_seconds,omitempty"`
	NoiseFloors           map[string]float64        `json:"noise_floors,omitempty"`
	MetricSemantics       map[string]MetricSemantic `json:"metric_semantics,omitempty"`
	EntityLinks           []EntityLink              `json:"entity_links,omitempty"`
	// 由数据源管理员按指标单位校准，不能由调查请求覆盖。
	DetectionFloors  map[string]float64          `json:"detection_floors,omitempty"`
	Kind             SourceKind                  `json:"kind"`
	URL              string                      `json:"url"`
	Tenant           string                      `json:"tenant"`
	BackendTenant    string                      `json:"backend_tenant"`
	Environment      string                      `json:"environment"`
	Services         map[string]authz.Permission `json:"services"`
	Permission       authz.Permission            `json:"permission"`
	BearerEnv        string                      `json:"bearer_env"`
	ServiceLabel     string                      `json:"service_label"`
	InstanceLabel    string                      `json:"instance_label"`
	EnvironmentLabel string                      `json:"environment_label"`
	ChangeEvents     bool                        `json:"change_events,omitempty"`

	// Replay-specific configuration for offline datasets.
	ManifestPath string `json:"manifest_path,omitempty"`
	RootDir      string `json:"root_dir,omitempty"`
}

type TimeRange struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

type DataQuality struct {
	SampleCount           int        `json:"sample_count"`
	MissingRatio          float64    `json:"missing_ratio,omitempty"`
	ResetCount            int        `json:"reset_count,omitempty"`
	Truncated             bool       `json:"truncated"`
	TruncationReason      string     `json:"truncation_reason,omitempty"`
	WindowStart           time.Time  `json:"window_start,omitempty"`
	WindowEnd             time.Time  `json:"window_end,omitempty"`
	SourceID              string     `json:"source_id,omitempty"`
	QueryDigest           string     `json:"query_digest,omitempty"`
	MetricType            MetricType `json:"metric_type,omitempty"`
	Unit                  string     `json:"unit,omitempty"`
	SampleIntervalSeconds int        `json:"sample_interval_seconds,omitempty"`
}

// Query is the canonical scoped telemetry query shared across providers,
// Eino adapters, MCP bridge tools, and offline replay.
type Query struct {
	Source        string            `json:"source"`
	Environment   string            `json:"environment"`
	Service       string            `json:"service"`
	Instance      string            `json:"instance,omitempty"`
	Start         string            `json:"start"`
	End           string            `json:"end"`
	BaselineStart string            `json:"baseline_start,omitempty"`
	BaselineEnd   string            `json:"baseline_end,omitempty"`
	Metric        string            `json:"metric,omitempty"`
	StepSeconds   int               `json:"step_seconds,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	Keyword       string            `json:"keyword,omitempty"`
	Operation     string            `json:"operation,omitempty"`
	Status        string            `json:"status,omitempty"`
	MinDurationMS int               `json:"min_duration_ms,omitempty"`
	MaxDurationMS int               `json:"max_duration_ms,omitempty"`
	Limit         int               `json:"limit,omitempty"`
	Cursor        string            `json:"cursor,omitempty"`
	CaseID        string            `json:"case_id,omitempty"`
	Materialize   bool              `json:"materialize,omitempty"`
}

type CatalogEntry struct {
	Source       string     `json:"source"`
	Kind         SourceKind `json:"kind"`
	Service      string     `json:"service"`
	Environment  string     `json:"environment"`
	Readiness    string     `json:"readiness"`
	CaseIDs      []string   `json:"case_ids,omitempty"`
	Capabilities []string   `json:"capabilities,omitempty"`
}

type Catalog struct {
	Status  QueryStatus    `json:"status"`
	Entries []CatalogEntry `json:"entries"`
}

type MetricDiscoverRequest struct {
	Query Query  `json:"query"`
	Mode  string `json:"mode" jsonschema:"enum=names,enum=labels,enum=values"`
	Label string `json:"label,omitempty"`
}

type MetricDiscoverResult struct {
	Status   QueryStatus    `json:"status"`
	Quality  DataQuality    `json:"quality"`
	Metadata map[string]any `json:"metadata"`
	Records  []string       `json:"records"`
	Warnings []string       `json:"warnings,omitempty"`
}

type MetricPoint struct {
	Timestamp time.Time `json:"timestamp"`
	Value     float64   `json:"value"`
}

type MetricSeries struct {
	Metric map[string]string `json:"metric"`
	Points []MetricPoint     `json:"points"`
}

type MetricDataset struct {
	Status          QueryStatus       `json:"status"`
	Quality         DataQuality       `json:"quality"`
	Metadata        map[string]any    `json:"metadata"`
	Series          []MetricSeries    `json:"series,omitempty"`
	BaselineSeries  []MetricSeries    `json:"baseline_series,omitempty"`
	BaselineQuality *DataQuality      `json:"baseline_quality,omitempty"`
	BaselineStatus  QueryStatus       `json:"baseline_status,omitempty"`
	RawRecords      []json.RawMessage `json:"raw_records,omitempty"`
	Warnings        []string          `json:"warnings,omitempty"`
}

type AlertsRequest struct {
	Source      string            `json:"source,omitempty"`
	MatchLabels map[string]string `json:"match_labels,omitempty"`
	States      []string          `json:"states,omitempty"`
}

type AlertItem struct {
	AlertName   string            `json:"alert_name"`
	Description string            `json:"description"`
	State       string            `json:"state"`
	ActiveAt    string            `json:"active_at"`
	Duration    string            `json:"duration"`
	Labels      map[string]string `json:"labels,omitempty"`
}

type AlertDataset struct {
	Status    QueryStatus `json:"status"`
	Quality   DataQuality `json:"quality"`
	Matched   int         `json:"matched"`
	Returned  int         `json:"returned"`
	Truncated bool        `json:"truncated"`
	Alerts    []AlertItem `json:"alerts"`
	Message   string      `json:"message,omitempty"`
	Error     string      `json:"error,omitempty"`
}

type LogEntry struct {
	Timestamp   string            `json:"timestamp"`
	Labels      map[string]string `json:"labels"`
	Snippet     string            `json:"snippet"`
	EvidenceRef string            `json:"evidence_ref,omitempty"`
}

type LogDataset struct {
	Status      QueryStatus    `json:"status"`
	Quality     DataQuality    `json:"quality"`
	Metadata    map[string]any `json:"metadata"`
	Entries     []LogEntry     `json:"entries"`
	NextCursor  string         `json:"next_cursor,omitempty"`
	RetryCursor string         `json:"retry_cursor,omitempty"`
}

type TraceDataset struct {
	Status   QueryStatus      `json:"status"`
	Quality  DataQuality      `json:"quality"`
	Metadata map[string]any   `json:"metadata"`
	Traces   []map[string]any `json:"traces"`
}

type ReadReferenceRequest struct {
	Reference      string `json:"reference"`
	ContextSeconds int    `json:"context_seconds,omitempty"`
	PageRunes      int    `json:"page_runes,omitempty"`
}

type ReadReferenceResult struct {
	Kind     SourceKind     `json:"kind"`
	Status   QueryStatus    `json:"status"`
	Quality  DataQuality    `json:"quality"`
	Metadata map[string]any `json:"metadata"`
	Records  any            `json:"records"`
}

type DependencyRequest struct {
	Source      string `json:"source"`
	Environment string `json:"environment"`
	Service     string `json:"service"`
	Start       string `json:"start"`
	End         string `json:"end"`
	Limit       int    `json:"limit,omitempty"`
	CaseID      string `json:"case_id,omitempty"`
}

type DependencyEdge struct {
	Caller       string  `json:"caller"`
	Callee       string  `json:"callee"`
	CallCount    int     `json:"call_count"`
	ErrorCount   int     `json:"error_count"`
	P50LatencyMS float64 `json:"p50_latency_ms,omitempty"`
	P95LatencyMS float64 `json:"p95_latency_ms,omitempty"`
}

type DependencyGraph struct {
	Status   QueryStatus      `json:"status"`
	Quality  DataQuality      `json:"quality"`
	Service  string           `json:"service"`
	Window   TimeRange        `json:"window"`
	Edges    []DependencyEdge `json:"edges"`
	Metadata map[string]any   `json:"metadata,omitempty"`
}

// Provider is the backend contract implemented by Prometheus, Loki, Tempo, and Replay adapters.
type Provider interface {
	Kind() SourceKind
	DiscoverMetrics(ctx context.Context, source SourceConfig, req MetricDiscoverRequest) (MetricDiscoverResult, error)
	QueryMetrics(ctx context.Context, source SourceConfig, query Query, window TimeRange) (MetricDataset, error)
	SearchLogs(ctx context.Context, source SourceConfig, query Query, window TimeRange, raw bool) (LogDataset, error)
	SearchTraces(ctx context.Context, source SourceConfig, query Query, window TimeRange) (TraceDataset, error)
	ReadTrace(ctx context.Context, source SourceConfig, loc Locator) (map[string]any, error)
	GetDependencies(ctx context.Context, source SourceConfig, req DependencyRequest, window TimeRange) (DependencyGraph, error)
}
