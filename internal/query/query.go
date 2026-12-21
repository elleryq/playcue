package query

import (
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// lookups 是支援的 lookup，與 FieldLookupBackend.SUPPORTED_LOOKUPS 相同，
// 但不含 search（跨關聯搜尋，見 ADR 0022）。
var lookups = []string{
	"exact", "iexact", "contains", "icontains", "startswith", "istartswith",
	"endswith", "iendswith", "regex", "iregex", "gt", "gte", "lt", "lte", "in", "isnull",
}

// reservedNames 是不當作欄位篩選的查詢參數，與 django-ansible-base 的
// ANSIBLE_BASE_REST_FILTERS_RESERVED_NAMES 預設值相同。
var reservedNames = []string{
	"page", "page_size", "format", "order", "order_by", "search", "type",
	"host_filter", "count_disabled", "no_truncate", "limit", "validate",
	"user_ansible_id", "team_ansible_id", "object_ansible_id", "assignment",
}

// Query 是一個資源的列表查詢：條件與排序。
type Query struct {
	schema *Schema
	where  []Cond
	order  []string // 已驗證過的排序路徑，可能以 - 開頭
	count  int64    // 已知符合的筆數，-1 表示不知道
}

// New 回傳沒有任何條件、使用預設排序的查詢。
func New(s *Schema) *Query { return &Query{schema: s, count: -1} }

// Schema 回傳查詢的資源。
func (q *Query) Schema() *Schema { return q.schema }

// And 加上一個條件，例如子端點限定父物件或 RBAC 限定可見範圍。條件改變後，之前 SetCount 的筆數不再適用。
func (q *Query) And(c Cond) { q.where = append(q.where, c); q.count = -1 }

// SetCount 記下符合條件的筆數（例如列表已經算好的總數），Select 依它與 Schema.FilterFirst 決定查詢的方式。
func (q *Query) SetCount(n int64) { q.count = n }

// Parse 依 s 解析列表端點的查詢參數。錯誤是 *Error。
func Parse(s *Schema, v url.Values) (*Query, error) {
	q := New(s)

	var andConds, orConds, chainConds []Cond
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	slices.Sort(keys) // 讓產生的 SQL 與參數順序固定
	for _, key := range keys {
		if slices.Contains(reservedNames, key) {
			continue
		}
		for _, r := range key {
			if r > unicode.MaxASCII {
				return nil, invalid(fmt.Sprintf("%s is not an allowed field name. Must be ascii encodable.", key))
			}
		}
		if strings.HasSuffix(key, "__search") {
			return nil, invalid(fmt.Sprintf("%s: searching across related objects (__search) is not supported", key))
		}

		name := key
		var isChain, isOr, isNot bool
		if after, ok := strings.CutPrefix(name, "chain__"); ok {
			name, isChain = after, true
		} else if after, ok := strings.CutPrefix(name, "or__"); ok {
			name, isOr = after, true
		}
		if after, ok := strings.CutPrefix(name, "not__"); ok {
			name, isNot = after, true
		}

		for _, value := range v[key] {
			c, err := s.filter(name, value)
			if err != nil {
				return nil, err
			}
			if isNot {
				c = Not(c)
			}
			switch {
			case isChain:
				chainConds = append(chainConds, c)
			case isOr:
				orConds = append(orConds, c)
			default:
				andConds = append(andConds, c)
			}
		}
	}
	q.where = append(q.where, andConds...)
	if len(orConds) > 0 {
		q.where = append(q.where, Or(orConds...))
	}
	if c, err := s.search(Last(v, "search")); err != nil {
		return nil, err
	} else if c != nil {
		q.where = append(q.where, c)
	}
	q.where = append(q.where, chainConds...)

	if types := Last(v, "type"); types != "" && !slices.Contains(strings.Split(types, ","), s.Type) {
		q.where = append(q.where, False())
	}

	order := Last(v, "order_by")
	if order == "" {
		order = Last(v, "order")
	}
	if order != "" {
		for term := range strings.SplitSeq(order, ",") {
			if term == "type" || term == "-type" || term == "" {
				// 不是多型的資源，依 type 排序沒有意義（OrderByBackend 也會略過）。
				continue
			}
			if err := s.checkOrder(term); err != nil {
				return nil, err
			}
			q.order = append(q.order, term)
		}
	}
	return q, nil
}

// Last 回傳查詢參數的最後一個值，與 Django 的 QueryDict.get 相同（url.Values.Get 取第一個）。
func Last(v url.Values, key string) string {
	if vs := v[key]; len(vs) > 0 {
		return vs[len(vs)-1]
	}
	return ""
}

// Filter 解析一個欄位條件，key 是欄位路徑加上選用的 lookup（例如 "name"、
// "organization__name__icontains"），value 依欄位型別轉換。錯誤是 *Error。
// 給 named URL 等需要以使用者提供的值建立條件的地方使用。
func (s *Schema) Filter(key, value string) (Cond, error) { return s.filter(key, value) }

// filter 解析一個查詢參數（不含 or__／not__ 等前綴）成條件。
//
// 與 Django 相同，不合法的 UTF-8 換成 U+FFFD；NUL 字元回 400
// （PostgreSQL 的 text 不能含 NUL）。
func (s *Schema) filter(key, value string) (Cond, error) {
	if strings.ContainsRune(value, 0) {
		return nil, invalid("A string literal cannot contain NUL (0x00) characters.")
	}
	value = strings.ToValidUTF8(value, "\uFFFD")
	path, lookup := key, "exact"
	if i := strings.LastIndex(key, "__"); i >= 0 && slices.Contains(lookups, key[i+2:]) {
		path, lookup = key[:i], key[i+2:]
	}
	steps, f, err := s.resolve(path)
	if err != nil {
		return nil, err
	}
	val, err := convertLookup(f, lookup, value)
	if err != nil {
		return nil, err
	}
	if lookup == "isnull" && val == true && len(steps) > 0 {
		// 經過關聯的 isnull=true：沒有關聯物件，或關聯物件的欄位是 NULL。
		// Django 以 LEFT JOIN 達成；這裡以「不存在非 NULL 的值」表示。
		return Not(wrap(steps, leafCond{column: f.Column, lookup: "isnull", value: false})), nil
	}
	return wrap(steps, leafCond{column: f.Column, lookup: lookup, value: val}), nil
}

// search 對應 DRF 的 SearchFilter：每個詞要符合任一個搜尋欄位（icontains），
// 所有的詞都要符合。
func (s *Schema) search(value string) (Cond, error) {
	if len(s.Search) == 0 {
		return nil, nil
	}
	terms := searchTerms(value)
	if len(terms) == 0 {
		return nil, nil
	}
	all := make([]Cond, 0, len(terms))
	for _, term := range terms {
		alts := make([]Cond, 0, len(s.Search))
		for _, path := range s.Search {
			c, err := s.filter(path+"__icontains", term)
			if err != nil {
				return nil, err
			}
			alts = append(alts, c)
		}
		all = append(all, Or(alts...))
	}
	return And(all...), nil
}

// searchTerms 對應 DRF 的 search_smart_split：以空白分隔（引號內的片語保持完整），
// 沒有引號的詞再以逗號分隔。
func searchTerms(s string) []string {
	var terms []string
	for _, tok := range smartSplit(s) {
		tok = strings.Trim(tok, ",")
		if len(tok) >= 2 && (tok[0] == '"' || tok[0] == '\'') && tok[len(tok)-1] == tok[0] {
			terms = append(terms, unquote(tok))
			continue
		}
		for sub := range strings.SplitSeq(tok, ",") {
			if sub = strings.TrimSpace(sub); sub != "" {
				terms = append(terms, sub)
			}
		}
	}
	return terms
}

// smartSplit 以空白分隔字串，但引號（"、'）內的空白不分隔，對應 Django 的 smart_split。
func smartSplit(s string) []string {
	var (
		out   []string
		cur   strings.Builder
		quote rune
		esc   bool
	)
	for _, r := range s {
		switch {
		case esc:
			esc = false
			cur.WriteRune(r)
		case quote != 0 && r == '\\':
			esc = true
			cur.WriteRune(r)
		case quote != 0:
			if r == quote {
				quote = 0
			}
			cur.WriteRune(r)
		case r == '"' || r == '\'':
			quote = r
			cur.WriteRune(r)
		case unicode.IsSpace(r):
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// unquote 去掉引號並還原跳脫字元，對應 Django 的 unescape_string_literal。
func unquote(s string) string {
	q := s[:1]
	return strings.NewReplacer(`\`+q, q, `\\`, `\`).Replace(s[1 : len(s)-1])
}

// checkOrder 檢查排序路徑。經過關聯排序時，路徑上的關聯都必須是外鍵（to-one）。
func (s *Schema) checkOrder(term string) error {
	path := strings.TrimPrefix(term, "-")
	if _, _, err := s.resolve(path); err != nil {
		return err
	}
	if !s.toOnePath(path) {
		return invalid(fmt.Sprintf("Cannot order by %s: ordering across a to-many relationship is not supported.", term))
	}
	return nil
}

// toOnePath 回傳路徑是否只經過外鍵，且不停在 to-many 關聯上。
func (s *Schema) toOnePath(path string) bool {
	cur := s
	parts := strings.Split(path, "__")
	for i, name := range parts {
		f := cur.field(name)
		if i == len(parts)-1 {
			return f.Relation == nil || f.toOne()
		}
		if !f.toOne() {
			return false
		}
		cur = f.Relation.Schema
	}
	return true
}

// orderExpr 回傳排序路徑的 SQL 運算式。經過外鍵時以純量子查詢取得關聯資源的欄位；
// 經過 Relation.Embedded 時直接使用對應的運算式（Check 保證只有一組、沒有 Where，欄位也沒有關聯）。
func (s *Schema) orderExpr(b *builder, t, path string) string {
	name, rest, nested := strings.Cut(path, "__")
	f := s.field(name)
	if !nested {
		return strings.ReplaceAll(f.Column, "{t}", t)
	}
	if e := f.Relation.Embedded; len(e) > 0 {
		if len(e) > 1 || e[0].Where != "" {
			panic("query: ordering through an embedded relation needs one group without a condition")
		}
		column := f.Relation.Schema.field(rest).Column
		mapped, ok := e[0].Columns[column]
		if !ok {
			panic("query: embedded relation has no column for " + column)
		}
		return strings.ReplaceAll(mapped, "{t}", t)
	}
	r := b.alias()
	from := strings.ReplaceAll(f.Relation.From, "{r}", r)
	where := strings.NewReplacer("{r}", r, "{t}", t).Replace(f.Relation.Where)
	return "(SELECT " + f.Relation.Schema.orderExpr(b, r, rest) + " FROM " + from + " WHERE " + where + ")"
}

// orderBy 回傳 ORDER BY 子句：查詢參數的排序、Schema 的預設排序，最後以 id 確保分頁穩定。
func (q *Query) orderBy(b *builder) string {
	terms := slices.Concat(q.order, q.schema.Order)
	hasID := false
	parts := make([]string, 0, len(terms)+1)
	for _, term := range terms {
		path, desc := strings.CutPrefix(term, "-")
		if path == "pk" {
			path = "id"
		}
		if path == "id" {
			hasID = true
		}
		expr := q.schema.orderExpr(b, "t0", path)
		if desc {
			expr += " DESC"
		}
		parts = append(parts, expr)
		if hasID {
			break // id 唯一，之後的排序不會有作用
		}
	}
	if !hasID {
		parts = append(parts, q.schema.orderExpr(b, "t0", "id"))
	}
	return strings.Join(parts, ", ")
}

func (q *Query) whereClause(b *builder) string {
	return And(q.where...).build(b, "t0")
}

// Select 回傳列表查詢的 SQL 與參數。columns 是 SELECT 的欄位，以 {t} 代表資料表別名；
// limit 小於 0 表示不限制筆數。
func (q *Query) Select(columns string, limit, offset int) (string, []any) {
	b := &builder{}
	var sb strings.Builder
	table := strings.ReplaceAll(q.schema.Table, "{t}", "t0")
	if q.schema.FilterFirst > 0 && q.count >= 0 && q.count <= q.schema.FilterFirst {
		// MATERIALIZED 讓 planner 只依條件選擇掃描方式，不會依排序的索引掃描、期待提早找到一頁。
		sb.WriteString("WITH t0 AS MATERIALIZED (SELECT t0.* FROM " + table + " WHERE " + q.whereClause(b) + ") ")
		sb.WriteString("SELECT " + strings.ReplaceAll(columns, "{t}", "t0") + " FROM t0")
	} else {
		sb.WriteString("SELECT " + strings.ReplaceAll(columns, "{t}", "t0") + " FROM " + table + " WHERE " + q.whereClause(b))
	}
	sb.WriteString(" ORDER BY ")
	sb.WriteString(q.orderBy(b))
	if limit >= 0 {
		sb.WriteString(" LIMIT " + strconv.Itoa(limit))
	}
	if offset > 0 {
		sb.WriteString(" OFFSET " + strconv.Itoa(offset))
	}
	return sb.String(), b.args
}

// Count 回傳計算符合筆數的 SQL 與參數。
func (q *Query) Count() (string, []any) {
	b := &builder{}
	where := q.whereClause(b)
	return "SELECT count(*) FROM " + strings.ReplaceAll(q.schema.Table, "{t}", "t0") + " WHERE " + where, b.args
}
