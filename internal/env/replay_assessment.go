package env

import (
	"fmt"
	"slices"
	"time"

	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/verifier"
)

// ReplayAssessment proposes a historical interpretation, never a runtime claim.
type ReplayAssessment struct {
	Outcome   string `json:"outcome" jsonschema:"enum=hypothesis,enum=not_detected,enum=insufficient"`
	ScanID    string `json:"scan_id"`
	Service   string `json:"service,omitempty"`
	Fault     string `json:"fault,omitempty" jsonschema:"enum=cpu,enum=mem,enum=disk,enum=socket,enum=delay,enum=loss,enum=unknown"`
	SupportID string `json:"support_id,omitempty"`
}

type ReplayReport struct {
	ReplayAssessment
	Scope         evidence.EvidenceScope `json:"scope"`
	Incomplete    bool                   `json:"incomplete"`
	FailedQueries []string               `json:"failed_queries,omitempty"`
}

func (s *Session) VerifyReplay(a ReplayAssessment) (ReplayReport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	items := verifier.Inspect(s.items, s.failures, time.Now()).UsableItems()
	report, err := checkReplay(a, items)
	if err != nil {
		return ReplayReport{}, err
	}
	for _, failed := range s.failures {
		report.FailedQueries = append(report.FailedQueries, failed.FailedQueryID)
		report.Incomplete = true
	}
	return report, nil
}

func checkReplay(a ReplayAssessment, items []evidence.EvidenceItem) (ReplayReport, error) {
	var scan, support evidence.EvidenceItem
	for _, item := range items {
		if item.SourceKind != "replay" || item.RuntimeVerified || len(item.Observations) == 0 {
			continue
		}
		if item.EvidenceID == a.SupportID {
			support = item
		}
		if item.ToolName == "scan_anomalies" && item.EvidenceID == a.ScanID {
			scan = item
		}
	}
	if scan.EvidenceID == "" || scan.Observations[0].Scope.Fields["scan_mode"] != "default" {
		return ReplayReport{}, fmt.Errorf("scan_id must refer to a default unrestricted replay scan in this session")
	}
	scope := scan.Observations[0].Scope
	if scope.Fields["case_id"] == "" {
		return ReplayReport{}, fmt.Errorf("replay requires explicit case_id")
	}
	for _, item := range items {
		if item.ToolName != "scan_anomalies" || item.SourceKind != "replay" || len(item.Observations) == 0 {
			continue
		}
		fields := item.Observations[0].Scope.Fields
		if fields["scan_mode"] == "default" && sameReplay(scope.Fields, fields) {
			if item.EvidenceID != scan.EvidenceID {
				return ReplayReport{}, fmt.Errorf("use the first default scan for this case: %s", item.EvidenceID)
			}
			break
		}
	}
	report := ReplayReport{ReplayAssessment: a, Scope: scope, Incomplete: scan.ResultMetadata.Truncated}
	candidates := make(map[string]bool)
	for _, obs := range scan.Observations {
		if obs.Kind == evidence.ObservationMetricAnomaly {
			candidates[obs.Subject.Service] = true
		}
	}
	switch a.Outcome {
	case "not_detected", "insufficient":
		if a.Service != "" || a.Fault != "" || a.SupportID != "" {
			return ReplayReport{}, fmt.Errorf("omit service, fault and support_id for a non-diagnostic outcome")
		}
		if a.Outcome == "not_detected" && len(candidates) != 0 {
			return ReplayReport{}, fmt.Errorf("scan has candidates, use insufficient if they cannot be explained")
		}
		return report, nil
	case "hypothesis":
		if len(candidates) == 0 {
			return ReplayReport{}, fmt.Errorf("no default candidates: use not_detected or insufficient")
		}
	default:
		return ReplayReport{}, fmt.Errorf("invalid replay outcome")
	}
	if a.Service == "" || !slices.Contains([]string{"cpu", "mem", "disk", "socket", "delay", "loss", "unknown"}, a.Fault) {
		return ReplayReport{}, fmt.Errorf("provide a service and a valid fault hypothesis")
	}
	if !replaySupport(scope, candidates, a.Service, support) {
		return ReplayReport{}, fmt.Errorf("support_id must be a sampled service inspection or a propagation edge connecting the service to a scan candidate in the same replay window")
	}
	report.Incomplete = report.Incomplete || support.ResultMetadata.Truncated
	return report, nil
}

func sameReplay(a, b map[string]string) bool {
	return a["case_id"] == b["case_id"] && a["source"] == b["source"] && a["environment"] == b["environment"]
}

func withinReplay(scope evidence.EvidenceScope, start, end string) bool {
	from, e1 := time.Parse(time.RFC3339Nano, scope.StartTime)
	to, e2 := time.Parse(time.RFC3339Nano, scope.EndTime)
	left, e3 := time.Parse(time.RFC3339Nano, start)
	right, e4 := time.Parse(time.RFC3339Nano, end)
	return e1 == nil && e2 == nil && e3 == nil && e4 == nil && !left.Before(from) && !right.After(to) && !right.Before(left)
}

func replaySupport(scope evidence.EvidenceScope, candidates map[string]bool, service string, item evidence.EvidenceItem) bool {
	if item.EvidenceID == "" || len(item.Observations) == 0 {
		return false
	}
	for _, obs := range item.Observations {
		fields := obs.Scope.Fields
		if !sameReplay(scope.Fields, fields) || !withinReplay(scope, obs.Scope.StartTime, obs.Scope.EndTime) {
			return false
		}
		if fields["baseline_start"] != "" && !withinReplay(scope, fields["baseline_start"], fields["baseline_end"]) {
			return false
		}
	}
	current := item.Observations[len(item.Observations)-1]
	subject := current.Subject.Service
	switch item.ToolName {
	case "inspect_service", "compare_windows":
		return candidates[service] && subject == service && current.Scope.Fields["sampled"] == "true"
	case "analyze_propagation":
		if current.Kind != evidence.ObservationDependencyEdge {
			return false
		}
		// Session snapshots are decoded from JSON. Only current-window peers count.
		peers, _ := current.Fields["peers"].([]any)
		for _, v := range peers {
			peer, ok := v.(string)
			if !ok {
				continue
			}
			if (subject == service && (candidates[subject] || candidates[peer])) ||
				(peer == service && (candidates[peer] || candidates[subject])) {
				return true
			}
		}
	}
	return false
}
