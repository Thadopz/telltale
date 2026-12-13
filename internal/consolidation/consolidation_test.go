package consolidation

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/knowledge/documentpolicy"
	"github.com/Thadopz/telltale/internal/storage"
	"github.com/gogf/gf/v2/frame/g"
	"github.com/gogf/gf/v2/os/gcfg"
)

func TestConsolidationSQLite(t *testing.T) {
	ctx := t.Context()
	tempRoot := filepath.Join("..", "..", "temp")
	if err := os.MkdirAll(tempRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	workspace, err := os.MkdirTemp(tempRoot, "consolidation-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(workspace); err != nil {
			t.Error(err)
		}
	})
	t.Setenv("SUPERBIZ_SQLITE_PATH", filepath.Join(workspace, "consolidation.db"))
	if err := storage.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	db := g.DB()
	t.Cleanup(func() {
		if err := db.Close(context.WithoutCancel(ctx)); err != nil {
			t.Error(err)
		}
	})
	store := NewStore(db)
	version, err := db.GetValue(ctx, `SELECT max(version) FROM schema_migrations`)
	if err != nil || version.Int() < 8 {
		t.Fatalf("consolidation migration = %v, %v", version, err)
	}

	config := DefaultConfig()
	config.DocumentDir = filepath.Join(workspace, "docs")
	shadow, err := NewEngine(store, config, StatisticalSynthesizer{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	activeConfig := config
	activeConfig.Mode = Active
	active, err := NewEngine(store, activeConfig, StatisticalSynthesizer{}, nil)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	insertDiagnosis(t, store, 1, true, now)
	insertDiagnosis(t, store, 2, true, now)
	insertDiagnosis(t, store, 3, false, now.Add(-24*time.Hour))
	if run, err := shadow.Run(ctx, Schedule); err != nil || run.Status != Skipped || run.ScannedIncidents != 2 {
		t.Fatalf("run below threshold = %+v, %v", run, err)
	}
	assertCount(t, store, `SELECT count(*) FROM consolidation_watermarks`, 0)
	if _, err := db.Exec(ctx, `UPDATE incident_diagnosis_jobs SET status = 'succeeded' WHERE id = 'job-3'`); err != nil {
		t.Fatal(err)
	}
	run, err := shadow.Run(ctx, Manual)
	if err != nil || run.Status != Succeeded || run.ScannedIncidents != 3 || run.VerifiedClaims != 6 || run.CandidatesCreated != 2 {
		t.Fatalf("run = %+v, %v", run, err)
	}
	assertCount(t, store, `SELECT count(*) FROM consolidation_watermarks`, 3)
	assertCount(t, store, `SELECT count(*) FROM consolidation_runs WHERE status = 'succeeded' AND trigger_reason = 'manual'`, 1)
	if next, err := shadow.Run(ctx, Schedule); err != nil || next.Status != Skipped || next.ScannedIncidents != 0 {
		t.Fatalf("consumed jobs reappeared: %+v, %v", next, err)
	}
	insertDiagnosis(t, store, 4, true, now.Add(-48*time.Hour))
	if late, err := shadow.Run(ctx, Schedule); err != nil || late.Status != Skipped || late.ScannedIncidents != 1 {
		t.Fatalf("late diagnosis should remain eligible: %+v, %v", late, err)
	}

	candidates, err := store.CandidatesForRun(ctx, run.RunID)
	if err != nil || len(candidates) != 2 {
		t.Fatalf("read candidates: %+v, %v", candidates, err)
	}
	pattern, gap := candidates[0], candidates[1]
	if pattern.Kind != Pattern {
		pattern, gap = gap, pattern
	}
	if pattern.State != PendingReview || !slices.Equal(pattern.SourceEvidenceIDs, []string{"ev-1", "ev-2", "ev-3"}) || len(pattern.SourceClaimIDs) != 6 {
		t.Fatalf("pattern contains ineligible references: %+v", pattern)
	}
	if !strings.Contains(pattern.MarkdownContent, "<redacted>") || !strings.Contains(pattern.MarkdownContent, "[supported]") ||
		strings.Contains(pattern.MarkdownContent, "must-not-appear") || strings.Contains(pattern.MarkdownContent, "secret-value") {
		t.Fatalf("pattern contains unfiltered material: %s", pattern.MarkdownContent)
	}
	if gap.Kind != EvidenceGap || len(gap.SourceEvidenceIDs) != 0 || len(gap.SourceClaimIDs) != 3 ||
		!strings.Contains(gap.MarkdownContent, "fq-1, fq-2, fq-3") || strings.Contains(gap.MarkdownContent, "retry warning") {
		t.Fatalf("evidence gap = %+v", gap)
	}
	if err := shadow.ApproveCandidate(ctx, gap.CandidateID, "operator-a", "reviewed"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(config.DocumentDir); !os.IsNotExist(err) {
		t.Fatalf("shadow approval accessed the document tree: %v", err)
	}
	assertReview(t, store, gap.CandidateID, Approved, "operator-a", "reviewed")
	if err := active.ApproveCandidate(ctx, gap.CandidateID, "operator-a", "reviewed"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(config.DocumentDir); !os.IsNotExist(err) {
		t.Fatalf("a shadow approval became a publication: %v", err)
	}

	if err := os.MkdirAll(config.DocumentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(config.DocumentDir, "previous.md")
	if err := os.WriteFile(old, []byte("# Previous runbook\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := policyJSON(documentpolicy.Record{
		State: "current", Version: "previous", VerifiedAt: timestamp(now), VerifiedBy: "author",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old+".meta.json", data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `UPDATE consolidation_candidates SET superseded_source = ? WHERE candidate_id = ?`, "previous.md", pattern.CandidateID); err != nil {
		t.Fatal(err)
	}
	var indexed []string
	active.index = func(ctx context.Context, paths []string) error {
		stored, err := store.Candidate(ctx, pattern.CandidateID)
		if err != nil {
			return err
		}
		if stored.State != Approved || stored.PublishedPath == "" {
			return fmt.Errorf("index callback executed before the approval committed")
		}
		indexed = slices.Clone(paths)
		return nil
	}
	if err := active.ApproveCandidate(ctx, pattern.CandidateID, "operator-b", "approved"); err != nil {
		t.Fatal(err)
	}
	approved := assertReview(t, store, pattern.CandidateID, Approved, "operator-b", "approved")
	if !slices.Equal(indexed, []string{approved.PublishedPath, old}) {
		t.Fatalf("index callback paths = %v", indexed)
	}
	markdown, err := os.ReadFile(approved.PublishedPath)
	if err != nil || !strings.Contains(string(markdown), pattern.Title) {
		t.Fatalf("published Markdown = %s, %v", markdown, err)
	}
	current := readPolicy(t, approved.PublishedPath)
	if current.State != "current" || current.Version != approved.CandidateID || current.VerifiedAt != timestamp(approved.ReviewedAt) ||
		current.VerifiedBy != "operator-b" || current.ValidFrom != timestamp(approved.ValidFrom) || current.ValidUntil != timestamp(approved.ValidUntil) {
		t.Fatalf("published policy = %+v", current)
	}
	relative, err := filepath.Rel(config.DocumentDir, approved.PublishedPath)
	if err != nil {
		t.Fatal(err)
	}
	if previous := readPolicy(t, old); previous.State != "deprecated" || previous.SupersededBy != filepath.ToSlash(relative) || previous.Version != "previous" {
		t.Fatalf("superseded policy = %+v", previous)
	}
	if err := active.ApproveCandidate(ctx, pattern.CandidateID, "operator-b", "approved"); err != nil {
		t.Fatalf("repeat approval: %v", err)
	}

	insertDiagnosis(t, store, 5, true, now)
	insertDiagnosis(t, store, 6, true, now)
	next, err := shadow.Run(ctx, Manual)
	if err != nil || next.Status != Succeeded {
		t.Fatalf("second batch = %+v, %v", next, err)
	}
	reviewable, err := store.CandidatesForRun(ctx, next.RunID)
	if err != nil || len(reviewable) == 0 {
		t.Fatalf("second batch candidates = %+v, %v", reviewable, err)
	}
	var id string
	for _, candidate := range reviewable {
		if candidate.Kind == Pattern {
			if err := shadow.ApproveCandidate(ctx, candidate.CandidateID, "operator-c", "shadow review"); err != nil {
				t.Fatal(err)
			}
			if err := active.ApproveCandidate(ctx, candidate.CandidateID, "operator-c", "shadow review"); err != nil {
				t.Fatal(err)
			}
			if stored := assertReview(t, store, candidate.CandidateID, Approved, "operator-c", "shadow review"); stored.PublishedPath != "" {
				t.Fatalf("a shadow pattern approval was published: %s", stored.PublishedPath)
			}
		} else if candidate.Kind == EvidenceGap {
			id = candidate.CandidateID
		}
	}
	if id == "" {
		t.Fatal("second batch did not produce a gap candidate")
	}
	if err := active.RejectCandidate(ctx, id, "operator-c", "insufficient"); err != nil {
		t.Fatal(err)
	}
	if rejected := assertReview(t, store, id, Rejected, "operator-c", "insufficient"); rejected.PublishedPath != "" {
		t.Fatalf("rejected candidate has published path %s", rejected.PublishedPath)
	}
	if err := active.ApproveCandidate(ctx, id, "operator-b", "approved"); err == nil {
		t.Fatal("rejected candidate was eligible for approval")
	}
}

func TestValidateCandidateRejectsInvalidProvenanceAndShape(t *testing.T) {
	at := time.Now().UTC()
	incident := Incident{IncidentID: "incident-1", Service: "catalog", Domain: "runtime"}
	collectReports(&incident, historicalReports(1, at))
	base := Candidate{
		Draft: Draft{
			Kind: RunbookDraft, Service: "catalog", Domain: "runtime", Title: "Diagnose retries", Summary: "Inspect retry logs",
			SourceIncidentIDs: []string{"incident-1"}, SourceEvidenceIDs: []string{"ev-1"}, SourceClaimIDs: []string{"fact-1"},
		},
		ValidFrom: at, ValidUntil: at.Add(time.Hour),
	}
	if err := ValidateCandidate(base, []Incident{incident}); err != nil {
		t.Fatalf("validate eligible candidate: %v", err)
	}
	for _, test := range []struct {
		name   string
		change func(*Candidate)
	}{
		{"empty title", func(c *Candidate) { c.Title = " " }},
		{"empty summary", func(c *Candidate) { c.Summary = " " }},
		{"empty service", func(c *Candidate) { c.Service = " " }},
		{"invalid kind", func(c *Candidate) { c.Kind = "unknown" }},
		{"invalid expiry", func(c *Candidate) { c.ValidUntil = c.ValidFrom }},
		{"unknown incident", func(c *Candidate) { c.SourceIncidentIDs = []string{"absent"} }},
		{"unknown evidence", func(c *Candidate) { c.SourceEvidenceIDs = []string{"absent"} }},
		{"unverified evidence", func(c *Candidate) { c.SourceEvidenceIDs = []string{"ev-ineligible"} }},
		{"uncovered claim", func(c *Candidate) { c.SourceClaimIDs = []string{"gap-1"} }},
		{"wrong service", func(c *Candidate) { c.Service = "payments" }},
		{"outside document directory", func(c *Candidate) { c.SupersededSource = "../outside.md" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := base
			test.change(&candidate)
			if err := ValidateCandidate(candidate, []Incident{incident}); err == nil {
				t.Fatal("candidate passed deterministic validation")
			}
		})
	}
}

func TestDecodeQuickDrafts(t *testing.T) {
	const valid = `{"candidates":[{"kind":"runbook_draft","service":"catalog","domain":"runtime","title":"Retries","summary":"Inspect errors","markdown_content":"Review retry logs","source_incident_ids":["incident-1"],"source_evidence_ids":["ev-1"],"source_claim_ids":["fact-1"]}]}`
	if drafts, err := decodeModelDrafts(valid); err != nil || len(drafts) != 1 || drafts[0].Kind != RunbookDraft {
		t.Fatalf("decode structured model draft: %+v, %v", drafts, err)
	}
	for _, input := range []string{
		`{"candidates":null}`, valid + `{}`,
		strings.Replace(valid, `"title":`, `"state":"approved","title":`, 1),
		strings.Replace(valid, `"runbook_draft"`, `"evidence_gap"`, 1),
		strings.Replace(valid, `["ev-1"]`, `[]`, 1),
	} {
		if _, err := decodeModelDrafts(input); err == nil {
			t.Fatalf("accepted invalid model output: %s", input)
		}
	}
}

func TestConfiguredConsolidation(t *testing.T) {
	config := g.Cfg()
	previous := config.GetAdapter()
	t.Cleanup(func() { config.SetAdapter(previous) })
	for _, test := range []struct {
		name    string
		content string
		want    Config
		invalid bool
	}{
		{name: "defaults", content: `{}`, want: DefaultConfig()},
		{
			name: "overrides", content: `{"file_dir":"knowledge","consolidation":{"mode":"active","interval":"30m","default_ttl":"12h","min_new_incidents":2,"max_batch_incidents":5}}`,
			want: Config{Mode: Active, Interval: 30 * time.Minute, DefaultTTL: 12 * time.Hour, MinNewIncidents: 2, MaxBatchIncidents: 5, DocumentDir: "knowledge"},
		},
		{name: "zero batch minimum", content: `{"consolidation":{"min_new_incidents":0}}`, invalid: true},
		{name: "invalid duration", content: `{"consolidation":{"interval":"sometimes"}}`, invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			adapter, err := gcfg.NewAdapterContent(test.content)
			if err != nil {
				t.Fatal(err)
			}
			config.SetAdapter(adapter)
			settings, err := Configured(t.Context())
			if (err != nil) != test.invalid || (!test.invalid && settings != test.want) {
				t.Fatalf("configuration = %+v, %v, want %+v", settings, err, test.want)
			}
		})
	}
}

func insertDiagnosis(t *testing.T, store *Store, number int, completed bool, at time.Time) {
	t.Helper()
	incidentID := fmt.Sprintf("incident-%d", number)
	if _, err := store.db.Exec(t.Context(), `INSERT INTO incidents(id, fingerprint, rule_id, domain, service, status, severity, first_seen_at, last_seen_at)
		VALUES (?, ?, 'retry-warning', 'runtime', 'catalog', 'resolved', 'warning', ?, ?)`, incidentID, incidentID, timestamp(at), timestamp(at)); err != nil {
		t.Fatal(err)
	}
	status := "pending"
	if completed {
		status = "succeeded"
	}
	result := struct {
		Answer          string                    `json:"answer"`
		CoverageReports []evidence.CoverageReport `json:"coverage_reports"`
	}{Answer: "must-not-appear: raw answer", CoverageReports: historicalReports(number, at)}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(t.Context(), `INSERT INTO incident_diagnosis_jobs(id, incident_id, episode_opened_at, request_json, status,
		next_attempt_at, conversation_id, result_json, completed_at) VALUES (?, ?, ?, '{}', ?, ?, ?, ?, ?)`, fmt.Sprintf("job-%d", number), incidentID,
		timestamp(at), status, timestamp(at), incidentID, string(data), timestamp(at)); err != nil {
		t.Fatal(err)
	}
}

func historicalReports(number int, at time.Time) []evidence.CoverageReport {
	id := fmt.Sprintf("ev-%d", number)
	claim := evidence.CandidateClaim{
		ClaimID: fmt.Sprintf("fact-%d", number), ClaimType: evidence.ClaimLogError,
		AssertionKind: evidence.AssertionFact, Predicate: "must-not-appear: unverified interpretation",
		Fields:      map[string]any{"error_message": "retry warning password=secret-value"},
		EvidenceIDs: []string{id},
	}
	item := evidence.EvidenceItem{
		EvidenceID: id, SourceKind: evidence.SourceRuntimeLog, RuntimeVerified: true,
		ObservedAt: at,
		Observations: []evidence.Observation{{
			Kind: evidence.ObservationLogError, Fields: map[string]any{"error_message": "retry warning password=secret-value"},
		}},
	}
	registry := evidence.DefaultClaimRuleRegistry()
	verified := registry.MatchAt(claim, []evidence.EvidenceItem{item}, nil, at)
	claim.ClaimID = fmt.Sprintf("supported-%d", number)
	claim.AssertionKind = evidence.AssertionHypothesis
	supported := registry.MatchAt(claim, []evidence.EvidenceItem{item}, nil, at)
	query := evidence.FailedQuery{FailedQueryID: fmt.Sprintf("fq-%d", number), Status: "failed"}
	gap := registry.MatchAt(evidence.CandidateClaim{
		ClaimID: fmt.Sprintf("gap-%d", number), ClaimType: evidence.ClaimLogError,
		Predicate: "Missing log correlation", EvidenceIDs: []string{"missing"}, FailedQueryIDs: []string{query.FailedQueryID},
	}, nil, []evidence.FailedQuery{query}, at)
	reports := []evidence.CoverageReport{verified, supported, gap}
	for _, status := range []string{evidence.CoverageConflict, evidence.CoverageStale, evidence.CoverageRefuted, evidence.CoverageUnknown} {
		reports = append(reports, evidence.CoverageReport{
			Claim:  evidence.CandidateClaim{ClaimID: status, Predicate: "must-not-appear: " + status},
			Status: status, MatchedEvidenceIDs: []string{"ev-ineligible"},
		})
	}
	return append(reports, evidence.CoverageReport{
		Claim:  evidence.CandidateClaim{ClaimID: "unsubstantiated", Predicate: "must-not-appear: unsubstantiated"},
		Status: evidence.CoverageCovered,
	})
}

func assertCount(t *testing.T, store *Store, query string, want int) {
	t.Helper()
	count, err := store.db.GetCount(t.Context(), query)
	if err != nil || count != want {
		t.Fatalf("count = %d, want %d, error %v", count, want, err)
	}
}

func assertReview(t *testing.T, store *Store, id string, state State, reviewer, note string) Candidate {
	t.Helper()
	c, err := store.Candidate(t.Context(), id)
	if err != nil || c.State != state || c.ReviewedBy != reviewer || c.ReviewNote != note || c.ReviewedAt.IsZero() {
		t.Fatalf("stored review = %+v, %v", c, err)
	}
	return c
}

func readPolicy(t *testing.T, markdownPath string) documentpolicy.Record {
	t.Helper()
	file, err := os.Open(markdownPath + ".meta.json")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	record, err := documentpolicy.Decode(file)
	if err != nil {
		t.Fatal(err)
	}
	return record
}
