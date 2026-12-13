package envbridge

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/env"
	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/sandbox"
	"github.com/Thadopz/telltale/internal/env/telemetry"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers/replay"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
)

func TestScanAnomaliesMCP(t *testing.T) {
	start := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	var csv strings.Builder
	csv.WriteString("time,api_cpu,secret_cpu\n")
	var values [][]any
	for i := 0; i <= 13; i++ {
		ts := start.Add(time.Duration(i) * 15 * time.Second)
		v := "1"
		if i >= 8 {
			v = "100"
		}
		fmt.Fprintf(&csv, "%s,%s,%s\n", ts.Format(time.RFC3339), v, v)
		values = append(values, []any{ts.Unix(), v})
	}
	root := t.TempDir()
	manifest, err := json.Marshal(replay.Manifest{
		Cases: map[string]replay.CaseEntry{
			"case1": {MetricsFile: "m.csv", Services: []string{"api", "secret"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "manifest.json")
	if err := os.WriteFile(path, manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "m.csv"), []byte(csv.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		selector := `{app="api",env="test"}`
		switch r.URL.Path {
		case "/api/v1/label/__name__/values":
			if q.Get("match[]") == `{__name__="cpu",app="api",env="test"}` {
				fmt.Fprint(w, `{"status":"success","data":["cpu"]}`)
				return
			}
			if q.Get("match[]") != selector {
				t.Errorf("unscoped discovery: %v", q)
			}
			fmt.Fprint(w, `{"status":"success","data":["cpu"]}`)
		case "/api/v1/query_range":
			if q.Get("query") == "placement_info"+selector {
				fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"__name__":"placement_info","app":"api","env":"test","node":"n1"},"values":[[%d,"1"]]}]}}`, start.Unix())
				return
			}
			if q.Get("query") != "cpu"+selector || q.Get("step") != "15" || q.Get("limit") != "9" {
				t.Errorf("unexpected query: %v", q)
			}
			raw, _ := json.Marshal(values)
			fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"app":"api"},"values":%s}]}}`, raw)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer prom.Close()

	services := map[string]authz.Permission{"api": authz.PermMetricsRead}
	tel := providers.NewDefaultService(telemetry.WithSources(map[string]telemetry.SourceConfig{
		"offline": {
			Kind:         telemetry.KindReplay,
			Tenant:       "tenant",
			Environment:  "test",
			Services:     services,
			RootDir:      root,
			ManifestPath: path,
		},
		"prom": {
			Kind:             telemetry.KindPrometheus,
			Tenant:           "tenant",
			Environment:      "test",
			Services:         services,
			ServiceLabel:     "app",
			EnvironmentLabel: "env",
			URL:              prom.URL,
			DetectionFloors:  map[string]float64{"cpu": 2},
			MetricSemantics: map[string]telemetry.MetricSemantic{
				"cpu": {Type: telemetry.MetricTypeGauge, Unit: "percent", Layer: "cpu"},
			},
			EntityLinks: []telemetry.EntityLink{
				{Metric: "placement_info", Labels: map[string]string{"node": "node"}},
			},
		},
	}))
	ws, err := sandbox.Open("scan-test", sandbox.Options{
		Root:      t.TempDir(),
		Retention: sandbox.RemoveOnClose,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	ctx := authz.WithPrincipal(t.Context(), authz.Principal{
		TenantID: "tenant",
		UserID:   "user",
		Roles:    []string{"oncall"},
	})
	ctx = sandbox.WithWorkspace(ctx, ws)
	session, err := env.NewSession(ctx, "scan-test", env.Backends{Telemetry: tel})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	incident := New(session, Options{IncidentService: "api"}).Server().ListTools()
	for _, tool := range []string{"discover_telemetry", "describe_metrics", "resolve_entities", "scan_anomalies", "inspect_service", "compare_windows", "analyze_propagation"} {
		if _, exists := incident[tool]; exists {
			t.Fatalf("incident exposes unrestricted tool %s", tool)
		}
	}
	bridge := New(session, Options{})
	cli, err := client.NewInProcessClient(bridge.Server())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	if _, err := cli.Initialize(ctx, mcp.InitializeRequest{}); err != nil {
		t.Fatal(err)
	}
	call := func(tool string, args map[string]any) evidence.Envelope {
		t.Helper()
		response, err := cli.CallTool(ctx, mcp.CallToolRequest{
			Params: mcp.CallToolParams{Name: tool, Arguments: args},
		})
		if err != nil || response.IsError {
			t.Fatalf("%s failed: %v %+v", tool, err, response)
		}
		var out evidence.Envelope
		raw, err := json.Marshal(response.StructuredContent)
		if err != nil || json.Unmarshal(raw, &out) != nil {
			t.Fatalf("invalid envelope: %s", raw)
		}
		return out
	}
	args := map[string]any{
		"source": "prom",
		"start":  start.Format(time.RFC3339),
		"end":    start.Add(195 * time.Second).Format(time.RFC3339),
	}
	catalog := call("discover_telemetry", map[string]any{})
	if catalog.Status != evidence.StatusSuccess || !strings.Contains(evidence.Marshal(catalog), `"prom"`) {
		t.Fatalf("expected delegated source discovery for authorized oncall: %s", evidence.Marshal(catalog))
	}
	scope := maps.Clone(args)
	scope["environment"] = "test"
	scope["service"] = "api"
	defs := call("describe_metrics", map[string]any{"query": scope, "metrics": []string{"cpu"}})
	if _, usable := defs.UsableEvidence(); defs.Status != evidence.StatusSuccess || !strings.Contains(evidence.Marshal(defs), `"unit":"percent"`) || usable {
		t.Fatalf("unexpected definitions: %s", evidence.Marshal(defs))
	}
	links := call("resolve_entities", map[string]any{"query": scope})
	if _, usable := links.UsableEvidence(); links.Status != evidence.StatusSuccess || !strings.Contains(evidence.Marshal(links), `"labels":{"node":"n1"}`) || usable {
		t.Fatalf("unexpected mapping: %s", evidence.Marshal(links))
	}
	live := call("scan_anomalies", args)
	if live.Evidence == nil || live.Evidence.Provenance.SourceKind != evidence.SourceRuntimeMetric ||
		!live.Evidence.Provenance.RuntimeVerified || len(live.Evidence.Observations) != 1 {
		t.Fatalf("missing runtime evidence: %+v", live)
	}
	obs := live.Evidence.Observations[0]
	if obs.Kind != evidence.ObservationMetricAnomaly || obs.Subject.Service != "api" ||
		obs.Fields["metric"] != "cpu" || obs.Fields["onset"] != "2026-12-12T10:02:00Z" ||
		obs.Fields["triggered_at"] != "2026-12-12T10:03:15Z" {
		t.Fatalf("invalid candidate: %+v", obs)
	}
	follow := call("query_metrics", map[string]any{
		"source":       obs.Scope.Fields["source"],
		"environment":  obs.Scope.Fields["environment"],
		"service":      obs.Subject.Service,
		"metric":       obs.Fields["metric"],
		"start":        obs.Fields["onset"],
		"end":          obs.Scope.EndTime,
		"step_seconds": 15,
		"limit":        8,
	})
	if follow.Status != evidence.StatusSuccess || follow.Evidence == nil {
		t.Fatalf("candidate follow-up failed: %+v", follow)
	}
	args["source"] = "offline"
	args["case_id"] = "case1"
	args["end"] = start.Add(165 * time.Second).Format(time.RFC3339)
	args["persistence"] = 3
	args["materialize"] = true
	offline := call("scan_anomalies", args)
	if offline.Evidence == nil || offline.Evidence.Provenance.RuntimeVerified ||
		offline.Evidence.Provenance.SourceKind != "replay" || len(session.Artifacts().Artifacts) != 1 ||
		offline.Evidence.Observations[0].Fields["triggered_at"] != "2026-12-12T10:02:45Z" {
		t.Fatalf("invalid replay evidence: %+v", offline)
	}
	for key, value := range map[string]any{
		"services":    []string{"api", "secret"},
		"environment": "another",
		"metrics":     []string{"missing"},
		"end":         "2026-12-12T10:02:00Z",
	} {
		bad := maps.Clone(args)
		bad[key] = value
		out := call("scan_anomalies", bad)
		if out.Failure == nil || out.Evidence != nil {
			t.Errorf("%s should produce a gap: %+v", key, out)
		}
	}
	delete(args, "persistence")
	delete(args, "materialize")
	args["end"] = start.Add(195 * time.Second).Format(time.RFC3339)
	scan := call("scan_anomalies", args)
	args["service"] = "api"
	args["environment"] = "test"
	sample := call("inspect_service", args)
	if scan.Evidence == nil || sample.Evidence == nil {
		t.Fatalf("missing replay evidence: %v %v", scan, sample)
	}
	valid := env.ReplayAssessment{
		Outcome: "hypothesis", Service: "api", Fault: "cpu",
		ScanID: scan.Evidence.EvidenceID, SupportID: sample.Evidence.EvidenceID,
	}
	submit := func(a env.ReplayAssessment) bool {
		t.Helper()
		res, err := cli.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{
			Name: "submit_diagnosis", Arguments: map[string]any{"replay": a},
		}})
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError {
			t.Logf("rejection: %v", res.Content)
			return false
		}
		var response submissionResult
		raw, err := json.Marshal(res.StructuredContent)
		if err != nil || json.Unmarshal(raw, &response) != nil {
			t.Fatal("invalid response")
		}
		return response.Accepted && response.Replay != nil
	}
	for _, change := range []func(*env.ReplayAssessment){
		func(a *env.ReplayAssessment) { a.ScanID = live.Evidence.EvidenceID },
		func(a *env.ReplayAssessment) { a.ScanID = offline.Evidence.EvidenceID },
		func(a *env.ReplayAssessment) { a.SupportID = "ev_invented" },
		func(a *env.ReplayAssessment) { a.SupportID = follow.Evidence.EvidenceID },
		func(a *env.ReplayAssessment) { a.Service = "secret" },
		func(a *env.ReplayAssessment) { a.Fault = "invented" },
	} {
		bad := valid
		change(&bad)
		if submit(bad) {
			t.Fatalf("accepted invalid replay: %+v", bad)
		}
	}
	if submit(env.ReplayAssessment{ScanID: valid.ScanID, Outcome: "not_detected"}) || !submit(valid) {
		t.Fatal("incorrect replay decision")
	}
	got, ok := bridge.Result()
	if !ok || got.Replay == nil || !got.Replay.Incomplete || len(got.Replay.FailedQueries) != 4 ||
		got.Verification.Accepted || !strings.Contains(got.Answer, "Cause unverified") {
		t.Fatalf("unexpected replay result: %+v", got)
	}
}
