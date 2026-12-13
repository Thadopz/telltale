package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/env"
	"github.com/Thadopz/telltale/internal/env/codeintel"
	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/sandbox"
	"github.com/Thadopz/telltale/internal/envbridge"
	"github.com/Thadopz/telltale/internal/runner"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

func TestReplayDoesNotCreateLiveFacts(t *testing.T) {
	got := convertResult(envbridge.Result{
		Answer: "Replay hypothesis",
		Replay: &env.ReplayReport{ReplayAssessment: env.ReplayAssessment{
			Outcome: "hypothesis", Service: "api", Fault: "cpu", ScanID: "scan", SupportID: "inspect",
		}},
	})
	if len(got.Hypotheses) != 1 || got.Hypotheses[0].Service != "api" ||
		len(got.ClaimSet.Claims) != 0 || len(got.CoverageReports) != 0 || len(got.RetainedHypotheses) != 0 {
		t.Fatalf("unexpected replay projection: %+v", got)
	}
}

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "-c" {
		if err := runCompatibleAgent(os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		return
	}
	os.Exit(m.Run())
}

func TestRunRequiresVerifiedSubmissionFromRealProcess(t *testing.T) {
	t.Run("accepted", func(t *testing.T) {
		executor, ctx := realProcess(t, "test-accepted", 15*time.Second)
		var events []runner.StreamEvent
		result, err := executor.Stream(ctx, runner.Request{Question: "Inspect OpenPool", ConversationID: "codex"}, func(event runner.StreamEvent) error {
			events = append(events, event)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(result.CoverageReports) != 1 || result.CoverageReports[0].Status != evidence.CoverageStaticallySupported ||
			len(result.EvidenceIDs) != 1 || result.TraceSummary.EvidenceCount != 1 ||
			!strings.Contains(result.Answer, "OpenPool") || strings.Contains(result.Answer, "unverified stdout") {
			t.Fatalf("unexpected runner result: %+v", result)
		}
		if len(events) != 2 || events[0].Name != "thinking" || events[1].Name != "draft_message" || events[1].Data != result.Answer {
			t.Fatalf("unexpected stream: %+v", events)
		}
	})
	t.Run("unsubmitted", func(t *testing.T) {
		executor, ctx := realProcess(t, "test-unsubmitted", 15*time.Second)
		_, err := executor.Run(ctx, runner.Request{Question: "Inspect OpenPool"})
		if err == nil || !strings.Contains(err.Error(), "without an accepted MCP diagnosis submission") {
			t.Fatalf("stdout bypassed the submission gate: %v", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		executor, ctx := realProcess(t, "test-timeout", time.Second)
		_, err := executor.Run(ctx, runner.Request{Question: "Inspect OpenPool"})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected process timeout, got %v", err)
		}
	})
}

func realProcess(t *testing.T, scenario string, timeout time.Duration) (*Runner, context.Context) {
	t.Helper()
	source := t.TempDir()
	if err := os.Mkdir(filepath.Join(source, "internal"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "internal", "pool.go"), []byte("package pool\nfunc OpenPool() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	code, err := codeintel.NewService(codeintel.Config{Enabled: true, Root: source, ServiceName: "orders"})
	if err != nil {
		t.Fatal(err)
	}
	workspace, err := sandbox.Open("run-codex", sandbox.Options{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := workspace.Close(); err != nil {
			t.Error(err)
		}
	})
	ctx := authz.WithPrincipal(t.Context(), authz.Principal{UserID: "operator", Roles: []string{"code_reader"}})
	ctx = sandbox.WithWorkspace(ctx, workspace)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	executor, err := New(Config{Command: executable, Model: scenario, Timeout: timeout}, func(ctx context.Context, conversationID string) (*env.Session, error) {
		return env.NewSession(ctx, conversationID, env.Backends{Code: code})
	})
	if err != nil {
		t.Fatal(err)
	}
	return executor, ctx
}

func runCompatibleAgent(args []string) error {
	sandboxFlag := slices.Index(args, "--sandbox")
	modelFlag := slices.Index(args, "--model")
	if sandboxFlag < 0 || sandboxFlag+1 >= len(args) || args[sandboxFlag+1] != "read-only" ||
		modelFlag < 0 || modelFlag+1 >= len(args) || !slices.Contains(args, "exec") || args[len(args)-1] != "-" {
		return fmt.Errorf("unexpected Codex command flags")
	}
	if !slices.Contains(args, "project_doc_max_bytes=0") {
		return fmt.Errorf("diagnosis must exclude development instructions")
	}
	if !slices.Contains(args, `approval_policy="never"`) || !slices.Contains(args, `features.shell_tool=false`) {
		return fmt.Errorf("missing execution restrictions")
	}
	if !slices.Contains(args, `mcp_servers.telltale.tools.submit_diagnosis.approval_mode="approve"`) {
		return fmt.Errorf("noninteractive session must allow local diagnosis submission")
	}
	for _, arg := range args {
		if strings.Contains(arg, "approval_mode=") && arg != `mcp_servers.telltale.tools.submit_diagnosis.approval_mode="approve"` {
			return fmt.Errorf("unexpected tool approval override %q", arg)
		}
	}
	data, err := os.ReadFile("manifest.json")
	if err != nil {
		return err
	}
	var manifest sandbox.Manifest
	if err := json.Unmarshal(data, &manifest); err != nil || manifest.RunID != "run-codex" {
		return fmt.Errorf("working directory does not contain the expected run manifest")
	}
	prompt, err := io.ReadAll(os.Stdin)
	if err != nil || !strings.Contains(string(prompt), "Inspect OpenPool") {
		return fmt.Errorf("diagnostic question was not passed through stdin")
	}
	if args[modelFlag+1] == "test-timeout" {
		time.Sleep(10 * time.Second)
		return nil
	}
	fmt.Println(`{"answer":"unverified stdout"}`)
	if args[modelFlag+1] == "test-unsubmitted" {
		return nil
	}

	var address string
	for _, arg := range args {
		if config, ok := strings.CutPrefix(arg, "mcp_servers.telltale.url="); ok {
			address, err = strconv.Unquote(config)
			if err != nil {
				return err
			}
		}
	}
	if !strings.HasPrefix(address, "http://127.0.0.1:") || os.Getenv(tokenVariable) == "" {
		return fmt.Errorf("missing authenticated loopback MCP configuration")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		return fmt.Errorf("MCP accepted an unauthenticated request")
	}
	connection, err := client.NewStreamableHttpClient(address, transport.WithHTTPHeaders(map[string]string{
		"Authorization": "Bearer " + os.Getenv(tokenVariable),
	}))
	if err != nil {
		return err
	}
	defer connection.Close()
	if err := connection.Start(ctx); err != nil {
		return err
	}
	var initialize mcp.InitializeRequest
	initialize.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initialize.Params.ClientInfo = mcp.Implementation{Name: "telltale-compatible-agent", Version: "1"}
	if _, err := connection.Initialize(ctx, initialize); err != nil {
		return err
	}
	var observation evidence.Envelope
	if err := agentCall(ctx, connection, "code_search", map[string]any{"query": "OpenPool", "mode": "symbol"}, &observation); err != nil {
		return err
	}
	if observation.Evidence == nil {
		return fmt.Errorf("no source data obtained through MCP")
	}
	claim := evidence.CandidateClaim{
		ClaimID: "implementation", ClaimType: evidence.ClaimImplementationContains,
		AssertionKind: evidence.AssertionImplementation, Subject: evidence.SubjectRef{Service: "orders"},
		Fields: map[string]any{"symbol": "OpenPool"}, EvidenceIDs: []string{"ev_unobserved"},
	}
	for _, accept := range []bool{false, true} {
		if accept {
			claim.EvidenceIDs = []string{observation.Evidence.EvidenceID}
		}
		var verdict struct {
			Accepted bool   `json:"accepted"`
			Answer   string `json:"answer"`
		}
		if err := agentCall(ctx, connection, "submit_diagnosis", map[string]any{
			"claim_set": evidence.ClaimSet{SchemaVersion: evidence.ClaimSchemaVersion, Claims: []evidence.CandidateClaim{claim}},
			"draft":     "unverified stdout",
		}, &verdict); err != nil {
			return err
		}
		if verdict.Accepted != accept || accept && !strings.Contains(verdict.Answer, "OpenPool") {
			return fmt.Errorf("unexpected submission verdict: %+v", verdict)
		}
	}
	return nil
}

func agentCall(ctx context.Context, connection *client.Client, name string, args any, destination any) error {
	request := mcp.CallToolRequest{}
	request.Params.Name = name
	request.Params.Arguments = args
	output, err := connection.CallTool(ctx, request)
	if err != nil {
		return err
	}
	if output.IsError {
		return fmt.Errorf("%s failed: %+v", name, output.Content)
	}
	payload, err := json.Marshal(output.StructuredContent)
	if err != nil {
		return err
	}
	return json.Unmarshal(payload, destination)
}
