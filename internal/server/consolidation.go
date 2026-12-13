package server

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"

	"github.com/Thadopz/telltale/api/chat/v1"
	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/consolidation"
	"github.com/Thadopz/telltale/internal/env/evidence/redaction"
	"github.com/gogf/gf/v2/frame/g"
)

func (c *ControllerV1) ConsolidationRun(ctx context.Context, req *v1.ConsolidationRunReq) (*v1.ConsolidationRunRes, error) {
	if _, err := c.consolidationPrincipal(ctx, true); err != nil {
		return nil, err
	}
	run, err := c.consolidation.RunManual(ctx, req.Force)
	if err != nil {
		return nil, consolidationHTTPError(ctx, err)
	}
	return &v1.ConsolidationRunRes{
		RunID: run.RunID, Status: string(run.Status), TriggerReason: string(run.TriggerReason),
		ScannedIncidents: run.ScannedIncidents, VerifiedClaims: run.VerifiedClaims, CandidatesCreated: run.CandidatesCreated,
		StartedAt: run.StartedAt, FinishedAt: run.FinishedAt, SkipReason: run.SkipReason,
	}, nil
}

func (c *ControllerV1) ConsolidationList(ctx context.Context, req *v1.ConsolidationListReq) (*v1.ConsolidationListRes, error) {
	if _, err := c.consolidationPrincipal(ctx, false); err != nil {
		return nil, err
	}
	query := consolidation.CandidateQuery{
		State: consolidation.State(req.State), Kind: consolidation.Kind(req.Kind), Limit: req.Limit,
	}
	if err := query.Validate(); err != nil {
		setConsolidationStatus(ctx, http.StatusBadRequest)
		return nil, err
	}
	candidates, err := c.consolidation.ListCandidates(ctx, query)
	if err != nil {
		return nil, consolidationHTTPError(ctx, err)
	}
	items := make([]v1.ConsolidationCandidateItem, 0, len(candidates))
	for _, candidate := range candidates {
		items = append(items, consolidationItem(candidate))
	}
	return &v1.ConsolidationListRes{Items: items}, nil
}

func (c *ControllerV1) ConsolidationApprove(ctx context.Context, req *v1.ConsolidationApproveReq) (*v1.ConsolidationReviewRes, error) {
	return c.reviewConsolidation(ctx, req.CandidateId, req.Note, consolidation.Approved)
}

func (c *ControllerV1) ConsolidationReject(ctx context.Context, req *v1.ConsolidationRejectReq) (*v1.ConsolidationReviewRes, error) {
	return c.reviewConsolidation(ctx, req.CandidateId, req.Note, consolidation.Rejected)
}

func (c *ControllerV1) reviewConsolidation(ctx context.Context, id, note string, state consolidation.State) (*v1.ConsolidationReviewRes, error) {
	principal, err := c.consolidationPrincipal(ctx, true)
	if err != nil {
		return nil, err
	}
	if request := g.RequestFromCtx(ctx); request != nil {
		id = request.GetRouter("CandidateId").String()
	}
	if decoded, err := hex.DecodeString(id); err != nil || len(decoded) != 16 {
		setConsolidationStatus(ctx, http.StatusBadRequest)
		return nil, fmt.Errorf("a valid candidate ID is required")
	}
	if state == consolidation.Approved {
		err = c.consolidation.ApproveCandidate(ctx, id, principal.UserID, note)
	} else {
		err = c.consolidation.RejectCandidate(ctx, id, principal.UserID, note)
	}
	if err != nil {
		return nil, consolidationHTTPError(ctx, err)
	}
	candidate, err := c.consolidation.Candidate(ctx, id)
	if err != nil {
		return nil, consolidationHTTPError(ctx, err)
	}
	return &v1.ConsolidationReviewRes{Candidate: consolidationItem(candidate)}, nil
}

func (c *ControllerV1) consolidationPrincipal(ctx context.Context, manage bool) (authz.Principal, error) {
	principal, err := authz.AuthorizeConsolidation(ctx, manage)
	if err != nil {
		setConsolidationStatus(ctx, http.StatusForbidden)
		return authz.Principal{}, err
	}
	if c.consolidation == nil {
		setConsolidationStatus(ctx, http.StatusServiceUnavailable)
		return authz.Principal{}, fmt.Errorf("consolidation service is unavailable")
	}
	return principal, nil
}

func setConsolidationStatus(ctx context.Context, status int) {
	if request := g.RequestFromCtx(ctx); request != nil {
		request.Response.Status = status
	}
}

func consolidationHTTPError(ctx context.Context, err error) error {
	if errors.Is(err, consolidation.ErrCandidateNotFound) {
		setConsolidationStatus(ctx, http.StatusNotFound)
		return consolidation.ErrCandidateNotFound
	}
	if errors.Is(err, consolidation.ErrReviewConflict) || errors.Is(err, consolidation.ErrOff) {
		setConsolidationStatus(ctx, http.StatusConflict)
		return err
	}
	setConsolidationStatus(ctx, http.StatusInternalServerError)
	g.Log().Warningf(ctx, "HTTP consolidation failed: %s", redaction.Text(err.Error()))
	return fmt.Errorf("consolidation operation failed")
}

func consolidationItem(c consolidation.Candidate) v1.ConsolidationCandidateItem {
	return v1.ConsolidationCandidateItem{
		CandidateID: c.CandidateID, RunID: c.RunID, State: string(c.State), Kind: string(c.Kind),
		Service: c.Service, Domain: c.Domain, Title: c.Title, Summary: c.Summary,
		SourceIncidentIDs: c.SourceIncidentIDs, SourceEvidenceIDs: c.SourceEvidenceIDs, SourceClaimIDs: c.SourceClaimIDs,
		CodeRevision: c.CodeRevision, ValidFrom: c.ValidFrom, ValidUntil: c.ValidUntil,
		ReviewedBy: c.ReviewedBy, ReviewedAt: c.ReviewedAt, ReviewNote: c.ReviewNote, PublishedPath: c.PublishedPath,
	}
}
