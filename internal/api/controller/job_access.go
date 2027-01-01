package controller

import (
	"context"

	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/project"
	"github.com/elleryq/playcue/internal/core/rbac"
)

// requireTemplateUse 檢查 actor 能不能使用 job template 的內容：inventory 與每個 credential 的使用權限（ADR 0053）。
func requireTemplateUse(ctx context.Context, rb *rbac.Service, actor identity.User, inventoryID *int64, credentials []int64) error {
	if inventoryID != nil {
		if err := requireAs(ctx, rb, actor, rbac.UseInventory, rbac.TypeInventory, *inventoryID); err != nil {
			return err
		}
	}
	for _, id := range credentials {
		if err := requireAs(ctx, rb, actor, rbac.UseCredential, rbac.TypeCredential, id); err != nil {
			return err
		}
	}
	return nil
}

// requireTemplateMove 檢查 actor 能不能把 job template 隨著 project 移到其他組織：新組織的管理者會得到它的執行權限，等於可以
// 使用它的 inventory 與 credential。
func requireTemplateMove(ctx context.Context, rb *rbac.Service, actor identity.User, t project.MovedTemplate) error {
	if err := requireAs(ctx, rb, actor, rbac.ChangeJobTemplate, rbac.TypeJobTemplate, t.ID); err != nil {
		return err
	}
	return requireTemplateUse(ctx, rb, actor, t.InventoryID, t.Credentials)
}
