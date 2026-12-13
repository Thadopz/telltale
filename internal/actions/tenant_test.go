package actions

import (
	"testing"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/runner/eino/tools"
	"github.com/gogf/gf/v2/frame/g"
	"github.com/gogf/gf/v2/os/gcfg"
)

func TestApprovalBoundToTenantAcrossConfirmationAndExecution(t *testing.T) {
	resetActionsForTest()
	t.Cleanup(resetActionsForTest)
	previous := g.Cfg().GetAdapter()
	t.Cleanup(func() { g.Cfg().SetAdapter(previous) })
	config, err := gcfg.NewAdapterContent(`{"tools":{"mysql":{"allow_write":true}}}`)
	if err != nil {
		t.Fatal(err)
	}
	g.Cfg().SetAdapter(config)
	principal := authz.Principal{UserID: "operator", Roles: []string{"admin"}, TenantID: "tenant-a"}
	owner := authz.WithPrincipal(t.Context(), principal)
	principal.TenantID = "tenant-b"
	other := authz.WithPrincipal(t.Context(), principal)
	args := `{"operate_type":"update","operation_id":"approval_scope_1","sql":"UPDATE orders SET status='closed' WHERE 1=0"}`
	prepared, err := Prepare(owner, "mysql_crud", args)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Confirm(other, prepared.Token, prepared.ArgumentsHash); err == nil || err.Error() != "principal mismatch" {
		t.Fatalf("cross-tenant confirmation: %v", err)
	}
	if _, err := Confirm(owner, prepared.Token, prepared.ArgumentsHash); err != nil {
		t.Fatal(err)
	}
	if _, err := Execute(other, prepared.Token, prepared.ToolName, args, tools.InvokeConfirmedTool); err == nil || err.Error() != "principal mismatch" {
		t.Fatalf("cross-tenant execution: %v", err)
	}
	action, err := findPendingAction(owner, prepared.Token)
	if err != nil || !action.Confirmed {
		t.Fatalf("rejected attempt consumed the owner's approval: %v", err)
	}
}
