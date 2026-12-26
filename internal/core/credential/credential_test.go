package credential

import (
	"bytes"
	"encoding/base64"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/identity/password"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/secret"
	"github.com/elleryq/playcue/internal/store/storetest/migrated"
)

func keyring(t *testing.T, keys ...byte) *secret.Keyring {
	t.Helper()
	var s []string
	for _, k := range keys {
		s = append(s, base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{k}, 32)))
	}
	k, err := secret.ParseKeys(strings.Join(s, ","))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

type env struct {
	*testing.T
	pool  *pgxpool.Pool
	svc   *Service
	org   identity.Organization
	types map[string]Type
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := migrated.NewPool(t)
	k := keyring(t, 1)
	if err := secret.RegisterKeys(t.Context(), pool, k); err != nil {
		t.Fatal(err)
	}
	e := &env{T: t, pool: pool, svc: New(pool, k), types: map[string]Type{}}
	types, err := e.svc.ListTypes(t.Context(), query.New(TypeSchema), -1, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, typ := range types {
		e.types[typ.NamespaceName()] = typ
	}
	if e.org, err = e.identity().CreateOrganization(t.Context(), nil, identity.Organization{Name: "O"}); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) identity() *identity.Service {
	return identity.New(e.pool, password.New(password.Params{Memory: 64, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}, 0), nil)
}

func (e *env) create(namespace, name string, in Inputs) Credential {
	e.Helper()
	c, err := e.svc.Create(e.Context(), nil, Credential{Name: name, OrganizationID: &e.org.ID, CredentialTypeID: e.types[namespace].ID}, in, 0)
	if err != nil {
		e.Fatal(err)
	}
	return c
}

func (e *env) update(id int64, ch Changes) (Credential, error) {
	e.Helper()
	var out Credential
	err := pgx.BeginFunc(e.Context(), e.pool, func(tx pgx.Tx) error {
		cur, err := e.svc.Lock(e.Context(), tx, id, ch)
		if err != nil {
			return err
		}
		out, err = e.svc.Update(e.Context(), tx, nil, cur, ch)
		return err
	})
	return out, err
}

func (e *env) resolve(id int64, prompts map[string]string) Inputs {
	e.Helper()
	v, err := e.svc.Resolve(e.Context(), id, prompts)
	if err != nil {
		e.Fatal(err)
	}
	return v.v
}

// 資料表與程式中的內建類型一致。
func TestBuiltinTypes(t *testing.T) {
	e := newEnv(t)
	if len(e.types) != len(builtins) {
		t.Errorf("types = %d, want %d", len(e.types), len(builtins))
	}
	for ns, d := range builtins {
		if typ, ok := e.types[ns]; !ok || !typ.Managed || !reflect.DeepEqual(typ.Inputs(), d) {
			t.Errorf("type %s = %+v", ns, typ)
		}
	}
}

func TestSecretsAreEncrypted(t *testing.T) {
	e := newEnv(t)
	c := e.create(NamespaceMachine, "m", Inputs{"username": "bob", "password": "s3cret", "become_password": "ASK", "ssh_key_unlock": ""})
	raw := string(c.Inputs)
	if strings.Contains(raw, "s3cret") || !strings.Contains(raw, `"bob"`) || !strings.Contains(raw, `"ASK"`) {
		t.Fatal("unexpected stored inputs")
	}
	got, err := c.Display(e.types[NamespaceMachine])
	if want := map[string]any{"username": "bob", "password": secret.Placeholder, "become_password": "ASK", "ssh_key_unlock": ""}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("Display = %v, %v", got, err)
	}

	// $encrypted$ 保留原本的值；沒有送出的欄位會移除。
	c, err = e.update(c.ID, Changes{Inputs: Inputs{"username": "eve", "password": secret.Placeholder, "become_password": "ASK"}})
	if err != nil {
		t.Fatal(err)
	}
	in := e.resolve(c.ID, map[string]string{"become_password": "asked", "username": "ignored"})
	if in["password"] != "s3cret" || in["become_password"] != "asked" || in["username"] != "eve" || in["ssh_key_unlock"] != nil {
		t.Error("unexpected resolved values")
	}
	if missing, ok := errors.AsType[*MissingInputsError](func() error { _, err := e.svc.Resolve(t.Context(), c.ID, nil); return err }()); !ok || !reflect.DeepEqual(missing.Fields, []string{"become_password"}) {
		t.Errorf("missing = %v", missing)
	}

	// 稽核只記錄 inputs 有修改；沒有改變時不記錄。
	if _, err := e.update(c.ID, Changes{Inputs: Inputs{"username": "eve", "password": "s3cret", "become_password": "ASK"}}); err != nil {
		t.Fatal(err)
	}
	var n int
	var changes string
	if err := e.pool.QueryRow(t.Context(), "SELECT count(*), string_agg(changes::text, ' ') FROM activity_stream WHERE object_type = 'credential'").Scan(&n, &changes); err != nil {
		t.Fatal(err)
	}
	if n != 2 || strings.Contains(changes, "s3cret") || strings.Contains(changes, "eve") || strings.Contains(changes, "enc:v1") || !strings.Contains(changes, "inputs") {
		t.Errorf("%d entries, unexpected changes", n)
	}
}

func TestResolveDefaultsAndRequired(t *testing.T) {
	e := newEnv(t)
	c := e.create(NamespaceRegistry, "r", Inputs{"username": "u"})
	if in := e.resolve(c.ID, nil); in["host"] != "quay.io" || in["verify_ssl"] != true {
		t.Error("defaults are missing")
	}
	c = e.create(NamespaceVault, "v", nil)
	if _, err := e.svc.Resolve(t.Context(), c.ID, nil); err == nil {
		t.Error("a vault credential without a password was resolved")
	}
	c = e.create(NamespaceVault, "ask", Inputs{"vault_password": "ASK"})
	if _, err := e.svc.Resolve(t.Context(), c.ID, map[string]string{"vault_password": ""}); err == nil {
		t.Error("a required input was resolved from an empty prompt")
	}
	if _, err := e.svc.Resolve(t.Context(), c.ID+100, nil); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestUpdateRules(t *testing.T) {
	e := newEnv(t)
	v := e.create(NamespaceVault, "v", Inputs{"vault_id": "dev", "vault_password": "p"})
	if _, err := e.update(v.ID, Changes{Inputs: Inputs{"vault_id": "prod", "vault_password": secret.Placeholder}}); err == nil {
		t.Error("vault_id was changed")
	}
	if _, err := e.update(v.ID, Changes{Inputs: Inputs{"vault_password": secret.Placeholder}}); err == nil {
		t.Error("vault_id was removed")
	}
	if _, err := e.update(v.ID, Changes{Inputs: Inputs{"vault_id": "dev", "vault_password": "p2"}}); err != nil {
		t.Error(err)
	}
	m := e.create(NamespaceMachine, "m", Inputs{"username": "u", "password": "p"})
	// 改成其他類型時，原本的輸入要符合新的類型，且仍能解密。
	if _, err := e.update(m.ID, Changes{TypeID: new(e.types[NamespaceVault].ID)}); err == nil {
		t.Error("machine inputs were accepted by the vault type")
	}
	if _, err := e.update(m.ID, Changes{TypeID: new(e.types[NamespaceSCM].ID)}); err != nil {
		t.Fatal(err)
	}
	if in := e.resolve(m.ID, nil); in["password"] != "p" {
		t.Error("the password was lost")
	}
	e.create(NamespaceSCM, "dup", nil)
	_, err := e.update(m.ID, Changes{Name: new("dup")})
	if _, ok := errors.AsType[*core.ValidationError](err); !ok {
		t.Errorf("duplicate name: %v", err)
	}
	_, err = e.update(m.ID, Changes{Organization: new(new(int64(9999)))})
	if _, ok := errors.AsType[*core.ValidationError](err); !ok {
		t.Errorf("unknown organization: %v", err)
	}
}

// 金鑰遺失之後，可以用新的值取代無法解密的值，不能保留它。
func TestReplaceUnreadableSecret(t *testing.T) {
	e := newEnv(t)
	c := e.create(NamespaceMachine, "m", Inputs{"username": "u", "password": "lost"})
	e.svc = New(e.pool, keyring(t, 2))
	if err := secret.RegisterKeys(t.Context(), e.pool, keyring(t, 2, 1)); err != nil {
		t.Fatal(err)
	}
	for name, ch := range map[string]Changes{
		"keep":        {Inputs: Inputs{"password": secret.Placeholder}},
		"change type": {TypeID: new(e.types[NamespaceSCM].ID)},
	} {
		_, err := e.update(c.ID, ch)
		if ie, ok := errors.AsType[*InputError](err); !ok || ie.Fields["password"] == nil {
			t.Errorf("%s: err = %v, want an input error", name, err)
		}
	}
	if _, err := e.update(c.ID, Changes{Name: new("renamed")}); err != nil {
		t.Error(err)
	}
	if _, err := e.update(c.ID, Changes{Inputs: Inputs{"username": "u", "password": "fresh"}}); err != nil {
		t.Fatal(err)
	}
	if in := e.resolve(c.ID, nil); in["password"] != "fresh" {
		t.Error("the new password was not stored")
	}
}

func TestReencrypt(t *testing.T) {
	e := newEnv(t)
	c := e.create(NamespaceMachine, "m", Inputs{"password": "s3cret", "become_password": "ASK"})
	e.create(NamespaceSCM, "plain", Inputs{"username": "u"})
	rotated := New(e.pool, keyring(t, 2, 1))
	err := pgx.BeginFunc(t.Context(), e.pool, func(tx pgx.Tx) error {
		n, err := rotated.Reencrypt(t.Context(), tx)
		if n != 1 {
			t.Errorf("re-encrypted %d credentials, want 1", n)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	e.svc = New(e.pool, keyring(t, 2))
	if in := e.resolve(c.ID, map[string]string{"become_password": "x"}); in["password"] != "s3cret" {
		t.Error("the password changed")
	}
	// 沒有舊的金鑰時失敗，不寫入。
	err = pgx.BeginFunc(t.Context(), e.pool, func(tx pgx.Tx) error {
		_, err := New(e.pool, keyring(t, 3)).Reencrypt(t.Context(), tx)
		return err
	})
	if err == nil {
		t.Error("re-encryption succeeded without the old key")
	}
}
