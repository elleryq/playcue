package rbac

import (
	"errors"
	"reflect"
	"testing"

	"github.com/elleryq/playcue/internal/core"
)

// 欄位本身的驗證失敗時不執行跨欄位的驗證，只回傳欄位錯誤（同 DRF，#39）。
func TestValidateRoleDefinitionFieldErrorsFirst(t *testing.T) {
	org, team := TypeOrganization, TypeTeam
	free := func(string) (bool, error) { return false, nil }
	taken := func(string) (bool, error) { return true, nil }
	for _, c := range []struct {
		name  string
		rd    RoleDefinition
		taken func(string) (bool, error)
		want  map[string][]string
	}{
		{"global role", RoleDefinition{Name: ""}, free, map[string][]string{"name": {msgBlank}}},
		{"team role", RoleDefinition{Name: "", ContentType: &team}, free, map[string][]string{"name": {msgBlank}}},
		{
			"invalid permissions",
			RoleDefinition{Name: "", Description: "a\x00b", ContentType: &org, Permissions: []string{"change_organization"}},
			free,
			map[string][]string{"name": {msgBlank}, "description": {"Null characters are not allowed."}},
		},
		// 名稱重複（DRF 的 UniqueValidator）也是欄位的錯誤。
		{"taken name", RoleDefinition{Name: "x", ContentType: &team}, taken, map[string][]string{"name": {MsgRoleNameTaken}}},
		{
			"taken name with other field errors",
			RoleDefinition{Name: "x", Description: "\x00"}, taken,
			map[string][]string{"name": {MsgRoleNameTaken}, "description": {"Null characters are not allowed."}},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := validateRoleDefinition(&c.rd, c.taken)
			ve, ok := errors.AsType[*core.ValidationError](err)
			if !ok {
				t.Fatalf("err = %v, want ValidationError", err)
			}
			if !reflect.DeepEqual(ve.Fields, c.want) || len(ve.NonField) > 0 {
				t.Errorf("errors = %v %v, want %v", ve.Fields, ve.NonField, c.want)
			}
		})
	}
	// 欄位沒有錯誤時才執行跨欄位的驗證。
	if _, err := validateRoleDefinition(&RoleDefinition{Name: "x", ContentType: &team}, free); err == nil {
		t.Error("team role accepted")
	}
	// 名稱本身不合法時不查詢是否重複。
	called := false
	_, err := validateRoleDefinition(&RoleDefinition{Name: "a\x00"}, func(string) (bool, error) { called = true; return false, nil })
	if called {
		t.Error("taken called for an invalid name")
	}
	if ve, ok := errors.AsType[*core.ValidationError](err); !ok || !reflect.DeepEqual(ve.Fields, map[string][]string{"name": {"Null characters are not allowed."}}) {
		t.Errorf("err = %v, want the null character error", err)
	}
	// 查詢失敗時原樣回傳錯誤。
	errBoom := errors.New("boom")
	if _, err := validateRoleDefinition(&RoleDefinition{Name: "x"}, func(string) (bool, error) { return false, errBoom }); !errors.Is(err, errBoom) {
		t.Errorf("err = %v, want %v", err, errBoom)
	}
}
