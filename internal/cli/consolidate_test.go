package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Thadopz/telltale/internal/consolidation"
	"github.com/Thadopz/telltale/internal/diagnosis"
	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/storage"
	"github.com/gogf/gf/v2/frame/g"
)

func TestMain(m *testing.M) {
	root := filepath.Join("..", "..", "temp")
	if err := os.MkdirAll(root, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	dir, err := os.MkdirTemp(root, "cli-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	ctx := context.Background()
	code := 1
	if err = os.Setenv("SUPERBIZ_SQLITE_PATH", filepath.Join(dir, "cli.db")); err == nil {
		if err = storage.Initialize(ctx); err == nil {
			code = m.Run()
			err = g.DB().Close(ctx)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	if err := os.RemoveAll(dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

func TestConsolidateCLIAndWatchOnce(t *testing.T) {
	ctx := t.Context()
	configDir := filepath.Dir(os.Getenv("SUPERBIZ_SQLITE_PATH"))
	const config = `
identity:
  user_id: local-operator
  roles: [oncall]
consolidation:
  mode: shadow
  use_quick_model: true
watch:
  enabled: true
  interval_seconds: 1
  rules:
    - id: local-alerts
      service: catalog
      domain: observability
      collector: prometheus_alerts
      operator: count_gt
      threshold: 1
`
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	adapter := g.Cfg().GetAdapter()
	t.Cleanup(func() {
		g.Cfg().SetAdapter(adapter)
		configure(ctx, "../../manifest/config")
	})
	seedConsolidationEpisodes(t, 1, 2)
	var output bytes.Buffer
	if err := runConsolidate(ctx, []string{"--help"}, configDir, &output); err != nil || !strings.Contains(output.String(), "approve <candidate_id>") {
		t.Fatalf("help: %s (%v)", output.String(), err)
	}
	runCLI := func(args ...string) []byte {
		t.Helper()
		output.Reset()
		if err := runConsolidate(ctx, args, configDir, &output); err != nil {
			t.Fatalf("consolidate %v: %v", args, err)
		}
		return output.Bytes()
	}
	var skipped consolidation.Run
	if err := json.Unmarshal(runCLI("run", "--json"), &skipped); err != nil || skipped.SkipReason != "insufficient_incidents" {
		t.Fatalf("minimum run gate: %+v, %v", skipped, err)
	}
	var forced consolidation.Run
	if err := json.Unmarshal(runCLI("run", "--force", "--json"), &forced); err != nil || forced.Status != consolidation.Succeeded || forced.CandidatesCreated != 2 {
		t.Fatalf("forced run: %+v, %v", forced, err)
	}
	var candidates []consolidation.Candidate
	if err := json.Unmarshal(runCLI("list", "--state", "pending_review", "--kind", "pattern", "--limit", "1", "--json"), &candidates); err != nil || len(candidates) != 1 {
		t.Fatalf("filtered candidates: %+v, %v", candidates, err)
	}
	var pattern consolidation.Candidate
	id := candidates[0].CandidateID
	if err := json.Unmarshal(runCLI("show", id, "--json"), &pattern); err != nil || len(pattern.SourceIncidentIDs) != 2 || len(pattern.SourceEvidenceIDs) != 2 || len(pattern.SourceClaimIDs) != 2 {
		t.Fatalf("show provenance: %+v, %v", pattern, err)
	}
	if err := json.Unmarshal(runCLI("approve", id, "--by", "reviewer-cli", "--note", "accepted", "--json"), &pattern); err != nil ||
		pattern.State != consolidation.Approved || pattern.ReviewedBy != "reviewer-cli" || pattern.ReviewNote != "accepted" {
		t.Fatalf("approve: %+v, %v", pattern, err)
	}
	if err := json.Unmarshal(runCLI("list", "--kind", "evidence_gap", "--json"), &candidates); err != nil || len(candidates) != 1 {
		t.Fatalf("list gaps: %+v, %v", candidates, err)
	}
	var rejected consolidation.Candidate
	if err := json.Unmarshal(runCLI("reject", candidates[0].CandidateID, "--json"), &rejected); err != nil ||
		rejected.State != consolidation.Rejected || rejected.ReviewedBy != "local-operator" {
		t.Fatalf("reject: %+v, %v", rejected, err)
	}
	if err := runConsolidate(ctx, []string{"list", "--limit", "101"}, configDir, &output); ExitCode(err) != ExitUsage {
		t.Fatalf("unexpected invalid-limit result: %v", err)
	}

	seedConsolidationEpisodes(t, 3, 5)
	if err := json.Unmarshal(runCLI("run", "--json"), &skipped); err != nil || skipped.SkipReason != "interval" {
		t.Fatalf("interval run gate: %+v, %v", skipped, err)
	}
	watchOnce := func(want int) {
		t.Helper()
		output.Reset()
		err := runWatch(ctx, []string{"--once"}, configDir, &output)
		// The real Prometheus collector has no endpoint in this offline configuration.
		if err == nil || !strings.Contains(output.String(), "rule=local-alerts") {
			t.Fatalf("expected watcher rule execution and the configured collector error: %s %v", output.String(), err)
		}
		got, err := g.DB().GetCount(ctx, `SELECT count(*) FROM consolidation_runs WHERE trigger_reason = 'schedule' AND status = 'succeeded'`)
		if err != nil || got != want {
			t.Fatalf("scheduled runs = %d, want %d: %v", got, want, err)
		}
	}
	watchOnce(0)
	if _, err := g.DB().Exec(ctx, `UPDATE consolidation_runs SET started_at = ? WHERE run_id = ?`, time.Now().Add(-7*time.Hour).UTC().Format(time.RFC3339Nano), forced.RunID); err != nil {
		t.Fatal(err)
	}
	watchOnce(1)
	watchOnce(1)

	seedConsolidationEpisodes(t, 6, 8)
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(strings.Replace(config, "mode: shadow", "mode: off", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(runCLI("run", "--force", "--json"), &skipped); err != nil || skipped.SkipReason != "mode_off" {
		t.Fatalf("disabled forced run: %+v, %v", skipped, err)
	}
	watchOnce(1)

	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := g.DB().Exec(ctx, `UPDATE consolidation_runs SET started_at = datetime('now', '-7 hours') WHERE trigger_reason = 'schedule'`); err != nil {
		t.Fatal(err)
	}
	if _, err := g.DB().Exec(ctx, `UPDATE incident_diagnosis_jobs SET result_json = 'invalid JSON' WHERE id = 'job-cli-incident-6'`); err != nil {
		t.Fatal(err)
	}
	watchCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runWatch(watchCtx, nil, configDir, io.Discard) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("continuous watcher exited with error: %v", err)
		}
	}()
	var firstCycle string
	poll := time.NewTicker(40 * time.Millisecond)
	defer poll.Stop()
	for range poll.C {
		if watchCtx.Err() != nil {
			t.Fatal("watcher did not continue cycling after the consolidation error")
		}
		failed, err := g.DB().GetCount(ctx, `SELECT count(*) FROM consolidation_runs WHERE trigger_reason = 'schedule' AND status = 'failed'`)
		if err != nil {
			t.Fatal(err)
		}
		cycle, err := g.DB().GetValue(ctx, `SELECT updated_at FROM detector_states WHERE rule_id = 'local-alerts'`)
		if err != nil {
			t.Fatal(err)
		}
		if failed == 0 || cycle.String() == "" {
			continue
		}
		if firstCycle == "" {
			firstCycle = cycle.String()
			continue
		}
		if firstCycle != cycle.String() {
			break
		}
	}
}

func seedConsolidationEpisodes(t *testing.T, first, last int) {
	t.Helper()
	ctx := t.Context()
	for value := first; value <= last; value++ {
		id := fmt.Sprintf("cli-incident-%d", value)
		at := time.Now().UTC()
		evidenceID := fmt.Sprintf("ev-cli-%d", value)
		matcher := evidence.DefaultClaimRuleRegistry()
		verified := matcher.MatchAt(evidence.CandidateClaim{
			ClaimID: "verified-" + id, ClaimType: evidence.ClaimLogError, EvidenceIDs: []string{evidenceID},
		}, []evidence.EvidenceItem{{
			EvidenceID: evidenceID, SourceKind: evidence.SourceRuntimeLog, RuntimeVerified: true, ObservedAt: at,
			Observations: []evidence.Observation{{Kind: evidence.ObservationLogError}},
		}}, nil, at)
		gap := matcher.MatchAt(evidence.CandidateClaim{ClaimID: "gap-" + id, ClaimType: evidence.ClaimLogError}, nil, nil, at)
		result, err := json.Marshal(diagnosis.DiagnoseResult{CoverageReports: []evidence.CoverageReport{verified, gap}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := g.DB().Exec(ctx, `INSERT INTO incidents(id, fingerprint, rule_id, domain, service, status, severity, first_seen_at, last_seen_at)
			VALUES (?, ?, 'retries', 'observability', 'catalog', 'resolved', 'warning', ?, ?)`, id, id, at, at); err != nil {
			t.Fatal(err)
		}
		if _, err := g.DB().Exec(ctx, `INSERT INTO incident_diagnosis_jobs(id, incident_id, episode_opened_at, request_json, status,
			next_attempt_at, conversation_id, result_json, completed_at) VALUES (?, ?, ?, '{}', 'succeeded', ?, ?, ?, ?)`, "job-"+id, id, at, at, id, string(result), at); err != nil {
			t.Fatal(err)
		}
	}
}
