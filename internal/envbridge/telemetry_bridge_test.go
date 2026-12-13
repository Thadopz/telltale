package envbridge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/env"
	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/sandbox"
	"github.com/Thadopz/telltale/internal/env/telemetry"
	telemetryproviders "github.com/Thadopz/telltale/internal/env/telemetry/providers"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers/replay"
	"github.com/Thadopz/telltale/internal/env/verifier"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
)

func TestBridgeExposesUnifiedTelemetryToolsAndReplayMaterialization(t *testing.T) {
	root := t.TempDir()
	metricsCSV := strings.Join([]string{
		"time,card-service_cpu",
		"2026-12-12T10:00:00Z,12.0",
		"2026-12-12T10:01:00Z,91.0",
	}, "\n")
	tracesCSV := strings.Join([]string{
		"traceID,spanID,parentSpanID,serviceName,operationName,startTime,duration_ms,statusCode",
		"tr1,s1,,card-service,Authorize,2026-12-12T10:01:00Z,210,error",
		"tr1,s2,s1,ledger-service,Post,2026-12-12T10:01:00Z,190,error",
	}, "\n")
	if err := os.WriteFile(filepath.Join(root, "m.csv"), []byte(metricsCSV), 0o644); err != nil {
		t.Fatalf("write metrics: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "t.csv"), []byte(tracesCSV), 0o644); err != nil {
		t.Fatalf("write traces: %v", err)
	}
	manifestBytes, _ := json.Marshal(replay.Manifest{
		Cases: map[string]replay.CaseEntry{
			"c1": {MetricsFile: "m.csv", TracesFile: "t.csv", Services: []string{"card-service", "ledger-service"}},
		},
	})
	manifestPath := filepath.Join(root, "manifest.json")
	if err := os.WriteFile(manifestPath, manifestBytes, 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	telSvc := telemetryproviders.NewDefaultService(telemetry.WithSources(map[string]telemetry.SourceConfig{
		"offline": {
			Kind:         telemetry.KindReplay,
			Tenant:       "t1",
			Environment:  "eval",
			ManifestPath: manifestPath,
			RootDir:      root,
			Services: map[string]authz.Permission{
				"card-service":   authz.PermMetricsRead,
				"ledger-service": authz.PermMetricsRead,
			},
		},
	}))

	ws, err := sandbox.Open("run-bridge-telemetry", sandbox.Options{
		Root:      t.TempDir(),
		Retention: sandbox.RemoveOnClose,
	})
	if err != nil {
		t.Fatalf("open sandbox: %v", err)
	}
	defer ws.Close()

	ctx := authz.WithPrincipal(context.Background(), authz.Principal{
		TenantID: "t1",
		UserID:   "u1",
		Roles:    []string{"oncall"},
	})
	ctx = authz.WithAgentScope(ctx, authz.AgentScopeObservability)
	ctx = sandbox.WithWorkspace(ctx, ws)

	session, err := env.NewSession(ctx, "conv-1", env.Backends{Telemetry: telSvc})
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	defer session.Close()

	bridge := New(session, Options{Question: "check card-service"})
	cli, err := client.NewInProcessClient(bridge.Server())
	if err != nil {
		t.Fatalf("in-process client: %v", err)
	}
	defer cli.Close()
	if _, err := cli.Initialize(ctx, mcp.InitializeRequest{}); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	listed, err := cli.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	names := make([]string, 0, len(listed.Tools))
	for _, item := range listed.Tools {
		names = append(names, item.Name)
		if item.Name == "inspect_service" || item.Name == "compare_windows" {
			fields := item.InputSchema.Properties
			for _, field := range []string{"service", "source", "metrics", "instance", "labels", "log_source", "trace_source"} {
				want := item.Name == "compare_windows" || (field != "log_source" && field != "trace_source")
				if _, exists := fields[field]; exists != want {
					t.Fatalf("%s schema field %s present=%v, want %v", item.Name, field, exists, want)
				}
			}
		}
	}
	for _, want := range []string{
		"discover_telemetry",
		"scan_anomalies",
		"inspect_service",
		"compare_windows",
		"analyze_propagation",
		"discover_metrics",
		"describe_metrics",
		"resolve_entities",
		"query_metrics",
		"query_metric_batch",
		"search_logs",
		"search_changes",
		"search_traces",
		"get_dependencies",
		"read_evidence",
	} {
		if !slices.Contains(names, want) {
			t.Fatalf("missing expected telemetry MCP tool %q in %v", want, names)
		}
	}

	callRes, err := cli.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name: "query_metrics",
			Arguments: map[string]any{
				"source":      "offline",
				"environment": "eval",
				"service":     "card-service",
				"start":       "2026-12-12T10:00:00Z",
				"end":         "2026-12-12T10:05:00Z",
				"metric":      "cpu",
				"case_id":     "c1",
				"materialize": true,
			},
		},
	})
	if err != nil || callRes.IsError {
		t.Fatalf("query_metrics call failed: isError=%v err=%v", callRes.IsError, err)
	}
	var envRes evidence.Envelope
	rawBytes, _ := json.Marshal(callRes.StructuredContent)
	if err := json.Unmarshal(rawBytes, &envRes); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if envRes.Status != evidence.StatusSuccess {
		t.Fatalf("expected success envelope, got %+v", envRes)
	}
	if len(session.Artifacts().Artifacts) == 0 {
		t.Fatalf("expected materialized artifact in sandbox")
	}

	for _, tc := range []struct {
		name     string
		kind     string
		baseline bool
	}{
		{"get_dependencies", evidence.ObservationDependencyEdge, false},
		{"search_traces", evidence.ObservationTraceSpan, false},
		{"inspect_service", evidence.ObservationMCPToolResult, false},
		{"compare_windows", evidence.ObservationMCPToolResult, true},
		{"analyze_propagation", evidence.ObservationDependencyEdge, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{
				"source":      "offline",
				"environment": "eval",
				"service":     "card-service",
				"start":       "2026-12-12T10:00:01Z",
				"end":         "2026-12-12T10:02:00Z",
				"case_id":     "c1",
			}
			if tc.baseline {
				args["baseline_start"] = "2026-12-12T09:59:00Z"
				args["baseline_end"] = "2026-12-12T10:00:00Z"
			}
			res, err := cli.CallTool(ctx, mcp.CallToolRequest{
				Params: mcp.CallToolParams{Name: tc.name, Arguments: args},
			})
			if err != nil || res.IsError {
				t.Fatalf("call failed: %v %+v", err, res)
			}
			var out evidence.Envelope
			raw, err := json.Marshal(res.StructuredContent)
			if err != nil || json.Unmarshal(raw, &out) != nil || out.Evidence == nil {
				t.Fatalf("missing evidence: %s", raw)
			}
			if err := verifier.VerifyEnvelope(out); err != nil {
				t.Fatal(err)
			}
			ev := out.Evidence
			if ev.Provenance.SourceKind != "replay" || ev.Provenance.RuntimeVerified ||
				len(ev.Observations) == 0 || ev.Observations[len(ev.Observations)-1].Kind != tc.kind {
				t.Fatalf("unexpected replay evidence: %s", raw)
			}
		})
	}
}
