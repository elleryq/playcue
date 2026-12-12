package controller

import (
	"context"
	"errors"
	"fmt"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// memberList 是成員子端點，例如 organizations/<id>/users/（AWX 的 BaseUsersList，ADR 0029）：
// 成員是在父物件上有內建角色 role 的直接指派的使用者。associate 與 disassociate 是指派與撤銷，
// 沒有 id 的 POST 建立使用者並指派。object 回傳父物件的 RBAC 物件。
func memberList[P any](s *Server, name string, parent *resource.Resource[P], users *resource.Resource[user],
	path, role string, object func(P) rbac.Object,
) *resource.SubList[P, user] {
	return &resource.SubList[P, user]{
		Name: name, Parent: parent, Child: users, Path: path,
		Filter: func(p P) query.Cond { return rbac.DirectUsers(object(p), role) },
		Associate: func(ctx context.Context, p P, u user) error {
			return s.setMember(ctx, role, object(p).ID, u, true)
		},
		Disassociate: func(ctx context.Context, p P, u user) error {
			return s.setMember(ctx, role, object(p).ID, u, false)
		},
		Create: func(ctx context.Context, parent P, p *resource.Payload) (user, error) {
			return s.createMember(ctx, role, object(parent).ID, p)
		},
		CanCreate: func(ctx context.Context, p P) (bool, error) {
			g, err := s.grant(ctx, role, object(p).ID)
			if err != nil {
				return false, err
			}
			return canCreateMember(ctx, s.RBAC, currentUser(ctx), g)
		},
	}
}

// grant 回傳物件上的內建角色 role。
func (s *Server) grant(ctx context.Context, role string, objectID int64) (identityapi.Grant, error) {
	rd, err := s.RBAC.GetRoleDefinitionByName(ctx, role)
	if err != nil {
		// 內建角色由 migration 建立，找不到不是請求的問題：不保留 core.ErrNotFound，避免回 404。
		return identityapi.Grant{}, fmt.Errorf("managed role %s: %v", role, err) //nolint:errorlint // 見上
	}
	return identityapi.Grant{Role: rd, ObjectID: &objectID}, nil
}

// setMember 指派（on 為 true）或撤銷使用者的角色。已經是要求的狀態時也成功，同 AWX。
func (s *Server) setMember(ctx context.Context, role string, objectID int64, u user, on bool) error {
	g, err := s.grant(ctx, role, objectID)
	if err != nil {
		return err
	}
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return err
	}
	_, err = s.ops.SetGrant(ctx, rb, u.ID, g, on, func(ctx context.Context, rb *rbac.Service, actor, target identity.User) error {
		var ok bool
		var err error
		if on {
			ok, err = rb.CanAssignUser(ctx, actor, target, g.Role, g.ObjectID)
		} else {
			ok, err = rb.CanManageAssignment(ctx, actor, g.Role, g.ObjectID)
		}
		return allowed(ok, err)
	})
	if errors.Is(err, core.ErrNotFound) {
		// 使用者在讀取之後被刪除：與一開始就不存在時相同（resource 的 associate）。
		return &resource.BadRequestError{Detail: identity.UserSchema.Model + " matching query does not exist."}
	}
	return parentGone(err)
}

// createMember 建立使用者並指派角色。與 AWX 相同先驗證欄位再檢查權限；建立與指派在同一個交易中，
// 沒有權限時不會留下使用者。
func (s *Server) createMember(ctx context.Context, role string, objectID int64, p *resource.Payload) (user, error) {
	g, err := s.grant(ctx, role, objectID)
	if err != nil {
		return user{}, err
	}
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return user{}, err
	}
	c, err := userInput(p, nil)
	if err != nil {
		return user{}, err
	}
	check := func(ctx context.Context, rb *rbac.Service, actor identity.User) error {
		// AWX 的 UserAccess.can_add：只有 superuser 能設定這兩個欄位。
		for _, v := range []*bool{c.IsSuperuser, c.IsAuditor} {
			if v != nil && *v && !actor.IsSuperuser {
				return resource.ErrPermissionDenied
			}
		}
		return allowed(canCreateMember(ctx, rb, actor, g))
	}
	if err := check(ctx, rb, currentUser(ctx)); err != nil {
		return user{}, err
	}
	created, err := s.ops.CreateUser(ctx, rb, c, check, g)
	if err != nil {
		return user{}, parentGone(err)
	}
	return reload(ctx, s.users(), created.ID)
}

// canCreateMember 回傳 actor 能不能建立使用者並指派 g。新的使用者沒有其他權限，不需要檢查對象。
func canCreateMember(ctx context.Context, rb *rbac.Service, actor identity.User, g identityapi.Grant) (bool, error) {
	if ok, err := rb.CanAddUser(ctx, actor); err != nil || !ok {
		return false, err
	}
	return rb.CanManageAssignment(ctx, actor, g.Role, g.ObjectID)
}

// parentGone 把指派的 object_id 錯誤轉成 404：物件就是路徑中的父物件，在讀取之後被刪除。
// 請求中沒有 object_id，不能直接回傳這個欄位錯誤。
func parentGone(err error) error {
	if ve, ok := errors.AsType[*core.ValidationError](err); ok && ve.Fields["object_id"] != nil {
		return core.ErrNotFound
	}
	return err
}

// allowed 把權限判斷的結果轉成錯誤：沒有權限時 403。
func allowed(ok bool, err error) error {
	if err == nil && !ok {
		return resource.ErrPermissionDenied
	}
	return err
}
