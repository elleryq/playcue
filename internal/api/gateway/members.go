package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// registerMembers 掛上組織與團隊的成員子端點 users/、admins/（ADR 0031）：成員是在父物件上有內建角色的
// 直接指派的使用者，associate/ 與 disassociate/ 是指派與撤銷。
func (s *Server) registerMembers(mux *http.ServeMux, orgs *resource.Resource[organization], teams *resource.Resource[team], users *resource.Resource[user]) {
	org := func(o organization) rbac.Object { return rbac.Object{Type: rbac.TypeOrganization, ID: o.ID} }
	tm := func(t team) rbac.Object { return rbac.Object{Type: rbac.TypeTeam, ID: t.ID} }
	resource.RegisterSubList(mux, s.api, Prefix, memberList(s, "Organization Users List", orgs, users, "users", rbac.OrganizationMember, org))
	resource.RegisterSubList(mux, s.api, Prefix, memberList(s, "Organization Admins List", orgs, users, "admins", rbac.OrganizationAdmin, org))
	resource.RegisterSubList(mux, s.api, Prefix, memberList(s, "Team Users List", teams, users, "users", rbac.TeamMember, tm))
	resource.RegisterSubList(mux, s.api, Prefix, memberList(s, "Team Admins List", teams, users, "admins", rbac.TeamAdmin, tm))
}

func memberList[P any](s *Server, name string, parent *resource.Resource[P], users *resource.Resource[user],
	path, role string, object func(P) rbac.Object,
) *resource.SubList[P, user] {
	return &resource.SubList[P, user]{
		Name: name, Parent: parent, Child: users, Path: path,
		Filter: func(p P) query.Cond { return rbac.DirectUsers(object(p), role) },
		Association: &resource.Association[P, user]{
			ChildName: "users",
			Allowed: func(ctx context.Context, p P) (bool, error) {
				g, err := s.ops.ManagedGrant(ctx, role, object(p).ID)
				if err != nil {
					return false, err
				}
				return s.RBAC.CanManageAssignment(ctx, currentUser(ctx), g.Role, g.ObjectID)
			},
			Set: func(ctx context.Context, p P, children []user, on bool) error {
				return s.setMembers(ctx, role, object(p).ID, children, on)
			},
		},
	}
}

// setMembers 在一個交易中指派（on 為 true）或撤銷使用者的內建角色 role。
func (s *Server) setMembers(ctx context.Context, role string, objectID int64, members []user, on bool) error {
	g, err := s.ops.ManagedGrant(ctx, role, objectID)
	if err != nil {
		return err
	}
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return err
	}
	ids := make([]int64, len(members))
	for i, u := range members {
		ids[i] = u.ID
	}
	_, err = s.ops.SetGrants(ctx, rb, ids, g, on, g.Check(on, resource.ErrPermissionDenied))
	if gone, ok := errors.AsType[*identityapi.UserGoneError](err); ok {
		// 使用者在讀取之後被刪除：與一開始就不存在時相同。
		return resource.FieldError("instances", fmt.Sprintf(`Invalid pk "%d" - object does not exist.`, gone.ID))
	}
	return identityapi.ParentGone(err)
}
