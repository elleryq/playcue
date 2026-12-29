package query

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Cond 是 WHERE 中的一個條件。由 Parse 產生，或以 And、Or、Not、SQL、
// Schema.Eq 組成（例如子端點限定父物件、RBAC 限定可見範圍）。
type Cond interface {
	// build 回傳以 t 為目前資源別名的 SQL，參數以 b.arg 加入。
	build(b *builder, t string) string
}

// builder 累積查詢參數，並為關聯產生唯一的別名。
type builder struct {
	args    []any
	aliases int
	// embedded 是 Relation.Embedded 的別名：欄位要換成目前資料列的運算式。
	embedded map[string]embedding
}

// embedding 是別名代表的一組欄位，以及目前資源的別名。
type embedding struct {
	outer   string
	columns map[string]string
}

// arg 加入一個參數並回傳它的佔位符（$1、$2…）。
func (b *builder) arg(v any) string {
	b.args = append(b.args, v)
	return "$" + strconv.Itoa(len(b.args))
}

// alias 回傳一個新的資料表別名。最外層的資源是 t0。
func (b *builder) alias() string {
	b.aliases++
	return "t" + strconv.Itoa(b.aliases)
}

type andCond []Cond

func (c andCond) build(b *builder, t string) string { return join(b, t, c, " AND ", "TRUE") }

type orCond []Cond

func (c orCond) build(b *builder, t string) string { return join(b, t, c, " OR ", "FALSE") }

func join(b *builder, t string, conds []Cond, sep, empty string) string {
	switch len(conds) {
	case 0:
		return empty
	case 1:
		return conds[0].build(b, t)
	}
	parts := make([]string, len(conds))
	for i, c := range conds {
		parts[i] = c.build(b, t)
	}
	return "(" + strings.Join(parts, sep) + ")"
}

// notCond 對應 Django 的 ~Q(...)。以 IS NOT TRUE 讓結果為 NULL 的資料列也算符合，
// 與 Django 對可為 NULL 的欄位所做的處理相同（例如 not__name=x 包含 name 為 NULL 的列）。
type notCond struct{ c Cond }

func (c notCond) build(b *builder, t string) string {
	return "(" + c.c.build(b, t) + ") IS NOT TRUE"
}

type constCond bool

func (c constCond) build(*builder, string) string {
	if c {
		return "TRUE"
	}
	return "FALSE"
}

// sqlCond 是呼叫端提供的 SQL 片段。
type sqlCond func(arg func(any) string, t string) string

func (c sqlCond) build(b *builder, t string) string { return "(" + c(b.arg, t) + ")" }

// existsCond 走到關聯資源並在其上套用 inner。
type existsCond struct {
	rel   *Relation
	inner Cond
}

func (c existsCond) build(b *builder, t string) string {
	if _, ok := b.embedded[t]; ok {
		panic("query: a relation inside an embedded relation is not supported")
	}
	if len(c.rel.Embedded) > 0 {
		parts := make([]string, len(c.rel.Embedded))
		for i, e := range c.rel.Embedded {
			r := b.alias()
			if b.embedded == nil {
				b.embedded = map[string]embedding{}
			}
			b.embedded[r] = embedding{outer: t, columns: e.Columns}
			if e.Where == "" {
				parts[i] = c.inner.build(b, r)
				continue
			}
			parts[i] = "(" + strings.ReplaceAll(e.Where, "{t}", t) + " AND " + c.inner.build(b, r) + ")"
		}
		if len(parts) == 1 {
			return parts[0]
		}
		return "(" + strings.Join(parts, " OR ") + ")"
	}
	r := b.alias()
	from := strings.ReplaceAll(c.rel.From, "{r}", r)
	where := strings.NewReplacer("{r}", r, "{t}", t).Replace(c.rel.Where)
	return "EXISTS (SELECT 1 FROM " + from + " WHERE " + where + " AND " + c.inner.build(b, r) + ")"
}

// leafCond 是單一欄位的比較。
type leafCond struct {
	column string // 含 {t} 的 SQL 運算式
	lookup string
	value  any
}

func (c leafCond) build(b *builder, t string) string {
	col := strings.ReplaceAll(c.column, "{t}", t)
	if e, ok := b.embedded[t]; ok {
		mapped, ok := e.columns[c.column]
		if !ok {
			panic("query: embedded relation has no column for " + c.column)
		}
		col = strings.ReplaceAll(mapped, "{t}", e.outer)
	}
	switch c.lookup {
	case "exact":
		if c.value == nil {
			return col + " IS NULL"
		}
		return col + " = " + b.arg(c.value)
	case "iexact":
		return "UPPER(" + col + "::text) = UPPER(" + b.arg(c.value) + "::text)"
	case "contains", "startswith", "endswith":
		return col + "::text LIKE " + b.arg(likePattern(c.lookup, c.value))
	case "icontains", "istartswith", "iendswith":
		return "UPPER(" + col + "::text) LIKE UPPER(" + b.arg(likePattern(c.lookup[1:], c.value)) + "::text)"
	case "regex":
		return col + "::text ~ " + b.arg(c.value)
	case "iregex":
		return col + "::text ~* " + b.arg(c.value)
	case "gt":
		return col + " > " + b.arg(c.value)
	case "gte":
		return col + " >= " + b.arg(c.value)
	case "lt":
		return col + " < " + b.arg(c.value)
	case "lte":
		return col + " <= " + b.arg(c.value)
	case "in":
		return col + " = ANY(" + b.arg(c.value) + ")"
	case "isnull":
		if c.value == true {
			return col + " IS NULL"
		}
		return col + " IS NOT NULL"
	}
	panic("query: unknown lookup " + c.lookup)
}

// likePattern 跳脫 LIKE 的特殊字元，並依 lookup 加上 %。
func likePattern(lookup string, v any) string {
	s := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(fmt.Sprint(v))
	switch lookup {
	case "contains":
		return "%" + s + "%"
	case "startswith":
		return s + "%"
	default: // endswith
		return "%" + s
	}
}

// And 回傳所有條件都成立的條件；沒有條件時恆真。
func And(conds ...Cond) Cond { return andCond(conds) }

// Or 回傳任一條件成立的條件；沒有條件時恆假。
func Or(conds ...Cond) Cond { return orCond(conds) }

// Not 回傳 c 不成立（或結果為 NULL）的條件。
func Not(c Cond) Cond { return notCond{c} }

// Through 回傳「rel 走到的資源中有符合 c 的」的條件，例如把父物件的可見範圍套用到它的子物件。
func Through(rel *Relation, c Cond) Cond { return existsCond{rel, c} }

// False 是恆假的條件，用來表示不會有任何結果（例如 ?type= 不符合）。
func False() Cond { return constCond(false) }

// SQL 以呼叫端提供的 SQL 片段當作條件。fn 收到 arg（加入參數並回傳佔位符）
// 與目前資源的別名 t，例如：
//
//	query.SQL(func(arg func(any) string, t string) string {
//		return t + ".id IN (SELECT user_id FROM team_members WHERE team_id = " + arg(teamID) + ")"
//	})
func SQL(fn func(arg func(any) string, t string) string) Cond { return sqlCond(fn) }

// Eq 回傳欄位路徑（例如 "id"、"organization__name"）等於 v 的條件；v 為 nil 時是 IS NULL。
// 路徑不存在是程式錯誤，會 panic。
func (s *Schema) Eq(path string, v any) Cond {
	steps, f, err := s.resolve(path)
	if err != nil {
		panic("query: " + err.Error())
	}
	return wrap(steps, leafCond{column: f.Column, lookup: "exact", value: v})
}

// wrap 依關聯的路徑由內而外包上 EXISTS。
func wrap(steps []*Relation, c Cond) Cond {
	for _, rel := range slices.Backward(steps) {
		c = existsCond{rel: rel, inner: c}
	}
	return c
}

// resolve 解析欄位路徑（以 __ 分隔，不含 lookup），回傳經過的關聯與最後的欄位。
// 路徑停在 to-many 關聯時，等同該關聯的 id（例如 teams=1 即 teams__id=1）。
func (s *Schema) resolve(path string) ([]*Relation, *Field, error) {
	if path == "" {
		return nil, nil, invalid("Query string field name not provided.")
	}
	var (
		steps []*Relation
		seen  []*Field
		cur   = s
	)
	parts := strings.Split(path, "__")
	for i, name := range parts {
		if cur == nil {
			return nil, nil, invalid(fmt.Sprintf("No related model for field %s.", name))
		}
		f := cur.field(name)
		if f == nil {
			return nil, nil, invalid(fmt.Sprintf("%s has no field named '%s'", cur.Model, name))
		}
		if f.Private {
			return nil, nil, forbidden(fmt.Sprintf("Filtering on field %s is not allowed.", f.Name))
		}
		if slices.Contains(seen, f) {
			return nil, nil, invalid(fmt.Sprintf("Loops not allowed in filters, detected on field %s.", f.Name))
		}
		seen = append(seen, f)
		last := i == len(parts)-1
		switch {
		case last && f.Relation != nil && f.Column == "":
			// 停在 to-many 關聯：比較關聯資源的 id。
			rs := f.Relation.Schema
			return append(steps, f.Relation), rs.field("id"), nil
		case last:
			return steps, f, nil
		case f.Relation == nil:
			cur = nil
		default:
			steps = append(steps, f.Relation)
			cur = f.Relation.Schema
		}
	}
	panic("unreachable")
}
