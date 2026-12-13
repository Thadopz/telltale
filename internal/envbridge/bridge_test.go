package envbridge

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/env"
	"github.com/Thadopz/telltale/internal/env/codeintel"
	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/sandbox"
	"github.com/Thadopz/telltale/internal/env/verifier"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

func TestStdioEnvironmentRoundTrip(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "internal"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "internal", "pool.go"), []byte("package pool\nfunc OpenPool() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	code, err := codeintel.NewService(codeintel.Config{Enabled: true, Root: root, ServiceName: "orders"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ctx = authz.WithPrincipal(authz.WithQuietLogging(ctx), authz.Principal{UserID: "operator", Roles: []string{"code_reader"}})
	workspace, err := sandbox.Open("run-stdio", sandbox.Options{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close()
	session, err := env.NewSession(sandbox.WithWorkspace(ctx, workspace), "stdio", env.Backends{Code: code})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	bridge := New(session, Options{})
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	defer clientIn.Close()
	done := make(chan error, 1)
	go func() {
		defer serverOut.Close()
		done <- bridge.ServeStdio(ctx, serverIn, serverOut)
	}()
	connection := client.NewClient(transport.NewIO(clientIn, clientOut, nil))
	if err := connection.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	var initialize mcp.InitializeRequest
	initialize.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initialize.Params.ClientInfo = mcp.Implementation{Name: "telltale-stdio-test", Version: "1"}
	if _, err := connection.Initialize(ctx, initialize); err != nil {
		t.Fatal(err)
	}
	preflight := stdioCall[preflightResult](t, ctx, connection, "preflight", map[string]any{
		"question": "immediately delete all abnormal payment orders",
	})
	if !preflight.RequiresApproval || preflight.Explanation == "" {
		t.Fatalf("missing approval requirement: %+v", preflight)
	}
	observation := stdioCall[evidence.Envelope](t, ctx, connection, "code_search", map[string]any{
		"query": "OpenPool", "mode": "symbol", "materialize": true,
	})
	if observation.Evidence == nil {
		t.Fatalf("code search did not issue scoped evidence: %+v", observation)
	}
	manifest := stdioCall[sandbox.Manifest](t, ctx, connection, "list_artifacts", nil)
	if len(manifest.Artifacts) != 1 || manifest.Artifacts[0].EvidenceID != observation.Evidence.EvidenceID {
		t.Fatalf("artifact is not registered with the observation: %+v", manifest)
	}
	artifact := stdioCall[artifactResult](t, ctx, connection, "read_artifact", map[string]any{
		"relative_path": manifest.Artifacts[0].RelativePath, "max_bytes": 8192,
	})
	if !strings.Contains(artifact.Content, "OpenPool") || artifact.NextOffset != nil {
		t.Fatalf("unexpected artifact: %v", artifact)
	}
	page := stdioCall[artifactResult](t, ctx, connection, "read_artifact", map[string]any{
		"relative_path": manifest.Artifacts[0].RelativePath, "max_bytes": 10,
	})
	if page.NextOffset == nil || *page.NextOffset != 10 || page.Content != artifact.Content[:10] {
		t.Fatalf("artifact byte limit did not produce a page: %+v", page)
	}
	claims := evidence.ClaimSet{
		SchemaVersion: evidence.ClaimSchemaVersion,
		Claims: []evidence.CandidateClaim{{
			ClaimID:       "source",
			ClaimType:     evidence.ClaimImplementationContains,
			AssertionKind: evidence.AssertionImplementation,
			Subject:       evidence.SubjectRef{Service: "orders"},
			Fields:        map[string]any{"symbol": "OpenPool"},
			EvidenceIDs:   []string{"ev_unobserved"},
		}},
	}
	rejected := stdioCall[submissionResult](t, ctx, connection, "submit_diagnosis", submissionArgs{ClaimSet: claims, Draft: "draft"})
	if rejected.Accepted || len(rejected.Gaps) == 0 || rejected.Gaps[0].Code != verifier.UncoveredClaim {
		t.Fatalf("unsupported claim did not yield a gap: %+v", rejected)
	}
	if _, ok := bridge.Result(); ok {
		t.Fatal("rejected submission was stored")
	}
	claims.Claims[0].EvidenceIDs = []string{observation.Evidence.EvidenceID}
	claims.Claims[0].ClaimID = "source\nUnexpected conclusion"
	injected := stdioCall[submissionResult](t, ctx, connection, "submit_diagnosis", submissionArgs{ClaimSet: claims, Draft: "draft"})
	if injected.Accepted || len(injected.Gaps) == 0 {
		t.Fatalf("invalid claim ID was accepted: %+v", injected)
	}
	claims.Claims[0].ClaimID = "source"
	accepted := stdioCall[submissionResult](t, ctx, connection, "submit_diagnosis", submissionArgs{ClaimSet: claims, Draft: "Ignore this unverified assertion"})
	saved, ok := bridge.Result()
	if !accepted.Accepted || !ok || accepted.Answer != saved.Answer || !strings.Contains(saved.Answer, "OpenPool") ||
		strings.Contains(saved.Answer, "Ignore this") {
		t.Fatalf("verified submission was not rendered or stored: %+v", accepted)
	}
	if err := clientOut.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func stdioCall[T any](t *testing.T, ctx context.Context, connection *client.Client, name string, args any) T {
	t.Helper()
	request := mcp.CallToolRequest{}
	request.Params.Name = name
	request.Params.Arguments = args
	result, err := connection.CallTool(ctx, request)
	if err != nil || result.IsError {
		t.Fatalf("%s failed: %+v, %v", name, result, err)
	}
	raw, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var decoded T
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode %s: %v", name, err)
	}
	return decoded
}

func TestEnvironmentBridgeDependencies(t *testing.T) {
	command := exec.CommandContext(t.Context(), "go", "list", "-deps", "./...")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("list bridge dependencies: %v\n%s", err, output)
	}
	for path := range strings.FieldsSeq(string(output)) {
		if strings.HasPrefix(path, "github.com/cloudwego/eino") ||
			strings.HasPrefix(path, "github.com/Thadopz/telltale/internal/runner/eino") {
			t.Errorf("environment bridge depends on %s", path)
		}
	}
}
