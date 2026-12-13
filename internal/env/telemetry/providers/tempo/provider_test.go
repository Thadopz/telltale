package tempo_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/env/telemetry"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers/tempo"
)

func TestTempoProviderSearchReadAndDependencyContract(t *testing.T) {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	t.Setenv(telemetry.LocatorKeyEnv, base64.StdEncoding.EncodeToString(key))

	traceID := "0123456789abcdef0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"metrics": map[string]any{"inspectedTraces": 1},
				"traces": []any{
					map[string]any{
						"traceID":         traceID,
						"rootServiceName": "frontend",
						"durationMs":      80.0,
						"spanSet": map[string]any{
							"spans": []any{
								map[string]any{
									"durationNanos": 50000000.0,
									"status":        "ok",
									"attributes": []any{
										map[string]any{"key": "peer.service", "value": map[string]any{"stringValue": "checkout"}},
									},
								},
							},
						},
					},
				},
			})
		case "/api/traces/" + traceID:
			_ = json.NewEncoder(w).Encode(map[string]any{"batches": []any{map[string]any{"resource": "frontend"}}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := tempo.New()
	src := telemetry.SourceConfig{
		Kind:        telemetry.KindTempo,
		URL:         srv.URL,
		Tenant:      "t1",
		Environment: "prod",
		Permission:  authz.PermLogsRead,
		Services:    map[string]authz.Permission{"frontend": authz.PermLogsRead},
	}
	ctx := authz.WithPrincipal(context.Background(), authz.Principal{TenantID: "t1", UserID: "u1", Roles: []string{"oncall"}})
	ctx = authz.WithAgentScope(ctx, authz.AgentScopeObservability)
	ctx = context.WithValue(ctx, "client_id", "sess-tempo")
	win := telemetry.TimeRange{
		Start: time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC),
		End:   time.Date(2026, 12, 12, 10, 10, 0, 0, time.UTC),
	}

	res, err := p.SearchTraces(ctx, src, telemetry.Query{
		Source: "tempo", Environment: "prod", Service: "frontend",
		Start: win.Start.Format(time.RFC3339), End: win.End.Format(time.RFC3339), Limit: 5,
	}, win)
	if err != nil || res.Status != telemetry.StatusOK || len(res.Traces) != 1 {
		t.Fatalf("SearchTraces unexpected: status=%q len=%d err=%v", res.Status, len(res.Traces), err)
	}
	if ref, _ := res.Traces[0]["evidence_ref"].(string); ref == "" {
		t.Fatalf("expected signed evidence_ref on trace")
	}

	rawTrace, err := p.ReadTrace(ctx, src, telemetry.Locator{TraceID: traceID})
	if err != nil || len(rawTrace) == 0 {
		t.Fatalf("ReadTrace failed: %v", err)
	}
	if _, err := p.ReadTrace(ctx, src, telemetry.Locator{TraceID: "invalid-id"}); err == nil {
		t.Fatalf("expected invalid trace ID error")
	}

	deps, err := p.GetDependencies(ctx, src, telemetry.DependencyRequest{
		Source: "tempo", Environment: "prod", Service: "frontend",
		Start: win.Start.Format(time.RFC3339), End: win.End.Format(time.RFC3339), Limit: 5,
	}, win)
	if err != nil || deps.Status != telemetry.StatusOK || len(deps.Edges) != 1 || deps.Edges[0].Callee != "checkout" {
		t.Fatalf("GetDependencies unexpected: %+v err=%v", deps, err)
	}
}
