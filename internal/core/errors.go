package core

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// ErrNotFound 表示物件不存在。API 層轉成 404。
var ErrNotFound = errors.New("not found")

// ActiveJob 是還沒結束的工作。
type ActiveJob struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

// ActiveJobsError 表示物件還有沒結束的工作，不能刪除。API 層轉成 409。
type ActiveJobsError struct{ Jobs []ActiveJob }

func (e *ActiveJobsError) Error() string { return "resource is being used by running jobs" }

// ValidationError 是領域規則的驗證錯誤（例如名稱格式、唯一性）。API 層轉成 400，
// 欄位錯誤以欄位名稱為 key；NonField 是不屬於特定欄位的錯誤，key 由各 API 決定
// （controller API 為 __all__，gateway API 為 non_field_errors）。
//
// 訊息沿用 Django／DRF 的英文訊息，讓 API 的錯誤與 AWX 相同。
type ValidationError struct {
	Fields   map[string][]string
	NonField []string
}

// AddField 加上一個欄位錯誤。
func (e *ValidationError) AddField(field, msg string) {
	if e.Fields == nil {
		e.Fields = map[string][]string{}
	}
	e.Fields[field] = append(e.Fields[field], msg)
}

// AddNonField 加上一個不屬於特定欄位的錯誤。
func (e *ValidationError) AddNonField(msg string) { e.NonField = append(e.NonField, msg) }

// Err 有錯誤時回傳 e，否則回傳 nil。
func (e *ValidationError) Err() error {
	if len(e.Fields) == 0 && len(e.NonField) == 0 {
		return nil
	}
	return e
}

func (e *ValidationError) Error() string {
	var b strings.Builder
	b.WriteString("validation failed")
	sep := ": "
	for _, k := range slices.Sorted(maps.Keys(e.Fields)) {
		for _, msg := range e.Fields[k] {
			fmt.Fprintf(&b, "%s%s: %s", sep, k, msg)
			sep = "; "
		}
	}
	for _, msg := range e.NonField {
		fmt.Fprintf(&b, "%s%s", sep, msg)
		sep = "; "
	}
	return b.String()
}

// FieldError 回傳只有一個欄位錯誤的 ValidationError。
func FieldError(field, msg string) *ValidationError {
	e := &ValidationError{}
	e.AddField(field, msg)
	return e
}

// NonFieldError 回傳只有一個不屬於特定欄位的錯誤的 ValidationError。
func NonFieldError(msg string) *ValidationError {
	e := &ValidationError{}
	e.AddNonField(msg)
	return e
}

// JobsActive 回傳工作 jobs（查詢 id 與 type 的結果）還沒結束的錯誤。
func JobsActive[T ~struct {
	ID   int64
	Type string
}](jobs []T) *ActiveJobsError {
	e := &ActiveJobsError{}
	for _, j := range jobs {
		e.Jobs = append(e.Jobs, ActiveJob(j))
	}
	return e
}
