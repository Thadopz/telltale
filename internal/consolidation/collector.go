package consolidation

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/evidence/redaction"
)

var commitRevision = regexp.MustCompile(`^[[:xdigit:]]{7,64}$`)

// Incident represents one completed diagnosis episode, with separate material for facts and gaps.
type Incident struct {
	IncidentID  string          `json:"incident_id"`
	Service     string          `json:"service"`
	Domain      string          `json:"domain"`
	Rule        string          `json:"rule"`
	Verified    []VerifiedClaim `json:"verified_claims"`
	Gaps        []Gap           `json:"-"`
	jobID       string
	completedAt string
}

type VerifiedClaim struct {
	ID          string   `json:"claim_id"`
	Type        string   `json:"claim_type"`
	Status      string   `json:"status"`
	Statement   string   `json:"statement"`
	EvidenceIDs []string `json:"evidence_ids"`
	Revisions   []string `json:"code_revisions,omitempty"`
}

type Gap struct {
	ClaimID        string
	ClaimType      string
	Statement      string
	MissingFields  []string
	FailedQueryIDs []string
}

const unprocessedDiagnoses = `FROM incident_diagnosis_jobs j JOIN incidents i ON i.id = j.incident_id
		WHERE j.status = 'succeeded' AND j.completed_at IS NOT NULL AND j.result_json IS NOT NULL
		AND NOT EXISTS (SELECT 1 FROM consolidation_watermarks w WHERE w.diagnosis_job_id = j.id)`

func (s *Store) hasBatch(ctx context.Context, minimum int) (bool, error) {
	count, err := s.db.GetCount(ctx, `SELECT count(*) FROM (SELECT 1 `+unprocessedDiagnoses+` LIMIT ?)`, minimum)
	return count >= minimum, err
}

func (s *Store) collect(ctx context.Context, limit int) ([]Incident, error) {
	rows, err := s.db.GetAll(ctx, `SELECT j.id AS job_id, j.completed_at, j.result_json,
		i.id AS incident_id, i.service, i.domain, i.rule_id `+unprocessedDiagnoses+`
		ORDER BY j.completed_at, j.id LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("read completed incident diagnoses: %w", err)
	}
	batch := make([]Incident, 0, len(rows))
	for _, row := range rows {
		incident := Incident{
			IncidentID:  row["incident_id"].String(),
			Service:     cleanText(row["service"].String()),
			Domain:      cleanText(row["domain"].String()),
			Rule:        cleanText(row["rule_id"].String()),
			jobID:       row["job_id"].String(),
			completedAt: row["completed_at"].String(),
		}
		var result struct {
			CoverageReports []evidence.CoverageReport `json:"coverage_reports"`
		}
		if err := json.Unmarshal(row["result_json"].Bytes(), &result); err != nil {
			return nil, fmt.Errorf("decode historical diagnosis %s: %w", incident.jobID, err)
		}
		collectReports(&incident, result.CoverageReports)
		batch = append(batch, incident)
	}
	return batch, nil
}

func collectReports(incident *Incident, reports []evidence.CoverageReport) {
	seen := make(map[string]int)
	for _, report := range reports {
		seen[report.Claim.ClaimID]++
	}
	for _, report := range reports {
		claim := report.Claim
		if claim.ClaimID == "" || seen[claim.ClaimID] != 1 {
			continue
		}
		switch report.Status {
		case evidence.CoverageCovered, evidence.CoverageSupported:
			ids := uniqueIDs(report.MatchedEvidenceIDs)
			if len(ids) == 0 || len(report.EvidenceConflicts) > 0 || len(report.ConflictFields) > 0 || len(report.MissingFields) > 0 {
				continue
			}
			var revisions, fields []string
			for _, match := range report.MatchedFields {
				if !slices.Contains(ids, match.EvidenceID) {
					continue
				}
				if commitRevision.MatchString(match.Revision) {
					revisions = append(revisions, match.Revision)
				}
				if key, ok := strings.CutPrefix(match.Field, "claim_field:"); ok && evidence.ValidClaimField(key) {
					if value, ok := claim.Fields[key]; ok {
						redacted := redaction.RedactToolPayload(map[string]any{key: value}).(map[string]any)
						fields = append(fields, key+": "+evidence.SanitizeUntrustedText(fmt.Sprint(redacted[key])))
					}
				}
			}
			statement := cleanText(claim.ClaimType)
			if len(fields) > 0 {
				statement += " (" + strings.Join(uniqueIDs(fields), ", ") + ")"
			}
			incident.Verified = append(incident.Verified, VerifiedClaim{
				ID: claim.ClaimID, Type: cleanText(claim.ClaimType), Status: report.Status,
				Statement: statement, EvidenceIDs: ids, Revisions: uniqueIDs(revisions),
			})
		case evidence.CoverageUncovered:
			var missing []string
			for _, field := range report.MissingFields {
				missing = append(missing, cleanText(field.Field))
			}
			incident.Gaps = append(incident.Gaps, Gap{
				ClaimID: claim.ClaimID, ClaimType: cleanText(claim.ClaimType), Statement: gapStatement(claim),
				MissingFields: uniqueIDs(missing), FailedQueryIDs: uniqueIDs(report.FailedQueryIDs),
			})
		}
	}
}

func gapStatement(claim evidence.CandidateClaim) string {
	if text := cleanText(evidence.SanitizeUntrustedText(claim.Predicate)); text != "" {
		return text
	}
	return cleanText(claim.ClaimType)
}

func cleanText(text string) string {
	return strings.TrimSpace(redaction.Text(text))
}
