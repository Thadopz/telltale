package telemetry

import (
	"context"
	"encoding/json"
	"fmt"
)

type ChangeEvent struct {
	Timestamp string `json:"timestamp"`
	Type      string `json:"event_type"`
	Version   string `json:"version,omitempty"`
	ChangeID  string `json:"change_id,omitempty"`
}

type ChangeDataset struct {
	Status     QueryStatus   `json:"status"`
	Quality    DataQuality   `json:"quality"`
	Events     []ChangeEvent `json:"events"`
	NextCursor string        `json:"next_cursor,omitempty"`
}

// 只从明确配置的结构化变更流读取，未接入变更流不能证明期间没有部署。
func (s *Service) SearchChanges(ctx context.Context, q Query) (ChangeDataset, error) {
	if q.Keyword != "" {
		return ChangeDataset{Status: StatusFailed}, fmt.Errorf("change stream uses a fixed event_type filter")
	}
	q.Keyword = `"event_type"`
	logs, err := s.searchLogs(ctx, q, true, true)
	if err != nil {
		return ChangeDataset{Status: StatusFailed}, err
	}
	out := ChangeDataset{
		Status: logs.Status, Quality: logs.Quality, NextCursor: logs.NextCursor,
	}
	for _, row := range logs.Entries {
		var event ChangeEvent
		if err := json.Unmarshal([]byte(row.Snippet), &event); err != nil {
			return ChangeDataset{Status: StatusFailed}, fmt.Errorf("malformed change event")
		}
		if event.Type != "deployment" && event.Type != "config_change" {
			continue
		}
		event.Timestamp = row.Timestamp
		event.Version = BoundedText(event.Version, 128)
		event.ChangeID = BoundedText(event.ChangeID, 128)
		out.Events = append(out.Events, event)
	}
	out.Quality.SampleCount = len(out.Events)
	if out.Quality.Truncated {
		out.Status = StatusPartial
	} else if out.Status == StatusOK && len(out.Events) == 0 {
		out.Status = StatusEmpty
	}
	return out, nil
}

func capabilities(src SourceConfig) []string {
	var tools []string
	if src.Kind == KindPrometheus || src.Kind == KindReplay {
		tools = append(tools, "discover_metrics", "describe_metrics", "query_metrics", "query_metric_batch", "inspect_service", "compare_windows")
	}
	if src.Kind == KindPrometheus && len(src.EntityLinks) > 0 {
		tools = append(tools, "resolve_entities")
	}
	if src.Kind == KindLoki || src.Kind == KindReplay {
		tools = append(tools, "search_logs")
		if src.ChangeEvents {
			tools = append(tools, "search_changes")
		}
	}
	if src.Kind == KindTempo || src.Kind == KindReplay {
		tools = append(tools, "search_traces", "get_dependencies", "analyze_propagation")
		if src.Permission != "" {
			tools = append(tools, "read_trace")
		}
	}
	return tools
}
