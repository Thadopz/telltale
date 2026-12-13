package loki

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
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
	return telemetry.KindLoki
}

func (p *Provider) DiscoverMetrics(context.Context, telemetry.SourceConfig, telemetry.MetricDiscoverRequest) (telemetry.MetricDiscoverResult, error) {
	return telemetry.MetricDiscoverResult{Status: telemetry.StatusFailed}, fmt.Errorf("loki provider does not support metric discovery")
}

func (p *Provider) QueryMetrics(context.Context, telemetry.SourceConfig, telemetry.Query, telemetry.TimeRange) (telemetry.MetricDataset, error) {
	return telemetry.MetricDataset{Status: telemetry.StatusFailed}, fmt.Errorf("loki provider does not support metric queries")
}

func (p *Provider) SearchLogs(ctx context.Context, source telemetry.SourceConfig, q telemetry.Query, window telemetry.TimeRange, raw bool) (telemetry.LogDataset, error) {
	if err := telemetry.HasLocatorKey(); err != nil {
		return telemetry.LogDataset{Status: telemetry.StatusFailed}, err
	}
	canonical := q
	canonical.Cursor = ""
	encoded, _ := json.Marshal(canonical)
	offset := 0
	snapshot := ""
	if q.Cursor != "" {
		sources := map[string]telemetry.SourceConfig{q.Source: source}
		loc, _, err := telemetry.OpenLocator(ctx, sources, q.Cursor)
		if err != nil {
			return telemetry.LogDataset{Status: telemetry.StatusFailed}, err
		}
		if q.Limit > loc.Query.Limit {
			return telemetry.LogDataset{Status: telemetry.StatusFailed}, fmt.Errorf("cursor page limit may only decrease")
		}
		loc.Query.Limit = q.Limit
		previous, _ := json.Marshal(loc.Query)
		if loc.Kind != telemetry.KindLoki || loc.Snapshot == "" || string(previous) != string(encoded) {
			return telemetry.LogDataset{Status: telemetry.StatusFailed}, fmt.Errorf("cursor query mismatch")
		}
		offset, snapshot = loc.Offset, loc.Snapshot
	}

	selector, err := telemetry.BuildSelector(source, q.Service, q.Environment, q.Instance, q.Labels)
	if err != nil {
		return telemetry.LogDataset{Status: telemetry.StatusFailed}, err
	}
	logQL := selector
	if q.Keyword != "" {
		logQL += " |= " + strconv.Quote(q.Keyword)
	}

	var result struct {
		Status string `json:"status"`
		Data   struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Stream map[string]string   `json:"stream"`
				Values [][]json.RawMessage `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	values := url.Values{
		"query":     {logQL},
		"start":     {strconv.FormatInt(window.Start.UnixNano(), 10)},
		"end":       {strconv.FormatInt(window.End.UnixNano(), 10)},
		"direction": {"forward"},
		"limit":     {"5000"},
	}
	if err := telemetry.HTTPGetJSON(ctx, source, "/loki/api/v1/query_range", values, &result, telemetry.DefaultMaxResponseBytes); err != nil {
		return telemetry.LogDataset{Status: telemetry.StatusFailed}, err
	}
	if result.Status != "success" || result.Data.ResultType != "streams" {
		return telemetry.LogDataset{Status: telemetry.StatusFailed}, fmt.Errorf("Loki query failed or unsupported result")
	}

	type rawLogRow struct {
		Timestamp string            `json:"timestamp"`
		Labels    map[string]string `json:"labels"`
		Line      string            `json:"line"`
	}
	rows := []rawLogRow{}
	for _, stream := range result.Data.Result {
		for _, pair := range stream.Values {
			var timestamp, line string
			if len(pair) < 2 || json.Unmarshal(pair[0], &timestamp) != nil || json.Unmarshal(pair[1], &line) != nil {
				return telemetry.LogDataset{Status: telemetry.StatusFailed}, fmt.Errorf("invalid Loki log entry")
			}
			if _, err := strconv.ParseInt(timestamp, 10, 64); err != nil {
				return telemetry.LogDataset{Status: telemetry.StatusFailed}, fmt.Errorf("invalid Loki timestamp")
			}
			rows = append(rows, rawLogRow{Timestamp: timestamp, Labels: stream.Stream, Line: line})
		}
	}
	slices.SortFunc(rows, func(a, b rawLogRow) int {
		if a.Timestamp != b.Timestamp {
			x, _ := strconv.ParseInt(a.Timestamp, 10, 64)
			y, _ := strconv.ParseInt(b.Timestamp, 10, 64)
			if x < y {
				return -1
			}
			return 1
		}
		x, _ := json.Marshal(a)
		y, _ := json.Marshal(b)
		return strings.Compare(string(x), string(y))
	})
	b, _ := json.Marshal(rows)
	h := sha256.Sum256(b)
	digest := hex.EncodeToString(h[:])
	if snapshot != "" && snapshot != digest {
		return telemetry.LogDataset{Status: telemetry.StatusFailed}, fmt.Errorf("Loki snapshot changed; restart query to avoid missing or duplicate entries")
	}
	if offset < 0 || offset > len(rows) {
		return telemetry.LogDataset{Status: telemetry.StatusFailed}, fmt.Errorf("invalid snapshot offset")
	}

	next := min(len(rows), offset+q.Limit)
	nextCursor := ""
	if next < len(rows) {
		nextCursor, err = telemetry.SealLocator(ctx, source, telemetry.Locator{
			Query:    canonical,
			Kind:     telemetry.KindLoki,
			Offset:   next,
			Snapshot: digest,
		})
		if err != nil {
			return telemetry.LogDataset{Status: telemetry.StatusFailed}, err
		}
	}
	retryCursor, err := telemetry.SealLocator(ctx, source, telemetry.Locator{
		Query:    canonical,
		Kind:     telemetry.KindLoki,
		Offset:   offset,
		Snapshot: digest,
	})
	if err != nil {
		return telemetry.LogDataset{Status: telemetry.StatusFailed}, err
	}

	entries := make([]telemetry.LogEntry, 0, next-offset)
	for _, row := range rows[offset:next] {
		readQuery := canonical
		ts, _ := strconv.ParseInt(row.Timestamp, 10, 64)
		readQuery.Start = time.Unix(0, ts).Format(time.RFC3339Nano)
		readQuery.End = time.Unix(0, ts+1).Format(time.RFC3339Nano)
		readQuery.Labels = row.Labels
		readQuery.Keyword = ""
		ref, err := telemetry.SealLocator(ctx, source, telemetry.Locator{
			Query: readQuery,
			Kind:  telemetry.KindLoki,
		})
		if err != nil {
			return telemetry.LogDataset{Status: telemetry.StatusFailed}, err
		}
		snippet := telemetry.BoundedText(row.Line, 256)
		if raw {
			snippet = row.Line
		}
		entries = append(entries, telemetry.LogEntry{
			Timestamp:   row.Timestamp,
			Labels:      row.Labels,
			Snippet:     snippet,
			EvidenceRef: ref,
		})
	}

	matched := any(len(rows))
	if len(rows) >= 5000 {
		matched = "unknown"
	}
	truncated := next < len(rows) || len(rows) >= 5000
	status := telemetry.StatusOK
	if len(entries) == 0 {
		status = telemetry.StatusEmpty
	}
	return telemetry.LogDataset{
		Status: status,
		Quality: telemetry.DataQuality{
			SampleCount:      len(entries),
			Truncated:        truncated,
			TruncationReason: "5000-entry snapshot cap; saturated ranges require narrower timestamps; late ingestion invalidates cursor",
			WindowStart:      window.Start,
			WindowEnd:        window.End,
		},
		Metadata: map[string]any{
			"scope":               canonical,
			"backend":             "loki",
			"query":               logQL,
			"query_status":        "success",
			"representation":      "raw_log_snippets",
			"matched":             matched,
			"returned":            len(entries),
			"truncated":           truncated,
			"reason":              "5000-entry snapshot cap; saturated ranges require narrower timestamps; late ingestion invalidates cursor",
			"next_cursor":         nextCursor,
			"retry_cursor":        retryCursor,
			"line_budget":         q.Limit,
			"backend_byte_budget": telemetry.DefaultMaxResponseBytes,
		},
		Entries:     entries,
		NextCursor:  nextCursor,
		RetryCursor: retryCursor,
	}, nil
}

func (p *Provider) SearchTraces(context.Context, telemetry.SourceConfig, telemetry.Query, telemetry.TimeRange) (telemetry.TraceDataset, error) {
	return telemetry.TraceDataset{Status: telemetry.StatusFailed}, fmt.Errorf("loki provider does not support trace search")
}

func (p *Provider) ReadTrace(context.Context, telemetry.SourceConfig, telemetry.Locator) (map[string]any, error) {
	return nil, fmt.Errorf("loki provider does not support trace read")
}

func (p *Provider) GetDependencies(context.Context, telemetry.SourceConfig, telemetry.DependencyRequest, telemetry.TimeRange) (telemetry.DependencyGraph, error) {
	return telemetry.DependencyGraph{Status: telemetry.StatusFailed}, fmt.Errorf("loki provider does not support dependency graph")
}
