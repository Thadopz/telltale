package env

import (
	"context"
	"fmt"
	"strings"

	"github.com/Thadopz/telltale/internal/env/sandbox"
	"github.com/gogf/gf/v2/frame/g"
)

// OpenRunSandbox creates the workspace and binds it to the diagnosis context.
func OpenRunSandbox(ctx context.Context, runID string) (context.Context, *sandbox.Workspace, error) {
	var options sandbox.Options
	var capture bool
	cfg := g.Cfg()
	if cfg.Available(ctx) {
		root, err := cfg.Get(ctx, "sandbox.root")
		if err != nil {
			return nil, nil, err
		}
		retention, err := cfg.Get(ctx, "sandbox.retention")
		if err != nil {
			return nil, nil, err
		}
		maxBytes, err := cfg.Get(ctx, "sandbox.max_artifact_bytes")
		if err != nil {
			return nil, nil, err
		}
		toolResults, err := cfg.Get(ctx, "sandbox.capture_tool_results")
		if err != nil {
			return nil, nil, err
		}
		options = sandbox.Options{
			Root:             strings.TrimSpace(root.String()),
			Retention:        sandbox.RetentionPolicy(strings.TrimSpace(retention.String())),
			MaxArtifactBytes: maxBytes.Int64(),
		}
		capture = toolResults.Bool()
	}
	workspace, err := sandbox.Open(runID, options)
	if err != nil {
		return nil, nil, fmt.Errorf("open diagnosis sandbox: %w", err)
	}
	ctx = sandbox.WithWorkspace(ctx, workspace)
	ctx = sandbox.WithToolCapture(ctx, capture)
	return ctx, workspace, nil
}
