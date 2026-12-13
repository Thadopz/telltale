package telemetry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/evidence/redaction"
)

// AlertsQuerier queries Prometheus alerts from a configured base URL or source.
type AlertsQuerier interface {
	QueryAlerts(ctx context.Context, source SourceConfig, req AlertsRequest) (AlertDataset, error)
}

// Service is the unified, framework-independent telemetry access facade.
type Service struct {
	sourcesLoader func(context.Context) (map[string]SourceConfig, error)
	promURL       func(context.Context) string
	providers     map[SourceKind]Provider
	alertsQuerier AlertsQuerier
	cache         *ScopeCache
	stats         queryCounters
}

type ServiceOption func(*Service)

func WithSources(sources map[string]SourceConfig) ServiceOption {
	cloned := maps.Clone(sources)
	return func(s *Service) {
		s.sourcesLoader = func(context.Context) (map[string]SourceConfig, error) {
			return maps.Clone(cloned), nil
		}
	}
}

func WithPrometheusBaseURL(baseURL string) ServiceOption {
	return func(s *Service) {
		s.promURL = func(context.Context) string {
			return strings.TrimRight(strings.TrimSpace(baseURL), "/")
		}
	}
}

func WithCache(cache *ScopeCache) ServiceOption {
	return func(s *Service) {
		s.cache = cache
	}
}

func WithAlertsQuerier(querier AlertsQuerier) ServiceOption {
	return func(s *Service) {
		s.alertsQuerier = querier
	}
}

func NewService(providers []Provider, opts ...ServiceOption) *Service {
	svc := &Service{
		sourcesLoader: LoadSourcesFromConfig,
		promURL:       ConfiguredPrometheusBaseURL,
		providers:     make(map[SourceKind]Provider, len(providers)),
		cache:         NewScopeCache(defaultCacheTTL, defaultCacheEntries),
	}
	for _, p := range providers {
		if p != nil {
			svc.providers[p.Kind()] = p
		}
	}
	for _, opt := range opts {
		if opt != nil {
			opt(svc)
		}
	}
	return svc
}

func (s *Service) RegisterProvider(p Provider) {
	if p != nil {
		s.providers[p.Kind()] = p
	}
}

func (s *Service) LoadSources(ctx context.Context) (map[string]SourceConfig, error) {
	return s.sourcesLoader(ctx)
}

func (s *Service) providerFor(kind SourceKind) (Provider, error) {
	p, ok := s.providers[kind]
	if !ok {
		return nil, fmt.Errorf("telemetry provider %q is not registered", kind)
	}
	return p, nil
}

func (s *Service) Discover(ctx context.Context) (Catalog, error) {
	sources, err := s.sourcesLoader(ctx)
	if err != nil {
		return Catalog{Status: StatusFailed}, err
	}
	sourceIDs := make([]string, 0, len(sources))
	for id := range sources {
		sourceIDs = append(sourceIDs, id)
	}
	slices.Sort(sourceIDs)

	entries := []CatalogEntry{}
	for _, id := range sourceIDs {
		cfg := sources[id]
		if !slices.Contains([]SourceKind{KindPrometheus, KindLoki, KindTempo, KindReplay}, cfg.Kind) {
			continue
		}
		services := make([]string, 0, len(cfg.Services))
		for svc := range cfg.Services {
			services = append(services, svc)
		}
		slices.Sort(services)
		for _, svc := range services {
			if _, err := ResolveSource(ctx, sources, id, svc, cfg.Environment, "", cfg.Kind); err != nil {
				continue
			}
			entries = append(entries, CatalogEntry{
				Source:       id,
				Kind:         cfg.Kind,
				Service:      svc,
				Environment:  cfg.Environment,
				Readiness:    "not_probed",
				Capabilities: capabilities(cfg),
			})
		}
	}
	status := StatusOK
	if len(entries) == 0 {
		status = StatusEmpty
	}
	return Catalog{Status: status, Entries: entries}, nil
}

func (s *Service) DetectionFloors(ctx context.Context, q Query) (map[string]float64, error) {
	sources, err := s.sourcesLoader(ctx)
	if err != nil {
		return nil, err
	}
	source, err := ResolveSource(ctx, sources, q.Source, q.Service, q.Environment, q.Instance, KindPrometheus)
	if err != nil {
		return nil, err
	}
	return maps.Clone(source.DetectionFloors), nil
}

func (s *Service) DiscoverMetrics(ctx context.Context, req MetricDiscoverRequest) (MetricDiscoverResult, error) {
	sources, err := s.sourcesLoader(ctx)
	if err != nil {
		return MetricDiscoverResult{Status: StatusFailed}, err
	}
	src, err := ResolveSource(ctx, sources, req.Query.Source, req.Query.Service, req.Query.Environment, req.Query.Instance, KindPrometheus)
	if err != nil {
		return MetricDiscoverResult{Status: StatusFailed}, err
	}
	cacheKey := CacheKey(ctx, "discover_metrics", src, req)
	if cached, ok := s.cache.Get(cacheKey); ok {
		if result, ok := cached.(MetricDiscoverResult); ok {
			return result, nil
		}
	}
	provider, err := s.providerFor(src.Kind)
	if err != nil {
		return MetricDiscoverResult{Status: StatusFailed}, err
	}
	result, err := provider.DiscoverMetrics(ctx, src, req)
	if err != nil {
		return MetricDiscoverResult{Status: StatusFailed}, err
	}
	result.Quality.SourceID = req.Query.Source
	result.Quality.QueryDigest = QueryDigest(req)
	s.cache.Set(cacheKey, result)
	return result, nil
}

func (s *Service) QueryMetrics(ctx context.Context, query Query) (MetricDataset, error) {
	results, err := s.QueryMetricBatch(ctx, []Query{query})
	if err != nil {
		return MetricDataset{Status: StatusFailed}, err
	}
	return results[0], nil
}

func (s *Service) QueryAlerts(ctx context.Context, req AlertsRequest) (AlertDataset, error) {
	if s.alertsQuerier == nil {
		return AlertDataset{Status: StatusFailed}, fmt.Errorf("alerts querier is not registered")
	}
	source := SourceConfig{URL: s.promURL(ctx)}
	if req.Source != "" {
		sources, err := s.sourcesLoader(ctx)
		if err != nil {
			return AlertDataset{Status: StatusFailed}, err
		}
		src := sources[req.Source]
		if src.Kind != KindPrometheus || src.ServiceLabel == "" || src.EnvironmentLabel == "" || src.ServiceLabel == src.EnvironmentLabel {
			return AlertDataset{Status: StatusFailed}, fmt.Errorf("invalid alert source or scope")
		}
		normalized, err := NormalizeLabelMap(req.MatchLabels, MaxAlertMatchLabels)
		if err != nil || len(normalized) != len(req.MatchLabels) {
			return AlertDataset{Status: StatusFailed}, fmt.Errorf("invalid alert scope filters")
		}
		req.MatchLabels = normalized
		source, err = ResolveSource(ctx, sources, req.Source, req.MatchLabels[src.ServiceLabel], req.MatchLabels[src.EnvironmentLabel], "", KindPrometheus)
		if err != nil {
			return AlertDataset{Status: StatusFailed}, err
		}
	}
	dataset, err := s.alertsQuerier.QueryAlerts(ctx, source, req)
	if err != nil {
		return AlertDataset{Status: StatusFailed, Error: err.Error()}, err
	}
	dataset.Quality.SourceID = req.Source
	dataset.Quality.QueryDigest = QueryDigest(req)
	return dataset, nil
}

func (s *Service) SearchLogs(ctx context.Context, query Query, raw bool) (LogDataset, error) {
	return s.searchLogs(ctx, query, raw, false)
}

func (s *Service) searchLogs(ctx context.Context, query Query, raw, changes bool) (LogDataset, error) {
	sources, err := s.sourcesLoader(ctx)
	if err != nil {
		return LogDataset{Status: StatusFailed}, err
	}
	window, err := ValidateRange(query.Start, query.End, &query.Limit, query.Keyword, query.Operation)
	if err != nil {
		return LogDataset{Status: StatusFailed}, err
	}
	src, err := ResolveSource(ctx, sources, query.Source, query.Service, query.Environment, query.Instance, KindLoki)
	if err != nil {
		return LogDataset{Status: StatusFailed}, err
	}
	if changes && !src.ChangeEvents {
		return LogDataset{Status: StatusUnavailable}, nil
	}
	provider, err := s.providerFor(src.Kind)
	if err != nil {
		return LogDataset{Status: StatusFailed}, err
	}
	dataset, err := provider.SearchLogs(ctx, src, query, window, raw)
	if err != nil {
		return LogDataset{Status: StatusFailed}, err
	}
	if dataset.Quality.Truncated {
		dataset.Status = StatusPartial
	}
	dataset.Quality.SourceID = query.Source
	dataset.Quality.WindowStart = window.Start
	dataset.Quality.WindowEnd = window.End
	dataset.Quality.QueryDigest = QueryDigest(query)
	return dataset, nil
}

func (s *Service) SearchTraces(ctx context.Context, query Query) (TraceDataset, error) {
	sources, err := s.sourcesLoader(ctx)
	if err != nil {
		return TraceDataset{Status: StatusFailed}, err
	}
	window, err := ValidateRange(query.Start, query.End, &query.Limit, query.Keyword, query.Operation)
	if err != nil {
		return TraceDataset{Status: StatusFailed}, err
	}
	src, err := ResolveSource(ctx, sources, query.Source, query.Service, query.Environment, query.Instance, KindTempo)
	if err != nil {
		return TraceDataset{Status: StatusFailed}, err
	}
	provider, err := s.providerFor(src.Kind)
	if err != nil {
		return TraceDataset{Status: StatusFailed}, err
	}
	dataset, err := provider.SearchTraces(ctx, src, query, window)
	if err != nil {
		return TraceDataset{Status: StatusFailed}, err
	}
	if dataset.Quality.Truncated {
		dataset.Status = StatusPartial
	}
	dataset.Quality.SourceID = query.Source
	dataset.Quality.WindowStart = window.Start
	dataset.Quality.WindowEnd = window.End
	dataset.Quality.QueryDigest = QueryDigest(query)
	return dataset, nil
}

func (s *Service) GetDependencies(ctx context.Context, req DependencyRequest) (DependencyGraph, error) {
	sources, err := s.sourcesLoader(ctx)
	if err != nil {
		return DependencyGraph{Status: StatusFailed}, err
	}
	window, err := ValidateRange(req.Start, req.End, &req.Limit, "", "")
	if err != nil {
		return DependencyGraph{Status: StatusFailed}, err
	}
	src, err := ResolveSource(ctx, sources, req.Source, req.Service, req.Environment, "", KindTempo)
	if err != nil {
		return DependencyGraph{Status: StatusFailed}, err
	}
	cacheKey := CacheKey(ctx, "get_dependencies", src, req)
	if cached, ok := s.cache.Get(cacheKey); ok {
		if graph, ok := cached.(DependencyGraph); ok {
			return graph, nil
		}
	}
	provider, err := s.providerFor(src.Kind)
	if err != nil {
		return DependencyGraph{Status: StatusFailed}, err
	}
	graph, err := provider.GetDependencies(ctx, src, req, window)
	if err != nil {
		return DependencyGraph{Status: StatusFailed}, err
	}
	graph.Service = req.Service
	graph.Window = window
	graph.Quality.SourceID = req.Source
	graph.Quality.WindowStart = window.Start
	graph.Quality.WindowEnd = window.End
	graph.Quality.QueryDigest = QueryDigest(req)
	s.cache.Set(cacheKey, graph)
	return graph, nil
}

func (s *Service) ReadReference(ctx context.Context, req ReadReferenceRequest) (ReadReferenceResult, error) {
	sources, err := s.sourcesLoader(ctx)
	if err != nil {
		return ReadReferenceResult{Status: StatusFailed}, err
	}
	loc, src, err := OpenLocator(ctx, sources, req.Reference)
	if err != nil {
		return ReadReferenceResult{Status: StatusFailed}, err
	}
	if req.ContextSeconds < 0 || req.ContextSeconds > 60 || (loc.Kind == KindLoki && loc.Snapshot != "") {
		return ReadReferenceResult{Status: StatusFailed}, fmt.Errorf("invalid evidence read or context")
	}
	if loc.Kind == KindLoki {
		start, _ := time.Parse(time.RFC3339Nano, loc.Query.Start)
		end, _ := time.Parse(time.RFC3339Nano, loc.Query.End)
		loc.Query.Start = start.Add(-time.Duration(req.ContextSeconds) * time.Second).Format(time.RFC3339Nano)
		loc.Query.End = end.Add(time.Duration(req.ContextSeconds) * time.Second).Format(time.RFC3339Nano)
		loc.Query.Limit = 100
		dataset, err := s.SearchLogs(ctx, loc.Query, true)
		if err != nil {
			return ReadReferenceResult{Kind: KindLoki, Status: StatusFailed}, err
		}
		return ReadReferenceResult{
			Kind:     KindLoki,
			Status:   dataset.Status,
			Quality:  dataset.Quality,
			Metadata: dataset.Metadata,
			Records:  dataset.Entries,
		}, nil
	}
	if loc.Kind != KindTempo || loc.TraceID == "" || src.Permission == "" {
		return ReadReferenceResult{Status: StatusFailed}, fmt.Errorf("full trace requires explicit source-wide permission")
	}
	pageRunes := req.PageRunes
	if pageRunes == 0 {
		pageRunes = 512
	}
	if pageRunes < 64 || pageRunes > 2048 {
		return ReadReferenceResult{Status: StatusFailed}, fmt.Errorf("page_runes must be between 64 and 2048")
	}
	provider, err := s.providerFor(src.Kind)
	if err != nil {
		return ReadReferenceResult{Kind: KindTempo, Status: StatusFailed}, err
	}
	trace, err := provider.ReadTrace(ctx, src, loc)
	if err != nil {
		return ReadReferenceResult{Kind: KindTempo, Status: StatusFailed}, err
	}
	if len(trace) == 0 {
		return ReadReferenceResult{Kind: KindTempo, Status: StatusFailed}, fmt.Errorf("trace backend returned no trace payload")
	}
	return PageRedactedTrace(ctx, src, loc, trace, pageRunes)
}

func PageRedactedTrace(ctx context.Context, src SourceConfig, loc Locator, trace map[string]any, size int) (ReadReferenceResult, error) {
	if size == 0 {
		size = 512
	}
	if size < 64 || size > 2048 {
		return ReadReferenceResult{Status: StatusFailed}, fmt.Errorf("page_runes must be between 64 and 2048")
	}
	data := evidence.SanitizeUntrustedValue(redaction.RedactToolPayload(trace))
	b, err := json.Marshal(data)
	if err != nil {
		return ReadReferenceResult{Status: StatusFailed}, err
	}
	digest := sha256.Sum256(b)
	snapshot := hex.EncodeToString(digest[:])
	if loc.Snapshot != "" && loc.Snapshot != snapshot {
		return ReadReferenceResult{Status: StatusFailed}, fmt.Errorf("trace changed; restart from original trace reference")
	}
	text := []rune(string(b))
	if loc.Offset < 0 || loc.Offset >= len(text) {
		return ReadReferenceResult{Status: StatusFailed}, fmt.Errorf("invalid trace page offset")
	}
	start := loc.Offset
	end := min(len(text), start+size)
	loc.Snapshot = snapshot
	retry, err := SealLocator(ctx, src, loc)
	if err != nil {
		return ReadReferenceResult{Status: StatusFailed}, err
	}
	next := ""
	if end < len(text) {
		loc.Offset = end
		next, err = SealLocator(ctx, src, loc)
		if err != nil {
			return ReadReferenceResult{Status: StatusFailed}, err
		}
	}
	meta := map[string]any{
		"scope":               loc.Query,
		"backend":             src.Kind,
		"trace_id":            loc.TraceID,
		"query_status":        "success",
		"representation":      "redacted_canonical_json_fragment",
		"offset_runes":        start,
		"end_runes":           end,
		"total_runes":         len(text),
		"returned":            end - start,
		"truncated":           end < len(text),
		"sampling":            "unknown",
		"missing_spans":       "unknown",
		"next_cursor":         next,
		"retry_cursor":        retry,
		"backend_byte_budget": DefaultTraceMaxBytes,
	}
	return ReadReferenceResult{
		Kind:     KindTempo,
		Status:   StatusOK,
		Quality:  DataQuality{SampleCount: end - start, Truncated: end < len(text), SourceID: loc.Query.Source},
		Metadata: meta,
		Records:  string(text[start:end]),
	}, nil
}
