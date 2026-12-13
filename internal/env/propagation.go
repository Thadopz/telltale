package env

import (
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/telemetry"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers/replay"
)

type PropagationRequest struct {
	Source        string `json:"source"`
	Environment   string `json:"environment"`
	Service       string `json:"service"`
	CaseID        string `json:"case_id,omitempty"`
	Start         string `json:"start"`
	End           string `json:"end"`
	BaselineStart string `json:"baseline_start"`
	BaselineEnd   string `json:"baseline_end"`
}

func (s *Session) AnalyzePropagation(req PropagationRequest, options ...ObservationOption) (evidence.Envelope, error) {
	return s.observe("analyze_propagation", func(ctx context.Context) (evidence.Envelope, error) {
		base, err := telemetry.ValidateRange(req.BaselineStart, req.BaselineEnd, nil, "", "")
		if err != nil {
			return evidence.Envelope{}, fmt.Errorf("baseline: %w", err)
		}
		current, err := telemetry.ValidateRange(req.Start, req.End, nil, "", "")
		if err != nil {
			return evidence.Envelope{}, err
		}
		if !base.End.Before(current.Start) || req.Service == "" {
			return evidence.Envelope{}, fmt.Errorf("service and a preceding non-overlapping baseline required")
		}
		query := telemetry.DependencyRequest{
			Source:      req.Source,
			Environment: req.Environment,
			Service:     req.Service,
			CaseID:      req.CaseID,
			Start:       req.BaselineStart,
			End:         req.BaselineEnd,
			Limit:       50,
		}
		before, err := s.backends.Telemetry.GetDependencies(ctx, query)
		if err != nil {
			return evidence.Envelope{}, fmt.Errorf("baseline dependencies: %w", err)
		}
		query.Start, query.End = req.Start, req.End
		after, err := s.backends.Telemetry.GetDependencies(ctx, query)
		if err != nil {
			return evidence.Envelope{}, fmt.Errorf("current dependencies: %w", err)
		}
		return propagationEnvelope(req, before, after)
	}, options)
}

type propagationStats struct {
	Calls  int          `json:"calls"`
	Errors int          `json:"errors"`
	P50    float64      `json:"p50_ms"`
	P95    float64      `json:"p95_ms"`
	Paired *pairedStats `json:"paired,omitempty"`
}

type pairedStats struct {
	Pairs  int     `json:"pairs"`
	Caller float64 `json:"caller_p95_ms"`
	GapP50 float64 `json:"gap_p50_ms"`
	Gap    float64 `json:"gap_p95_ms"`
}

type propagationEdge struct {
	Caller    string            `json:"caller"`
	Callee    string            `json:"callee"`
	Direction string            `json:"direction"`
	Baseline  *propagationStats `json:"baseline"`
	Current   *propagationStats `json:"current"`
	Delta     *propagationStats `json:"delta,omitempty"`
}

func compareDependencies(service string, before, after telemetry.DependencyGraph) []propagationEdge {
	edges := []propagationEdge{}
	index := make(map[[2]string]int)
	for window, graph := range []telemetry.DependencyGraph{after, before} {
		timings, _ := graph.Metadata["paired_timings"].([]replay.EdgeTiming)
		paired := make(map[[2]string]*pairedStats)
		for _, t := range timings {
			paired[[2]string{t.Caller, t.Callee}] = &pairedStats{
				Pairs:  t.Pairs,
				Caller: t.CallerP95MS,
				GapP50: t.GapP50MS,
				Gap:    t.GapP95MS,
			}
		}
		for _, e := range graph.Edges {
			if e.Caller != service && e.Callee != service {
				continue
			}
			key := [2]string{e.Caller, e.Callee}
			i, ok := index[key]
			if !ok {
				direction := "downstream"
				if e.Callee == service {
					direction = "upstream"
				}
				i = len(edges)
				index[key] = i
				edges = append(edges, propagationEdge{
					Caller:    e.Caller,
					Callee:    e.Callee,
					Direction: direction,
				})
			}
			stats := &propagationStats{
				Calls:  e.CallCount,
				Errors: e.ErrorCount,
				P50:    e.P50LatencyMS,
				P95:    e.P95LatencyMS,
				Paired: paired[key],
			}
			if window == 0 {
				edges[i].Current = stats
				continue
			}
			edges[i].Baseline = stats
			if c := edges[i].Current; c != nil {
				d := &propagationStats{
					Calls:  c.Calls - stats.Calls,
					Errors: c.Errors - stats.Errors,
					P50:    c.P50 - stats.P50,
					P95:    c.P95 - stats.P95,
				}
				if p, b := c.Paired, stats.Paired; p != nil && b != nil {
					d.Paired = &pairedStats{
						Pairs:  p.Pairs - b.Pairs,
						Caller: p.Caller - b.Caller,
						GapP50: p.GapP50 - b.GapP50,
						Gap:    p.Gap - b.Gap,
					}
				}
				edges[i].Delta = d
			}
		}
	}
	return edges
}

type branchComparison struct {
	Status    string   `json:"status"`
	Shifted   []string `json:"shifted"`
	Unchanged []string `json:"unchanged"`
	Unknown   []string `json:"unknown"`
	Threshold string   `json:"threshold"`
}

func compareBranches(edges []propagationEdge, truncated bool) branchComparison {
	result := branchComparison{
		Status:    "insufficient",
		Shifted:   []string{},
		Unchanged: []string{},
		Unknown:   []string{},
		Threshold: "Requires >= 20 pairs per window. Shift if current minus baseline gap_p95_ms >= max(20 ms, 50% of absolute baseline gap_p95_ms). Timing alone does not establish causality.",
	}
	for _, edge := range edges {
		if edge.Direction != "downstream" {
			continue
		}
		if edge.Baseline == nil || edge.Current == nil ||
			edge.Baseline.Paired == nil || edge.Current.Paired == nil ||
			edge.Baseline.Paired.Pairs < 20 || edge.Current.Paired.Pairs < 20 {
			result.Unknown = append(result.Unknown, edge.Callee)
			continue
		}
		base := edge.Baseline.Paired.Gap
		if edge.Current.Paired.Gap-base >= math.Max(20, math.Abs(base)*0.5) {
			result.Shifted = append(result.Shifted, edge.Callee)
		} else {
			result.Unchanged = append(result.Unchanged, edge.Callee)
		}
	}
	slices.Sort(result.Shifted)
	slices.Sort(result.Unchanged)
	slices.Sort(result.Unknown)
	if len(result.Shifted) >= 2 {
		result.Status = "multi_shift"
	} else if !truncated && len(result.Unknown) == 0 && len(result.Unchanged) > 0 {
		if len(result.Shifted) == 1 {
			result.Status = "single_shift"
		} else {
			result.Status = "no_shift"
		}
	}
	return result
}

func propagationEnvelope(req PropagationRequest, before, after telemetry.DependencyGraph) (evidence.Envelope, error) {
	var observations []evidence.Observation
	truncated := false
	for _, g := range []telemetry.DependencyGraph{before, after} {
		if g.Status != telemetry.StatusOK && g.Status != telemetry.StatusPartial && g.Status != telemetry.StatusEmpty {
			return evidence.Envelope{}, fmt.Errorf("dependency window %s: %s", g.Window.Start, g.Status)
		}
		kind := evidence.ObservationDependencyEdge
		if len(g.Edges) == 0 {
			kind = evidence.ObservationMCPToolResult
		}
		var peers []string
		for _, edge := range g.Edges {
			if edge.CallCount <= 0 {
				continue
			}
			switch req.Service {
			case edge.Caller:
				peers = append(peers, edge.Callee)
			case edge.Callee:
				peers = append(peers, edge.Caller)
			}
		}
		observations = append(observations, evidence.Observation{
			Kind:    kind,
			Subject: evidence.SubjectRef{Service: req.Service},
			Scope: evidence.EvidenceScope{
				StartTime: g.Window.Start.Format(time.RFC3339Nano),
				EndTime:   g.Window.End.Format(time.RFC3339Nano),
				Fields: map[string]string{
					"case_id":     req.CaseID,
					"source":      req.Source,
					"environment": req.Environment,
				},
			},
			Fields: map[string]any{
				"query_digest": g.Quality.QueryDigest,
				"edge_count":   len(g.Edges),
				"peers":        peers,
				"status":       g.Status,
			},
		})
		truncated = truncated || g.Quality.Truncated || g.Status == telemetry.StatusPartial
	}
	edges := compareDependencies(req.Service, before, after)
	notes := "Root-to-span candidates only. Tempo may substitute trace duration. Direct parentage and caller wait are unknown."
	if after.Metadata["backend"] == "replay" {
		notes = "Replay parent→child edges. Latency includes nested calls in the callee. " +
			"Paired samples require a sole nested child matching the parent method. Caller duration approximates wait. " +
			"Gap is parent minus child per pair and may include scheduling and transport. " +
			"Rising gap_p50_ms and gap_p95_ms suggest broader delays. Rising P95 with stable P50 suggests longer tail waits. " +
			"Fewer than 20 pairs in either window are insufficient to compare distributions. Timing cannot establish packet loss."
	}
	data := map[string]any{
		"request":           req,
		"backend":           after.Metadata["backend"],
		"baseline_status":   before.Status,
		"current_status":    after.Status,
		"edges":             edges,
		"branch_comparison": compareBranches(edges, truncated),
		"interpretation":    notes,
	}
	result := evidence.NewDataWithResultMetadata(data,
		"Delta = current minus baseline. Counts are observed totals. Null means unobserved. Downstream delays may affect upstream callers. Changes alone do not establish causality.",
		observations, evidence.ResultMetadata{
			ReturnedRows: len(edges),
			Truncated:    truncated,
		})
	if result.Evidence == nil || len(result.Evidence.Observations) != len(observations) {
		return evidence.Envelope{}, fmt.Errorf("incomplete propagation evidence")
	}
	if truncated {
		result.Evidence.ResultMetadata.TruncationReason = "Incomplete dependency coverage within authorized scope"
	} else if len(edges) == 0 {
		result.DataStatus = evidence.DataEmpty
	}
	if after.Metadata["backend"] == "replay" {
		result.Evidence.Provenance.SourceKind = "replay"
		result.Evidence.Provenance.RuntimeVerified = false
	}
	return result, nil
}
