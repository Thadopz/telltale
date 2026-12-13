package cli

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Thadopz/telltale/internal/appconfig"
	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/consolidation"
	"github.com/Thadopz/telltale/internal/runtime"
)

func runConsolidate(ctx context.Context, args []string, configDir string, output io.Writer) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		printConsolidationUsage(output)
		return nil
	}
	command := args[0]
	args = args[1:]
	flags := flag.NewFlagSet("telltale consolidate "+command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	jsonOutput := flags.Bool("json", false, "write JSON output")
	var force bool
	var filterState, filterKind, reviewer, note, id string
	var limit int
	var manage, needsID bool
	switch command {
	case "run":
		manage = true
		flags.BoolVar(&force, "force", false, "skip the interval and minimum new-incident gates")
	case "list":
		flags.StringVar(&filterState, "state", "", "candidate state")
		flags.StringVar(&filterKind, "kind", "", "candidate kind")
		flags.IntVar(&limit, "limit", 20, "maximum candidates to return (1–100)")
	case "show":
		needsID = true
	case "approve", "reject":
		manage, needsID = true, true
		flags.StringVar(&reviewer, "by", "", "reviewer label, defaults to the configured user")
		flags.StringVar(&note, "note", "", "review note")
	default:
		return usageError(fmt.Errorf("unknown consolidation command %q", command))
	}
	if needsID && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		id, args = args[0], args[1:]
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printConsolidationUsage(output)
			return nil
		}
		return usageError(err)
	}
	if needsID && id == "" && flags.NArg() == 1 {
		id = flags.Arg(0)
	} else if flags.NArg() != 0 {
		return usageError(fmt.Errorf("unexpected argument %q", flags.Arg(0)))
	}
	if needsID {
		if decoded, err := hex.DecodeString(id); err != nil || len(decoded) != 16 {
			return usageError(fmt.Errorf("a valid candidate ID is required"))
		}
	}
	query := consolidation.CandidateQuery{State: consolidation.State(filterState), Kind: consolidation.Kind(filterKind), Limit: limit}
	if command == "list" {
		if limit < 1 {
			return usageError(fmt.Errorf("--limit must be between 1 and 100"))
		}
		if err := query.Validate(); err != nil {
			return usageError(err)
		}
	}

	ctx = quietCommandContext(ctx)
	configure(ctx, configDir)
	if err := appconfig.ValidateRuntimeSecurity(ctx); err != nil {
		return runtimeError(err)
	}
	principal, err := authz.AuthorizeConsolidation(ctx, manage)
	if err != nil {
		return runtimeError(err)
	}
	engine, err := runtime.NewConsolidation(ctx)
	if err != nil {
		return runtimeError(err)
	}
	if command == "run" {
		run, err := engine.RunManual(ctx, force)
		if err != nil {
			return runtimeError(err)
		}
		if *jsonOutput {
			return writeIndentedJSON(output, run)
		}
		_, err = fmt.Fprintf(output, "run_id=%s status=%s incidents=%d verified_claims=%d candidates=%d reason=%s\n",
			run.RunID, run.Status, run.ScannedIncidents, run.VerifiedClaims, run.CandidatesCreated, run.SkipReason)
		return runtimeError(err)
	}
	if command == "list" {
		candidates, err := engine.ListCandidates(ctx, query)
		if err != nil {
			return runtimeError(err)
		}
		if *jsonOutput {
			return writeIndentedJSON(output, candidates)
		}
		for _, candidate := range candidates {
			if _, err := fmt.Fprintf(output, "%s %s %s %s %s\n", candidate.CandidateID, candidate.State, candidate.Kind, candidate.Service, candidate.Title); err != nil {
				return runtimeError(err)
			}
		}
		return nil
	}
	if strings.TrimSpace(reviewer) == "" {
		reviewer = principal.UserID
	}
	switch command {
	case "approve":
		err = engine.ApproveCandidate(ctx, id, reviewer, note)
	case "reject":
		err = engine.RejectCandidate(ctx, id, reviewer, note)
	}
	if err != nil {
		return runtimeError(err)
	}
	candidate, err := engine.Candidate(ctx, id)
	if err != nil {
		return runtimeError(err)
	}
	if *jsonOutput {
		return writeIndentedJSON(output, candidate)
	}
	_, err = fmt.Fprintf(output, "%s %s %s %s\n%s\n%s\n%s\n\nrun_id=%s incidents=%v evidence=%v claims=%v\nrevision=%s valid_from=%s valid_until=%s superseded_source=%s\nreviewed_by=%s reviewed_at=%s note=%s published_path=%s\n",
		candidate.CandidateID, candidate.State, candidate.Kind, candidate.Service, candidate.Title, candidate.Summary, candidate.MarkdownContent,
		candidate.RunID, candidate.SourceIncidentIDs, candidate.SourceEvidenceIDs, candidate.SourceClaimIDs,
		candidate.CodeRevision, candidate.ValidFrom.Format(time.RFC3339Nano), candidate.ValidUntil.Format(time.RFC3339Nano), candidate.SupersededSource,
		candidate.ReviewedBy, candidate.ReviewedAt.Format(time.RFC3339Nano), candidate.ReviewNote, candidate.PublishedPath)
	return runtimeError(err)
}

func printConsolidationUsage(output io.Writer) {
	fmt.Fprintln(output, "Usage: telltale consolidate <run|list|show|approve|reject> [options]")
	fmt.Fprintln(output, "  run [--force] [--json]")
	fmt.Fprintln(output, "  list [--state pending_review|approved|rejected|superseded] [--kind pattern|runbook_draft|evidence_gap|deprecation_proposal] [--limit N] [--json]")
	fmt.Fprintln(output, "  show <candidate_id> [--json]")
	fmt.Fprintln(output, "  approve <candidate_id> [--by REVIEWER] [--note TEXT] [--json]")
	fmt.Fprintln(output, "  reject <candidate_id> [--by REVIEWER] [--note TEXT] [--json]")
}
