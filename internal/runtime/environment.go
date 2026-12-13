package runtime

import (
	"context"

	"github.com/Thadopz/telltale/internal/env"
	"github.com/Thadopz/telltale/internal/env/codeintel"
	"github.com/Thadopz/telltale/internal/env/telemetry"
	telemetryproviders "github.com/Thadopz/telltale/internal/env/telemetry/providers"
	"github.com/Thadopz/telltale/internal/runner/eino/tools"
)

// NewEnvironment opens the diagnosis session with the configured sources.
func NewEnvironment(ctx context.Context, conversationID string) (*env.Session, error) {
	code, err := codeintel.LoadFromConfig(ctx)
	if err != nil {
		return nil, err
	}
	svc := telemetry.FromContext(ctx)
	if svc == nil {
		svc = telemetryproviders.NewDefaultService()
	}
	return env.NewSession(tools.WithKnowledgeSearchBudget(ctx), conversationID, env.Backends{
		Code:            code,
		Telemetry:       svc,
		SearchKnowledge: tools.SearchInternalDocs,
	})
}
