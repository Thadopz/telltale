package toolpolicy

import (
	"testing"

	"github.com/Thadopz/telltale/internal/authz"
)

func TestRegistryPolicy(t *testing.T) {
	for name, meta := range metadataByName {
		if name == "" || meta.Name != name || meta.Permission == "" {
			t.Errorf("%q: inconsistent name or missing permission", name)
		}
		switch meta.Risk {
		case RiskReadOnly:
			if meta.Permission == authz.PermDatabaseWrite || !ExecutionPolicyFor(name).ReadOnly {
				t.Errorf("%s: read-only metadata conflicts with write policy", name)
			}
		case RiskWrite:
			if meta.AgentVisible || !meta.RequiresConfirm || ExecutionPolicyFor(name).ReadOnly {
				t.Errorf("%s: writes require a separate confirmation path", name)
			}
		default:
			t.Errorf("%s: unknown risk %q", name, meta.Risk)
		}
	}
}
