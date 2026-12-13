package env

import (
	"maps"
	"testing"
	"time"

	"github.com/Thadopz/telltale/internal/env/evidence"
)

func TestReplayAssessmentScopeAndOutcomes(t *testing.T) {
	scope := evidence.EvidenceScope{
		StartTime: "2026-01-01T00:00:00Z",
		EndTime:   "2026-01-01T00:07:00Z",
		Fields:    map[string]string{"source": "local", "case_id": "one", "environment": "eval", "scan_mode": "default"},
	}
	scan := evidence.EvidenceItem{
		EvidenceID: "scan", SourceKind: "replay", ToolName: "scan_anomalies",
		Observations: []evidence.Observation{{
			Kind: evidence.ObservationMetricAnomaly, Scope: scope,
			Subject: evidence.SubjectRef{Service: "child"},
		}},
	}
	probe := evidence.EvidenceItem{
		EvidenceID: "edge", SourceKind: "replay", ToolName: "analyze_propagation",
		Observations: []evidence.Observation{{
			Kind: evidence.ObservationDependencyEdge, Scope: scope,
			Subject: evidence.SubjectRef{Service: "parent"},
			Fields:  map[string]any{"peers": []any{"child"}},
		}},
	}
	a := ReplayAssessment{
		Outcome: "hypothesis", ScanID: "scan", Service: "parent", Fault: "delay", SupportID: "edge",
	}
	if _, err := checkReplay(a, []evidence.EvidenceItem{scan, probe}); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*evidence.Observation){
		"case":        func(o *evidence.Observation) { o.Scope.Fields["case_id"] = "two" },
		"source":      func(o *evidence.Observation) { o.Scope.Fields["source"] = "different" },
		"environment": func(o *evidence.Observation) { o.Scope.Fields["environment"] = "prod" },
		"window":      func(o *evidence.Observation) { o.Scope.EndTime = "2026-01-01T00:07:01Z" },
		"baseline": func(o *evidence.Observation) {
			o.Scope.Fields["baseline_start"] = "2025-12-31T23:59:00Z"
			o.Scope.Fields["baseline_end"] = scope.StartTime
		},
		"unrelated": func(o *evidence.Observation) { o.Fields["peers"] = []any{"elsewhere"} },
		"empty":     func(o *evidence.Observation) { o.Kind = evidence.ObservationMCPToolResult },
	} {
		t.Run(name, func(t *testing.T) {
			bad := probe
			o := probe.Observations[0]
			o.Scope.Fields = maps.Clone(o.Scope.Fields)
			o.Fields = maps.Clone(o.Fields)
			change(&o)
			bad.Observations = []evidence.Observation{o}
			if _, err := checkReplay(a, []evidence.EvidenceItem{scan, bad}); err == nil {
				t.Fatal("accepted unrelated evidence")
			}
		})
	}
	empty := scan
	empty.EvidenceID = "empty"
	empty.Observations = []evidence.Observation{{Kind: evidence.ObservationMCPToolResult, Scope: scope}}
	empty.ResultMetadata.Truncated = true
	items := []evidence.EvidenceItem{empty, scan, probe}
	if _, err := checkReplay(a, items); err == nil {
		t.Fatal("later scan replaced first scan")
	}
	a.ScanID = "empty"
	if _, err := checkReplay(a, items); err == nil {
		t.Fatal("promoted empty scan to diagnosis")
	}
	for _, outcome := range []string{"not_detected", "insufficient"} {
		report, err := checkReplay(ReplayAssessment{ScanID: "empty", Outcome: outcome}, items)
		if err != nil || !report.Incomplete {
			t.Fatalf("missing coverage gap: %+v %v", report, err)
		}
	}
}

func TestReplayRejectsExpiredAndTamperedScan(t *testing.T) {
	expired := time.Now().Add(-time.Minute)
	item := evidence.EvidenceItem{
		EvidenceID: "scan", ToolName: "scan_anomalies", SourceKind: "replay",
		DigestVersion: evidence.ContentDigestVersion,
		Observations: []evidence.Observation{{
			Kind:  evidence.ObservationMCPToolResult,
			Scope: evidence.EvidenceScope{Fields: map[string]string{"case_id": "one", "scan_mode": "default"}},
		}},
	}
	item.ContentDigest = evidence.DigestEvidenceItem(item)
	s := Session{items: []evidence.EvidenceItem{item}}
	assessment := ReplayAssessment{Outcome: "not_detected", ScanID: item.EvidenceID}
	if _, err := s.VerifyReplay(assessment); err != nil {
		t.Fatalf("valid control: %v", err)
	}
	s.items[0].ExpiresAt = &expired
	s.items[0].ContentDigest = evidence.DigestEvidenceItem(s.items[0])
	if _, err := s.VerifyReplay(assessment); err == nil {
		t.Fatal("expired scan accepted")
	}
	s.items[0] = item
	s.items[0].Observations[0].Scope.Fields["case_id"] = "altered"
	if _, err := s.VerifyReplay(assessment); err == nil {
		t.Fatal("tampered scan accepted")
	}
}
