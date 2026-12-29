package executionenv

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/secret"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/store/storetest/migrated"
)

type env struct {
	*testing.T
	pool     *pgxpool.Pool
	settings *settings.Store
	creds    *credential.Service
	svc      *Service
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := migrated.NewPool(t)
	keys, err := secret.ParseKeys(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32)))
	if err == nil {
		err = secret.RegisterKeys(t.Context(), pool, keys)
	}
	if err != nil {
		t.Fatal(err)
	}
	st := settings.NewStore(settings.NewDefaultRegistry(), pool, keys, slog.New(slog.DiscardHandler))
	creds := credential.New(pool, keys)
	return &env{T: t, pool: pool, settings: st, creds: creds, svc: New(pool, creds, st)}
}

func (e *env) id(sql string, args ...any) int64 {
	e.Helper()
	var id int64
	if err := e.pool.QueryRow(e.Context(), sql, args...).Scan(&id); err != nil {
		e.Fatal(err)
	}
	return id
}

func (e *env) org(name string) int64 {
	e.Helper()
	return e.id("INSERT INTO organizations (name) VALUES ($1) RETURNING id", name)
}

func (e *env) create(x ExecutionEnvironment) ExecutionEnvironment {
	e.Helper()
	var out ExecutionEnvironment
	err := pgx.BeginFunc(e.Context(), e.pool, func(tx pgx.Tx) (err error) {
		out, err = e.svc.Create(e.Context(), tx, nil, x)
		return err
	})
	if err != nil {
		e.Fatal(err)
	}
	return out
}

func (e *env) update(id int64, ch Changes) error {
	return pgx.BeginFunc(e.Context(), e.pool, func(tx pgx.Tx) error {
		cur, err := e.svc.Lock(e.Context(), tx, id, ch)
		if err == nil {
			_, err = e.svc.Update(e.Context(), tx, nil, cur, ch)
		}
		return err
	})
}

func (e *env) set(key string, v any) {
	e.Helper()
	raw, err := json.Marshal(v)
	if err == nil {
		err = e.settings.Set(e.Context(), map[string]json.RawMessage{key: raw})
	}
	if err != nil {
		e.Fatal(err)
	}
}

func (e *env) credential(namespace string, in credential.Inputs) int64 {
	e.Helper()
	typ := e.id("SELECT id FROM credential_types WHERE namespace = $1", namespace)
	org := e.org("creds-" + e.Name() + fmt.Sprint(len(in)) + namespace)
	c, err := e.creds.Create(e.Context(), nil, credential.Credential{Name: "c", OrganizationID: &org, CredentialTypeID: typ}, in, 0)
	if err != nil {
		e.Fatal(err)
	}
	return c.ID
}

func TestValidate(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("a", 64)
	for image, ok := range map[string]bool{
		"awx-ee": true, "quay.io/ansible/awx-ee:latest": true, "localhost:5000/a/b_c/d__e/f--g:1.0_x-y": true,
		"registry.example.com/x" + digest: true, "x:tag" + digest: true, "Registry.Example/x": true, "a.b-c/d.e": true,
		"": false, "Upper": false, "x/Upper": false, "x:": false, "x: y": false, "--privileged": false, "-v": false, "/x": false, "x/": false,
		"x:-tag": false, "https://quay.io/x": false, "x@sha256:abc": false, "x\n": false, "x y": false, "x\x00": false,
		"x:" + strings.Repeat("a", 129): false, strings.Repeat("a", 1025): false,
	} {
		if err := validate(ExecutionEnvironment{Name: "n", Image: image}); (err == nil) != ok {
			t.Errorf("image %q: %v, want ok=%v", image, err, ok)
		}
	}
	if err := validate(ExecutionEnvironment{Name: "n", Image: "x", Pull: "sometimes"}); err == nil {
		t.Error("invalid pull accepted")
	}
}

func TestResolve(t *testing.T) {
	e := newEnv(t)
	resolve := func(src Sources, want string) {
		t.Helper()
		got, err := e.svc.Resolve(t.Context(), src)
		if err != nil || got.Name != want {
			t.Errorf("Resolve = %q, %v, want %q", got.Name, err, want)
		}
	}
	unavailable := func(src Sources) {
		t.Helper()
		_, err := e.svc.Resolve(t.Context(), src)
		if _, ok := errors.AsType[*UnavailableError](err); !ok {
			t.Errorf("Resolve = %v, want UnavailableError", err)
		}
	}
	o1, o2, o3 := e.org("o1"), e.org("o2"), e.org("o3")
	global := e.create(ExecutionEnvironment{Name: "global", Image: "x"})
	mine := e.create(ExecutionEnvironment{Name: "mine", Image: "x", OrganizationID: &o1})
	other := e.create(ExecutionEnvironment{Name: "other", Image: "x", OrganizationID: &o2})
	for org, id := range map[int64]int64{o1: mine.ID, o2: other.ID} {
		if _, err := e.pool.Exec(t.Context(), "UPDATE organizations SET default_environment_id = $2 WHERE id = $1", org, id); err != nil {
			t.Fatal(err)
		}
	}
	// 後來建立的全域 execution environment 不會改變預設。
	resolve(Sources{}, "AWX EE (latest)")
	resolve(Sources{Organizations: []*int64{nil, &o3}}, "AWX EE (latest)")
	resolve(Sources{Organizations: []*int64{&o3, &o2}}, "other")
	resolve(Sources{Organizations: []*int64{&o1, &o2}}, "mine")
	resolve(Sources{Environments: []*int64{nil, &global.ID, &other.ID}, Organizations: []*int64{&o1}}, "global")
	unavailable(Sources{Environments: []*int64{new(int64(9999))}, Organizations: []*int64{&o1}})

	e.set(settings.DefaultExecutionEnvironment, other.ID)
	resolve(Sources{Organizations: []*int64{&o3}}, "other")
	resolve(Sources{Organizations: []*int64{&o1}}, "mine")
	e.set(settings.DefaultExecutionEnvironment, 9999)
	unavailable(Sources{})
	e.set(settings.DefaultExecutionEnvironment, nil)

	if _, err := e.pool.Exec(t.Context(), "DELETE FROM execution_environments WHERE name <> 'mine'"); err != nil {
		t.Fatal(err)
	}
	unavailable(Sources{Organizations: []*int64{&o2}}) // 刪除之後組織沒有預設
}

func TestParams(t *testing.T) {
	e := newEnv(t)
	e.set(settings.DefaultContainerRunOptions, []string{"--network", "host"})
	p, err := e.svc.Params(t.Context(), ExecutionEnvironment{Image: "x"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"process_isolation": true, "process_isolation_executable": "podman", "container_image": "x",
		"container_options": []string{"--user=root", "--network", "host"},
	}
	if !reflect.DeepEqual(p.Kwargs, want) || len(p.Secrets) != 0 {
		t.Errorf("Params = %v", p.Kwargs)
	}

	const password = "s3cret-registry"
	full := e.credential(credential.NamespaceRegistry, credential.Inputs{"host": "quay.io", "username": "u", "password": password, "verify_ssl": false})
	if p, err = e.svc.Params(t.Context(), ExecutionEnvironment{Image: "x", Pull: PullAlways, CredentialID: &full}); err != nil {
		t.Fatal(err)
	}
	if got := p.Kwargs["container_auth_data"]; !reflect.DeepEqual(got, map[string]any{
		"host": "quay.io", "username": "u", "password": password, "verify_ssl": false,
	}) || !reflect.DeepEqual(p.Secrets, []string{password}) {
		t.Error("container_auth_data or secrets are wrong")
	}
	if got := p.Kwargs["container_options"]; !reflect.DeepEqual(got, []string{"--user=root", "--network", "host", "--pull=always"}) {
		t.Errorf("container_options = %v", got)
	}
	var log bytes.Buffer
	slog.New(slog.NewTextHandler(&log, nil)).Info("x", "p", p)
	if out := log.String() + fmt.Sprintf("%v %+v %#v", p, p, p); strings.Contains(out, password) {
		t.Errorf("password in output: %s", out)
	}

	anonymous := e.credential(credential.NamespaceRegistry, credential.Inputs{"host": "quay.io"})
	machine := e.credential(credential.NamespaceMachine, credential.Inputs{"username": "u"})
	for _, id := range []int64{anonymous, machine, 9999} {
		_, err := e.svc.Params(t.Context(), ExecutionEnvironment{Name: "n", Image: "x", CredentialID: &id})
		if _, ok := errors.AsType[*UnavailableError](err); !ok {
			t.Errorf("credential %d: %v, want UnavailableError", id, err)
		}
	}
}

func TestUpdateErrors(t *testing.T) {
	e := newEnv(t)
	o1, o2 := e.org("o1"), e.org("o2")
	x := e.create(ExecutionEnvironment{Name: "x", Image: "x", OrganizationID: &o1})
	machine := e.credential(credential.NamespaceMachine, credential.Inputs{"username": "u"})
	ref := func(id int64) **int64 { return new(&id) }
	for name, c := range map[string]struct {
		ch    Changes
		field string
	}{
		"duplicate name":     {Changes{Name: new("AWX EE (latest)")}, "name"},
		"other organization": {Changes{Organization: ref(o2)}, "organization"},
		"no organization":    {Changes{Organization: ref(9999)}, "organization"},
		"machine credential": {Changes{Credential: ref(machine)}, "credential"},
		"no credential":      {Changes{Credential: ref(9999)}, "credential"},
	} {
		ve, ok := errors.AsType[*core.ValidationError](e.update(x.ID, c.ch))
		if !ok || len(ve.Fields[c.field]) == 0 {
			t.Errorf("%s: %v", name, ve)
		}
	}
	if err := e.update(9999, Changes{}); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
	var none *int64
	if err := e.update(x.ID, Changes{Organization: &none}); err != nil {
		t.Errorf("clear organization: %v", err)
	}
}

// 刪除與把它設為組織的預設同時進行時不會 deadlock：先鎖住組織的一方完成後，刪除一併清除組織的欄位。
func TestDeleteLocksOrganizationsFirst(t *testing.T) {
	e := newEnv(t)
	org := e.org("o")
	x := e.create(ExecutionEnvironment{Name: "x", Image: "x"})
	if _, err := e.pool.Exec(t.Context(), "UPDATE organizations SET default_environment_id = $1", x.ID); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, "SELECT 1 FROM organizations WHERE id = $1 FOR UPDATE", org); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
			cur, err := e.svc.LockForDelete(ctx, tx, x.ID)
			if err == nil {
				err = e.svc.Delete(ctx, tx, nil, cur)
			}
			return err
		})
	}()
	for {
		n := e.id("SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'")
		if n > 0 {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("delete did not wait for the organization: %v", err)
		default:
		}
	}
	// 刪除還沒有鎖住 execution environment，所以持有組織的交易可以取得它。
	if _, err := tx.Exec(ctx, "SELECT 1 FROM execution_environments WHERE id = $1 FOR KEY SHARE NOWAIT", x.ID); err != nil {
		t.Errorf("execution environment is locked before the organization: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := e.id("SELECT count(*) FROM organizations WHERE default_environment_id IS NOT NULL"); n != 0 {
		t.Errorf("%d organizations still use the deleted environment", n)
	}
}
