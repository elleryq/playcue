package identity

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/elleryq/playcue/internal/core"
)

// 欄位長度上限，與 Django 的 User 及 AWX 的模型相同。
const (
	maxUsername = 150
	maxName     = 150 // first_name、last_name
	maxEmail    = 254
	maxResource = 512 // 組織與團隊的 name
	noLimit     = math.MaxInt
)

// Django 驗證錯誤的訊息。
const (
	msgBlank         = "This field may not be blank."
	msgInvalidUser   = "Enter a valid username. This value may contain only letters, numbers, and @/./+/-/_ characters."
	msgInvalidEmail  = "Enter a valid email address."
	msgMaxLength     = "Ensure this field has no more than %d characters."
	msgMinValue      = "Ensure this value is greater than or equal to %d."
	msgNullCharacter = "Null characters are not allowed."
)

// usernamePattern 同 Django 的 UnicodeUsernameValidator（^[\w.@+-]+\Z）：
// Python 的 \w 在 str 中是 Unicode 字母、數字與底線。
var usernamePattern = regexp.MustCompile(`^[\p{L}\p{N}_.@+-]+$`)

// NormalizeUsername 以 NFKC 正規化帳號，同 Django 的 AbstractBaseUser.normalize_username（AWX 經由
// serializer 的 full_clean 呼叫，#31），例如全形的「ａｄｍｉｎ」與「admin」是同一個帳號。identity 寫入前
// 一律正規化；API 在驗證、檢查唯一性與權限之前也先正規化，讓比較的是實際寫入的值。
//
// Django 先以原本的值驗證欄位再正規化；這裡先正規化再驗證，確保寫入的值符合規則。
func NormalizeUsername(name string) string { return norm.NFKC.String(name) }

// checkString 檢查必填、長度與 NUL 字元（PostgreSQL 的 text 不能存 NUL）。
func checkString(ve *core.ValidationError, field, value string, required bool, maxLen int) bool {
	switch {
	case strings.ContainsRune(value, 0):
		ve.AddField(field, msgNullCharacter)
	case required && value == "":
		ve.AddField(field, msgBlank)
	case utf8.RuneCountInString(value) > maxLen:
		ve.AddField(field, fmt.Sprintf(msgMaxLength, maxLen))
	default:
		return true
	}
	return false
}

// ValidateUser 以 CreateUser／UpdateUser 的規則檢查 u 的欄位（不含唯一性），回傳每個欄位的錯誤；
// 沒有錯誤時為 nil。API 層用來在寫入前得知哪些欄位本身就不合法（DRF 的欄位驗證）。
// u.Username 要先以 NormalizeUsername 正規化（寫入時也會正規化，長度等以正規化後的值計算）。
// 只回傳欄位錯誤：使用者的檢查目前沒有非欄位錯誤，之後加入時要一併調整這裡與呼叫端。
func ValidateUser(u User) map[string][]string {
	if ve, ok := errors.AsType[*core.ValidationError](validateUser(&u)); ok {
		return ve.Fields
	}
	return nil
}

func validateUser(u *User) error {
	ve := &core.ValidationError{}
	if checkString(ve, "username", u.Username, true, maxUsername) && !usernamePattern.MatchString(u.Username) {
		ve.AddField("username", msgInvalidUser)
	}
	if checkString(ve, "email", u.Email, false, maxEmail) && u.Email != "" && !validEmail(u.Email) {
		ve.AddField("email", msgInvalidEmail)
	}
	checkString(ve, "first_name", u.FirstName, false, maxName)
	checkString(ve, "last_name", u.LastName, false, maxName)
	return ve.Err()
}

// validateUserChanges 驗證 u 與目前的值 cur 不同的欄位（同 DRF 只驗證請求中有的欄位，#68）：
// 資料庫中已存的值不符合目前的規則（例如規則變嚴之前存入）時，沒有修改這個欄位的寫入不會失敗。
func validateUserChanges(cur, u *User) error {
	ve, ok := errors.AsType[*core.ValidationError](validateUser(u))
	if !ok {
		return nil
	}
	unchanged := map[string]bool{
		"username":   u.Username == cur.Username,
		"email":      u.Email == cur.Email,
		"first_name": u.FirstName == cur.FirstName,
		"last_name":  u.LastName == cur.LastName,
	}
	out := &core.ValidationError{}
	for field, msgs := range ve.Fields {
		if unchanged[field] {
			continue
		}
		for _, msg := range msgs {
			out.AddField(field, msg)
		}
	}
	return out.Err()
}

func validateOrganization(o *Organization) error {
	ve := &core.ValidationError{}
	checkString(ve, "name", o.Name, true, maxResource)
	checkString(ve, "description", o.Description, false, noLimit)
	if o.MaxHosts < 0 {
		ve.AddField("max_hosts", fmt.Sprintf(msgMinValue, 0))
	}
	return ve.Err()
}

func validateTeam(t *Team) error {
	ve := &core.ValidationError{}
	checkString(ve, "name", t.Name, true, maxResource)
	checkString(ve, "description", t.Description, false, noLimit)
	if t.OrganizationID == 0 {
		ve.AddField("organization", "This field may not be null.")
	}
	return ve.Err()
}

// invalidPK 是關聯物件不存在時的訊息，同 DRF 的 PrimaryKeyRelatedField。
func invalidPK(id int64) string {
	return fmt.Sprintf("Invalid pk \"%d\" - object does not exist.", id)
}
