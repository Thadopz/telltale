package consolidation

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

// IndexDocuments refreshes the supplied Markdown paths after approval commits.
type IndexDocuments func(context.Context, []string) error

type Engine struct {
	store       *Store
	config      Config
	synthesizer Synthesizer
	index       IndexDocuments
	runMu       sync.Mutex
}

func NewEngine(store *Store, config Config, synthesizer Synthesizer, index IndexDocuments) (*Engine, error) {
	if store == nil || store.db == nil || synthesizer == nil {
		return nil, fmt.Errorf("consolidation requires a store and a synthesizer")
	}
	if err := config.validate(); err != nil {
		return nil, err
	}
	return &Engine{store: store, config: config, synthesizer: synthesizer, index: index}, nil
}

func (e *Engine) Run(ctx context.Context, trigger Trigger) (Run, error) {
	return e.runBatch(ctx, trigger, false, false)
}

// RunIfDue applies both the persisted interval and the completed-episode threshold.
func (e *Engine) RunIfDue(ctx context.Context) (Run, error) {
	return e.runBatch(ctx, Schedule, true, false)
}

func (e *Engine) RunManual(ctx context.Context, force bool) (Run, error) {
	return e.runBatch(ctx, Manual, true, force)
}

func (e *Engine) ListCandidates(ctx context.Context, q CandidateQuery) ([]Candidate, error) {
	return e.store.ListCandidates(ctx, q)
}

func (e *Engine) Candidate(ctx context.Context, id string) (Candidate, error) {
	return e.store.Candidate(ctx, id)
}

func (e *Engine) runBatch(ctx context.Context, trigger Trigger, gate bool, force bool) (Run, error) {
	if trigger != Schedule && trigger != Manual {
		return Run{}, fmt.Errorf("invalid consolidation trigger %q", trigger)
	}
	skipped := Run{Status: Skipped, TriggerReason: trigger}
	if e.config.Mode == Off {
		skipped.SkipReason = "mode_off"
		return skipped, nil
	}
	if !e.runMu.TryLock() {
		skipped.SkipReason = "already_running"
		return skipped, nil
	}
	defer e.runMu.Unlock()
	if gate && !force {
		enough, err := e.store.hasBatch(ctx, e.config.MinNewIncidents)
		if err != nil {
			return Run{}, fmt.Errorf("check new consolidation incidents: %w", err)
		}
		if !enough {
			skipped.SkipReason = "insufficient_incidents"
			return skipped, nil
		}
	}
	run := Run{
		RunID: newID(), Status: Running, TriggerReason: trigger, StartedAt: time.Now().UTC(),
	}
	if gate && !force {
		started, err := e.store.startIfDue(ctx, run, e.config.Interval)
		if err != nil {
			return Run{}, fmt.Errorf("start due consolidation: %w", err)
		}
		if !started {
			skipped.SkipReason = "interval"
			return skipped, nil
		}
	} else if err := e.store.start(ctx, run); err != nil {
		return Run{}, fmt.Errorf("start consolidation: %w", err)
	}
	if err := e.run(ctx, &run, force); err != nil {
		run.Status = Failed
		run.CandidatesCreated = 0
		run.ErrorMessage = cleanText(err.Error())
		run.FinishedAt = time.Now().UTC()
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return run, errors.Join(err, e.store.finish(finishCtx, run, nil, nil))
	}
	return run, nil
}

func (e *Engine) run(ctx context.Context, run *Run, force bool) error {
	batch, err := e.store.collect(ctx, e.config.MaxBatchIncidents)
	if err != nil {
		return err
	}
	run.ScannedIncidents = len(batch)
	for _, incident := range batch {
		run.VerifiedClaims += len(incident.Verified)
	}
	if len(batch) == 0 || (!force && len(batch) < e.config.MinNewIncidents) {
		run.Status = Skipped
		run.SkipReason = "insufficient_incidents"
		run.FinishedAt = time.Now().UTC()
		return e.store.finish(ctx, *run, nil, nil)
	}
	drafts, err := e.synthesizer.Synthesize(ctx, batch)
	if err != nil {
		return err
	}
	createdAt := time.Now().UTC()
	candidates := make([]Candidate, 0, len(drafts))
	for _, draft := range drafts {
		candidate := Candidate{
			Draft: sanitizeDraft(draft), CandidateID: newID(), RunID: run.RunID, State: PendingReview,
			ValidFrom: createdAt, ValidUntil: createdAt.Add(e.config.DefaultTTL), CreatedAt: createdAt, UpdatedAt: createdAt,
		}
		if err := ValidateCandidate(candidate, batch); err != nil {
			return fmt.Errorf("validate consolidation candidate: %w", err)
		}
		candidates = mergeCandidate(candidates, candidate)
	}
	for _, candidate := range candidates {
		if err := ValidateCandidate(candidate, batch); err != nil {
			return fmt.Errorf("validate merged consolidation candidate: %w", err)
		}
	}
	run.Status = Succeeded
	run.CandidatesCreated = len(candidates)
	run.FinishedAt = time.Now().UTC()
	return e.store.finish(ctx, *run, batch, candidates)
}

func mergeCandidate(candidates []Candidate, candidate Candidate) []Candidate {
	for i := range candidates {
		existing := &candidates[i]
		if candidate.Kind != existing.Kind || candidate.Service != existing.Service || candidate.Domain != existing.Domain ||
			candidate.CodeRevision != existing.CodeRevision || candidate.SupersededSource != existing.SupersededSource ||
			normalizedTitle(candidate.Title) != normalizedTitle(existing.Title) {
			continue
		}
		existing.SourceIncidentIDs = uniqueIDs(slices.Concat(existing.SourceIncidentIDs, candidate.SourceIncidentIDs))
		existing.SourceEvidenceIDs = uniqueIDs(slices.Concat(existing.SourceEvidenceIDs, candidate.SourceEvidenceIDs))
		existing.SourceClaimIDs = uniqueIDs(slices.Concat(existing.SourceClaimIDs, candidate.SourceClaimIDs))
		if existing.MarkdownContent != candidate.MarkdownContent && candidate.MarkdownContent != "" {
			existing.MarkdownContent = strings.TrimSpace(existing.MarkdownContent + "\n\n" + candidate.MarkdownContent)
		}
		return candidates
	}
	return append(candidates, candidate)
}

func normalizedTitle(title string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(title), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	}), " ")
}

func newID() string {
	var id [16]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}
