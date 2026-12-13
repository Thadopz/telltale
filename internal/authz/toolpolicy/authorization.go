package toolpolicy

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/gogf/gf/v2/frame/g"
)

func Describe(ctx context.Context, name string, arguments string) (authz.ToolCall, authz.Decision) {
	call := BuildCall(ctx, name, arguments, "")
	decision := authz.NewAuthorizer().Authorize(ctx, call)
	Audit(ctx, call, decision)
	return call, decision
}

func BuildCall(ctx context.Context, name string, arguments string, overridePermission authz.Permission) authz.ToolCall {
	meta, _ := LookupMetadata(name)
	permission := meta.Permission
	if overridePermission != "" {
		permission = overridePermission
	}
	risk := meta.Risk
	requiresConfirm := meta.RequiresConfirm
	operation := ""
	var payload map[string]any
	if err := json.Unmarshal([]byte(arguments), &payload); err != nil {
		payload = nil
	}
	operationID, _ := payload["operation_id"].(string)
	if name == "mysql_crud" {
		operation, _ = payload["operate_type"].(string)
		operation = strings.ToLower(strings.TrimSpace(operation))
		if operation == "" {
			operation = "query"
		}
		if IsWriteOperation(operation) {
			permission = authz.PermDatabaseWrite
			risk = authz.RiskWrite
			requiresConfirm = true
		} else {
			permission = authz.PermDatabaseRead
			risk = authz.RiskReadOnly
			requiresConfirm = false
		}
	}

	conversationID, _ := ctx.Value("client_id").(string)
	return authz.ToolCall{
		Name:               name,
		Permission:         permission,
		Risk:               risk,
		RequiresConfirm:    requiresConfirm,
		Confirmed:          authz.IsToolCallConfirmed(ctx, name, arguments),
		AgentScope:         authz.AgentScopeFromContext(ctx),
		AllowedAgentScopes: meta.AllowedAgentScopes,
		RequiredCapability: meta.RequiredCapability,
		ConversationID:     strings.TrimSpace(conversationID),
		ArgumentsInJSON:    arguments,
		Operation:          operation,
		OperationID:        strings.TrimSpace(operationID),
		ServerWriteEnabled: MySQLWriteEnabled(ctx),
	}
}

func Audit(ctx context.Context, call authz.ToolCall, decision authz.Decision) {
	if authz.QuietLogging(ctx) {
		return
	}
	principal := authz.PrincipalFromContext(ctx)
	g.Log().Infof(ctx,
		"[authz] user=%s tenant=%s roles=%s agent_scope=%s tool=%s permission=%s risk=%s operation=%s operation_id=%s conversation_id=%s allowed=%t reason=%s",
		principal.UserID,
		principal.TenantID,
		strings.Join(principal.Roles, ","),
		call.AgentScope,
		call.Name,
		call.Permission,
		call.Risk,
		call.Operation,
		call.OperationID,
		call.ConversationID,
		decision.Allowed,
		decision.Reason,
	)
}

func MySQLWriteEnabled(ctx context.Context) bool {
	value, err := g.Cfg().Get(ctx, "tools.mysql.allow_write")
	return err == nil && value.Bool()
}
