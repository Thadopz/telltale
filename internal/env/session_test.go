package env

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/env/codeintel"
	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/knowledge/documentpolicy"
	"github.com/Thadopz/telltale/internal/env/sandbox"
	"github.com/Thadopz/telltale/internal/env/sqlobserve"
	"github.com/Thadopz/telltale/internal/env/verifier"
	"github.com/gogf/gf/v2/frame/g"
	"github.com/gogf/gf/v2/os/gcfg"
)

func configureTestSandbox(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	settings, err := json.Marshal(map[string]any{
		"sandbox": map[string]any{"root": root},
	})
	if err != nil {
		t.Fatal(err)
	}
	config, err := gcfg.NewAdapterContent(string(settings))
	if err != nil {
		t.Fatal(err)
	}
	previous := g.Cfg().GetAdapter()
	g.Cfg().SetAdapter(config)
	t.Cleanup(func() {
		g.Cfg().SetAdapter(previous)
	})
	return root
}

func TestSessionIssuesStaticEvidenceFromConfiguredSnapshot(t *testing.T) {
	sandboxRoot := configureTestSandbox(t)
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "internal"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "internal", "pool.go"), []byte("package pool\n\nfunc OpenPool() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	code, err := codeintel.NewService(codeintel.Config{
		Enabled:     true,
		Repository:  codeintel.RepositoryName,
		ServiceName: "orders",
		Root:        root,
		Revision:    "snapshot-revision",
		Include:     []string{"internal/**"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := authz.WithPrincipal(t.Context(), authz.Principal{
		UserID:   "operator",
		TenantID: "tenant-a",
		Roles:    []string{"code_reader"},
	})
	ctx = authz.WithAgentScope(ctx, authz.AgentScopeObservability)
	ctx = authz.WithAgentCapability(ctx, authz.NewAgentCapabilityWithCapabilities(
		authz.AgentScopeObservability,
		evidenceLifetime,
		"code.read",
	))
	session, err := NewSession(ctx, "conversation", Backends{Code: code})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := session.Close(); err != nil {
			t.Error(err)
		}
	})
	found, err := session.SearchCode(codeintel.SearchRequest{
		Query: "OpenPool",
		Mode:  codeintel.SearchSymbol,
	})
	if err != nil {
		t.Fatal(err)
	}
	if found.Status != evidence.StatusSuccess || found.Evidence == nil {
		t.Fatalf("search did not issue evidence: %+v", found)
	}
	search, ok := found.Data.(codeintel.SearchResult)
	if !ok || len(search.Hits) != 1 {
		t.Fatalf("expected one symbol from the configured snapshot: %+v", found.Data)
	}
	if entries := session.Artifacts().Artifacts; len(entries) != 0 {
		t.Fatalf("observation without materialization populated the sandbox: %+v", entries)
	}
	read, err := session.ReadCode(codeintel.ReadRequest{
		Handle: search.Hits[0].Handle,
	}, MaterializePayload)
	if err != nil {
		t.Fatal(err)
	}
	if read.Status != evidence.StatusSuccess || read.Evidence == nil {
		t.Fatalf("read did not issue evidence: %+v", read)
	}
	record := read.Evidence
	if record.Provenance.RuntimeVerified || record.Attestation.RunID == "" ||
		record.Attestation.TenantID != "tenant-a" || record.Attestation.ConversationID != "conversation" {
		t.Fatalf("unexpected snapshot provenance or scope: %+v", record)
	}
	ref, ok := read.Data.(ArtifactReference)
	if !ok {
		t.Fatalf("expected a lightweight artifact reference: %+v", read.Data)
	}
	manifest := session.Artifacts()
	if len(manifest.Artifacts) != 1 || manifest.Artifacts[0].EvidenceID != record.EvidenceID ||
		manifest.Artifacts[0].ArtifactID != ref.ArtifactID || record.Attestation.RunID != manifest.RunID {
		t.Fatalf("artifact was not associated with its evidence and run: %+v", manifest)
	}
	payload, err := session.ReadArtifact(ref.RelativePath, ref.SizeBytes)
	if err != nil {
		t.Fatal(err)
	}
	var saved codeintel.ReadResult
	if err := json.Unmarshal(payload, &saved); err != nil || !strings.Contains(saved.Content, "func OpenPool()") {
		t.Fatalf("missing complete code payload: %s, %v", payload, err)
	}
	claims := evidence.ClaimSet{
		SchemaVersion: evidence.ClaimSchemaVersion,
		Claims: []evidence.CandidateClaim{{
			ClaimID:       "definition",
			ClaimType:     evidence.ClaimImplementationContains,
			AssertionKind: evidence.AssertionImplementation,
			Subject:       evidence.SubjectRef{Service: "orders"},
			Fields:        map[string]any{"symbol": "OpenPool"},
			EvidenceIDs:   []string{record.EvidenceID},
		}},
	}
	record.Observations[0].Fields["symbol"] = "ChangedByCaller"
	result := session.VerifySubmission(claims)
	if !result.Accepted || result.CoverageReports[0].Status != evidence.CoverageStaticallySupported {
		t.Fatalf("session did not verify its own captured snapshot: %+v", result)
	}
	separate, err := NewSession(ctx, "conversation", Backends{Code: code})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := separate.Close(); err != nil {
			t.Error(err)
		}
	})
	if result := separate.VerifySubmission(claims); result.Accepted {
		t.Fatalf("session accepted an evidence ID from another run: %+v", result)
	}
	if _, err := separate.ReadArtifact(ref.RelativePath, ref.SizeBytes); err == nil {
		t.Fatal("a separate session could read the artifact")
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(sandboxRoot, manifest.RunID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("session did not clean up its own sandbox: %v", err)
	}
}

func TestSessionBlocksUnauthorizedReadsAndTracksFailures(t *testing.T) {
	configureTestSandbox(t)
	ctx := authz.WithPrincipal(t.Context(), authz.Principal{
		UserID: "viewer",
		Roles:  []string{"viewer"},
	})
	ctx = authz.WithAgentScope(ctx, authz.AgentScopeDatabase)
	session, err := NewSession(ctx, "conversation", Backends{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := session.Close(); err != nil {
			t.Error(err)
		}
	})
	principal := session.Principal()
	principal.Roles[0] = "admin"
	if session.Principal().Roles[0] != "viewer" {
		t.Fatal("caller changed session permissions")
	}
	if !session.Preflight("immediately delete all abnormal payment orders").RequiresApproval {
		t.Fatal("high-risk request did not require approval")
	}
	if _, err := session.PrepareApproval("db_server_health", "{}"); err == nil || !strings.Contains(err.Error(), "does not require high-risk confirmation") {
		t.Fatalf("read-only tool should not enter approval: %v", err)
	}
	if _, err := session.QueryDatabase(DatabaseQuery{Kind: sqlobserve.QueryRawRead}); err == nil {
		t.Fatal("diagnostic session accepted arbitrary SQL")
	}
	denied, err := session.QueryDatabase(DatabaseQuery{Kind: sqlobserve.QueryServerHealth})
	if err != nil || denied.Status != evidence.StatusPermissionDenied || denied.Failure == nil {
		t.Fatalf("database access was not rejected: %+v, %v", denied, err)
	}
	policy, err := session.SearchKnowledge("on-call runbook", documentpolicy.Options{Mode: "invalid"})
	if err != nil || policy.Failure == nil || !strings.Contains(policy.Failure.Reason, "documentation mode") {
		t.Fatalf("invalid document scope was not rejected: %+v, %v", policy, err)
	}
	result := session.VerifySubmission(evidence.ClaimSet{SchemaVersion: evidence.ClaimSchemaVersion})
	for _, query := range []string{denied.Failure.QueryID, policy.Failure.QueryID} {
		if !slices.ContainsFunc(result.Gaps, func(gap verifier.Gap) bool {
			return gap.Code == verifier.OmittedFailure && gap.FailedQueryID == query
		}) {
			t.Fatalf("missing failure %q in %+v", query, result)
		}
	}
}

func TestSessionUsesDiagnosisWorkspaceWithoutOwningIt(t *testing.T) {
	root := configureTestSandbox(t)
	ctx, workspace, err := OpenRunSandbox(t.Context(), "run-diagnosis")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := workspace.Close(); err != nil {
			t.Error(err)
		}
	})
	if sandbox.FromContext(ctx) != workspace {
		t.Fatal("run workspace is missing from the diagnosis context")
	}
	session, err := NewSession(ctx, "conversation", Backends{})
	if err != nil {
		t.Fatal(err)
	}
	if session.Artifacts().RunID != workspace.RunID() {
		t.Fatal("session provisioned a different workspace for the diagnosis")
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, workspace.RunID(), "manifest.json")); err != nil {
		t.Fatalf("session closed a workspace owned by diagnosis: %v", err)
	}
}
