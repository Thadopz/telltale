package v1

import (
	"time"

	"github.com/gogf/gf/v2/frame/g"
)

type ConsolidationRunReq struct {
	g.Meta `path:"/consolidation/run" method:"post" summary:"Run incident consolidation"`
	Force  bool `json:"force"`
}

type ConsolidationRunRes struct {
	RunID             string    `json:"run_id"`
	Status            string    `json:"status"`
	TriggerReason     string    `json:"trigger_reason"`
	ScannedIncidents  int       `json:"scanned_incidents"`
	VerifiedClaims    int       `json:"verified_claims"`
	CandidatesCreated int       `json:"candidates_created"`
	StartedAt         time.Time `json:"started_at,omitzero"`
	FinishedAt        time.Time `json:"finished_at,omitzero"`
	SkipReason        string    `json:"skip_reason,omitempty"`
}

type ConsolidationCandidateItem struct {
	CandidateID       string    `json:"candidate_id"`
	RunID             string    `json:"run_id"`
	State             string    `json:"state"`
	Kind              string    `json:"kind"`
	Service           string    `json:"service"`
	Domain            string    `json:"domain"`
	Title             string    `json:"title"`
	Summary           string    `json:"summary"`
	SourceIncidentIDs []string  `json:"source_incident_ids"`
	SourceEvidenceIDs []string  `json:"source_evidence_ids"`
	SourceClaimIDs    []string  `json:"source_claim_ids"`
	CodeRevision      string    `json:"code_revision,omitempty"`
	ValidFrom         time.Time `json:"valid_from"`
	ValidUntil        time.Time `json:"valid_until"`
	ReviewedBy        string    `json:"reviewed_by,omitempty"`
	ReviewedAt        time.Time `json:"reviewed_at,omitzero"`
	ReviewNote        string    `json:"review_note,omitempty"`
	PublishedPath     string    `json:"published_path,omitempty"`
}

type ConsolidationListReq struct {
	g.Meta `path:"/consolidation/candidates" method:"get" summary:"List consolidation candidates"`
	State  string `in:"query" json:"state"`
	Kind   string `in:"query" json:"kind"`
	Limit  int    `in:"query" json:"limit"`
}

type ConsolidationListRes struct {
	Items []ConsolidationCandidateItem `json:"items"`
}

type ConsolidationApproveReq struct {
	g.Meta      `path:"/consolidation/candidates/{CandidateId}/approve" method:"post" summary:"Approve a consolidation candidate"`
	CandidateId string `in:"path" json:"candidateId"`
	Note        string `json:"note"`
}

type ConsolidationRejectReq struct {
	g.Meta      `path:"/consolidation/candidates/{CandidateId}/reject" method:"post" summary:"Reject a consolidation candidate"`
	CandidateId string `in:"path" json:"candidateId"`
	Note        string `json:"note"`
}

type ConsolidationReviewRes struct {
	Candidate ConsolidationCandidateItem `json:"candidate"`
}
