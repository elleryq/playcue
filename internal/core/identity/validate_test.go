package identity_test

import (
	"reflect"
	"testing"

	"github.com/elleryq/playcue/internal/core/identity"
)

func TestValidateUser(t *testing.T) {
	const (
		invalidUser  = "Enter a valid username. This value may contain only letters, numbers, and @/./+/-/_ characters."
		invalidEmail = "Enter a valid email address."
	)
	tests := []struct {
		name string
		u    identity.User
		want map[string][]string
	}{
		{"valid", identity.User{Username: "alice", Email: "a@example.com"}, nil},
		{"invalid username", identity.User{Username: "bad name!"}, map[string][]string{"username": {invalidUser}}},
		{"invalid email", identity.User{Username: "alice", Email: "nope"}, map[string][]string{"email": {invalidEmail}}},
		{"blank username", identity.User{}, map[string][]string{"username": {"This field may not be blank."}}},
		{"several fields", identity.User{Username: "bad name!", Email: "nope", FirstName: string(make([]byte, 151))},
			map[string][]string{
				"username":   {invalidUser},
				"email":      {invalidEmail},
				"first_name": {"Null characters are not allowed."},
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := identity.ValidateUser(tt.u); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ValidateUser() = %v, want %v", got, tt.want)
			}
		})
	}
}
