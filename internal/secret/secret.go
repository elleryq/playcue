// Package secret 加密存放在資料庫中的機密欄位（ADR 0043）。
//
// 新增存放密文的資料表時，要把重新加密的函式加入 playcue secret reencrypt（cmd/playcue/secret.go），
// 否則更換金鑰之後會無法解密。
package secret

import (
	"context"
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
	"regexp"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/store/db"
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
	// ErrKeyRetired 表示用來加密的金鑰已經沒有登記，要以新的設定重新啟動。
	ErrKeyRetired = errors.New("encryption key has been retired; restart with the current encryption keys")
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

// Hold 在交易 tx 中確認第一把金鑰仍有登記並鎖住登記，直到交易結束。之後要鎖住存放密文的資料列、再呼叫
// Encrypt 時先呼叫它，鎖的順序才會與 Rotate 相同。金鑰已經沒有登記時回傳 ErrKeyRetired。
func (k *Keyring) Hold(ctx context.Context, tx pgx.Tx) error {
	if k == nil {
		return ErrNoKey
	}
	n, err := db.New(tx).LockEncryptionKey(ctx, k.active)
	if err != nil {
		return fmt.Errorf("lock encryption key: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrKeyRetired, k.active)
	}
	return nil
}

// Encrypt 以第一把金鑰加密 ref 的值，密文必須在同一個交易 tx 中寫入。
//
// 金鑰已經沒有登記時（這個行程的設定比 playcue secret reencrypt 舊）回傳 ErrKeyRetired，否則寫入的密文在
// 移除舊的金鑰之後無法解密。登記鎖到交易結束；要在鎖住存放密文的資料列之前呼叫（或先呼叫 Hold），
// 順序與 Rotate 相同。
func (k *Keyring) Encrypt(ctx context.Context, tx pgx.Tx, ref Ref, plaintext []byte) (string, error) {
	if err := k.Hold(ctx, tx); err != nil {
		return "", err
	}
	return k.seal(ref, plaintext), nil
}

func (k *Keyring) seal(ref Ref, plaintext []byte) string {
	sealed := k.keys[k.active].Seal(nil, nil, plaintext, ref.aad()) //nolint:gosec // nonce 由 NewGCMWithRandomNonce 隨機產生，這裡必須是空的
	return prefix + k.active + ":" + base64.StdEncoding.EncodeToString(sealed)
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

// Reencrypt 以第一把金鑰重新加密，只能在 Rotate 中使用。已經使用第一把金鑰時原樣回傳，changed 為 false；仍會確認可以解密。
func (k *Keyring) Reencrypt(ref Ref, ciphertext string) (out string, changed bool, err error) {
	plaintext, id, err := k.decrypt(ref, ciphertext)
	if err != nil {
		return "", false, err
	}
	if id == k.active {
		return ciphertext, false, nil
	}
	return k.seal(ref, plaintext), true, nil
}

var ciphertextPattern = regexp.MustCompile(`^enc:v[0-9]+:`)

// IsCiphertext 回傳 s 是否為密文的格式，包括之後的版本產生的（不確認能不能解密）。
func IsCiphertext(s string) bool { return ciphertextPattern.MatchString(s) }
