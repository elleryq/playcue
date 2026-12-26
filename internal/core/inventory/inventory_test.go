package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store/storetest/migrated"
)

type env struct {
	*testing.T
	pool *pgxpool.Pool
	svc  *Service
	org  int64
	inv  Inventory
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{T: t, pool: migrated.NewPool(t)}
	e.svc = New(e.pool)
	if err := e.pool.QueryRow(t.Context(), "INSERT INTO organizations (name) VALUES ('O') RETURNING id").Scan(&e.org); err != nil {
		t.Fatal(err)
	}
	e.inv = e.inventory("inv")
	return e
}

func (e *env) tx(fn func(ctx context.Context, tx pgx.Tx) error) error {
	return pgx.BeginFunc(e.Context(), e.pool, func(tx pgx.Tx) error { return fn(e.Context(), tx) })
}

func (e *env) inventory(name string) Inventory {
	e.Helper()
	var out Inventory
	if err := e.tx(func(ctx context.Context, tx pgx.Tx) (err error) {
		out, err = e.svc.Create(ctx, tx, nil, Inventory{Name: name, OrganizationID: e.org})
		return err
	}); err != nil {
		e.Fatal(err)
	}
	return out
}

func (e *env) edit(fn func(ctx context.Context, ed *Edit) error) error {
	return e.tx(func(ctx context.Context, tx pgx.Tx) error {
		ed, err := e.svc.Edit(ctx, tx, nil, e.inv.ID)
		if err != nil {
			return err
		}
		return fn(ctx, ed)
	})
}

func (e *env) must(err error) {
	e.Helper()
	if err != nil {
		e.Fatal(err)
	}
}

func (e *env) host(name, vars string, groups ...int64) (h Host) {
	e.Helper()
	e.must(e.edit(func(ctx context.Context, ed *Edit) (err error) {
		if h, err = ed.CreateHost(ctx, Host{Name: name, Enabled: true, Variables: vars}); err != nil {
			return err
		}
		for _, g := range groups {
			if err := ed.SetHost(ctx, g, h.ID, true); err != nil {
				return err
			}
		}
		return nil
	}))
	return h
}

func (e *env) group(name, vars string, parents ...int64) (g Group) {
	e.Helper()
	e.must(e.edit(func(ctx context.Context, ed *Edit) (err error) {
		if g, err = ed.CreateGroup(ctx, Group{Name: name, Variables: vars}); err != nil {
			return err
		}
		for _, p := range parents {
			if err := ed.SetChild(ctx, p, g.ID, true); err != nil {
				return err
			}
		}
		return nil
	}))
	return g
}

func (e *env) wantError(err error, msg string) {
	e.Helper()
	ve, ok := errors.AsType[*core.ValidationError](err)
	if !ok {
		e.Fatalf("err = %v, want a validation error", err)
	}
	if b, _ := json.Marshal([]any{ve.Fields, ve.NonField}); !strings.Contains(string(b), msg) {
		e.Errorf("err = %s, want %q", b, msg)
	}
}

func (e *env) hosts(c query.Cond) []string {
	e.Helper()
	q := query.New(HostSchema)
	q.And(c)
	items, err := e.svc.ListHosts(e.Context(), q, -1, 0)
	e.must(err)
	out := []string{}
	for _, h := range items {
		out = append(out, h.Name)
	}
	slices.Sort(out)
	return out
}

func (e *env) groups(c query.Cond) []string {
	e.Helper()
	q := query.New(GroupSchema)
	q.And(c)
	items, err := e.svc.ListGroups(e.Context(), q, -1, 0)
	e.must(err)
	out := []string{}
	for _, g := range items {
		out = append(out, g.Name)
	}
	slices.Sort(out)
	return out
}

func (e *env) equal(what string, got, want any) {
	e.Helper()
	if !reflect.DeepEqual(got, want) {
		e.Errorf("%s = %v, want %v", what, got, want)
	}
}

func TestHostNames(t *testing.T) {
	e := newEnv(t)
	h := e.host("web:2222", "a: 1")
	if h.Name != "web" || h.Variables != `{"a":1,"ansible_ssh_port":2222}` {
		t.Errorf("host with port = %+v", h)
	}
	if h := e.host("::1", ""); h.Name != "::1" {
		t.Errorf("IPv6 host = %+v", h)
	}
	e.group("db", "")
	create := func(name string) error {
		return e.edit(func(ctx context.Context, ed *Edit) error {
			_, err := ed.CreateHost(ctx, Host{Name: name})
			return err
		})
	}
	for name, msg := range map[string]string{
		"web": "Host with this Name and Inventory already exists.", "web:22": "already exists", "db": "A Group with that name already exists.",
		"x:99999": "Invalid port specification", "x:y": "Invalid port specification", "{{ x }}": "Inline Jinja", "": "name",
	} {
		e.wantError(create(name), msg)
	}
	group := func(name string) error {
		return e.edit(func(ctx context.Context, ed *Edit) error {
			_, err := ed.CreateGroup(ctx, Group{Name: name})
			return err
		})
	}
	for name, msg := range map[string]string{"web": "A Host with that name", "db": "Group with this Name", "all": "Invalid group name", "_meta": "Invalid group name"} {
		e.wantError(group(name), msg)
	}
	// 帶 port 時存入的是展開後的內容，大小也要符合上限。
	big := "a: &a " + strings.Repeat("x", 200000) + "\nb: [*a, *a, *a, *a, *a, *a]"
	e.wantError(e.edit(func(ctx context.Context, ed *Edit) error {
		_, err := ed.CreateHost(ctx, Host{Name: "big:22", Variables: big})
		return err
	}), "exceed the maximum size")
	e.host("big", big)
	if _, err := e.svc.Data(t.Context(), e.inv.ID, DataOptions{HostVars: true, Disabled: true}); err != nil {
		t.Errorf("data = %v", err)
	}
	// 修改為目前的名稱（加上 port）不是重複。
	e.must(e.edit(func(ctx context.Context, ed *Edit) error {
		got, err := ed.UpdateHost(ctx, h.ID, HostChanges{Name: new("web:2200")})
		if err == nil && got.Variables != `{"a":1,"ansible_ssh_port":2200}` {
			t.Errorf("updated host = %+v", got)
		}
		return err
	}))
	// 其他 inventory 的 host 找不到。
	other := e.inventory("other")
	err := e.tx(func(ctx context.Context, tx pgx.Tx) error {
		ed, err := e.svc.Edit(ctx, tx, nil, other.ID)
		if err != nil {
			return err
		}
		return ed.DeleteHost(ctx, h.ID)
	})
	if !errors.Is(err, core.ErrNotFound) {
		t.Errorf("delete through another inventory = %v", err)
	}
}

// a ─ b ─ c，a ─ d ─ c。
func TestGroupTree(t *testing.T) {
	e := newEnv(t)
	a := e.group("a", "")
	b := e.group("b", "", a.ID)
	d := e.group("d", "", a.ID)
	c := e.group("c", "", b.ID, d.ID)
	free := e.group("free", "")
	h := e.host("h", "", c.ID)
	e.host("onlyB", "", b.ID)
	e.host("shared", "", b.ID, free.ID)

	inv := e.inv.ID
	e.equal("root", e.groups(RootGroups(inv)), []string{"a", "free"})
	e.equal("children", e.groups(GroupChildren(a.ID)), []string{"b", "d"})
	e.equal("potential of c", e.groups(PotentialChildren(c)), []string{"free"})
	e.equal("potential of b", e.groups(PotentialChildren(b)), []string{"d", "free"})
	e.equal("host groups", e.groups(HostGroups(h.ID)), []string{"c"})
	e.equal("all host groups", e.groups(AllHostGroups(h.ID)), []string{"a", "b", "c", "d"})
	e.equal("hosts of a", e.hosts(GroupHosts(a.ID)), []string{})
	e.equal("all hosts of a", e.hosts(AllGroupHosts(a.ID)), []string{"h", "onlyB", "shared"})

	for _, p := range []Group{a, c} { // 間接的循環與自己
		e.wantError(e.edit(func(ctx context.Context, ed *Edit) error { return ed.SetChild(ctx, c.ID, p.ID, true) }), "Cyclical")
	}

	// 刪除 b：c 還屬於 d，shared 還屬於 free。
	e.must(e.edit(func(ctx context.Context, ed *Edit) error { return ed.DeleteGroup(ctx, b.ID) }))
	all := GroupSchema.Eq("inventory", inv)
	e.equal("groups", e.groups(all), []string{"a", "c", "d", "free"})
	e.equal("hosts", e.hosts(HostSchema.Eq("inventory", inv)), []string{"h", "shared"})
	e.must(e.edit(func(ctx context.Context, ed *Edit) error { return ed.DeleteGroup(ctx, a.ID) }))
	e.equal("groups", e.groups(all), []string{"free"})
	e.equal("hosts", e.hosts(HostSchema.Eq("inventory", inv)), []string{"shared"})
}

func TestMaxHosts(t *testing.T) {
	e := newEnv(t)
	e.host("h1", "")
	if _, err := e.pool.Exec(t.Context(), "UPDATE organizations SET max_hosts = 2"); err != nil {
		t.Fatal(err)
	}
	e.host("h2", "")
	create := func(name string) error {
		return e.edit(func(ctx context.Context, ed *Edit) error {
			_, err := ed.CreateHost(ctx, Host{Name: name})
			return err
		})
	}
	if le, ok := errors.AsType[*HostLimitError](create("h3")); !ok || le.Max != 2 {
		t.Errorf("third host: %v", le)
	}
	// 同名的 host 在組織中只算一次。
	e.inv = e.inventory("second")
	e.must(create("h1"))
	if _, ok := errors.AsType[*HostLimitError](create("h3")); !ok {
		t.Error("the limit is not shared between inventories")
	}
}

func dataJSON(e *env, o DataOptions) string {
	e.Helper()
	d, err := e.svc.Data(e.Context(), e.inv.ID, o)
	e.must(err)
	b, err := json.Marshal(d)
	e.must(err)
	return string(b)
}

func dataEnv(t *testing.T) *env {
	e := newEnv(t)
	e.must(e.tx(func(ctx context.Context, tx pgx.Tx) error {
		cur, err := e.svc.Lock(ctx, tx, e.inv.ID, Changes{})
		if err == nil {
			_, err = e.svc.Update(ctx, tx, nil, cur, Changes{Variables: new("env: prod")})
		}
		return err
	}))
	web := e.group("web", "port: 80")
	sub := e.group("sub", "", web.ID)
	e.group("empty", "")
	e.host("loose", "x: yes")
	h := e.host("w1", "", sub.ID)
	e.host("w2", "", web.ID)
	e.must(e.edit(func(ctx context.Context, ed *Edit) error {
		_, err := ed.UpdateHost(ctx, h.ID, HostChanges{Enabled: new(false)})
		return err
	}))
	return e
}

func TestData(t *testing.T) {
	e := dataEnv(t)
	e.equal("data", dataJSON(e, DataOptions{HostVars: true}),
		`{"_meta":{"hostvars":{"loose":{"x":true},"w2":{}}},"all":{"hosts":["loose"],"children":["empty","sub","web"],"vars":{"env":"prod"}},"web":{"hosts":["w2"],"children":["sub"],"vars":{"port":80}}}`)
	if s := dataJSON(e, DataOptions{Disabled: true}); !strings.Contains(s, `"sub":{"hosts":["w1"]}`) || strings.Contains(s, "_meta") {
		t.Errorf("data with disabled hosts = %s", s)
	}
	if s := dataJSON(e, DataOptions{HostVars: true, RemoteVars: true}); !strings.Contains(s, `"remote_tower_enabled":"true"`) {
		t.Errorf("data with remote vars = %s", s)
	}
	if _, err := e.svc.Data(t.Context(), 0, DataOptions{}); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("missing inventory = %v", err)
	}
}

// TestCompatInventory 以實際的 ansible-inventory 讀取 Data 的輸出，沒有安裝時略過。
func TestCompatInventory(t *testing.T) {
	bin, err := exec.LookPath("ansible-inventory")
	if err != nil {
		t.Skip("ansible-inventory is not installed")
	}
	e := dataEnv(t)
	path := filepath.Join(t.TempDir(), "hosts")
	script := "#!/bin/sh\ncat <<'EOF'\n" + dataJSON(e, DataOptions{HostVars: true}) + "\nEOF\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), bin, "-i", path, "--host", "w2")
	cmd.Env = append(os.Environ(), "ANSIBLE_LOCAL_TEMP="+t.TempDir(), "ANSIBLE_INVENTORY_UNPARSED_FAILED=true")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ansible-inventory: %v", err)
	}
	var vars map[string]any
	if err := json.Unmarshal(out, &vars); err != nil {
		t.Fatal(err)
	}
	e.equal("w2", vars, map[string]any{"env": "prod", "port": 80.0})
}

// race 同時執行 fns，回傳成功的數量；失敗的必須是驗證錯誤或 HostLimitError。
func (e *env) race(fns ...func() error) int {
	e.Helper()
	errs := make([]error, len(fns))
	var wg sync.WaitGroup
	for i, fn := range fns {
		wg.Go(func() { errs[i] = fn() })
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		_, invalid := errors.AsType[*core.ValidationError](err)
		_, limited := errors.AsType[*HostLimitError](err)
		switch {
		case err == nil:
			ok++
		case !invalid && !limited:
			e.Errorf("unexpected error: %v", err)
		}
	}
	return ok
}

// 檢查與寫入之間不能有其他的寫入：同名的 host 與 group、合起來形成循環、跨 inventory 的 max_hosts。
func TestConcurrentEdits(t *testing.T) {
	e := newEnv(t)
	second := e.inventory("second")
	in := func(inv int64, fn func(ctx context.Context, ed *Edit) error) func() error {
		return func() error {
			return e.tx(func(ctx context.Context, tx pgx.Tx) error {
				ed, err := e.svc.Edit(ctx, tx, nil, inv)
				if err != nil {
					return err
				}
				return fn(ctx, ed)
			})
		}
	}
	host := func(inv int64, name string) func() error {
		return in(inv, func(ctx context.Context, ed *Edit) error {
			_, err := ed.CreateHost(ctx, Host{Name: name})
			return err
		})
	}
	for i := range 10 {
		n := fmt.Sprintf("n%d", i)
		group := in(e.inv.ID, func(ctx context.Context, ed *Edit) error {
			_, err := ed.CreateGroup(ctx, Group{Name: n})
			return err
		})
		if ok := e.race(host(e.inv.ID, n), group, host(e.inv.ID, n), group); ok != 1 {
			t.Errorf("%d writers created %s", ok, n)
		}
		a, b := e.group("a"+n, ""), e.group("b"+n, "")
		child := func(p, c int64) func() error {
			return in(e.inv.ID, func(ctx context.Context, ed *Edit) error { return ed.SetChild(ctx, p, c, true) })
		}
		if ok := e.race(child(a.ID, b.ID), child(b.ID, a.ID)); ok != 1 {
			t.Errorf("%d of two opposite associations succeeded", ok)
		}
	}
	for _, sql := range []string{"DELETE FROM hosts", "UPDATE organizations SET max_hosts = 3"} {
		if _, err := e.pool.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	var fns []func() error
	for i := range 6 {
		fns = append(fns, host([]int64{e.inv.ID, second.ID}[i%2], fmt.Sprintf("m%d", i)))
	}
	if ok := e.race(fns...); ok != 3 {
		t.Errorf("%d hosts were created, the limit is 3", ok)
	}
}
