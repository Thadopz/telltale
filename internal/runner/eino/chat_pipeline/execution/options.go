package execution

import (
	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/runner/eino/contextbudget"
	aitools "github.com/Thadopz/telltale/internal/runner/eino/tools"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
)

type ChatAgentOptions struct {
	ChatModel              model.ToolCallingChatModel
	FailoverModel          model.ToolCallingChatModel
	Tools                  []tool.BaseTool
	MaxIterations          int
	ModelRetries           *int
	ContextProfile         *contextbudget.ModelContextProfile
	FailoverContextProfile *contextbudget.ModelContextProfile
	PromptOverheadTokens   int
	DisableToolSearch      bool
	AgentScope             authz.AgentScope
	AllowedDomains         []aitools.Domain
	AllowedToolNames       map[aitools.Domain][]string
	// EvalEvidenceMode is used only by the in-process evidence ablation
	// harness. Production callers leave it empty.
	EvalEvidenceMode string
}
