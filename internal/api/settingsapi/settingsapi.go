// Package settingsapi 是執行期設定的端點（ADR 0051），controller API 與 gateway API 共用。
//
// settings/ 列出分類，settings/<分類>/ 讀寫分類中的設定；all 是全部的設定，changed 是修改過的。
package settingsapi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/core/executionenv"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/settings"
)

// 不是註冊表中的分類。
const (
	categoryAll     = "all"
	categoryChanged = "changed"
)

// Server 提供設定的端點。
type Server struct {
	API      *resource.API
	Ops      *identityapi.Service
	Settings *settings.Store
	// Environments 用來檢查設定 DEFAULT_EXECUTION_ENVIRONMENT 指向的 execution environment 存在。
	Environments *executionenv.Service
}

// Register 把端點掛到 mux 的 prefix 之下。
func (s *Server) Register(mux *http.ServeMux, prefix string) {
	text := func(name, label string) render.Field {
		return render.Field{Name: name, Info: render.FieldInfo{Type: "string", ReadOnly: true, Label: label}}
	}
	resource.RegisterItemList(mux, s.API, prefix, "settings/{$}", &resource.ItemList{
		Name:   "Setting Categories",
		Fields: []render.Field{text("url", "Url"), text("slug", "Slug"), text("name", "Name")},
		Items: func(r *http.Request) ([]any, error) {
			items := []any{}
			readable, err := s.canRead(r.Context())
			if err != nil || !readable {
				return items, err
			}
			for _, c := range s.categories() {
				items = append(items, category{URL: prefix + "settings/" + c.Slug + "/", Slug: c.Slug, Name: c.Name})
			}
			return items, nil
		},
	})
	resource.RegisterView(mux, s.API, prefix, "settings/{category}/{$}", &resource.View{
		Name: "Setting Detail", Get: s.get, Update: s.update, Delete: s.reset, Fields: s.fields,
	})
}

// category 是 settings/ 的一個項目，欄位與順序同 AWX。
type category struct {
	URL  string `json:"url"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// categories 依 slug 的順序回傳所有分類。
func (s *Server) categories() []settings.Category {
	out := append(s.Settings.Registry().Categories(),
		settings.Category{Slug: categoryAll, Name: "All"}, settings.Category{Slug: categoryChanged, Name: "Changed"})
	slices.SortFunc(out, func(a, b settings.Category) int { return cmp.Compare(a.Slug, b.Slug) })
	return out
}

// canRead 回傳目前的使用者能不能讀取設定：superuser 與 Platform Auditor。
func (s *Server) canRead(ctx context.Context) (bool, error) {
	u := identityapi.CurrentUser(ctx)
	if u.IsSuperuser {
		return true, nil
	}
	auditors, err := s.Ops.RBAC.PlatformAuditors(ctx, []int64{u.ID})
	return auditors[u.ID], err
}

// definitions 回傳請求的分類中的設定。分類不存在時是 404，沒有權限時是 403（同 AWX 的順序）。
func (s *Server) definitions(r *http.Request, write bool) ([]settings.Definition, error) {
	slug := r.PathValue("category")
	if !slices.ContainsFunc(s.categories(), func(c settings.Category) bool { return c.Slug == slug }) {
		return nil, resource.ErrNotFound
	}
	allowed, err := s.canRead(r.Context())
	if err != nil {
		return nil, err
	}
	if !allowed || write && !identityapi.CurrentUser(r.Context()).IsSuperuser {
		return nil, resource.ErrPermissionDenied
	}
	if slug == categoryAll || slug == categoryChanged {
		slug = ""
	}
	return s.Settings.Registry().Definitions(slug), nil
}

// values 是依註冊順序輸出的設定。
type values []settings.Value

func (l values) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, v := range l {
		if i > 0 {
			b.WriteByte(',')
		}
		key, err := json.Marshal(v.Key)
		if err != nil {
			return nil, err
		}
		value, err := json.Marshal(v.Value)
		if err != nil {
			return nil, err
		}
		b.Write(key)
		b.WriteByte(':')
		b.Write(value)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// has 回傳請求中 name 的值是否與 l 中的相同。
func (l values) has(p *resource.Payload, name string) bool {
	i := slices.IndexFunc(l, func(v settings.Value) bool { return v.Key == name })
	if i < 0 {
		return false
	}
	shown, err := json.Marshal(l[i].Value)
	if err != nil {
		return false
	}
	raw, _ := p.Raw(name)
	var a, b any
	return json.Unmarshal(raw, &a) == nil && json.Unmarshal(shown, &b) == nil && reflect.DeepEqual(a, b)
}

func (s *Server) get(r *http.Request) (any, error) {
	defs, err := s.definitions(r, false)
	if err != nil {
		return nil, err
	}
	return s.list(r, defs)
}

// list 回傳 defs 目前的值；changed 只有修改過的，不含系統寫入的唯讀設定。
func (s *Server) list(r *http.Request, defs []settings.Definition) (values, error) {
	all, err := s.Settings.List(r.Context(), "")
	if err != nil {
		return nil, err
	}
	readOnly := make(map[string]bool, len(defs))
	for _, d := range defs {
		readOnly[d.Key] = d.ReadOnly
	}
	return slices.DeleteFunc(values(all), func(v settings.Value) bool {
		ro, ok := readOnly[v.Key]
		return !ok || r.PathValue("category") == categoryChanged && (ro || v.IsDefault())
	}), nil
}

// update 處理 PUT 與 PATCH，兩者相同：沒有送出的設定不變。唯讀的設定會被忽略（同 DRF），與 GET 的內容相同的設定
// 不變也不檢查，讓 GET 的內容可以原樣送回，即使資料庫中的值不合格，或是由較新的版本寫入。不在這個分類的名稱是錯誤，避免拼錯的設定看起來有生效。
func (s *Server) update(r *http.Request, p *resource.Payload) (any, error) {
	defs, err := s.definitions(r, true)
	if err != nil {
		return nil, err
	}
	before, err := s.list(r, defs)
	if err != nil {
		return nil, err
	}
	in := map[string]json.RawMessage{}
	for _, name := range p.Names() {
		i := slices.IndexFunc(defs, func(d settings.Definition) bool { return d.Key == name })
		if i < 0 {
			p.AddError(name, "This setting does not exist in this category.")
		} else if d := defs[i]; !d.ReadOnly && !before.has(p, name) {
			if raw, ok := value(p, d); ok {
				in[name] = raw
			}
		}
	}
	invalid, _ := errors.AsType[settings.ValidationError](s.Settings.Check(in))
	for name, msg := range invalid {
		p.AddError(name, msg)
	}
	if _, bad := invalid[settings.DefaultExecutionEnvironment]; !bad {
		if err := s.checkEnvironment(r.Context(), p, in[settings.DefaultExecutionEnvironment]); err != nil {
			return nil, err
		}
	}
	if err := p.Err(); err != nil {
		return nil, err
	}
	if err := s.write(r.Context(), func(ctx context.Context, tx pgx.Tx, actor *int64) error {
		return s.Settings.Update(ctx, tx, actor, in)
	}); err != nil {
		return nil, err
	}
	return s.list(r, defs)
}

// checkEnvironment 檢查 raw（DEFAULT_EXECUTION_ENVIRONMENT 的新值，沒有修改時是 nil）指向存在的 execution
// environment。之後仍可能被刪除，所以不鎖住它，由執行工作時處理（ADR 0050）。
func (s *Server) checkEnvironment(ctx context.Context, p *resource.Payload, raw json.RawMessage) error {
	if raw == nil {
		return nil
	}
	var id *int64
	if err := json.Unmarshal(raw, &id); err != nil || id == nil {
		return err
	}
	found, err := s.Environments.ByID(ctx, []int64{*id})
	if err != nil {
		return err
	}
	if _, ok := found[*id]; !ok {
		p.AddError(settings.DefaultExecutionEnvironment, fmt.Sprintf(`Invalid pk "%d" - object does not exist.`, *id))
	}
	return nil
}

// value 依 DRF 的規則取出設定的值，例如整數與布林值可以是字串；清單、物件與 null 由 settings 檢查。
func value(p *resource.Payload, d settings.Definition) (json.RawMessage, bool) {
	raw, _ := p.Raw(d.Key)
	if string(bytes.TrimSpace(raw)) == "null" {
		return raw, true
	}
	var v any
	var ok bool
	switch d.Type {
	case settings.Bool:
		v, ok = p.Bool(d.Key, resource.BoolField{})
	case settings.Int:
		v, ok = p.Int(d.Key, resource.IntField{Min: d.Min, Max: d.Max})
	case settings.String:
		v, ok = p.String(d.Key, resource.StringField{AllowBlank: true, KeepWhitespace: d.Encrypted})
	default:
		return raw, true
	}
	if !ok {
		return nil, false
	}
	b, err := json.Marshal(v)
	return b, err == nil
}

// reset 處理 DELETE：讓分類中的設定回到預設值。
func (s *Server) reset(r *http.Request) error {
	defs, err := s.definitions(r, true)
	if err != nil {
		return err
	}
	var keys []string
	for _, d := range defs {
		if !d.ReadOnly {
			keys = append(keys, d.Key)
		}
	}
	return s.write(r.Context(), func(ctx context.Context, tx pgx.Tx, actor *int64) error {
		return s.Settings.Clear(ctx, tx, actor, keys...)
	})
}

// write 在交易中鎖住 actor、確認憑證還有效而且仍是 superuser，再執行 fn。鎖的順序是使用者、金鑰登記、設定。
func (s *Server) write(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx, actor *int64) error) error {
	rb, err := s.Ops.RBAC.PinSettings(ctx)
	if err != nil {
		return err
	}
	return s.Ops.Write(ctx, rb, func(context.Context, pgx.Tx) error { return nil },
		func(ctx context.Context, tx pgx.Tx, _ *rbac.Service, actor identity.User) error {
			if !actor.IsSuperuser {
				return resource.ErrPermissionDenied
			}
			return fn(ctx, tx, &actor.ID)
		})
}

// fields 是 OPTIONS 的欄位。
func (s *Server) fields(r *http.Request) ([]render.Field, bool, error) {
	defs, err := s.definitions(r, false)
	if err != nil {
		return nil, false, err
	}
	names := map[string]string{}
	for _, c := range s.Settings.Registry().Categories() {
		names[c.Slug] = c.Name
	}
	out := make([]render.Field, len(defs))
	for i, d := range defs {
		info := render.FieldInfo{
			Type: d.Type.String(), ReadOnly: d.ReadOnly, Label: d.Label, HelpText: d.Help, MinValue: d.Min, MaxValue: d.Max,
			Category: names[d.Category], CategorySlug: d.Category, HasDefault: true, Default: d.Default,
		}
		if len(d.Choices) > 0 {
			info.Type = "choice"
			for _, c := range d.Choices {
				info.Choices = append(info.Choices, [2]any{c, c})
			}
		}
		out[i] = render.Field{Name: d.Key, Info: info}
	}
	return out, identityapi.CurrentUser(r.Context()).IsSuperuser, nil
}
