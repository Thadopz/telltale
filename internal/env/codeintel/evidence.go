package codeintel

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Thadopz/telltale/internal/env/evidence"
)

func (service *Service) SearchEvidence(ctx context.Context, request SearchRequest) (evidence.Envelope, error) {
	if err := validateEvidenceAnchor(ctx, request.AnchorID, request.Query); err != nil {
		return evidence.Envelope{}, err
	}
	result, err := service.Search(ctx, request)
	if err != nil {
		return evidence.Envelope{}, err
	}
	envelope := evidence.NewDataWithObservations(result, fmt.Sprintf("code search returned %d bounded hits", len(result.Hits)), codeSearchObservations(result))
	if len(result.Hits) == 0 {
		envelope.DataStatus = evidence.DataEmpty
	}
	kind := evidence.SourceStaticCode
	if strings.EqualFold(strings.TrimSpace(string(request.PathScope)), string(ScopeConfig)) ||
		slices.ContainsFunc(result.Hits, func(hit CodeHit) bool {
			return isEvidenceConfigPath(hit.Path)
		}) {
		kind = evidence.SourceStaticConfig
	}
	envelope.Evidence.Provenance = evidence.Provenance{
		SourceKind:       kind,
		Repository:       result.Repository,
		Revision:         result.Revision,
		SnapshotDigest:   result.SnapshotDigest,
		VersionAlignment: evidence.VersionAlignment(result.VersionAlign),
		PayloadTrust:     evidence.ContentTrustUntrustedRepository,
	}
	return envelope, nil
}

func (service *Service) ReadEvidence(ctx context.Context, request ReadRequest) (evidence.Envelope, error) {
	result, err := service.Read(ctx, request)
	if err != nil {
		return evidence.Envelope{}, err
	}
	kind := evidence.SourceStaticCode
	observationKind := evidence.ObservationStaticCodeDeclaration
	if isEvidenceConfigPath(result.Path) {
		kind = evidence.SourceStaticConfig
		observationKind = evidence.ObservationStaticConfig
	} else if result.MatchKind == "static_route" {
		observationKind = evidence.ObservationStaticRoute
	} else if strings.HasSuffix(strings.ToLower(filepath.ToSlash(result.Path)), ".sql") {
		observationKind = evidence.ObservationStaticSQL
	}
	envelope := evidence.NewDataWithObservations(result, fmt.Sprintf("read sanitized code %s:%d-%d", result.Path, result.StartLine, result.EndLine), []evidence.Observation{{
		Kind:    observationKind,
		Subject: evidence.SubjectRef{Type: "code", Service: result.ServiceName},
		Scope: evidence.EvidenceScope{Fields: map[string]string{
			"repository":        result.Repository,
			"path":              result.Path,
			"start_line":        fmt.Sprintf("%d", result.StartLine),
			"end_line":          fmt.Sprintf("%d", result.EndLine),
			"symbol":            result.Symbol,
			"revision":          result.Revision,
			"version_alignment": result.VersionAlign,
		}},
		Fields: map[string]any{
			"path":             result.Path,
			"symbol":           result.Symbol,
			"match_kind":       result.MatchKind,
			"runtime_verified": false,
			"content_trust":    result.ContentTrust,
		},
		Summary: "static source snippet; runtime execution is not verified",
	}})
	envelope.Evidence.Provenance = evidence.Provenance{
		SourceKind:       kind,
		Repository:       result.Repository,
		Revision:         result.Revision,
		SnapshotDigest:   result.SnapshotDigest,
		VersionAlignment: evidence.VersionAlignment(result.VersionAlign),
		PayloadTrust:     evidence.ContentTrustUntrustedRepository,
	}
	return envelope, nil
}

func validateEvidenceAnchor(ctx context.Context, anchorID string, query string) error {
	anchorID = strings.TrimSpace(anchorID)
	if anchorID == "" {
		return nil
	}
	store := evidence.AnchorStoreFromContext(ctx)
	if store == nil {
		return fmt.Errorf("runtime anchor store is unavailable")
	}
	anchor, ok := store.Get(anchorID)
	if !ok {
		return fmt.Errorf("runtime anchor %q was not found", anchorID)
	}
	if !strings.Contains(strings.ToLower(query), strings.ToLower(anchor.Value)) {
		return fmt.Errorf("code query does not contain the selected runtime anchor")
	}
	return nil
}

func codeSearchObservations(result SearchResult) []evidence.Observation {
	if len(result.Hits) == 0 {
		return []evidence.Observation{{
			Kind:    evidence.ObservationEmptyResult,
			Subject: evidence.SubjectRef{Type: "code", Service: result.ServiceName},
			Fields: map[string]any{
				"repository":        result.Repository,
				"version_alignment": result.VersionAlign,
			},
			Summary: "no code hit in the exact configured repository scope",
		}}
	}
	observations := make([]evidence.Observation, 0, len(result.Hits))
	for _, hit := range result.Hits {
		kind := evidence.ObservationStaticCodeDeclaration
		if strings.HasPrefix(hit.MatchKind, "static_code_call_site") {
			kind = evidence.ObservationStaticCodeCallSite
		} else if hit.MatchKind == "static_route" {
			kind = evidence.ObservationStaticRoute
		}
		if isEvidenceConfigPath(hit.Path) {
			kind = evidence.ObservationStaticConfig
		} else if strings.HasSuffix(strings.ToLower(filepath.ToSlash(hit.Path)), ".sql") {
			kind = evidence.ObservationStaticSQL
		}
		observations = append(observations, evidence.Observation{
			Kind:    kind,
			Subject: evidence.SubjectRef{Type: "code", Service: result.ServiceName},
			Scope: evidence.EvidenceScope{Fields: map[string]string{
				"repository":        hit.Repository,
				"path":              hit.Path,
				"start_line":        fmt.Sprintf("%d", hit.StartLine),
				"end_line":          fmt.Sprintf("%d", hit.EndLine),
				"revision":          hit.Revision,
				"version_alignment": hit.VersionAlign,
			}},
			Fields: map[string]any{
				"symbol":           hit.Symbol,
				"match_kind":       hit.MatchKind,
				"generated":        hit.Generated,
				"runtime_verified": false,
			},
			Summary: hit.MatchReason,
		})
	}
	return observations
}

func isEvidenceConfigPath(path string) bool {
	path = filepath.ToSlash(strings.ToLower(strings.TrimSpace(path)))
	return strings.HasPrefix(path, "manifest/config/") || strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml") || strings.HasSuffix(path, ".json") || strings.HasSuffix(path, ".toml")
}
