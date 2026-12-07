package query

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Error 是查詢參數不正確的錯誤，API 層依 Forbidden 回 403 或 400，
// 回應內容為 {"detail": Detail}。
type Error struct {
	// Forbidden 表示查詢使用了不允許的欄位（DRF 的 PermissionDenied）；
	// 否則是格式錯誤（DRF 的 ParseError）。
	Forbidden bool
	Detail    string
}

func (e *Error) Error() string { return e.Detail }

func invalid(detail string) error   { return &Error{Detail: detail} }
func forbidden(detail string) error { return &Error{Forbidden: true, Detail: detail} }

// AsError 回傳 err 中的 *Error。
func AsError(err error) (*Error, bool) {
	var e *Error
	ok := errors.As(err, &e)
	return e, ok
}

// validationError 是 Django 的 ValidationError 經 ParseError 包裝後的 detail：
// 訊息清單的 JSON（json.dumps(e.messages, ensure_ascii=False)）。
func validationError(msg string) error {
	return invalid(`["` + strings.ReplaceAll(msg, `"`, `\"`) + `"]`)
}

// parseBool 對應 django-ansible-base 的 to_python_boolean。
func parseBool(s string) (bool, error) {
	switch strings.ToLower(s) {
	case "true", "1", "t":
		return true, nil
	case "false", "0", "f":
		return false, nil
	}
	return false, invalid(fmt.Sprintf("Unable to convert %q to boolean", s))
}

// timeLayouts 是 Django parse_datetime／parse_date 接受的格式。
// 沒有時區的時間視為 UTC（AWX 的 TIME_ZONE）。
var timeLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04Z07:00",
	"2006-01-02T15:04",
	"2006-01-02 15:04Z07:00",
	"2006-01-02 15:04",
	"2006-01-02",
}

func parseTime(s string) (time.Time, error) {
	for _, layout := range timeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, validationError(fmt.Sprintf("“%s” value has an invalid format. It must be in YYYY-MM-DD HH:MM[:ss[.uuuuuu]][TZ] format.", s))
}

// convert 依欄位型別轉換一個值，對應 FieldLookupBackend.value_to_python_for_field。
func convert(f *Field, s string) (any, error) {
	switch f.Type {
	case Int:
		n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil {
			return nil, validationError(fmt.Sprintf("“%s” value must be an integer.", s))
		}
		return n, nil
	case Bool:
		return parseBool(s)
	case Time:
		return parseTime(s)
	case Ref:
		switch strings.ToLower(s) {
		case "none", "null":
			return nil, nil
		}
		n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil {
			return nil, invalid(fmt.Sprintf("Invalid %s id: %s", f.Name, s))
		}
		return n, nil
	default:
		return s, nil
	}
}

// convertLookup 依 lookup 轉換查詢參數的值，對應 FieldLookupBackend.value_to_python。
func convertLookup(f *Field, lookup, s string) (any, error) {
	switch lookup {
	case "isnull":
		return parseBool(s)
	case "in":
		if s == "" {
			return nil, invalid("cannot provide empty value for __in")
		}
		return convertList(f, strings.Split(s, ","))
	case "regex", "iregex":
		// 正規表示式的語法錯誤由 PostgreSQL 回報（store 把它轉成 *Error）。
		return s, nil
	case "iexact":
		if f.Type != String {
			return nil, invalid(fmt.Sprintf("%s is not a text field and cannot be filtered by case-insensitive search", f.Name))
		}
		return s, nil
	case "contains", "icontains", "startswith", "istartswith", "endswith", "iendswith":
		if f.Type == Time {
			// 時間欄位以文字比對，不轉換成時間。
			return s, nil
		}
	}
	return convert(f, s)
}

// convertList 轉換 __in 的值，產生 pgx 可以直接當作陣列參數的 slice。
// 與 Django 相同，null 會被忽略。
func convertList(f *Field, items []string) (any, error) {
	switch f.Type {
	case Int, Ref:
		out := make([]int64, 0, len(items))
		for _, it := range items {
			v, err := convert(f, it)
			if err != nil {
				return nil, err
			}
			if v != nil {
				out = append(out, v.(int64))
			}
		}
		return out, nil
	case Bool:
		out := make([]bool, 0, len(items))
		for _, it := range items {
			v, err := parseBool(it)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case Time:
		out := make([]time.Time, 0, len(items))
		for _, it := range items {
			v, err := parseTime(it)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	default:
		return items, nil
	}
}
