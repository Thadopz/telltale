package prometheus_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/env/telemetry"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers/prometheus"
)

func TestPrometheusProviderContract(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/label/__name__/values":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data":   []string{"http_requests_total", "process_cpu_seconds_total"},
			})
		case "/api/v1/query_range":
			q := r.URL.Query().Get("query")
			switch q {
			case `empty_metric{env="prod",service="svc"}`:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": "success",
					"data":   map[string]any{"resultType": "matrix", "result": []any{}},
				})
			case `fail_metric{env="prod",service="svc"}`:
				w.WriteHeader(http.StatusBadGateway)
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": "success",
					"data": map[string]any{
						"resultType": "matrix",
						"result": []any{
							map[string]any{
								"metric": map[string]string{"__name__": "http_requests_total", "instance": "i1"},
								"values": []any{[]any{1700000000.0, "10"}, []any{1700000060.0, "5"}},
							},
							map[string]any{
								"metric": map[string]string{"__name__": "http_requests_total", "instance": "i2"},
								"values": []any{[]any{1700000000.0, "20"}},
							},
						},
					},
				})
			}
		case "/api/v1/alerts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data":   map[string]any{"alerts": []any{}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := prometheus.New()
	src := telemetry.SourceConfig{
		Kind:             telemetry.KindPrometheus,
		URL:              srv.URL,
		Tenant:           "t1",
		Environment:      "prod",
		ServiceLabel:     "service",
		EnvironmentLabel: "env",
		Services:         map[string]authz.Permission{"svc": authz.PermMetricsRead},
	}
	win := telemetry.TimeRange{
		Start: time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC),
		End:   time.Date(2026, 12, 12, 10, 10, 0, 0, time.UTC),
	}

	disc, err := p.DiscoverMetrics(context.Background(), src, telemetry.MetricDiscoverRequest{
		Query: telemetry.Query{
			Source: "prom", Environment: "prod", Service: "svc",
			Start: win.Start.Format(time.RFC3339), End: win.End.Format(time.RFC3339), Limit: 10,
		},
		Mode: "names",
	})
	if err != nil || disc.Status != telemetry.StatusOK || len(disc.Records) != 2 {
		t.Fatalf("DiscoverMetrics unexpected: status=%q records=%v err=%v", disc.Status, disc.Records, err)
	}

	// Truncation when limit=1 and backend returns 2 series.
	partial, err := p.QueryMetrics(context.Background(), src, telemetry.Query{
		Source: "prom", Environment: "prod", Service: "svc", Metric: "http_requests_total", StepSeconds: 60, Limit: 1,
	}, win)
	if err != nil || !partial.Quality.Truncated || partial.Quality.ResetCount != 1 {
		t.Fatalf("expected truncated counter with 1 reset, got quality=%+v err=%v", partial.Quality, err)
	}

	src.MetricSemantics = map[string]telemetry.MetricSemantic{
		"http_requests_total": {
			Type: telemetry.MetricTypeGauge,
			Unit: "inflight",
		},
	}
	configured, err := p.QueryMetrics(context.Background(), src, telemetry.Query{
		Environment: "prod",
		Service:     "svc",
		Metric:      "http_requests_total",
		StepSeconds: 60,
		Limit:       5,
	}, win)
	if err != nil || configured.Quality.ResetCount != 0 ||
		configured.Quality.MetricType != telemetry.MetricTypeGauge || configured.Quality.Unit != "inflight" {
		t.Fatalf("unexpected configured semantics: %+v err=%v", configured.Quality, err)
	}

	// Empty result.
	empty, err := p.QueryMetrics(context.Background(), src, telemetry.Query{
		Source: "prom", Environment: "prod", Service: "svc", Metric: "empty_metric", StepSeconds: 60, Limit: 5,
	}, win)
	if err != nil || empty.Status != telemetry.StatusEmpty {
		t.Fatalf("expected StatusEmpty, got status=%q err=%v", empty.Status, err)
	}

	// Backend failure.
	failed, err := p.QueryMetrics(context.Background(), src, telemetry.Query{
		Source: "prom", Environment: "prod", Service: "svc", Metric: "fail_metric", StepSeconds: 60, Limit: 5,
	}, win)
	if err == nil || failed.Status != telemetry.StatusFailed {
		t.Fatalf("expected StatusFailed, got status=%q err=%v", failed.Status, err)
	}

	// Empty alerts.
	alerts, err := p.QueryAlerts(context.Background(), src, telemetry.AlertsRequest{})
	if err != nil || alerts.Status != telemetry.StatusEmpty {
		t.Fatalf("expected empty alerts, got status=%q err=%v", alerts.Status, err)
	}

	// Unsupported methods must fail explicitly.
	if _, err := p.SearchLogs(context.Background(), src, telemetry.Query{}, win, false); err == nil {
		t.Fatalf("expected SearchLogs unsupported error")
	}
	if _, err := p.SearchTraces(context.Background(), src, telemetry.Query{}, win); err == nil {
		t.Fatalf("expected SearchTraces unsupported error")
	}
}
