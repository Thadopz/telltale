package verifier

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Thadopz/telltale/internal/env/evidence"
)

type GapCode string

const (
	InvalidClaimSet  GapCode = "invalid_claim_set"
	InvalidEvidence  GapCode = "invalid_evidence"
	ExpiredEvidence  GapCode = "expired_evidence"
	ConflictingID    GapCode = "conflicting_evidence_id"
	UncoveredClaim   GapCode = "uncovered_claim"
	ConflictingClaim GapCode = "conflicting_claim"
	OmittedFailure   GapCode = "omitted_failed_query"
	InvalidFailure   GapCode = "invalid_failed_query"
)

type Gap struct {
	Code          GapCode `json:"code"`
	ClaimID       string  `json:"claim_id,omitempty"`
	EvidenceID    string  `json:"evidence_id,omitempty"`
	FailedQueryID string  `json:"failed_query_id,omitempty"`
	Detail        string  `json:"detail,omitempty"`
}

type VerificationResult struct {
	Accepted        bool                        `json:"accepted"`
	ClaimSet        evidence.ClaimSet           `json:"claim_set"`
	CoverageReports []evidence.CoverageReport   `json:"coverage_reports"`
	Conflicts       []evidence.EvidenceConflict `json:"conflicts,omitempty"`
	Gaps            []Gap                       `json:"gaps,omitempty"`
	ClaimError      error                       `json:"-"`
}

// VerifySubmission checks claims against a trusted collection captured by the
// environment. Callers supply the check time so a submission can be replayed.
func VerifySubmission(items []evidence.EvidenceItem, failed []evidence.FailedQuery, claimSet evidence.ClaimSet, at time.Time) VerificationResult {
	return Inspect(items, failed, at).Verify(claimSet, nil, at)
}

type Collection struct {
	Items         []evidence.EvidenceItem
	FailedQueries []evidence.FailedQuery
	Conflicts     []evidence.EvidenceConflict
	gaps          []Gap
	blocked       map[string]bool
	at            time.Time
}

// Inspect collects integrity, conflict, and expiration gaps before claims
// are extracted. Only issued evidence is eligible for matching.
func Inspect(items []evidence.EvidenceItem, failed []evidence.FailedQuery, at time.Time) Collection {
	collection := Collection{
		at:      at,
		blocked: make(map[string]bool),
	}
	byID := make(map[string]evidence.EvidenceItem, len(items))
	for _, item := range items {
		id := strings.TrimSpace(item.EvidenceID)
		if err := validateEvidence(item); err != nil {
			collection.blocked[id] = true
			collection.gaps = append(collection.gaps, Gap{
				Code:       InvalidEvidence,
				EvidenceID: id,
				Detail:     err.Error(),
			})
		}
		previous, exists := byID[id]
		if exists {
			first, second := evidence.DigestEvidenceItem(previous), evidence.DigestEvidenceItem(item)
			if first != second {
				collection.blocked[id] = true
				collection.Conflicts = append(collection.Conflicts, evidence.EvidenceConflict{
					EvidenceID:     id,
					FirstDigest:    first,
					SecondDigest:   second,
					FirstToolName:  previous.ToolName,
					SecondToolName: item.ToolName,
				})
				collection.gaps = append(collection.gaps, Gap{
					Code:       ConflictingID,
					EvidenceID: id,
				})
			}
		} else if id != "" {
			byID[id] = item
			collection.Items = append(collection.Items, item)
		}
		if evidence.IsExpired(item, at) {
			collection.blocked[id] = true
			collection.gaps = append(collection.gaps, Gap{
				Code:       ExpiredEvidence,
				EvidenceID: id,
			})
		}
	}

	failures := make(map[string]bool, len(failed))
	for _, query := range failed {
		id := strings.TrimSpace(query.FailedQueryID)
		switch query.Status {
		case evidence.StatusError, evidence.StatusTimeout, evidence.StatusPermissionDenied, evidence.StatusProtocolError:
			if id != "" && !failures[id] {
				query.FailedQueryID = id
				failures[id] = true
				collection.FailedQueries = append(collection.FailedQueries, query)
			}
			if id != "" {
				continue
			}
		}
		collection.gaps = append(collection.gaps, Gap{
			Code:          InvalidFailure,
			FailedQueryID: id,
		})
	}
	return collection
}

func validateEvidence(item evidence.EvidenceItem) error {
	if item.EvidenceID == "" || item.EvidenceID != strings.TrimSpace(item.EvidenceID) {
		return fmt.Errorf("invalid evidence ID")
	}
	if len(item.Observations) == 0 {
		return fmt.Errorf("no structured observations")
	}
	for _, observation := range item.Observations {
		if !evidence.ValidObservation(observation) {
			return fmt.Errorf("invalid observation kind %q", observation.Kind)
		}
	}
	return evidence.VerifyEvidenceDigest(item)
}

// UsableItems returns original, eligible evidence for projection or matching.
func (c Collection) UsableItems() []evidence.EvidenceItem {
	var items []evidence.EvidenceItem
	for _, item := range c.Items {
		if !c.blocked[item.EvidenceID] {
			items = append(items, item)
		}
	}
	return items
}

// Verify optionally restricts matching to evidence IDs selected for the
// current diagnosis. Failed queries are checked across the whole collection.
func (c Collection) Verify(claimSet evidence.ClaimSet, selectedIDs map[string]bool, at time.Time) VerificationResult {
	result := VerificationResult{
		ClaimSet:  evidence.NormalizeClaimSet(claimSet),
		Conflicts: slices.Clone(c.Conflicts),
		Gaps:      slices.Clone(c.gaps),
	}
	result.ClaimError = evidence.ValidateClaimSet(result.ClaimSet)
	if result.ClaimError != nil {
		result.Gaps = append(result.Gaps, Gap{
			Code:   InvalidClaimSet,
			Detail: result.ClaimError.Error(),
		})
		for _, query := range c.FailedQueries {
			result.Gaps = append(result.Gaps, omittedFailure(query))
		}
		return result
	}

	items := c.UsableItems()
	for _, item := range c.Items {
		if !evidence.IsExpired(item, c.at) && evidence.IsExpired(item, at) {
			result.Gaps = append(result.Gaps, Gap{
				Code:       ExpiredEvidence,
				EvidenceID: item.EvidenceID,
			})
		}
	}
	items = slices.DeleteFunc(items, func(item evidence.EvidenceItem) bool {
		return evidence.IsExpired(item, at) || selectedIDs != nil && !selectedIDs[item.EvidenceID]
	})
	registry := evidence.ClaimRuleRegistryWithPayment()
	acknowledged := make(map[string]bool)
	result.CoverageReports = make([]evidence.CoverageReport, 0, len(result.ClaimSet.Claims))
	for _, claim := range result.ClaimSet.Claims {
		report := registry.MatchAt(claim, items, c.FailedQueries, at)
		for _, conflict := range c.Conflicts {
			if slices.Contains(claim.EvidenceIDs, conflict.EvidenceID) {
				report.Status = evidence.CoverageConflict
				report.EvidenceConflicts = append(report.EvidenceConflicts, conflict)
			}
		}
		for _, failureID := range report.FailedQueryIDs {
			acknowledged[failureID] = true
		}
		result.CoverageReports = append(result.CoverageReports, report)
		switch report.Status {
		case evidence.CoverageCovered, evidence.CoverageSupported, evidence.CoverageStaticallySupported:
			continue
		case evidence.CoverageActionOnly:
			if len(report.MissingFields) == 0 || len(claim.EvidenceIDs) == 0 && len(claim.FailedQueryIDs) == 0 {
				continue
			}
		case evidence.CoverageUnknown:
			if claim.AssertionKind == evidence.AssertionHypothesis && len(claim.EvidenceIDs) == 0 &&
				len(report.FailedQueryIDs) > 0 && len(report.FailedQueryIDs) == len(claim.FailedQueryIDs) {
				continue
			}
		}
		code := UncoveredClaim
		if report.Status == evidence.CoverageConflict || report.Status == evidence.CoverageRefuted {
			code = ConflictingClaim
		}
		result.Gaps = append(result.Gaps, Gap{
			Code:    code,
			ClaimID: claim.ClaimID,
			Detail:  report.Status,
		})
	}
	for _, query := range c.FailedQueries {
		if !acknowledged[query.FailedQueryID] {
			result.Gaps = append(result.Gaps, omittedFailure(query))
		}
	}
	result.Accepted = len(result.Gaps) == 0
	return result
}

func omittedFailure(query evidence.FailedQuery) Gap {
	return Gap{
		Code:          OmittedFailure,
		FailedQueryID: query.FailedQueryID,
		Detail:        query.Status,
	}
}

// VerifyEnvelope checks the protocol and any issued observation digest.
func VerifyEnvelope(envelope evidence.Envelope) error {
	if err := envelope.Validate(); err != nil {
		return err
	}
	if item, ok := envelope.ToEvidenceItem(""); ok {
		if (envelope.DataStatus == evidence.DataPartial) != item.ResultMetadata.Truncated {
			return fmt.Errorf("data status does not match signed truncation metadata")
		}
		return validateEvidence(item)
	}
	return nil
}

// IssueEnvelope assigns a local evidence ID and verifies the signed content.
func IssueEnvelope(envelope evidence.Envelope, metadata evidence.IssueMetadata) (evidence.Envelope, error) {
	if err := envelope.Validate(); err != nil {
		return evidence.Envelope{}, err
	}
	issued := evidence.IssueEnvelope(envelope, metadata)
	if err := VerifyEnvelope(issued); err != nil {
		return evidence.Envelope{}, err
	}
	return issued, nil
}
