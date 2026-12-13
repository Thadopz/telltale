package tools

import "github.com/Thadopz/telltale/internal/authz/toolpolicy"

type RiskLevel = toolpolicy.RiskLevel
type ExecutionPolicy = toolpolicy.ExecutionPolicy
type Metadata = toolpolicy.Metadata

const (
	RiskReadOnly = toolpolicy.RiskReadOnly
	RiskWrite    = toolpolicy.RiskWrite
)

func ExecutionPolicyFor(name string) ExecutionPolicy {
	return toolpolicy.ExecutionPolicyFor(name)
}

func LookupMetadata(name string) (Metadata, bool) {
	return toolpolicy.LookupMetadata(name)
}

func IsWriteOperation(operation string) bool {
	return toolpolicy.IsWriteOperation(operation)
}
