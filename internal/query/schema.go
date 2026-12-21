package query

import "fmt"

// Type 是欄位在篩選時的型別，決定查詢參數的值如何轉換。
type Type int

// 欄位型別，對應 Django 的欄位類別。
const (
	String Type = iota + 1 // CharField、TextField
	Int                    // IntegerField、AutoField
	Bool                   // BooleanField
	Time                   // DateTimeField
	Ref                    // ForeignKey：值是關聯物件的 id，可以是 null／none
)

// Schema 描述一種資源可以篩選、搜尋與排序的欄位，也就是欄位白名單。
//
// 每個 Schema 都必須有名為 id 的 Int 欄位；查詢參數中的 pk 等同 id。
type Schema struct {
	// Model 是錯誤訊息中的模型名稱，例如 "Organization"（Django 的 object_name）。
	Model string
	// Type 是 API 物件的 type，例如 "organization"，給 ?type= 使用。
	Type string
	// Table 是 FROM 子句，以 {t} 代表別名，例如 "organizations {t}"。
	Table string
	// Fields 是可以篩選與排序的欄位。
	Fields []Field
	// Search 是 ?search= 比對的欄位路徑，對應 AWX 的 search_fields。
	Search []string
	// Order 是預設排序，格式同 order_by（例如 "name"、"-created"）。
	Order []string
	// FilterFirst 大於 0 時，已知符合的筆數（Query.SetCount）不超過它的列表查詢，先取出符合的資料列再排序。
	// 給資料量大、可見範圍或篩選常只符合少數資料列的資源：planner 估計的筆數偏高時，會依排序的索引掃描整個
	// 資料表再逐筆過濾。Table 必須是單一資料表。
	FilterFirst int64
}

// Field 是 Schema 中的一個欄位。
type Field struct {
	// Name 是 API 上的欄位名稱，也是查詢參數中使用的名稱。
	Name string
	// Column 是 SQL 運算式，以 {t} 代表資料表別名，例如 "{t}.name"。
	// to-many 關聯沒有本地欄位，Column 為空字串。
	Column string
	// Type 決定查詢參數的值如何轉換。to-many 關聯不需要設定。
	Type Type
	// Relation 不是 nil 時，可以用 name__欄位 走到關聯的資源，例如 organization__name。
	Relation *Relation
	// Private 的欄位（例如密碼）不可篩選或排序，使用時回 403。
	Private bool
}

// Relation 描述從一個資源走到關聯資源的方式。
//
// 篩選關聯資源的欄位時，組成
//
//	EXISTS (SELECT 1 FROM <From> WHERE <Where> AND <條件>)
//
// 其中 From 與 Where 的 {r} 換成關聯資源的別名、{t} 換成目前資源的別名。
// 例如 team 的 organization：
//
//	From:  "organizations {r}"
//	Where: "{r}.id = {t}.organization_id"
//
// 經過中介表的 to-many 關聯，可以在 From 中以 {r} 開頭的名稱為中介表命名
// （例如 "{r}m"），組 SQL 時同樣會被換成唯一的別名。
type Relation struct {
	// Schema 是關聯資源的 Schema。互相關聯的 Schema（例如 users 與 teams）
	// 宣告成套件層級的變數時會形成初始化循環，可以先以 new(Schema) 宣告，
	// 再於 init 中填入內容。
	Schema *Schema
	From   string
	Where  string
	// Embedded 不是空的時候，關聯資源是目前資料列中的幾組欄位（例如稽核紀錄的物件與關聯物件），
	// 不使用 From 與 Where。條件套用在每一組上、以 OR 連接，與 EXISTS 走到任一組的結果相同，
	// 但條件直接比較目前資料列的欄位，可以使用它們的索引。Schema 的欄位不可再有關聯。
	//
	// 只有一組、而且它的 Where 是空字串時，欄位可以有 Column（例如稽核紀錄的操作者，ADR 0035），與外鍵相同：
	// 可以直接比較 id，也可以依它與關聯資源的欄位排序（排序時直接使用對應的運算式）。
	Embedded []Embedded
}

// Embedded 是目前資料列中當作關聯資源的一組欄位。
type Embedded struct {
	// Where 是這一組存在的條件，以 {t} 代表目前資源的別名，例如 "{t}.object_type = 'team'"；
	// 空字串表示一定存在。
	Where string
	// Columns 把關聯資源 Schema 中每個欄位的 Column 對應到目前資料列的運算式，例如
	// "{t}.name" → "{t}.object_name"，兩邊的 {t} 分別是關聯資源與目前資源。
	Columns map[string]string
}

// Check 檢查 Schema 與它走得到的關聯是否宣告正確，給註冊端點時使用；目前檢查 Relation.Embedded：欄位有
// Column 時只能有一組且沒有 Where，關聯資源的欄位不可再有關聯，每個欄位的 Column 在每一組都有對應。
func (s *Schema) Check() error { return s.check(map[*Schema]bool{}) }

func (s *Schema) check(seen map[*Schema]bool) error {
	if seen[s] {
		return nil
	}
	seen[s] = true
	for _, f := range s.Fields {
		rel := f.Relation
		if rel == nil {
			continue
		}
		if len(rel.Embedded) == 0 {
			if err := rel.Schema.check(seen); err != nil {
				return err
			}
			continue
		}
		// 有 Column 時以它比較與排序，不看 Where，所以只能有一組且一定存在。
		if f.Column != "" && (len(rel.Embedded) > 1 || rel.Embedded[0].Where != "") {
			return fmt.Errorf("query: %s.%s: an embedded relation with a column must have one group without a condition", s.Model, f.Name)
		}
		for _, rf := range rel.Schema.Fields {
			if rf.Relation != nil {
				return fmt.Errorf("query: %s.%s: relation %s inside an embedded relation", s.Model, f.Name, rf.Name)
			}
			for _, e := range rel.Embedded {
				if _, ok := e.Columns[rf.Column]; !ok {
					return fmt.Errorf("query: %s.%s: no column for %s", s.Model, f.Name, rf.Column)
				}
			}
		}
	}
	return nil
}

// field 依名稱找欄位；pk 等同 id。
func (s *Schema) field(name string) *Field {
	if name == "pk" {
		name = "id"
	}
	for i := range s.Fields {
		if s.Fields[i].Name == name {
			return &s.Fields[i]
		}
	}
	return nil
}

// toOne 表示這個欄位是有本地欄位的關聯（外鍵），可以直接比較 id，也可以用來排序。
func (f *Field) toOne() bool { return f.Relation != nil && f.Column != "" }
