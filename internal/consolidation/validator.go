package consolidation

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// ValidateCandidate checks every supplied reference against the eligible source batch.
func ValidateCandidate(candidate Candidate, batch []Incident) error {
	if err := validateDraftShape(candidate); err != nil {
		return err
	}
	var incidents, claims, evidenceIDs, revisions []string
	for _, incident := range batch {
		if candidate.Service != incident.Service || (candidate.Domain != "" && candidate.Domain != incident.Domain) {
			continue
		}
		if len(candidate.SourceIncidentIDs) > 0 && !slices.Contains(candidate.SourceIncidentIDs, incident.IncidentID) {
			continue
		}
		if candidate.Kind == EvidenceGap {
			for _, gap := range incident.Gaps {
				if len(candidate.SourceClaimIDs) == 0 || slices.Contains(candidate.SourceClaimIDs, gap.ClaimID) {
					incidents = append(incidents, incident.IncidentID)
					claims = append(claims, gap.ClaimID)
				}
			}
			continue
		}
		for _, claim := range incident.Verified {
			if len(candidate.SourceClaimIDs) > 0 && !slices.Contains(candidate.SourceClaimIDs, claim.ID) {
				continue
			}
			if len(candidate.SourceEvidenceIDs) > 0 && !slices.ContainsFunc(claim.EvidenceIDs, func(id string) bool {
				return slices.Contains(candidate.SourceEvidenceIDs, id)
			}) {
				continue
			}
			incidents = append(incidents, incident.IncidentID)
			claims = append(claims, claim.ID)
			evidenceIDs = append(evidenceIDs, claim.EvidenceIDs...)
			revisions = append(revisions, claim.Revisions...)
		}
	}
	for _, refs := range []struct {
		kind  string
		given []string
		known []string
	}{
		{"incident", candidate.SourceIncidentIDs, incidents},
		{"evidence", candidate.SourceEvidenceIDs, evidenceIDs},
		{"claim", candidate.SourceClaimIDs, claims},
	} {
		for _, id := range refs.given {
			if id == "" || !slices.Contains(refs.known, id) {
				return fmt.Errorf("candidate references an ineligible source %s ID", refs.kind)
			}
		}
	}
	if candidate.CodeRevision != "" && !slices.Contains(revisions, candidate.CodeRevision) {
		return fmt.Errorf("candidate code revision is not supported by its sources")
	}
	return nil
}

func validateDraftShape(c Candidate) error {
	switch c.Kind {
	case Pattern, RunbookDraft, EvidenceGap, DeprecationProposal:
	default:
		return fmt.Errorf("invalid candidate kind %q", c.Kind)
	}
	if strings.TrimSpace(c.Service) == "" || strings.TrimSpace(c.Title) == "" || strings.TrimSpace(c.Summary) == "" {
		return fmt.Errorf("candidate requires service, title and summary")
	}
	if len(c.SourceIncidentIDs) == 0 && len(c.SourceEvidenceIDs) == 0 {
		return fmt.Errorf("candidate requires at least one incident or evidence reference")
	}
	if c.ValidFrom.IsZero() || !c.ValidFrom.Before(c.ValidUntil) {
		return fmt.Errorf("candidate validity requires valid_from < valid_until")
	}
	if c.SupersededSource != "" && !documentPath(c.SupersededSource) {
		return fmt.Errorf("superseded source must be a local Markdown path relative to the document directory")
	}
	return nil
}

func documentPath(path string) bool {
	return filepath.IsLocal(path) && filepath.Clean(path) != "." && !strings.ContainsAny(path, ":\x00\r\n") &&
		!strings.Contains(strings.ReplaceAll(path, `\`, "/"), "../") &&
		strings.EqualFold(filepath.Ext(path), ".md")
}

func sanitizeDraft(d Draft) Draft {
	d.Service = cleanText(d.Service)
	d.Domain = cleanText(d.Domain)
	d.Title = cleanText(d.Title)
	d.Summary = cleanText(d.Summary)
	d.MarkdownContent = cleanText(d.MarkdownContent)
	d.SourceIncidentIDs = uniqueIDs(d.SourceIncidentIDs)
	d.SourceEvidenceIDs = uniqueIDs(d.SourceEvidenceIDs)
	d.SourceClaimIDs = uniqueIDs(d.SourceClaimIDs)
	return d
}
