package authz

import (
	"context"
	"fmt"
)

// AuthorizeConsolidation uses the configured standalone identity for both CLI and HTTP.
func AuthorizeConsolidation(ctx context.Context, manage bool) (Principal, error) {
	principal := ConfiguredPrincipal(ctx)
	for _, role := range principal.Roles {
		if role == "oncall" || role == "admin" || (role == "viewer" && !manage) {
			return principal, nil
		}
	}
	return Principal{}, fmt.Errorf("consolidation permission denied")
}
