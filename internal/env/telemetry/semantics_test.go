package telemetry_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/env/telemetry"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers/replay"
)

func TestDescribeMetricsScopedDiscovery(t *testing.T) {
	q := telemetry.Query{
		Source:      "prom",
		Environment: "prod",
		Service:     "svc",
		Instance:    "i1",
		Start:       "2026-12-12T10:00:00Z",
		End:         "2026-12-12T10:10:00Z",
		Labels:      map[string]string{"zone": "z1"},
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		values := r.URL.Query()
		if r.URL.Path != "/api/v1/label/__name__/values" || values.Get("start") != q.Start || values.Get("end") != q.End {
			t.Errorf("unexpected discovery: %s", r.URL)
		}
		switch values.Get("match[]") {
		case `{__name__="http_requests_total",env="prod",instance="i1",service="svc",zone="z1"}`:
			_, _ = w.Write([]byte(`{"status":"success","data":["http_requests_total"]}`))
		case `{__name__="private",env="prod",instance="i1",service="svc",zone="z1"}`:
			_, _ = w.Write([]byte(`{"status":"success","data":["unrelated"]}`))
		case `{__name__="broken",env="prod",instance="i1",service="svc",zone="z1"}`:
			w.WriteHeader(http.StatusBadGateway)
		default:
			t.Errorf("unexpected selector: %s", values.Get("match[]"))
		}
	}))
	defer srv.Close()
	svc := providers.NewDefaultService(telemetry.WithSources(map[string]telemetry.SourceConfig{
		"prom": {
			Kind:             telemetry.KindPrometheus,
			URL:              srv.URL,
			Tenant:           "t1",
			Environment:      "prod",
			ServiceLabel:     "service",
			EnvironmentLabel: "env",
			InstanceLabel:    "instance",
			Services:         map[string]authz.Permission{"svc": authz.PermMetricsRead},
			MetricSemantics: map[string]telemetry.MetricSemantic{
				"http_requests_total": {Type: telemetry.MetricTypeGauge, Unit: "inflight"},
				"private":             {Description: "secret"},
			},
		},
	}))
	ctx := principalContext("t1", "u1", "oncall")
	req := telemetry.DescribeMetricsRequest{Query: q, Metrics: []string{"http_requests_total", "private"}}
	got, err := svc.DescribeMetrics(ctx, req)
	if err != nil || got.Status != telemetry.StatusPartial || len(got.Records) != 1 ||
		got.Records[0].Source != "configured" || got.Records[0].Unit != "inflight" {
		t.Fatalf("unexpected result: %+v err=%v", got, err)
	}
	if _, err := svc.DescribeMetrics(principalContext("other", "u1", "oncall"), req); err == nil {
		t.Fatal("cross-tenant request succeeded")
	}
	for _, names := range [][]string{nil, {"x", "x"}, {"x", ".*"}, {"a", "b", "c", "d", "e", "f", "g", "h", "i"}} {
		req.Metrics = names
		if _, err := svc.DescribeMetrics(ctx, req); err == nil {
			t.Fatalf("accepted %v", names)
		}
	}
	req.Metrics = []string{"private"}
	got, err = svc.DescribeMetrics(ctx, req)
	if err != nil || got.Status != telemetry.StatusEmpty || len(got.Records) != 0 || hits.Load() != 3 {
		t.Fatalf("unexpected discovery: %+v hits=%d err=%v", got, hits.Load(), err)
	}
	req.Metrics = []string{"http_requests_total", "broken"}
	got, err = svc.DescribeMetrics(ctx, req)
	if err == nil || got.Status != telemetry.StatusFailed || len(got.Records) != 0 {
		t.Fatalf("lost discovery failure: %+v err=%v", got, err)
	}
}

func TestDescribeReplayMetricNames(t *testing.T) {
	root := t.TempDir()
	manifest := replay.Manifest{
		Cases: map[string]replay.CaseEntry{
			"case_001": {
				MetricsFile: "metrics.csv",
				Services:    []string{"svc", "other"},
			},
		},
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "manifest.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	csv := "time,svc_latency.p99,svc_node_network_receive_bytes_total,svc_custom_bucket,other_private\n2026-12-12T10:01:00Z,1,2,3,4\n"
	if err := os.WriteFile(filepath.Join(root, "metrics.csv"), []byte(csv), 0600); err != nil {
		t.Fatal(err)
	}
	svc := providers.NewDefaultService(telemetry.WithSources(map[string]telemetry.SourceConfig{
		"offline": {
			Kind:         telemetry.KindReplay,
			Tenant:       "t1",
			Environment:  "eval",
			ManifestPath: path,
			RootDir:      root,
			Services:     map[string]authz.Permission{"svc": authz.PermMetricsRead},
		},
	}))
	got, err := svc.DescribeMetrics(principalContext("t1", "u1", "oncall"), telemetry.DescribeMetricsRequest{
		Query: telemetry.Query{
			Source:      "offline",
			Environment: "eval",
			Service:     "svc",
			CaseID:      "case_001",
			Start:       "2026-12-12T10:00:00Z",
			End:         "2026-12-12T10:10:00Z",
		},
		Metrics: []string{"latency.p99", "node_network_receive_bytes_total", "custom_bucket", "private"},
	})
	if err != nil || got.Status != telemetry.StatusPartial || len(got.Records) != 3 {
		t.Fatalf("unexpected replay result: %+v err=%v", got, err)
	}
	a, b, c := got.Records[0], got.Records[1], got.Records[2]
	if a.Source != "unknown" || a.Type != telemetry.MetricTypeUnknown ||
		b.Source != "builtin" || b.Type != telemetry.MetricTypeCounter || b.Unit != "bytes" ||
		c.Source != "inferred" || c.Type != telemetry.MetricTypeHistogram {
		t.Fatalf("unexpected semantic sources: %+v", got.Records)
	}
}
