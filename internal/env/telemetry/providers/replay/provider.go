package replay

import (
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Thadopz/telltale/internal/env/telemetry"
)

// Manifest maps anonymous case IDs to local offline dataset files without
// exposing raw paths or fault labels in any response or error message.
type Manifest struct {
	Cases map[string]CaseEntry `json:"cases"`
}

type CaseEntry struct {
	MetricsFile  string   `json:"metrics_file,omitempty"`
	LogsFile     string   `json:"logs_file,omitempty"`
	TracesFile   string   `json:"traces_file,omitempty"`
	Services     []string `json:"services,omitempty"`
	DurationUnit string   `json:"duration_unit,omitempty"`
}

type Provider struct{}

func New() *Provider {
	return &Provider{}
}

func (p *Provider) Kind() telemetry.SourceKind {
	return telemetry.KindReplay
}

func loadCase(source telemetry.SourceConfig, caseID string) (string, CaseEntry, error) {
	manifestPath := filepath.Clean(source.ManifestPath)
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return "", CaseEntry{}, fmt.Errorf("replay manifest unavailable")
	}
	var manifest Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return "", CaseEntry{}, fmt.Errorf("invalid replay manifest")
	}
	if len(manifest.Cases) == 0 {
		return "", CaseEntry{}, fmt.Errorf("replay manifest has no cases")
	}
	if strings.TrimSpace(caseID) == "" {
		if len(manifest.Cases) == 1 {
			for id := range manifest.Cases {
				caseID = id
			}
		} else {
			return "", CaseEntry{}, fmt.Errorf("case_id is required for multi-case replay source")
		}
	}
	entry, ok := manifest.Cases[caseID]
	if !ok {
		return "", CaseEntry{}, fmt.Errorf("replay case %q unavailable", caseID)
	}
	root := strings.TrimSpace(source.RootDir)
	if root == "" {
		root = filepath.Dir(manifestPath)
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", CaseEntry{}, fmt.Errorf("invalid replay root")
	}
	return rootAbs, entry, nil
}

func resolveSafeFile(rootAbs string, rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", fmt.Errorf("replay dataset file not configured")
	}
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("replay dataset path must be relative")
	}
	joined := filepath.Clean(filepath.Join(rootAbs, rel))
	resolvedRoot, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return "", fmt.Errorf("replay root unavailable")
	}
	resolvedFile, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return "", fmt.Errorf("replay dataset file unavailable")
	}
	relCheck, err := filepath.Rel(resolvedRoot, resolvedFile)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) || filepath.IsAbs(relCheck) {
		return "", fmt.Errorf("replay dataset path escapes root directory")
	}
	return resolvedFile, nil
}

func (p *Provider) DiscoverMetrics(ctx context.Context, source telemetry.SourceConfig, req telemetry.MetricDiscoverRequest) (telemetry.MetricDiscoverResult, error) {
	q := req.Query
	window, err := telemetry.ValidateRange(q.Start, q.End, &q.Limit, q.Keyword, q.Operation)
	if err != nil {
		return telemetry.MetricDiscoverResult{Status: telemetry.StatusFailed}, err
	}
	root, entry, err := loadCase(source, q.CaseID)
	if err != nil {
		return telemetry.MetricDiscoverResult{Status: telemetry.StatusFailed}, err
	}
	metricsPath, err := resolveSafeFile(root, entry.MetricsFile)
	if err != nil {
		return telemetry.MetricDiscoverResult{Status: telemetry.StatusFailed}, err
	}
	f, err := os.Open(metricsPath)
	if err != nil {
		return telemetry.MetricDiscoverResult{Status: telemetry.StatusFailed}, fmt.Errorf("replay metrics dataset unavailable")
	}
	defer f.Close()

	reader := csv.NewReader(f)
	header, err := reader.Read()
	if err != nil {
		return telemetry.MetricDiscoverResult{Status: telemetry.StatusFailed}, fmt.Errorf("invalid replay metrics header")
	}

	found := map[string]struct{}{}
	switch req.Mode {
	case "names":
		for _, col := range header {
			col = strings.TrimSpace(col)
			if col == "" || col == "time" || col == "timestamp" {
				continue
			}
			owner, metricName := metricOwner(entry, col)
			if owner == q.Service {
				if q.Metric == "" || q.Metric == metricName {
					found[metricName] = struct{}{}
				}
			}
		}
	case "labels":
		found["service"] = struct{}{}
		found["environment"] = struct{}{}
	case "values":
		switch req.Label {
		case "service":
			found[q.Service] = struct{}{}
		case "environment":
			found[q.Environment] = struct{}{}
		default:
			return telemetry.MetricDiscoverResult{Status: telemetry.StatusEmpty}, nil
		}
	default:
		return telemetry.MetricDiscoverResult{Status: telemetry.StatusFailed}, fmt.Errorf("mode must be names, labels or values")
	}

	records := make([]string, 0, len(found))
	for item := range found {
		records = append(records, item)
	}
	slices.Sort(records)
	truncated := len(records) > q.Limit
	records = records[:min(len(records), q.Limit)]
	status := telemetry.StatusOK
	if len(records) == 0 {
		status = telemetry.StatusEmpty
	}
	return telemetry.MetricDiscoverResult{
		Status: status,
		Quality: telemetry.DataQuality{
			SampleCount: len(records),
			Truncated:   truncated,
			WindowStart: window.Start,
			WindowEnd:   window.End,
		},
		Metadata: map[string]any{
			"backend":        "replay",
			"case_id":        q.CaseID,
			"representation": "metadata_" + req.Mode,
			"returned":       len(records),
			"truncated":      truncated,
		},
		Records: records,
	}, nil
}

func (p *Provider) QueryMetrics(ctx context.Context, source telemetry.SourceConfig, q telemetry.Query, window telemetry.TimeRange) (telemetry.MetricDataset, error) {
	result, err := p.QueryMetricBatch(ctx, source, []telemetry.Query{q}, window)
	if err != nil {
		return telemetry.MetricDataset{Status: telemetry.StatusFailed}, err
	}
	return result[0], nil
}

// 清单列出全部服务，按最长前缀区分名称含下划线的服务。
func metricOwner(entry CaseEntry, column string) (string, string) {
	owner := ""
	for _, name := range entry.Services {
		if len(name) > len(owner) && strings.HasPrefix(column, name+"_") {
			owner = name
		}
	}
	if owner == "" {
		return "", ""
	}
	return owner, strings.TrimPrefix(column, owner+"_")
}

func (p *Provider) QueryMetricBatch(ctx context.Context, source telemetry.SourceConfig, queries []telemetry.Query, window telemetry.TimeRange) ([]telemetry.MetricDataset, error) {
	if len(queries) == 0 || len(queries) > telemetry.MaxBatchMetrics {
		return nil, fmt.Errorf("invalid replay batch size")
	}
	q := queries[0]
	root, entry, err := loadCase(source, q.CaseID)
	if err != nil {
		return nil, err
	}
	if len(entry.Services) == 0 {
		return nil, fmt.Errorf("replay manifest requires a complete service list")
	}
	requested := make(map[[2]string]int)
	for i, query := range queries {
		if query.Metric == "" || query.StepSeconds < 0 || query.StepSeconds > 86400 ||
			query.CaseID != q.CaseID || query.StepSeconds != q.StepSeconds ||
			len(query.Labels) != 0 || query.Instance != "" {
			return nil, fmt.Errorf("invalid or unsupported replay metric filter")
		}
		key := [2]string{query.Service, query.Metric}
		if _, exists := requested[key]; exists {
			return nil, fmt.Errorf("duplicate replay metric")
		}
		requested[key] = i
	}
	results := make([]telemetry.MetricDataset, len(queries))
	for i := range results {
		results[i].Status = telemetry.StatusUnavailable
	}
	if entry.MetricsFile == "" {
		return results, nil
	}
	metricsPath, err := resolveSafeFile(root, entry.MetricsFile)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(metricsPath)
	if err != nil {
		return nil, fmt.Errorf("replay metrics dataset unavailable")
	}
	defer f.Close()

	reader := csv.NewReader(f)
	header, err := reader.Read()
	if err != nil {
		return nil, fmt.Errorf("invalid replay metrics header")
	}
	timeIdx := -1
	targetCols := map[int]int{}
	for idx, rawCol := range header {
		col := strings.TrimSpace(rawCol)
		if col == "time" || col == "timestamp" {
			timeIdx = idx
			continue
		}
		service, metric := metricOwner(entry, col)
		key := [2]string{service, metric}
		if i, ok := requested[key]; ok {
			targetCols[idx] = i
			delete(requested, key)
		}
	}
	if timeIdx < 0 {
		return nil, fmt.Errorf("replay metrics dataset missing time column")
	}
	if len(targetCols) == 0 {
		return results, nil
	}

	colOrder := make([]int, 0, len(targetCols))
	for idx := range targetCols {
		colOrder = append(colOrder, idx)
	}
	slices.Sort(colOrder)

	seriesByCol := make(map[int][]telemetry.MetricPoint, len(colOrder))
	totalRows := 0
	step := time.Duration(q.StepSeconds) * time.Second
	var lastEmitted time.Time
	var intervalSum time.Duration
	var intervalCount int
	var prevTS time.Time

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		record, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil || timeIdx >= len(record) {
			return nil, fmt.Errorf("malformed replay metrics row")
		}
		ts, err := parseTimestamp(record[timeIdx])
		if err != nil {
			return nil, fmt.Errorf("invalid replay metric timestamp")
		}
		if ts.Before(window.Start) || ts.After(window.End) {
			continue
		}
		if !prevTS.IsZero() && !ts.After(prevTS) {
			return nil, fmt.Errorf("replay metric timestamps must increase")
		}
		if !prevTS.IsZero() && ts.After(prevTS) {
			intervalSum += ts.Sub(prevTS)
			intervalCount++
		}
		prevTS = ts
		if step > 0 && !lastEmitted.IsZero() && ts.Sub(lastEmitted) < step {
			continue
		}
		lastEmitted = ts
		totalRows++
		if totalRows > 2000 {
			return nil, fmt.Errorf("replay exceeds 2000 points per metric, increase step_seconds")
		}
		for _, idx := range colOrder {
			if idx >= len(record) || strings.TrimSpace(record[idx]) == "" {
				continue
			}
			val, err := strconv.ParseFloat(strings.TrimSpace(record[idx]), 64)
			if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
				continue
			}
			seriesByCol[idx] = append(seriesByCol[idx], telemetry.MetricPoint{
				Timestamp: ts.UTC(),
				Value:     val,
			})
		}
	}

	sampleInterval := q.StepSeconds
	if sampleInterval <= 0 && intervalCount > 0 {
		sampleInterval = max(1, int((intervalSum / time.Duration(intervalCount)).Seconds()))
	}
	for idx, i := range targetCols {
		query := queries[i]
		pts := seriesByCol[idx]
		if len(pts) == 0 {
			results[i].Quality.MissingRatio = 1
			continue
		}
		expected := totalRows
		if sampleInterval > 0 {
			expected = max(expected, int(window.End.Sub(window.Start)/time.Second)/sampleInterval+1)
		}
		status := telemetry.StatusOK
		if len(pts) < expected {
			status = telemetry.StatusPartial
		}
		results[i] = telemetry.MetricDataset{
			Status: status,
			Quality: telemetry.DataQuality{
				SampleCount:           len(pts),
				MissingRatio:          float64(expected-len(pts)) / float64(expected),
				WindowStart:           window.Start,
				WindowEnd:             window.End,
				MetricType:            telemetry.MetricTypeGauge,
				SampleIntervalSeconds: sampleInterval,
			},
			Metadata: map[string]any{
				"backend":  "replay",
				"case_id":  q.CaseID,
				"service":  query.Service,
				"metric":   query.Metric,
				"returned": 1,
			},
			Series: []telemetry.MetricSeries{{
				Metric: map[string]string{
					"__name__":    query.Metric,
					"service":     query.Service,
					"environment": query.Environment,
				},
				Points: pts,
			}},
		}
	}
	return results, nil
}

func (p *Provider) SearchLogs(ctx context.Context, source telemetry.SourceConfig, q telemetry.Query, window telemetry.TimeRange, raw bool) (telemetry.LogDataset, error) {
	root, entry, err := loadCase(source, q.CaseID)
	if err != nil {
		return telemetry.LogDataset{Status: telemetry.StatusFailed}, err
	}
	if strings.TrimSpace(entry.LogsFile) == "" {
		return telemetry.LogDataset{
			Status: telemetry.StatusUnavailable,
			Quality: telemetry.DataQuality{
				WindowStart: window.Start,
				WindowEnd:   window.End,
			},
			Metadata: map[string]any{"backend": "replay", "case_id": q.CaseID},
		}, nil
	}
	logsPath, err := resolveSafeFile(root, entry.LogsFile)
	if err != nil {
		return telemetry.LogDataset{Status: telemetry.StatusFailed}, err
	}
	f, err := os.Open(logsPath)
	if err != nil {
		return telemetry.LogDataset{Status: telemetry.StatusFailed}, fmt.Errorf("replay logs dataset unavailable")
	}
	defer f.Close()

	reader := csv.NewReader(f)
	header, err := reader.Read()
	if err != nil {
		return telemetry.LogDataset{Status: telemetry.StatusFailed}, fmt.Errorf("invalid replay logs header")
	}
	tsIdx, svcIdx, msgIdx := -1, -1, -1
	for i, col := range header {
		switch strings.ToLower(strings.TrimSpace(col)) {
		case "time", "timestamp":
			tsIdx = i
		case "service", "container_name", "service_name":
			svcIdx = i
		case "message", "line", "log":
			msgIdx = i
		}
	}
	if tsIdx < 0 || msgIdx < 0 || svcIdx < 0 {
		return telemetry.LogDataset{Status: telemetry.StatusFailed}, fmt.Errorf("replay logs dataset missing required columns")
	}

	if len(q.Labels) > 0 || q.Instance != "" {
		return telemetry.LogDataset{}, fmt.Errorf("unsupported replay log filter")
	}
	var cursor telemetry.Locator
	if q.Cursor != "" {
		cursor, _, err = telemetry.OpenLocator(ctx, map[string]telemetry.SourceConfig{q.Source: source}, q.Cursor)
		q.Cursor = ""
		if q.Limit > cursor.Query.Limit {
			return telemetry.LogDataset{}, fmt.Errorf("cursor page limit may only decrease")
		}
		cursor.Query.Limit = q.Limit
		if err != nil || cursor.Kind != telemetry.KindLoki || cursor.Snapshot == "" ||
			telemetry.QueryDigest(cursor.Query) != telemetry.QueryDigest(q) {
			return telemetry.LogDataset{}, fmt.Errorf("invalid replay log cursor or changed scope")
		}
	}
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	matched := 0
	entries := []telemetry.LogEntry{}
	truncated := false
	for {
		if err := ctx.Err(); err != nil {
			return telemetry.LogDataset{Status: telemetry.StatusFailed}, err
		}
		record, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil || tsIdx >= len(record) || msgIdx >= len(record) {
			return telemetry.LogDataset{}, fmt.Errorf("invalid replay log record")
		}
		ts, err := parseTimestamp(record[tsIdx])
		if err != nil {
			return telemetry.LogDataset{}, fmt.Errorf("invalid replay log timestamp")
		}
		if ts.Before(window.Start) || ts.After(window.End) {
			continue
		}
		if strings.TrimSpace(record[svcIdx]) != q.Service {
			continue
		}
		line := record[msgIdx]
		if q.Keyword != "" && !strings.Contains(line, q.Keyword) {
			continue
		}
		if err := encoder.Encode(record); err != nil {
			return telemetry.LogDataset{}, err
		}
		matched++
		if matched <= cursor.Offset {
			continue
		}
		if len(entries) >= q.Limit {
			truncated = true
			continue
		}
		snippet := telemetry.BoundedText(line, 256)
		if raw {
			snippet = line
		}
		entries = append(entries, telemetry.LogEntry{
			Timestamp: strconv.FormatInt(ts.UnixNano(), 10),
			Labels: map[string]string{
				"service":     q.Service,
				"environment": q.Environment,
			},
			Snippet: snippet,
		})
	}
	snapshot := fmt.Sprintf("%x", hash.Sum(nil))
	if cursor.Snapshot != "" && cursor.Snapshot != snapshot {
		return telemetry.LogDataset{}, fmt.Errorf("replay logs changed, restart query")
	}
	status := telemetry.StatusOK
	var next string
	if truncated {
		status = telemetry.StatusPartial
		next, err = telemetry.SealLocator(ctx, source, telemetry.Locator{
			Kind: telemetry.KindLoki, Query: q, Snapshot: snapshot, Offset: cursor.Offset + len(entries),
		})
		if err != nil {
			return telemetry.LogDataset{}, err
		}
	} else if len(entries) == 0 {
		status = telemetry.StatusEmpty
	}
	return telemetry.LogDataset{
		NextCursor: next,
		Status:     status,
		Quality: telemetry.DataQuality{
			SampleCount: len(entries),
			Truncated:   truncated,
			WindowStart: window.Start,
			WindowEnd:   window.End,
		},
		Metadata: map[string]any{
			"backend":     "replay",
			"case_id":     q.CaseID,
			"returned":    len(entries),
			"next_cursor": next,
			"truncated":   truncated,
		},
		Entries: entries,
	}, nil
}

func (p *Provider) SearchTraces(ctx context.Context, source telemetry.SourceConfig, q telemetry.Query, window telemetry.TimeRange) (telemetry.TraceDataset, error) {
	if q.Instance != "" || len(q.Labels) != 0 || (q.Status != "" && q.Status != "ok" && q.Status != "error") {
		return telemetry.TraceDataset{}, fmt.Errorf("unsupported replay trace filter")
	}
	spans, err := loadReplaySpans(ctx, source, q.CaseID, window)
	if err != nil {
		return telemetry.TraceDataset{Status: telemetry.StatusFailed}, err
	}
	if spans == nil {
		return telemetry.TraceDataset{Status: telemetry.StatusUnavailable}, nil
	}
	traces := []map[string]any{}
	truncated := false
	for _, sp := range spans {
		if sp.service != q.Service {
			continue
		}
		if q.Operation != "" && sp.operation != q.Operation {
			continue
		}
		if q.Status == "error" && !sp.isError {
			continue
		}
		if q.Status == "ok" && sp.isError {
			continue
		}
		if q.MinDurationMS > 0 && sp.durationMS < float64(q.MinDurationMS) {
			continue
		}
		if q.MaxDurationMS > 0 && sp.durationMS > float64(q.MaxDurationMS) {
			continue
		}
		if len(traces) >= q.Limit {
			truncated = true
			break
		}
		row := map[string]any{
			"traceID":         sp.traceID,
			"spanID":          sp.spanID,
			"parentSpanID":    sp.parentSpanID,
			"rootServiceName": sp.service,
			"rootTraceName":   sp.operation,
			"durationMs":      sp.durationMS,
			"error":           sp.isError,
		}
		if source.Permission != "" {
			ref, err := telemetry.SealLocator(ctx, source, telemetry.Locator{
				Kind: telemetry.KindTempo, Query: q, TraceID: sp.traceID,
			})
			if err != nil {
				return telemetry.TraceDataset{}, err
			}
			row["evidence_ref"] = ref
		}
		traces = append(traces, row)
	}
	status := telemetry.StatusOK
	if truncated {
		status = telemetry.StatusPartial
	} else if len(traces) == 0 {
		status = telemetry.StatusEmpty
	}
	return telemetry.TraceDataset{
		Status: status,
		Quality: telemetry.DataQuality{
			SampleCount: len(traces),
			Truncated:   truncated,
			WindowStart: window.Start,
			WindowEnd:   window.End,
		},
		Metadata: map[string]any{
			"backend":  "replay",
			"case_id":  q.CaseID,
			"returned": len(traces),
		},
		Traces: traces,
	}, nil
}

func (p *Provider) ReadTrace(ctx context.Context, source telemetry.SourceConfig, loc telemetry.Locator) (map[string]any, error) {
	window, err := telemetry.ValidateRange(loc.Query.Start, loc.Query.End, nil, "", "")
	if err != nil {
		return nil, err
	}
	spans, err := loadReplaySpans(ctx, source, loc.Query.CaseID, window)
	if err != nil {
		return nil, err
	}
	var rows []map[string]any
	found := false
	for _, sp := range spans {
		if sp.traceID != loc.TraceID {
			continue
		}
		found = found || sp.service == loc.Query.Service
		rows = append(rows, map[string]any{
			"spanID": sp.spanID, "parentSpanID": sp.parentSpanID,
			"service": sp.service, "operation": sp.operation,
			"start": sp.start, "durationMs": sp.durationMS, "error": sp.isError,
		})
	}
	if !found {
		return nil, fmt.Errorf("trace unavailable in replay window")
	}
	return map[string]any{"traceID": loc.TraceID, "spans": rows}, nil
}

func (p *Provider) GetDependencies(ctx context.Context, source telemetry.SourceConfig, req telemetry.DependencyRequest, window telemetry.TimeRange) (telemetry.DependencyGraph, error) {
	spans, err := loadReplaySpans(ctx, source, req.CaseID, window)
	if err != nil {
		return telemetry.DependencyGraph{Status: telemetry.StatusFailed}, err
	}
	if spans == nil {
		return telemetry.DependencyGraph{Status: telemetry.StatusUnavailable}, nil
	}
	bySpanID := make(map[[2]string]*replaySpan, len(spans))
	children := make(map[[2]string]int)
	for i := range spans {
		sp := &spans[i]
		if sp.traceID == "" || sp.spanID == "" {
			continue
		}
		id := [2]string{sp.traceID, sp.spanID}
		if _, exists := bySpanID[id]; exists {
			bySpanID[id] = nil
		} else {
			bySpanID[id] = sp
		}
		children[[2]string{sp.traceID, sp.parentSpanID}]++
	}
	type aggKey struct {
		caller string
		callee string
	}
	type aggVal struct {
		calls     int
		errors    int
		latencies []float64
		callers   []float64
		gaps      []float64
	}
	agg := map[aggKey]*aggVal{}
	filtered := false
	for _, sp := range spans {
		if sp.parentSpanID == "" {
			continue
		}
		parentID := [2]string{sp.traceID, sp.parentSpanID}
		parent := bySpanID[parentID]
		if parent == nil || bySpanID[[2]string{sp.traceID, sp.spanID}] == nil ||
			parent.service == "" || sp.service == "" || parent.service == sp.service {
			continue
		}
		if req.Service != "" && parent.service != req.Service && sp.service != req.Service {
			continue
		}
		if source.Permission == "" {
			peer := parent.service
			if peer == req.Service {
				peer = sp.service
			}
			if _, err := telemetry.ResolveSource(ctx, map[string]telemetry.SourceConfig{req.Source: source},
				req.Source, peer, req.Environment, "", telemetry.KindTempo); err != nil {
				filtered = true
				continue
			}
		}
		key := aggKey{caller: parent.service, callee: sp.service}
		v, ok := agg[key]
		if !ok {
			v = &aggVal{}
			agg[key] = v
		}
		v.calls++
		if sp.isError {
			v.errors++
		}
		v.latencies = append(v.latencies, sp.durationMS)
		// 只用同方法、唯一子调用且时间嵌套的父 span 估算调用方耗时。
		offset := float64(sp.start.Sub(parent.start)) / float64(time.Millisecond)
		gap := parent.durationMS - sp.durationMS
		if children[parentID] == 1 && sp.method != "" && sp.method == parent.method &&
			offset >= 0 && offset <= gap+1e-9 {
			v.callers = append(v.callers, parent.durationMS)
			v.gaps = append(v.gaps, max(0, gap))
		}
	}
	edges := make([]telemetry.DependencyEdge, 0, len(agg))
	for key, v := range agg {
		slices.Sort(v.latencies)
		edges = append(edges, telemetry.DependencyEdge{
			Caller:       key.caller,
			Callee:       key.callee,
			CallCount:    v.calls,
			ErrorCount:   v.errors,
			P50LatencyMS: slicePercentile(v.latencies, 0.50),
			P95LatencyMS: slicePercentile(v.latencies, 0.95),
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
	truncated := req.Limit > 0 && len(edges) > req.Limit
	if truncated {
		status = telemetry.StatusPartial
		edges = edges[:req.Limit]
	} else if len(edges) == 0 {
		status = telemetry.StatusEmpty
	}
	if filtered {
		status = telemetry.StatusPartial
		truncated = true
	}
	var timings []EdgeTiming
	for _, edge := range edges {
		v := agg[aggKey{edge.Caller, edge.Callee}]
		if len(v.callers) == 0 {
			continue
		}
		slices.Sort(v.callers)
		slices.Sort(v.gaps)
		timings = append(timings, EdgeTiming{
			Caller:      edge.Caller,
			Callee:      edge.Callee,
			Pairs:       len(v.callers),
			CallerP95MS: slicePercentile(v.callers, 0.95),
			GapP50MS:    slicePercentile(v.gaps, 0.50),
			GapP95MS:    slicePercentile(v.gaps, 0.95),
		})
	}
	return telemetry.DependencyGraph{
		Status: status,
		Quality: telemetry.DataQuality{
			SampleCount: len(edges),
			Truncated:   truncated,
			WindowStart: window.Start,
			WindowEnd:   window.End,
		},
		Service: req.Service,
		Window:  window,
		Edges:   edges,
		Metadata: map[string]any{
			"backend":        "replay",
			"case_id":        req.CaseID,
			"paired_timings": timings,
		},
	}, nil
}

type EdgeTiming struct {
	Caller      string  `json:"caller"`
	Callee      string  `json:"callee"`
	Pairs       int     `json:"pairs"`
	CallerP95MS float64 `json:"caller_p95_ms"`
	GapP50MS    float64 `json:"gap_p50_ms"`
	GapP95MS    float64 `json:"gap_p95_ms"`
}

type replaySpan struct {
	method       string
	traceID      string
	spanID       string
	parentSpanID string
	service      string
	operation    string
	start        time.Time
	durationMS   float64
	isError      bool
}

func loadReplaySpans(ctx context.Context, source telemetry.SourceConfig, caseID string, window telemetry.TimeRange) ([]replaySpan, error) {
	root, entry, err := loadCase(source, caseID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(entry.TracesFile) == "" {
		return nil, nil
	}
	tracesPath, err := resolveSafeFile(root, entry.TracesFile)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(tracesPath)
	if err != nil {
		return nil, fmt.Errorf("replay traces dataset unavailable")
	}
	defer f.Close()

	reader := csv.NewReader(f)
	header, err := reader.Read()
	if err != nil {
		return nil, fmt.Errorf("invalid replay traces header")
	}
	idx := map[string]int{}
	for i, col := range header {
		idx[strings.ToLower(strings.TrimSpace(col))] = i
	}
	durationColumn, factor := "duration", 0.0
	if _, ok := idx["duration_ms"]; ok {
		durationColumn, factor = "duration_ms", 1
	} else if _, ok := idx["durationms"]; ok {
		durationColumn, factor = "durationms", 1
	} else {
		// RCAEval 的 Jaeger 导出同时包含 startTimeMillis、startTime 和微秒 duration。
		unit := entry.DurationUnit
		_, millis := idx["starttimemillis"]
		_, start := idx["starttime"]
		if unit == "" && millis && start {
			unit = "us"
		}
		factor = map[string]float64{"ns": 1e-6, "us": 1e-3, "ms": 1, "s": 1000}[unit]
		if factor == 0 {
			return nil, fmt.Errorf("replay trace requires duration_unit (ns, us, ms or s)")
		}
	}
	colAt := func(rec []string, names ...string) string {
		for _, n := range names {
			if i, ok := idx[n]; ok && i < len(rec) {
				return strings.TrimSpace(rec[i])
			}
		}
		return ""
	}
	spans := []replaySpan{}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rec, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("invalid replay trace row")
		}
		tsRaw := colAt(rec, "starttime", "start_time", "time", "timestamp")
		ts, err := parseTimestamp(tsRaw)
		if err != nil {
			return nil, fmt.Errorf("invalid replay span timestamp")
		}
		if ts.Before(window.Start) || ts.After(window.End) {
			continue
		}
		duration, err := strconv.ParseFloat(colAt(rec, durationColumn), 64)
		durMS := duration * factor
		if err != nil || durMS < 0 || math.IsInf(durMS, 0) || math.IsNaN(durMS) {
			return nil, fmt.Errorf("invalid replay span duration")
		}
		statusVal := strings.ToLower(colAt(rec, "statuscode", "status", "error"))
		isErr := statusVal == "error" || statusVal == "true" || statusVal == "2"
		spans = append(spans, replaySpan{
			method:       colAt(rec, "methodname", "method_name"),
			traceID:      colAt(rec, "traceid", "trace_id"),
			spanID:       colAt(rec, "spanid", "span_id"),
			parentSpanID: colAt(rec, "parentspanid", "parent_span_id"),
			service:      colAt(rec, "servicename", "service_name", "service"),
			operation:    colAt(rec, "operationname", "operation_name", "operation"),
			start:        ts,
			durationMS:   durMS,
			isError:      isErr,
		})
	}
	return spans, nil
}

func parseTimestamp(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, fmt.Errorf("empty timestamp")
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), nil
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		switch {
		case n > 1e17:
			return time.Unix(0, n).UTC(), nil
		case n > 1e14:
			return time.UnixMicro(n).UTC(), nil
		case n > 1e11:
			return time.UnixMilli(n).UTC(), nil
		default:
			return time.Unix(n, 0).UTC(), nil
		}
	}
	if f, err := strconv.ParseFloat(raw, 64); err == nil {
		sec, frac := math.Modf(f)
		return time.Unix(int64(sec), int64(frac*1e9)).UTC(), nil
	}
	return time.Time{}, fmt.Errorf("unsupported timestamp format")
}

func slicePercentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}
