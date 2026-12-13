package consolidation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/gogf/gf/v2/database/gdb"
)

type Kind string
type State string
type Trigger string
type Status string

const (
	Pattern             Kind = "pattern"
	RunbookDraft        Kind = "runbook_draft"
	EvidenceGap         Kind = "evidence_gap"
	DeprecationProposal Kind = "deprecation_proposal"

	PendingReview State = "pending_review"
	Approved      State = "approved"
	Rejected      State = "rejected"
	Superseded    State = "superseded"

	Schedule Trigger = "schedule"
	Manual   Trigger = "manual"

	Running   Status = "running"
	Succeeded Status = "succeeded"
	Failed    Status = "failed"
	Skipped   Status = "skipped"
)

var ErrCandidateNotFound = errors.New("consolidation candidate not found")

type Draft struct {
	Kind              Kind     `json:"kind"`
	Service           string   `json:"service"`
	Domain            string   `json:"domain"`
	Title             string   `json:"title"`
	Summary           string   `json:"summary"`
	MarkdownContent   string   `json:"markdown_content"`
	SourceIncidentIDs []string `json:"source_incident_ids"`
	SourceEvidenceIDs []string `json:"source_evidence_ids"`
	SourceClaimIDs    []string `json:"source_claim_ids"`
	CodeRevision      string   `json:"code_revision,omitempty"`
	SupersededSource  string   `json:"superseded_source,omitempty"`
}

type Candidate struct {
	Draft
	CandidateID   string    `json:"candidate_id"`
	RunID         string    `json:"run_id"`
	State         State     `json:"state"`
	ValidFrom     time.Time `json:"valid_from"`
	ValidUntil    time.Time `json:"valid_until"`
	ReviewedBy    string    `json:"reviewed_by"`
	ReviewedAt    time.Time `json:"reviewed_at,omitzero"`
	ReviewNote    string    `json:"review_note"`
	PublishedPath string    `json:"published_path"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

type Run struct {
	RunID             string    `json:"run_id"`
	Status            Status    `json:"status"`
	TriggerReason     Trigger   `json:"trigger_reason"`
	ScannedIncidents  int       `json:"scanned_incidents"`
	VerifiedClaims    int       `json:"verified_claims"`
	CandidatesCreated int       `json:"candidates_created"`
	StartedAt         time.Time `json:"started_at"`
	FinishedAt        time.Time `json:"finished_at,omitzero"`
	ErrorMessage      string    `json:"error_message"`
	SkipReason        string    `json:"skip_reason,omitempty"`
}

type Store struct {
	db gdb.DB
}

// NewStore uses the SQLite connection initialized by storage.Initialize.
func NewStore(db gdb.DB) *Store {
	return &Store{db: db}
}

func (s *Store) Candidate(ctx context.Context, id string) (Candidate, error) {
	row, err := s.db.GetOne(ctx, `SELECT * FROM consolidation_candidates WHERE candidate_id = ?`, id)
	if err != nil {
		return Candidate{}, err
	}
	return decodeCandidate(row)
}

type CandidateQuery struct {
	State State
	Kind  Kind
	Limit int
}

func (q CandidateQuery) Validate() error {
	switch q.State {
	case "", PendingReview, Approved, Rejected, Superseded:
	default:
		return fmt.Errorf("invalid consolidation state %q", q.State)
	}
	switch q.Kind {
	case "", Pattern, RunbookDraft, EvidenceGap, DeprecationProposal:
	default:
		return fmt.Errorf("invalid consolidation kind %q", q.Kind)
	}
	if q.Limit < 0 || q.Limit > 100 {
		return fmt.Errorf("candidate limit must be between 1 and 100")
	}
	return nil
}

func (s *Store) ListCandidates(ctx context.Context, q CandidateQuery) ([]Candidate, error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}
	if q.Limit == 0 {
		q.Limit = 20
	}
	rows, err := s.db.GetAll(ctx, `SELECT * FROM consolidation_candidates
		WHERE (? = '' OR state = ?) AND (? = '' OR kind = ?)
		ORDER BY julianday(created_at) DESC, candidate_id DESC LIMIT ?`, q.State, q.State, q.Kind, q.Kind, q.Limit)
	if err != nil {
		return nil, err
	}
	return decodeCandidates(rows)
}

func (s *Store) CandidatesForRun(ctx context.Context, runID string) ([]Candidate, error) {
	rows, err := s.db.GetAll(ctx, `SELECT * FROM consolidation_candidates WHERE run_id = ? ORDER BY candidate_id`, runID)
	if err != nil {
		return nil, err
	}
	return decodeCandidates(rows)
}

func decodeCandidates(rows gdb.Result) ([]Candidate, error) {
	candidates := make([]Candidate, 0, len(rows))
	for _, row := range rows {
		candidate, err := decodeCandidate(row)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, candidate)
	}
	return candidates, nil
}

func decodeCandidate(row gdb.Record) (Candidate, error) {
	if len(row) == 0 {
		return Candidate{}, ErrCandidateNotFound
	}
	candidate := Candidate{
		Draft: Draft{
			Kind:             Kind(row["kind"].String()),
			Service:          row["service"].String(),
			Domain:           row["domain"].String(),
			Title:            row["title"].String(),
			Summary:          row["summary"].String(),
			MarkdownContent:  row["markdown_content"].String(),
			CodeRevision:     row["code_revision"].String(),
			SupersededSource: row["superseded_source"].String(),
		},
		CandidateID:   row["candidate_id"].String(),
		RunID:         row["run_id"].String(),
		State:         State(row["state"].String()),
		ReviewedBy:    row["reviewed_by"].String(),
		ReviewNote:    row["review_note"].String(),
		PublishedPath: row["published_path"].String(),
	}
	for _, field := range []struct {
		name string
		ids  *[]string
	}{
		{"source_incident_ids", &candidate.SourceIncidentIDs},
		{"source_evidence_ids", &candidate.SourceEvidenceIDs},
		{"source_claim_ids", &candidate.SourceClaimIDs},
	} {
		if err := json.Unmarshal(row[field.name].Bytes(), field.ids); err != nil {
			return Candidate{}, fmt.Errorf("decode %s: %w", field.name, err)
		}
	}
	for _, field := range []struct {
		name string
		date *time.Time
	}{
		{"valid_from", &candidate.ValidFrom},
		{"valid_until", &candidate.ValidUntil},
		{"reviewed_at", &candidate.ReviewedAt},
		{"created_at", &candidate.CreatedAt},
		{"updated_at", &candidate.UpdatedAt},
	} {
		if field.name == "reviewed_at" && row[field.name].IsNil() {
			continue
		}
		parsed, err := time.Parse(time.RFC3339Nano, row[field.name].String())
		if err != nil {
			return Candidate{}, fmt.Errorf("decode %s: %w", field.name, err)
		}
		*field.date = parsed
	}
	return candidate, nil
}

func (s *Store) start(ctx context.Context, run Run) error {
	_, err := s.db.Exec(ctx, `INSERT INTO consolidation_runs(run_id, status, trigger_reason, started_at) VALUES (?, ?, ?, ?)`,
		run.RunID, run.Status, run.TriggerReason, timestamp(run.StartedAt))
	return err
}

func (s *Store) startIfDue(ctx context.Context, run Run, interval time.Duration) (bool, error) {
	result, err := s.db.Exec(ctx, `INSERT INTO consolidation_runs(run_id, status, trigger_reason, started_at)
		SELECT ?, ?, ?, ? WHERE NOT EXISTS (
			SELECT 1 FROM consolidation_runs WHERE status <> 'skipped' AND julianday(started_at) > julianday(?)
		)`, run.RunID, run.Status, run.TriggerReason, timestamp(run.StartedAt), timestamp(run.StartedAt.Add(-interval)))
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func (s *Store) finish(ctx context.Context, run Run, batch []Incident, candidates []Candidate) error {
	return s.db.Transaction(ctx, func(_ context.Context, tx gdb.TX) error {
		for _, incident := range batch {
			if _, err := tx.Exec(`INSERT INTO consolidation_watermarks(diagnosis_job_id, incident_id, completed_at, run_id) VALUES (?, ?, ?, ?)`,
				incident.jobID, incident.IncidentID, incident.completedAt, run.RunID); err != nil {
				return fmt.Errorf("advance diagnosis watermark: %w", err)
			}
		}
		for _, candidate := range candidates {
			if err := insertCandidate(tx, candidate); err != nil {
				return err
			}
		}
		return updateRun(tx, run)
	})
}

func updateRun(tx gdb.TX, run Run) error {
	result, err := tx.Exec(`UPDATE consolidation_runs SET status = ?, scanned_incidents = ?, verified_claims = ?,
		candidates_created = ?, finished_at = ?, error_message = ? WHERE run_id = ? AND status = 'running'`,
		run.Status, run.ScannedIncidents, run.VerifiedClaims, run.CandidatesCreated, timestamp(run.FinishedAt), run.ErrorMessage, run.RunID)
	return requireUpdated(result, err, "consolidation run is no longer running")
}

func insertCandidate(tx gdb.TX, c Candidate) error {
	encoded := make([]string, 0, 3)
	for _, ids := range [][]string{c.SourceIncidentIDs, c.SourceEvidenceIDs, c.SourceClaimIDs} {
		data, err := json.Marshal(append([]string{}, ids...))
		if err != nil {
			return err
		}
		encoded = append(encoded, string(data))
	}
	_, err := tx.Exec(`INSERT INTO consolidation_candidates(
		candidate_id, run_id, kind, state, service, domain, title, summary, markdown_content,
		source_incident_ids, source_evidence_ids, source_claim_ids, code_revision,
		valid_from, valid_until, superseded_source, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.CandidateID, c.RunID, c.Kind, c.State, c.Service, c.Domain, c.Title, c.Summary, c.MarkdownContent,
		encoded[0], encoded[1], encoded[2], c.CodeRevision, timestamp(c.ValidFrom), timestamp(c.ValidUntil),
		c.SupersededSource, timestamp(c.CreatedAt), timestamp(c.UpdatedAt))
	return err
}

func requireUpdated(result sql.Result, err error, message string) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errors.New(message)
	}
	return nil
}

func timestamp(at time.Time) string {
	return at.UTC().Format(time.RFC3339Nano)
}

func uniqueIDs(ids []string) []string {
	ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == "" })
	slices.Sort(ids)
	return slices.Compact(ids)
}
