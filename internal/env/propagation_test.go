package env

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/telemetry"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers"
)

func TestPropagationDirectionsAndMissingEdges(t *testing.T) {
	before := telemetry.DependencyGraph{Edges: []telemetry.DependencyEdge{
		{Caller: "a", Callee: "b", CallCount: 2, P50LatencyMS: 2, P95LatencyMS: 4},
		{Caller: "b", Callee: "c", CallCount: 1},
	}}
	after := telemetry.DependencyGraph{Edges: []telemetry.DependencyEdge{
		{Caller: "a", Callee: "b", CallCount: 3, ErrorCount: 1, P50LatencyMS: 5, P95LatencyMS: 9},
		{Caller: "b", Callee: "a", CallCount: 2},
		{Caller: "a", Callee: "c", CallCount: 1},
	}}
	rows := compareDependencies("b", before, after)
	if len(rows) != 3 || rows[0].Direction != "upstream" ||
		*rows[0].Delta != (propagationStats{Calls: 1, Errors: 1, P50: 3, P95: 5}) ||
		rows[1].Direction != "downstream" || rows[1].Baseline != nil || rows[1].Delta != nil ||
		rows[2].Current != nil || rows[2].Delta != nil {
		t.Fatalf("unexpected comparisons: %+v", rows)
	}
}

func TestPropagationBranches(t *testing.T) {
	branch := func(name string, baseline, current float64) propagationEdge {
		return propagationEdge{
			Direction: "downstream",
			Callee:    name,
			Baseline:  &propagationStats{Paired: &pairedStats{Pairs: 20, Gap: baseline}},
			Current:   &propagationStats{Paired: &pairedStats{Pairs: 20, Gap: current}},
		}
	}
	upstream := branch("parent", 0, 100)
	upstream.Direction = "upstream"
	slow := branch("z", 0, 20)
	stable := branch("b", 100, 149)
	missing := branch("new", 0, 80)
	missing.Baseline = nil
	gone := branch("old", 0, 80)
	gone.Current = nil
	unpaired := branch("unpaired", 0, 80)
	unpaired.Current.Paired = nil
	thinBase := branch("base", 0, 80)
	thinBase.Baseline.Paired.Pairs = 19
	thinCurrent := branch("current", 0, 80)
	thinCurrent.Current.Paired.Pairs = 19

	for _, tc := range []struct {
		name      string
		edges     []propagationEdge
		truncated bool
		want      string
	}{
		{"upstream only", []propagationEdge{upstream}, false, "insufficient"},
		{"no sibling", []propagationEdge{slow}, false, "insufficient"},
		{"stable sibling", []propagationEdge{upstream, stable, slow}, false, "single_shift"},
		{"unknown sibling", []propagationEdge{stable, slow, missing}, false, "insufficient"},
		{"partial single", []propagationEdge{stable, slow}, true, "insufficient"},
		{"partial stable", []propagationEdge{stable}, true, "insufficient"},
		{"missing samples", []propagationEdge{stable, thinBase}, false, "insufficient"},
		{"stable", []propagationEdge{stable, upstream}, false, "no_shift"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := compareBranches(tc.edges, tc.truncated)
			if got.Status != tc.want || got.Shifted == nil || got.Unchanged == nil || got.Unknown == nil {
				t.Fatalf("want %s, got %+v", tc.want, got)
			}
		})
	}
	got := compareBranches([]propagationEdge{
		upstream, slow, stable, branch("a", -100, -51), branch("y", 100, 150),
		unpaired, missing, gone, thinCurrent, thinBase,
	}, true)
	if got.Status != "multi_shift" || !slices.Equal(got.Shifted, []string{"y", "z"}) ||
		!slices.Equal(got.Unchanged, []string{"a", "b"}) ||
		!slices.Equal(got.Unknown, []string{"base", "current", "new", "old", "unpaired"}) {
		t.Fatalf("unexpected branches: %+v", got)
	}
}

func TestPropagationReplay(t *testing.T) {
	root := t.TempDir()
	manifest := filepath.Join(root, "manifest.json")
	if err := os.WriteFile(manifest, []byte(`{"cases":{"one":{"traces_file":"traces.csv","services":["a","b"]}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	csv := strings.Join([]string{
		"traceID,spanID,parentSpanID,serviceName,methodName,startTimeMillis,startTime,duration,statusCode",
		"one,p,,a,Get,1705353846000,1705353846000000,3000,0",
		"one,c,p,b,Get,1705353846001,1705353846001000,1000,0",
		"two,p,,a,Get,1705353906000,1705353906000000,9000,0",
		"two,c,p,b,Get,1705353906001,1705353906001000,2000,2",
		"three,p,,a,Get,1705353966000,1705353966000000,9000,0",
		"three,c,p,hidden,Get,1705353966001,1705353966001000,2000,2",
	}, "\n")
	// 三个窗口分别覆盖基线、仅长尾等待增加、整体等待增加。
	var samples strings.Builder
	samples.WriteString(csv)
	for window, typical := range []int{2, 2, 42} {
		for i := 0; i < 20; i++ {
			gap := typical
			if window == 1 && i >= 17 {
				gap = 42
			}
			start := int64(1705354026000) + int64(window*60000+i*100)
			child := 20 - i
			fmt.Fprintf(&samples, "\n%d,p,,a,Get,%d,%d,%d,0", start, start, start*1000, (child+gap)*1000)
			fmt.Fprintf(&samples, "\n%d,c,p,b,Get,%d,%d,%d,0", start, start+1, (start+1)*1000, child*1000)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "traces.csv"), []byte(samples.String()), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := authz.WithPrincipal(context.Background(), authz.Principal{
		TenantID: "t1",
		UserID:   "eval",
		Roles:    []string{"oncall"},
	})
	svc := providers.NewDefaultService(telemetry.WithSources(map[string]telemetry.SourceConfig{
		"offline": {
			Kind:         telemetry.KindReplay,
			Tenant:       "t1",
			Environment:  "eval",
			RootDir:      root,
			ManifestPath: manifest,
			Services: map[string]authz.Permission{
				"a": authz.PermMetricsRead,
				"b": authz.PermMetricsRead,
			},
		},
	}))
	s, err := NewSession(ctx, "propagation", Backends{Telemetry: svc})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	req := PropagationRequest{
		Source:        "offline",
		Environment:   "eval",
		Service:       "a",
		CaseID:        "one",
		BaselineStart: "2024-01-15T21:24:00Z",
		BaselineEnd:   "2024-01-15T21:24:59Z",
		Start:         "2024-01-15T21:25:00Z",
		End:           "2024-01-15T21:25:59Z",
	}
	run := func() evidence.Envelope {
		t.Helper()
		env, err := s.AnalyzePropagation(req, DelegateRead)
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	env := run()
	var result struct {
		Data struct {
			Branches branchComparison  `json:"branch_comparison"`
			Edges    []propagationEdge `json:"edges"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(evidence.Marshal(env)), &result); err != nil {
		t.Fatal(err)
	}
	branches := result.Data.Branches
	if branches.Status != "insufficient" || !slices.Equal(branches.Unknown, []string{"b"}) ||
		branches.Shifted == nil || branches.Unchanged == nil || branches.Threshold == "" {
		t.Fatal(evidence.Marshal(env))
	}
	if env.Evidence == nil || env.Evidence.Provenance.SourceKind != "replay" ||
		len(env.Evidence.Observations) != 2 || env.Evidence.Observations[0].Kind != evidence.ObservationDependencyEdge ||
		env.Evidence.Provenance.RuntimeVerified || !strings.Contains(evidence.Marshal(env), `"gap_p95_ms":5`) {
		t.Fatal(evidence.Marshal(env))
	}
	req.BaselineStart, req.BaselineEnd = "2024-01-15T21:27:00Z", "2024-01-15T21:27:59Z"
	for _, tc := range []struct {
		minute int
		p50    float64
	}{
		{28, 2},
		{29, 42},
	} {
		req.Start = fmt.Sprintf("2024-01-15T21:%d:00Z", tc.minute)
		req.End = fmt.Sprintf("2024-01-15T21:%d:59Z", tc.minute)
		raw := evidence.Marshal(run())
		result.Data.Edges = nil
		if err := json.Unmarshal([]byte(raw), &result); err != nil || len(result.Data.Edges) != 1 {
			t.Fatal(raw)
		}
		edge := result.Data.Edges[0]
		if edge.Baseline == nil || edge.Current == nil || edge.Delta == nil ||
			edge.Baseline.Paired == nil || edge.Current.Paired == nil || edge.Delta.Paired == nil ||
			edge.Baseline.Paired.Pairs != 20 || edge.Current.Paired.Pairs != 20 ||
			edge.Baseline.Paired.GapP50 != 2 || edge.Baseline.Paired.Gap != 2 ||
			edge.Current.Paired.GapP50 != tc.p50 || edge.Current.Paired.Gap != 42 ||
			edge.Delta.Paired.GapP50 != tc.p50-2 || edge.Delta.Paired.Gap != 40 {
			t.Fatal(raw)
		}
	}
	req.BaselineStart, req.BaselineEnd = "2024-01-15T20:00:00Z", "2024-01-15T20:01:00Z"
	req.Start, req.End = "2024-01-15T21:26:00Z", "2024-01-15T21:26:59Z"
	if env = run(); env.DataStatus != evidence.DataPartial || strings.Contains(evidence.Marshal(env), "hidden") {
		t.Fatal(evidence.Marshal(env))
	}
	req.Start, req.End = "2024-01-15T21:00:00Z", "2024-01-15T21:01:00Z"
	if env = run(); env.DataStatus != evidence.DataEmpty {
		t.Fatal(evidence.Marshal(env))
	}
	for _, end := range []string{req.Start, req.End} {
		req.BaselineEnd = end
		if env = run(); env.Failure == nil || env.Evidence != nil {
			t.Fatal(evidence.Marshal(env))
		}
	}
}
