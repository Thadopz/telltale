package replay_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/telemetry"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers/replay"
)

func TestReplayProviderMetricsLogsTracesDependenciesAndSecurity(t *testing.T) {
	root := t.TempDir()
	// Deliberately put a fault-label-looking directory name to verify it is never leaked.
	secretDir := filepath.Join(root, "secret_checkout_cpu_fault")
	if err := os.MkdirAll(secretDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	metricsCSV := strings.Join([]string{
		"time,checkoutservice_cpu,checkoutservice_latency_p99",
		"2026-12-12T10:00:00Z,10.5,0.02",
		"2026-12-12T10:01:00Z,85.0,0.45",
		"2026-12-12T10:02:00Z,,0.50",
	}, "\n")
	logsCSV := strings.Join([]string{
		"timestamp,service,message",
		"2026-12-12T10:01:10Z,checkoutservice,upstream timeout calling paymentservice",
		"2026-12-12T10:01:20Z,paymentservice,healthy heartbeat",
	}, "\n")
	tracesCSV := strings.Join([]string{
		"traceID,spanID,parentSpanID,serviceName,operationName,startTime,duration_ms,statusCode",
		"tr1,sp1,,checkoutservice,PlaceOrder,2026-12-12T10:01:05Z,450,error",
		"tr1,sp2,sp1,paymentservice,Charge,2026-12-12T10:01:06Z,320,error",
	}, "\n")
	if err := os.WriteFile(filepath.Join(secretDir, "metrics.csv"), []byte(metricsCSV), 0o644); err != nil {
		t.Fatalf("write metrics: %v", err)
	}
	if err := os.WriteFile(filepath.Join(secretDir, "logs.csv"), []byte(logsCSV), 0o644); err != nil {
		t.Fatalf("write logs: %v", err)
	}
	if err := os.WriteFile(filepath.Join(secretDir, "traces.csv"), []byte(tracesCSV), 0o644); err != nil {
		t.Fatalf("write traces: %v", err)
	}

	manifest := replay.Manifest{
		Cases: map[string]replay.CaseEntry{
			"case_001": {
				MetricsFile: filepath.ToSlash(filepath.Join("secret_checkout_cpu_fault", "metrics.csv")),
				LogsFile:    filepath.ToSlash(filepath.Join("secret_checkout_cpu_fault", "logs.csv")),
				TracesFile:  filepath.ToSlash(filepath.Join("secret_checkout_cpu_fault", "traces.csv")),
				Services:    []string{"checkoutservice", "paymentservice"},
			},
			"escape_case": {
				MetricsFile: "../outside.csv",
			},
		},
	}
	manifestBytes, _ := json.Marshal(manifest)
	manifestPath := filepath.Join(root, "manifest.json")
	if err := os.WriteFile(manifestPath, manifestBytes, 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	sources := map[string]telemetry.SourceConfig{
		"offline": {
			Kind:         telemetry.KindReplay,
			Tenant:       "t1",
			Environment:  "eval",
			ManifestPath: manifestPath,
			RootDir:      root,
			Services: map[string]authz.Permission{
				"checkoutservice": authz.PermMetricsRead,
				"paymentservice":  authz.PermMetricsRead,
			},
		},
	}
	svc := providers.NewDefaultService(telemetry.WithSources(sources))
	ctx := authz.WithPrincipal(context.Background(), authz.Principal{
		TenantID: "t1",
		UserID:   "eval-user",
		Roles:    []string{"oncall"},
	})
	ctx = authz.WithAgentScope(ctx, authz.AgentScopeObservability)

	// 1. Discover metrics
	disc, err := svc.DiscoverMetrics(ctx, telemetry.MetricDiscoverRequest{
		Query: telemetry.Query{
			Source:      "offline",
			Environment: "eval",
			Service:     "checkoutservice",
			Start:       "2026-12-12T10:00:00Z",
			End:         "2026-12-12T10:05:00Z",
			CaseID:      "case_001",
		},
		Mode: "names",
	})
	if err != nil {
		t.Fatalf("DiscoverMetrics failed: %v", err)
	}
	if len(disc.Records) != 2 || disc.Records[0] != "cpu" || disc.Records[1] != "latency_p99" {
		t.Fatalf("unexpected discovered metrics: %+v", disc.Records)
	}

	// 2. Query metrics reproducibly and verify no path/label leak
	q := telemetry.Query{
		Source:      "offline",
		Environment: "eval",
		Service:     "checkoutservice",
		Start:       "2026-12-12T10:00:00Z",
		End:         "2026-12-12T10:05:00Z",
		Metric:      "cpu",
		CaseID:      "case_001",
	}
	ds1, err := svc.QueryMetrics(ctx, q)
	if err != nil {
		t.Fatalf("QueryMetrics failed: %v", err)
	}
	ds2, err := svc.QueryMetrics(ctx, q)
	if err != nil {
		t.Fatalf("second QueryMetrics failed: %v", err)
	}
	b1, _ := json.Marshal(ds1)
	b2, _ := json.Marshal(ds2)
	if string(b1) != string(b2) {
		t.Fatalf("replay query not deterministic")
	}
	if strings.Contains(string(b1), "secret_checkout_cpu_fault") {
		t.Fatalf("replay metadata leaked raw fault directory name: %s", string(b1))
	}
	if ds1.Quality.SampleCount != 2 || ds1.Quality.MissingRatio <= 0 {
		t.Fatalf("expected 2 valid samples and >0 missing ratio, got %+v", ds1.Quality)
	}

	// 3. Search logs
	logs, err := svc.SearchLogs(ctx, telemetry.Query{
		Source:      "offline",
		Environment: "eval",
		Service:     "checkoutservice",
		Start:       "2026-12-12T10:00:00Z",
		End:         "2026-12-12T10:05:00Z",
		Keyword:     "timeout",
		CaseID:      "case_001",
	}, false)
	if err != nil || logs.Status != telemetry.StatusOK || len(logs.Entries) != 1 {
		t.Fatalf("unexpected replay logs: status=%q len=%d err=%v", logs.Status, len(logs.Entries), err)
	}

	// 4. Dependencies from traces
	deps, err := svc.GetDependencies(ctx, telemetry.DependencyRequest{
		Source:      "offline",
		Environment: "eval",
		Service:     "checkoutservice",
		Start:       "2026-12-12T10:00:00Z",
		End:         "2026-12-12T10:05:00Z",
		CaseID:      "case_001",
	})
	if err != nil || deps.Status != telemetry.StatusOK || len(deps.Edges) != 1 {
		t.Fatalf("unexpected replay dependencies: status=%q edges=%+v err=%v", deps.Status, deps.Edges, err)
	}
	if deps.Edges[0].Caller != "checkoutservice" || deps.Edges[0].Callee != "paymentservice" {
		t.Fatalf("unexpected edge: %+v", deps.Edges[0])
	}

	// 5. Path traversal must be rejected
	_, err = svc.QueryMetrics(ctx, telemetry.Query{
		Source:      "offline",
		Environment: "eval",
		Service:     "checkoutservice",
		Start:       "2026-12-12T10:00:00Z",
		End:         "2026-12-12T10:05:00Z",
		Metric:      "cpu",
		CaseID:      "escape_case",
	})
	if err == nil {
		t.Fatalf("expected path traversal replay case to be rejected")
	}
}

func TestReplayRealSchemaAndScope(t *testing.T) {
	t.Setenv(telemetry.LocatorKeyEnv, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	root := t.TempDir()
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("manifest.json", `{"cases":{
		"a":{"metrics_file":"m.csv","traces_file":"t.csv","logs_file":"l.csv","services":["cart","cart_api"]},
		"b":{"services":["cart"]}
	}}`)
	write("m.csv", "time,cart_cpu,cart_api_cpu,cart_mem\n1705353846,1,7,\n1705353847,2,8,3\n")
	write("t.csv", "time,traceID,spanID,serviceName,operationName,parentSpanID,startTimeMillis,startTime,duration,statusCode\n"+
		"21:24,t1,s1,cart,Get,,1705353846065,1705353846065999,186,0\n"+
		"21:24,t1,s2,cart_api,Call,s1,1705353846066,1705353846066999,12000,2\n")
	const logs = "timestamp,container_name,message\n1705353846,cart,first\n1705353847,cart,second\n"
	write("l.csv", logs)
	ctx := authz.WithPrincipal(context.Background(), authz.Principal{
		UserID: "u", TenantID: "t", Roles: []string{"oncall"},
	})
	ctx = authz.WithAgentScope(ctx, authz.AgentScopeObservability)
	svc := providers.NewDefaultService(telemetry.WithSources(map[string]telemetry.SourceConfig{
		"r": {
			Kind: telemetry.KindReplay, Environment: "eval", Tenant: "t",
			ManifestPath: filepath.Join(root, "manifest.json"),
			Permission:   authz.PermLogsRead,
			ChangeEvents: true,
			Services:     map[string]authz.Permission{"cart": authz.PermMetricsRead},
		},
	}))
	q := telemetry.Query{
		Source: "r", Environment: "eval", CaseID: "a", Service: "cart",
		Start: "2024-01-15T21:24:06Z", End: "2024-01-15T21:24:07Z",
		Limit: 1, StepSeconds: 1,
	}
	cpu, mem := q, q
	cpu.Metric, mem.Metric = "cpu", "mem"
	outside := cpu
	outside.Service = "cart_api"
	if _, err := svc.QueryMetricBatch(ctx, []telemetry.Query{cpu, outside}); err == nil {
		t.Fatal("accepted batch with unauthorized service")
	}
	batch, err := svc.QueryMetricBatch(ctx, []telemetry.Query{cpu, mem})
	if err != nil || len(batch) != 2 || batch[0].Quality.SampleCount != 2 ||
		batch[1].Status != telemetry.StatusPartial || batch[1].Quality.MissingRatio != 0.5 {
		t.Fatalf("unexpected batch: %+v %v", batch, err)
	}
	batch[0].Series[0].Points[0].Value = -1
	if cached, err := svc.QueryMetrics(ctx, cpu); err != nil || svc.MetricStats().CacheHits != 1 || cached.Series[0].Points[0].Value != 1 {
		t.Fatalf("single query did not reuse batch: %v", err)
	}
	for _, name := range []string{"cart_api_cpu", "api_cpu"} {
		query := q
		query.Metric = name
		got, err := svc.QueryMetrics(ctx, query)
		if err != nil || got.Status != telemetry.StatusUnavailable || len(got.Series) != 0 {
			t.Fatalf("foreign column returned as cart metric: %+v %v", got, err)
		}
	}
	traces, err := svc.SearchTraces(ctx, q)
	if err != nil || len(traces.Traces) != 1 || traces.Traces[0]["durationMs"] != 0.186 {
		t.Fatalf("Jaeger microseconds converted incorrectly: %+v %v", traces, err)
	}
	ref := traces.Traces[0]["evidence_ref"].(string)
	var payload strings.Builder
	for ref != "" {
		page, err := svc.ReadReference(ctx, telemetry.ReadReferenceRequest{Reference: ref, PageRunes: 64})
		if err != nil || page.Metadata["backend"] != telemetry.KindReplay {
			t.Fatalf("trace continuation failed: %v", err)
		}
		payload.WriteString(page.Records.(string))
		ref = page.Metadata["next_cursor"].(string)
	}
	if !json.Valid([]byte(payload.String())) || !strings.Contains(payload.String(), `"durationMs":12`) {
		t.Fatal(payload.String())
	}
	first, err := svc.SearchLogs(ctx, q, false)
	if err != nil || first.Status != telemetry.StatusPartial || first.NextCursor == "" {
		t.Fatalf("missing continuation: %+v %v", first, err)
	}
	next := q
	next.Cursor = first.NextCursor
	second, err := svc.SearchLogs(ctx, next, false)
	if err != nil || len(second.Entries) != 1 || second.Entries[0].Snippet != "second" || second.NextCursor != "" {
		t.Fatalf("unexpected second page: %+v %v", second, err)
	}
	write("l.csv", logs+"1705353847,cart,third\n")
	if _, err := svc.SearchLogs(ctx, next, false); err == nil {
		t.Fatal("stale cursor accepted")
	}
	write("l.csv", logs+`1705353847,cart,"{""event_type"":""deployment"",""version"":""v2"",""other"":""hidden""}"`+"\n")
	changes, err := svc.SearchChanges(ctx, q)
	if err != nil || len(changes.Events) != 1 || changes.Events[0].Version != "v2" {
		t.Fatalf("unexpected change events: %+v %v", changes, err)
	}
	q.CaseID = "b"
	missing, err := svc.SearchLogs(ctx, q, false)
	if err != nil || missing.Status != telemetry.StatusUnavailable ||
		telemetry.BuildLogEnvelope(q, missing, "").Status == evidence.StatusSuccess {
		t.Fatal("missing log source became positive evidence")
	}
}

func BenchmarkReplayMetrics(b *testing.B) {
	root := b.TempDir()
	path := filepath.Join(root, "manifest.json")
	if err := os.WriteFile(path, []byte(`{"cases":{"sample":{"services":["api"],"metrics_file":"m.csv"}}}`), 0600); err != nil {
		b.Fatal(err)
	}
	var csv strings.Builder
	csv.WriteString("time")
	queries := make([]telemetry.Query, 16)
	for i := range queries {
		fmt.Fprintf(&csv, ",api_m%d", i)
		queries[i] = telemetry.Query{
			Source: "r", CaseID: "sample", Service: "api", Environment: "eval",
			Start: "2024-01-15T21:24:06Z", End: "2024-01-15T21:31:05Z",
			Metric: fmt.Sprintf("m%d", i), StepSeconds: 1,
		}
	}
	for i := range 420 {
		fmt.Fprintf(&csv, "\n%d%s", 1705353846+i, strings.Repeat(",1", len(queries)))
	}
	if err := os.WriteFile(filepath.Join(root, "m.csv"), []byte(csv.String()), 0600); err != nil {
		b.Fatal(err)
	}
	ctx := authz.WithPrincipal(b.Context(), authz.Principal{
		UserID: "benchmark", TenantID: "t", Roles: []string{"oncall"},
	})
	ctx = authz.WithAgentScope(ctx, authz.AgentScopeObservability)
	for _, mode := range []string{"serial", "batch", "cached"} {
		b.Run(mode, func(b *testing.B) {
			var cache *telemetry.ScopeCache
			if mode == "cached" {
				cache = telemetry.NewScopeCache(0, 32)
			}
			svc := providers.NewDefaultService(telemetry.WithCache(cache), telemetry.WithSources(map[string]telemetry.SourceConfig{
				"r": {
					Kind: telemetry.KindReplay, Tenant: "t", Environment: "eval",
					ManifestPath: path, Services: map[string]authz.Permission{"api": authz.PermMetricsRead},
				},
			}))
			if mode == "cached" {
				if _, err := svc.QueryMetricBatch(ctx, queries); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if mode == "serial" {
					for _, q := range queries {
						if data, err := svc.QueryMetrics(ctx, q); err != nil || data.Quality.SampleCount != 420 {
							b.Fatalf("serial read: %v", err)
						}
					}
				} else if data, err := svc.QueryMetricBatch(ctx, queries); err != nil || len(data) != 16 || data[0].Quality.SampleCount != 420 {
					b.Fatalf("batch read: %v", err)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(svc.MetricStats().CacheHits)/float64(b.N*len(queries)), "hit_ratio")
		})
	}
}
