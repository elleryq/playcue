package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// userSummary 是 summary_fields 中的使用者摘要（AWX 的 SUMMARIZABLE_FK_FIELDS['user']）。
type userSummary = identityapi.UserSummary

// links 是有順序的 related：AWX 的 get_related 是 OrderedDict，依加入的順序輸出。
type links []link

type link struct{ key, url string }

// MarshalJSON 依加入的順序輸出 key。
func (l links) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, x := range l {
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := json.Marshal(x.key)
		if err != nil {
			return nil, err
		}
		v, err := json.Marshal(x.url)
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// related 回傳 AWX BaseSerializer.get_related 的共同部分：詳細頁與建立的回應有 named_url，
// 之後是 created_by、modified_by（有值時）。
func related(c *resource.Context, path, namedURL string, createdBy, modifiedBy *int64) links {
	var l links
	if c.Detail {
		l = append(l, link{"named_url", c.Prefix + path + "/" + namedURL + "/"})
	}
	if createdBy != nil {
		l = append(l, link{"created_by", c.URL("users", *createdBy)})
	}
	if modifiedBy != nil {
		l = append(l, link{"modified_by", c.URL("users", *modifiedBy)})
	}
	return l
}

// sub 回傳物件的子端點連結。
func sub(c *resource.Context, path string, id int64, names ...string) links {
	l := make(links, len(names))
	for i, n := range names {
		l[i] = link{n, c.URL(path, id, n)}
	}
	return l
}

// commonFields 回傳 AWX BaseSerializer 共同欄位的 OPTIONS 資訊；model 是 verbose name（例如
// "organization"），modelTimes 表示模型本身有 created、modified 欄位（可以篩選）。
func commonFields(typ, display string, modelTimes bool) []render.Field {
	ro := func(name, t, label, help string, filterable *bool) render.Field {
		return render.Field{Name: name, Info: render.FieldInfo{
			Type: t, ReadOnly: true, Label: label, HelpText: help, Filterable: filterable,
		}}
	}
	typeField := ro("type", "choice", "Type", fmt.Sprintf("Data type for this %s.", typ), nil)
	typeField.Info.Choices = [][2]any{{typ, display}}
	return []render.Field{
		ro("id", "integer", "ID", fmt.Sprintf("Database ID for this %s.", typ), new(true)),
		typeField,
		ro("url", "string", "Url", fmt.Sprintf("URL for this %s.", typ), new(false)),
		ro("related", "object", "Related", "Data structure with URLs of related resources.", new(false)),
		ro("summary_fields", "object", "Summary fields", "Data structure with name/description for related resources.  "+
			"The output for some objects may be limited for performance reasons.", new(false)),
		ro("created", "datetime", "Created", fmt.Sprintf("Timestamp when this %s was created.", typ), new(modelTimes)),
		ro("modified", "datetime", "Modified", fmt.Sprintf("Timestamp when this %s was last modified.", typ), new(modelTimes)),
	}
}

// field 是一般的可寫入欄位的 OPTIONS 資訊。
func field(name string, info render.FieldInfo) render.Field {
	return render.Field{Name: name, Info: info}
}

// require 回傳使用者對物件沒有 perm 時的 403。物件已經通過可見範圍（看得到）。
func (s *Server) require(ctx context.Context, perm, typ string, id int64) error {
	return requireAs(ctx, s.RBAC, currentUser(ctx), perm, typ, id)
}

// requireAs 同 require，以 rb 檢查 actor，給交易中的重新檢查使用。
func requireAs(ctx context.Context, rb *rbac.Service, actor identity.User, perm, typ string, id int64) error {
	ok, err := rb.Has(ctx, actor, perm, &rbac.Object{Type: typ, ID: id})
	if err != nil {
		return err
	}
	if !ok {
		return resource.ErrPermissionDenied
	}
	return nil
}

// reload 以資源的 List 讀取一個物件，不套用可見範圍：寫入之後的回應。
func reload[T any](ctx context.Context, res *resource.Resource[T], id int64) (T, error) {
	q := query.New(res.Schema)
	q.And(res.Schema.Eq("id", id))
	items, err := res.List(ctx, q, 1, 0)
	if err != nil || len(items) == 0 {
		var zero T
		if err == nil {
			err = resource.ErrNotFound
		}
		return zero, err
	}
	return items[0], nil
}

// currentUser 回傳發出請求的使用者。endpoint 已經確認請求通過驗證。
func currentUser(ctx context.Context) identity.User { return identityapi.CurrentUser(ctx) }

// actorID 回傳寫入 created_by／modified_by 的使用者 id。
func actorID(ctx context.Context) *int64 { return identityapi.ActorID(ctx) }

// rawValue 解析請求中欄位原始的 JSON；不存在時 ok 為 false。數字保留為 json.Number。
func rawValue(p *resource.Payload, name string) (any, bool) {
	raw, ok := p.Raw(name)
	if !ok {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	return v, true
}

// pythonBool 對應 AWX 的 to_python_boolean(value, allow_none=True)：str(value) 為 true、1、t
// （不分大小寫）時是 true。其他值（含無法轉換的值）回傳 false，交給欄位驗證處理。
func pythonBool(v any) bool {
	var s string
	switch v := v.(type) {
	case bool:
		return v
	case json.Number:
		s = v.String()
	case string:
		s = v
	default:
		return false
	}
	switch strings.ToLower(s) {
	case "true", "1", "t":
		return true
	}
	return false
}

// pythonEqual 回傳請求的原始值是否等於目前的值 current（字串或布林）。與 Python 相同，布林值與
// 數字 0、1 相等。
func pythonEqual(v, current any) bool {
	n, isNumber := v.(json.Number)
	b, isBool := current.(bool)
	if isNumber && isBool {
		f, err := n.Float64()
		return err == nil && (b && f == 1 || !b && f == 0)
	}
	return v == current
}

// pythonInt 對應 Python 的 int(value)：整數、整數形式的字串，以及 bool（true 為 1）；
// 浮點數去掉小數。不能轉換時 ok 為 false。
func pythonInt(v any) (int64, bool) {
	switch v := v.(type) {
	case bool:
		if v {
			return 1, true
		}
		return 0, true
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n, true
		}
		if f, err := v.Float64(); err == nil {
			return int64(f), true
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}
