// Package secret 加密存放在資料庫中的機密欄位（ADR 0043）。
//
// 新增存放密文的資料表時，要把重新加密的函式加入 playcue secret reencrypt（cmd/playcue/secret.go），
// 否則更換金鑰之後會無法解密。
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"unicode"
)

// Placeholder 是 API 輸出機密欄位時的值；寫入這個值表示不變（同 AWX）。
const Placeholder = "$encrypted$"

const (
	version = "v1"
	prefix  = "enc:" + version + ":"
	keySize = 32 // AES-256
)

var (
	// ErrNoKey 表示沒有設定金鑰。
	ErrNoKey = errors.New("no encryption key is configured")
	// ErrUnknownKey 表示密文的金鑰不在設定中。
	ErrUnknownKey = errors.New("encryption key is not configured")
	// ErrDecrypt 表示密文的格式不正確、被修改過，或不屬於這個欄位。
	ErrDecrypt = errors.New("cannot decrypt value")
)

// Ref 是密文所屬的欄位。解密時必須與加密時相同，密文因此不能搬到其他欄位使用。
type Ref struct {
	Type  string // 物件類型，例如 "credential"
	ID    string // 物件的 id
	Field string // 欄位名稱
}

// aad 是綁定在密文上的資料。各部分以長度開頭，不會因為串接而混淆。
func (r Ref) aad() []byte {
	var b []byte
	for _, s := range []string{version, r.Type, r.ID, r.Field} {
		b = binary.BigEndian.AppendUint32(b, uint32(len(s))) //nolint:gosec // 名稱與 id 的長度不會超過 uint32
		b = append(b, s...)
	}
	return b
}

// Keyring 保存加密用的金鑰，可以同時被多個 goroutine 使用。
//
// nil 表示沒有設定金鑰：加密與解密都回傳 ErrNoKey。
type Keyring struct {
	active string // 用來加密的金鑰
	keys   map[string]cipher.AEAD
}

// ParseKeys 解析設定中的金鑰：以空白、換行或逗號分隔，每把是 base64 編碼的 32 位元組。第一把用來加密，
// 其他的只用來解密。沒有任何金鑰時回傳 ErrNoKey。錯誤訊息不包含金鑰的內容。
func ParseKeys(s string) (*Keyring, error) {
	fields := strings.FieldsFunc(s, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
	if len(fields) == 0 {
		return nil, ErrNoKey
	}
	k := &Keyring{keys: make(map[string]cipher.AEAD, len(fields))}
	for i, f := range fields {
		key, err := base64.StdEncoding.DecodeString(f)
		if err != nil || len(key) != keySize {
			return nil, fmt.Errorf("encryption key %d must be %d random bytes encoded as base64", i+1, keySize)
		}
		id := keyID(key)
		if _, dup := k.keys[id]; dup {
			return nil, fmt.Errorf("encryption key %d is listed more than once", i+1)
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		if k.keys[id], err = cipher.NewGCMWithRandomNonce(block); err != nil {
			return nil, err
		}
		if i == 0 {
			k.active = id
		}
	}
	return k, nil
}

// keyID 回傳金鑰的識別，不會洩漏金鑰。
func keyID(key []byte) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("playcue encryption key id"))
	return hex.EncodeToString(m.Sum(nil)[:8])
}

// String 不輸出金鑰。
func (k *Keyring) String() string { return "secret.Keyring" }

// GoString 不輸出金鑰。
func (k *Keyring) GoString() string { return k.String() }

// LogValue 不輸出金鑰。
func (k *Keyring) LogValue() slog.Value { return slog.StringValue(k.String()) }

// Encrypt 以第一把金鑰加密 ref 的值。
func (k *Keyring) Encrypt(ref Ref, plaintext []byte) (string, error) {
	if k == nil {
		return "", ErrNoKey
	}
	sealed := k.keys[k.active].Seal(nil, nil, plaintext, ref.aad()) //nolint:gosec // nonce 由 NewGCMWithRandomNonce 隨機產生，這裡必須是空的
	return prefix + k.active + ":" + base64.StdEncoding.EncodeToString(sealed), nil
}

// Decrypt 解密 ref 的值。
func (k *Keyring) Decrypt(ref Ref, ciphertext string) ([]byte, error) {
	plaintext, _, err := k.decrypt(ref, ciphertext)
	return plaintext, err
}

func (k *Keyring) decrypt(ref Ref, ciphertext string) (plaintext []byte, id string, err error) {
	if k == nil {
		return nil, "", ErrNoKey
	}
	rest, ok := strings.CutPrefix(ciphertext, prefix)
	id, encoded, ok2 := strings.Cut(rest, ":")
	if !ok || !ok2 {
		return nil, "", ErrDecrypt
	}
	aead, ok := k.keys[id]
	if !ok {
		return nil, "", fmt.Errorf("%w: %s", ErrUnknownKey, id)
	}
	sealed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, "", ErrDecrypt
	}
	if plaintext, err = aead.Open(nil, nil, sealed, ref.aad()); err != nil {
		return nil, "", ErrDecrypt
	}
	return plaintext, id, nil
}

// Reencrypt 以第一把金鑰重新加密。已經使用第一把金鑰時原樣回傳，changed 為 false；仍會確認可以解密。
func (k *Keyring) Reencrypt(ref Ref, ciphertext string) (out string, changed bool, err error) {
	plaintext, id, err := k.decrypt(ref, ciphertext)
	if err != nil {
		return "", false, err
	}
	if id == k.active {
		return ciphertext, false, nil
	}
	out, err = k.Encrypt(ref, plaintext)
	return out, err == nil, err
}

// IsCiphertext 回傳 s 是否為這個套件產生的密文格式（不確認能不能解密）。
func IsCiphertext(s string) bool { return strings.HasPrefix(s, prefix) }
