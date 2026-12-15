//go:build networklab

package codex

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/env"
	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/sandbox"
	"github.com/Thadopz/telltale/internal/env/telemetry"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers"
	"github.com/Thadopz/telltale/internal/env/verifier"
	"github.com/Thadopz/telltale/internal/envbridge"
	"github.com/mark3labs/mcp-go/mcp"
)

type labWindow struct {
	Start int64
	End   int64
}

type labCase struct {
	Service  string
	Baseline labWindow
	Incident labWindow
}

// Only the anonymized windows are loaded here. Scoring reads the injection log separately.
func TestNetworkLab(t *testing.T) {
	if os.Getenv("LAB_CODEX") == "" {
		t.Skip("requires explicit LAB_CODEX executable and a local Prometheus lab")
	}
	for _, key := range []string{"LAB_CODEX", "LAB_DATA", "LAB_RESULTS"} {
		if !filepath.IsAbs(os.Getenv(key)) {
			t.Fatalf("set %s to an absolute path", key)
		}
	}
	raw, err := os.ReadFile(filepath.Join(os.Getenv("LAB_DATA"), "windows.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []labCase
	if err := json.Unmarshal(raw, &cases); err != nil || len(cases) == 0 {
		t.Fatalf("invalid windows: %v", err)
	}
	serviceName := regexp.MustCompile(`^svc-[0-9a-f]{6}$`)
	for _, c := range cases {
		if !serviceName.MatchString(c.Service) ||
			c.Baseline.Start >= c.Baseline.End || c.Baseline.End >= c.Incident.Start || c.Incident.Start >= c.Incident.End {
			t.Fatal("invalid case")
		}
		t.Run(c.Service, func(t *testing.T) {
			runNetworkCase(t, c)
		})
	}
}

func runNetworkCase(t *testing.T, c labCase) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	id := c.Service
	dir := filepath.Join(os.Getenv("LAB_RESULTS"), id)
	must(os.Mkdir(dir, 0700))
	write := func(file string, value any) {
		data, err := json.Marshal(value)
		must(err)
		must(os.WriteFile(filepath.Join(dir, file), data, 0600))
	}
	key := make([]byte, 32)
	_, err := rand.Read(key)
	must(err)
	t.Setenv(telemetry.LocatorKeyEnv, base64.StdEncoding.EncodeToString(key))
	source := telemetry.SourceConfig{
		Kind:   telemetry.KindPrometheus,
		URL:    "http://127.0.0.1:19138",
		Tenant: "offline", Environment: "lab",
		Services:     map[string]authz.Permission{id: authz.PermMetricsRead},
		ServiceLabel: "service", EnvironmentLabel: "environment",
	}
	if os.Getenv("LAB_CALIBRATION") == "1" {
		source.ComparisonStepSeconds = 1
		source.NoiseFloors = map[string]float64{
			"lab_tcp_echo_rtt_seconds": 0.001,
			"lab_udp_echo_rtt_seconds": 0.001,
		}
		source.MetricSemantics = map[string]telemetry.MetricSemantic{
			"lab_tcp_echo_rtt_seconds": {Type: telemetry.MetricTypeGauge, Unit: "seconds"},
			"lab_udp_echo_rtt_seconds": {Type: telemetry.MetricTypeGauge, Unit: "seconds"},
		}
	}
	svc := providers.NewDefaultService(telemetry.WithSources(map[string]telemetry.SourceConfig{
		"network": source,
	}))
	ws, err := sandbox.Open("lab-"+id, sandbox.Options{Root: t.TempDir(), Retention: sandbox.RemoveOnClose})
	must(err)
	defer ws.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	ctx = authz.WithPrincipal(ctx, authz.Principal{UserID: "probe", TenantID: "offline", Roles: []string{"oncall"}})
	ctx = sandbox.WithWorkspace(authz.WithQuietLogging(ctx), ws)
	session, err := env.NewSession(ctx, "lab-"+id, env.Backends{Telemetry: svc})
	must(err)
	defer session.Close()
	stamp := func(unix int64) string {
		return time.Unix(unix, 0).UTC().Format(time.RFC3339)
	}
	request := env.WindowRequest{
		Source: "network", Environment: "lab", Service: id,
		Start: stamp(c.Incident.Start), End: stamp(c.Incident.End),
		BaselineStart: stamp(c.Baseline.Start), BaselineEnd: stamp(c.Baseline.End),
	}
	payload, err := json.Marshal(request)
	must(err)
	question := "Classify this isolated network interval using only telltale. Call compare_windows with " + string(payload) +
		" to read all metrics. Compare TCP application RTT, kernel TCP retransmissions and independent UDP echo probes with baseline. " +
		"Use measured values. Report uncertainty and a competing explanation or limitation. " +
		"Return only JSON with verdict (delay, loss, normal or insufficient), reason and limitation (strings). At most 6 reads."
	b := envbridge.New(session, envbridge.Options{Question: question})
	server := b.Server()
	var mu sync.Mutex
	var calls []map[string]any
	reads := 0
	for name, tool := range server.ListTools() {
		server.DeleteTools(name)
		if name != "compare_windows" && name != "query_metrics" && name != "describe_metrics" {
			continue
		}
		server.AddTool(tool.Tool, func(c context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			mu.Lock()
			defer mu.Unlock()
			reads++
			if reads > 6 {
				return mcp.NewToolResultError("Budget exhausted. Finish now."), nil
			}
			result, e := tool.Handler(c, r)
			row := map[string]any{"name": name, "args": r.Params.Arguments}
			if e != nil {
				row["error"] = e.Error()
			}
			if result != nil {
				row["result"] = result.StructuredContent
				row["failed"] = result.IsError
				if out, ok := result.StructuredContent.(evidence.Envelope); ok && out.Evidence != nil {
					row["valid"] = verifier.VerifyEnvelope(out) == nil
				}
			}
			calls = append(calls, row)
			return result, e
		})
	}
	address, token, stop, err := startBridge(ctx, b)
	must(err)
	defer stop()
	write("prompt.json", question)
	runner := Runner{config: Config{Model: "gpt-6.1-terra"}}
	args := runner.arguments(address)
	args = append(args[:len(args)-1], "-c", `model_reasoning_effort="low"`, "--json", "-")
	cmd := exec.CommandContext(ctx, os.Getenv("LAB_CODEX"), args...)
	cmd.Dir, err = ws.WorkingDirectory()
	must(err)
	cmd.Env = childEnvironment(cmd.Environ(), token)
	cmd.Stdin = strings.NewReader(question)
	cmd.WaitDelay = time.Second
	for _, name := range []string{"events.jsonl", "stderr.log"} {
		file, e := os.Create(filepath.Join(dir, name))
		must(e)
		defer file.Close()
		if name == "events.jsonl" {
			cmd.Stdout = file
		} else {
			cmd.Stderr = file
		}
	}
	start := time.Now()
	err = cmd.Run()
	elapsed := time.Since(start).Seconds()
	mu.Lock()
	defer mu.Unlock()
	write("audit.json", map[string]any{
		"seconds": elapsed, "calls": calls, "reads": reads, "exit": fmt.Sprint(err),
	})
	t.Log(id, elapsed, reads, err)
	must(err)
}
