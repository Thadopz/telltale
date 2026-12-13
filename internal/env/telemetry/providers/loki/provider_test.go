package loki_test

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
	"github.com/Thadopz/telltale/internal/env/telemetry/providers/loki"
)

func TestLokiProviderPaginationEmptyAndFailureContract(t *testing.T) {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	t.Setenv(telemetry.LocatorKeyEnv, base64.StdEncoding.EncodeToString(key))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		switch {
		case q == `{env="prod",service="svc"} |= "none"`:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data":   map[string]any{"resultType": "streams", "result": []any{}},
			})
		case q == `{env="prod",service="svc"} |= "boom"`:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"resultType": "streams",
					"result": []any{
						map[string]any{
							"stream": map[string]string{"env": "prod", "service": "svc"},
							"values": [][]string{
								{"1700000001000000000", "line one"},
								{"1700000002000000000", "line two"},
							},
						},
					},
				},
			})
		}
	}))
	defer srv.Close()

	p := loki.New()
	src := telemetry.SourceConfig{
		Kind:             telemetry.KindLoki,
		URL:              srv.URL,
		Tenant:           "t1",
		Environment:      "prod",
		ServiceLabel:     "service",
		EnvironmentLabel: "env",
		Services:         map[string]authz.Permission{"svc": authz.PermLogsRead},
	}
	ctx := authz.WithPrincipal(context.Background(), authz.Principal{TenantID: "t1", UserID: "u1", Roles: []string{"oncall"}})
	ctx = authz.WithAgentScope(ctx, authz.AgentScopeObservability)
	ctx = context.WithValue(ctx, "client_id", "sess-loki")
	win := telemetry.TimeRange{
		Start: time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC),
		End:   time.Date(2026, 12, 12, 10, 10, 0, 0, time.UTC),
	}

	baseQ := telemetry.Query{
		Source: "loki", Environment: "prod", Service: "svc",
		Start: win.Start.Format(time.RFC3339), End: win.End.Format(time.RFC3339), Limit: 1,
	}
	page1, err := p.SearchLogs(ctx, src, baseQ, win, false)
	if err != nil || len(page1.Entries) != 1 || page1.NextCursor == "" || !page1.Quality.Truncated {
		t.Fatalf("unexpected page1: len=%d cursor=%q truncated=%v err=%v", len(page1.Entries), page1.NextCursor, page1.Quality.Truncated, err)
	}
	nextQ := baseQ
	nextQ.Cursor = page1.NextCursor
	page2, err := p.SearchLogs(ctx, src, nextQ, win, false)
	if err != nil || len(page2.Entries) != 1 || page2.Entries[0].Snippet != "line two" {
		t.Fatalf("unexpected page2: entries=%+v err=%v", page2.Entries, err)
	}

	emptyQ := baseQ
	emptyQ.Keyword = "none"
	emptyRes, err := p.SearchLogs(ctx, src, emptyQ, win, false)
	if err != nil || emptyRes.Status != telemetry.StatusEmpty {
		t.Fatalf("expected StatusEmpty, got status=%q err=%v", emptyRes.Status, err)
	}

	failQ := baseQ
	failQ.Keyword = "boom"
	failRes, err := p.SearchLogs(ctx, src, failQ, win, false)
	if err == nil || failRes.Status != telemetry.StatusFailed {
		t.Fatalf("expected StatusFailed, got status=%q err=%v", failRes.Status, err)
	}
}
