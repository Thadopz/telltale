package eino

import (
	"slices"
	"testing"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/runner"
	aitools "github.com/Thadopz/telltale/internal/runner/eino/tools"
)

func TestIncidentOptionsRestrictTools(t *testing.T) {
	for _, domain := range []string{"observability", "payment"} {
		options := incidentOptions(&runner.Incident{Domain: domain})
		if options.AgentScope != authz.AgentScopeObservability ||
			!slices.Equal(options.AllowedDomains, []aitools.Domain{aitools.DomainObservability}) ||
			len(options.AllowedToolNames) != 0 || !options.DisableToolSearch {
			t.Fatalf("unexpected tool scope for %s: %+v", domain, options)
		}
	}

	options := incidentOptions(&runner.Incident{
		Domain:        "observability",
		DatabaseProbe: true,
	})
	if options.AgentScope != authz.AgentScopeCoordinator ||
		!slices.Equal(options.AllowedDomains, []aitools.Domain{aitools.DomainObservability, aitools.DomainDatabase}) ||
		len(options.AllowedToolNames) != 1 ||
		!slices.Equal(options.AllowedToolNames[aitools.DomainDatabase], []string{"db_slow_queries"}) ||
		!options.DisableToolSearch {
		t.Fatalf("unexpected database probe scope: %+v", options)
	}
}
