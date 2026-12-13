package telemetry_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/env/telemetry"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers"
)

func setTestTelemetryKey(t *testing.T) {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("generate key: %v", err)
	}
	t.Setenv(telemetry.LocatorKeyEnv, base64.StdEncoding.EncodeToString(key))
}

func principalContext(tenant, user string, roles ...string) context.Context {
	ctx := context.Background()
	ctx = authz.WithPrincipal(ctx, authz.Principal{
		TenantID: tenant,
		UserID:   user,
		Roles:    roles,
	})
	ctx = authz.WithAgentScope(ctx, authz.AgentScopeObservability)
	ctx = context.WithValue(ctx, "client_id", "session-1")
	return ctx
}

func TestPrometheusBaselineCounterResetAndFailureStatus(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/query_range":
			hits.Add(1)
			if r.URL.Query().Get("query") == `broken_metric{env="prod",service="card-service"}` {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"resultType": "matrix",
					"result": []any{
						map[string]any{
							"metric": map[string]string{"__name__": "http_requests_total", "service": "card-service"},
							"values": []any{
								[]any{1700000000.0, "100"},
								[]any{1700000060.0, "150"},
								[]any{1700000120.0, "20"}, // counter reset
							},
						},
					},
				},
			})
		case "/api/v1/alerts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"alerts": []any{
						map[string]any{
							"labels":      map[string]string{"alertname": "HighLatency", "service": "card-service"},
							"annotations": map[string]string{"summary": "p99 latency above 2s"},
							"state":       "firing",
							"activeAt":    time.Now().Add(-5 * time.Minute).UTC().Format(time.RFC3339),
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	sources := map[string]telemetry.SourceConfig{
		"prom": {
			Kind:             telemetry.KindPrometheus,
			URL:              srv.URL,
			Tenant:           "t1",
			Environment:      "prod",
			ServiceLabel:     "service",
			EnvironmentLabel: "env",
			Services:         map[string]authz.Permission{"card-service": authz.PermMetricsRead},
		},
	}
	svc := providers.NewDefaultService(telemetry.WithSources(sources), telemetry.WithPrometheusBaseURL(srv.URL))
	ctx := principalContext("t1", "u1", "oncall")

	q := telemetry.Query{
		Source:        "prom",
		Environment:   "prod",
		Service:       "card-service",
		Start:         "2026-12-12T10:00:00Z",
		End:           "2026-12-12T10:15:00Z",
		BaselineStart: "2026-12-12T09:00:00Z",
		BaselineEnd:   "2026-12-12T09:15:00Z",
		Metric:        "http_requests_total",
		StepSeconds:   60,
		Limit:         10,
	}
	ds, err := svc.QueryMetrics(ctx, q)
	if err != nil {
		t.Fatalf("QueryMetrics failed: %v", err)
	}
	if ds.Status != telemetry.StatusOK {
		t.Fatalf("expected status ok, got %q", ds.Status)
	}
	if ds.BaselineStatus != telemetry.StatusOK || ds.BaselineQuality == nil ||
		ds.BaselineQuality.QueryDigest == ds.Quality.QueryDigest || len(ds.BaselineSeries) == 0 {
		t.Fatalf("baseline lost its independent provenance: %+v", ds.BaselineQuality)
	}
	if ds.Quality.MetricType != telemetry.MetricTypeCounter || ds.Quality.ResetCount != 1 {
		t.Fatalf("expected counter with 1 reset, got type=%q resets=%d", ds.Quality.MetricType, ds.Quality.ResetCount)
	}
	if len(ds.Series) != 1 || len(ds.BaselineSeries) != 1 {
		t.Fatalf("expected incident and baseline series, got %d and %d", len(ds.Series), len(ds.BaselineSeries))
	}
	// Cache hit for identical principal & query should not hit backend again.
	before := hits.Load()
	if _, err := svc.QueryMetrics(ctx, q); err != nil {
		t.Fatalf("cached QueryMetrics failed: %v", err)
	}
	if hits.Load() != before {
		t.Fatalf("expected cache hit for same principal, hits grew from %d to %d", before, hits.Load())
	}
	// Different role must not share cache key.
	adminCtx := principalContext("t1", "u1", "admin")
	if _, err := svc.QueryMetrics(adminCtx, q); err != nil {
		t.Fatalf("admin QueryMetrics failed: %v", err)
	}
	if hits.Load() == before {
		t.Fatalf("expected cache miss for different role set")
	}

	// Cross-tenant access must be denied.
	otherTenantCtx := principalContext("t2", "u2", "admin")
	if _, err := svc.QueryMetrics(otherTenantCtx, q); err == nil {
		t.Fatalf("expected cross-tenant query to fail")
	}

	// Backend HTTP 500 must return StatusFailed, never StatusEmpty.
	broken := q
	broken.Metric = "broken_metric"
	broken.BaselineStart = ""
	broken.BaselineEnd = ""
	failedDS, err := svc.QueryMetrics(ctx, broken)
	if err == nil || failedDS.Status != telemetry.StatusFailed {
		t.Fatalf("expected failed status on backend 500, got status=%q err=%v", failedDS.Status, err)
	}

	// Alerts query.
	alerts, err := svc.QueryAlerts(ctx, telemetry.AlertsRequest{
		MatchLabels: map[string]string{"service": "card-service"},
		States:      []string{"firing"},
	})
	if err != nil {
		t.Fatalf("QueryAlerts failed: %v", err)
	}
	if alerts.Status != telemetry.StatusOK || alerts.Matched != 1 {
		t.Fatalf("expected 1 firing alert, got status=%q matched=%d", alerts.Status, alerts.Matched)
	}
	for _, source := range []string{"missing", "prom"} {
		_, err := svc.QueryAlerts(ctx, telemetry.AlertsRequest{
			Source:      source,
			MatchLabels: map[string]string{"service": "outside", "env": "prod"},
		})
		if err == nil {
			t.Fatalf("accepted unknown source or unauthorized service on %q", source)
		}
	}
}

func TestTempoDependenciesExtraction(t *testing.T) {
	setTestTelemetryKey(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/search" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"metrics": map[string]any{"inspectedTraces": 2},
			"traces": []any{
				map[string]any{
					"traceID":         "0123456789abcdef0123456789abcdef",
					"rootServiceName": "checkoutservice",
					"durationMs":      120.0,
					"spanSet": map[string]any{
						"spans": []any{
							map[string]any{
								"durationNanos": 95000000.0,
								"status":        "error",
								"attributes": []any{
									map[string]any{"key": "peer.service", "value": map[string]any{"stringValue": "paymentservice"}},
								},
							},
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	sources := map[string]telemetry.SourceConfig{
		"tempo": {
			Kind:        telemetry.KindTempo,
			URL:         srv.URL,
			Tenant:      "t1",
			Environment: "prod",
			Services:    map[string]authz.Permission{"checkoutservice": authz.PermLogsRead},
		},
	}
	svc := providers.NewDefaultService(telemetry.WithSources(sources))
	ctx := principalContext("t1", "u1", "oncall")

	graph, err := svc.GetDependencies(ctx, telemetry.DependencyRequest{
		Source:      "tempo",
		Environment: "prod",
		Service:     "checkoutservice",
		Start:       "2026-12-12T10:00:00Z",
		End:         "2026-12-12T10:15:00Z",
	})
	if err != nil {
		t.Fatalf("GetDependencies failed: %v", err)
	}
	if graph.Status != telemetry.StatusOK || len(graph.Edges) != 1 {
		t.Fatalf("expected 1 dependency edge, got status=%q edges=%+v", graph.Status, graph.Edges)
	}
	edge := graph.Edges[0]
	if edge.Caller != "checkoutservice" || edge.Callee != "paymentservice" || edge.ErrorCount != 1 {
		t.Fatalf("unexpected dependency edge: %+v", edge)
	}
}
