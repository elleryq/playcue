// Package password 以 argon2id 雜湊與驗證密碼，格式為 PHC 字串（見 ADR 0023）：
//
//	$argon2id$v=19$m=19456,t=2,p=1$<salt>$<hash>
//
// 驗證時依字串中的參數計算；參數與目前的不同時，[Hasher.NeedsRehash] 回傳 true，
// 呼叫端應在驗證成功後以明文重新雜湊。
package password

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
)

// Params 是 argon2id 的參數。
type Params struct {
	Memory  uint32 // KiB
	Time    uint32 // 迭代次數
	Threads uint8
	SaltLen uint32
	KeyLen  uint32
}

// DefaultParams 是 OWASP Password Storage Cheat Sheet 列出的第一組參數（ADR 0023）。
var DefaultParams = Params{Memory: 19 * 1024, Time: 2, Threads: 1, SaltLen: 16, KeyLen: 32}

// 驗證時接受的參數上限，避免異常的雜湊字串耗盡資源。
const (
	maxMemory  = 1 << 20 // 1 GiB
	maxTime    = 16
	maxKeyLen  = 64
	maxSaltLen = 64
	minSaltLen = 8
	minKeyLen  = 16
)

// ErrMalformed 表示雜湊字串的格式不正確或參數超出範圍。
var ErrMalformed = errors.New("malformed password hash")

const algorithm = "argon2id"

// Hasher 雜湊與驗證密碼，並限制同時進行的計算數量（每次計算配置 Params.Memory 的記憶體）。
// 可以同時在多個 goroutine 中使用。
type Hasher struct {
	params Params
	sem    chan struct{}
}

// New 以參數建立 Hasher；concurrency 是同時進行的計算數上限，小於 1 時為 GOMAXPROCS。
func New(params Params, concurrency int) *Hasher {
	if concurrency < 1 {
		concurrency = runtime.GOMAXPROCS(0)
	}
	return &Hasher{params: params, sem: make(chan struct{}, concurrency)}
}

// Default 回傳使用 DefaultParams 的 Hasher，同時計算數為 GOMAXPROCS。
func Default() *Hasher { return New(DefaultParams, 0) }

// Hash 以新的隨機 salt 雜湊密碼，回傳 PHC 字串。
func (h *Hasher) Hash(ctx context.Context, password string) (string, error) {
	salt := make([]byte, h.params.SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := h.derive(ctx, password, salt, h.params)
	if err != nil {
		return "", err
	}
	return encode(h.params, salt, key), nil
}

// Verify 回傳密碼是否符合雜湊字串。字串格式不正確時回傳 ErrMalformed。
func (h *Hasher) Verify(ctx context.Context, password, encoded string) (bool, error) {
	p, salt, key, err := decode(encoded)
	if err != nil {
		return false, err
	}
	got, err := h.derive(ctx, password, salt, p)
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(got, key) == 1, nil
}

// NeedsRehash 回傳雜湊字串是否應該以目前的參數重新雜湊：演算法不同，或參數比目前的弱
// （記憶體、迭代次數、salt 與雜湊長度都不超過目前的值，且至少一項較小）。
//
// 只看「較弱」而不是「不同」，是因為升級時新舊版本會同時執行（ADR 0020）：
// 兩邊都在參數不同時重新雜湊的話，同一個密碼會在兩組參數之間來回改寫。
// 參數有增有減時不重新雜湊；平行度不影響強度，不比較。
func (h *Hasher) NeedsRehash(encoded string) bool {
	p, _, _, err := decode(encoded)
	if err != nil {
		return true
	}
	cur := h.params
	if p.Memory > cur.Memory || p.Time > cur.Time || p.SaltLen > cur.SaltLen || p.KeyLen > cur.KeyLen {
		return false
	}
	return p.Memory < cur.Memory || p.Time < cur.Time || p.SaltLen < cur.SaltLen || p.KeyLen < cur.KeyLen
}

// derive 取得 semaphore 後計算 argon2id。
func (h *Hasher) derive(ctx context.Context, password string, salt []byte, p Params) ([]byte, error) {
	select {
	case h.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-h.sem }()
	return argon2.IDKey([]byte(password), salt, p.Time, p.Memory, p.Threads, p.KeyLen), nil
}

var b64 = base64.RawStdEncoding

func encode(p Params, salt, key []byte) string {
	return fmt.Sprintf("$%s$v=%d$m=%d,t=%d,p=%d$%s$%s",
		algorithm, argon2.Version, p.Memory, p.Time, p.Threads, b64.EncodeToString(salt), b64.EncodeToString(key))
}

// decode 解析 PHC 字串。只接受本套件產生的格式（參數依 m、t、p 的順序）。
func decode(encoded string) (Params, []byte, []byte, error) {
	var p Params
	parts := strings.Split(encoded, "$")
	// "", "argon2id", "v=19", "m=..,t=..,p=..", salt, hash
	if len(parts) != 6 || parts[0] != "" || parts[1] != algorithm || parts[2] != "v="+strconv.Itoa(argon2.Version) {
		return p, nil, nil, ErrMalformed
	}
	params := strings.Split(parts[3], ",")
	if len(params) != 3 {
		return p, nil, nil, ErrMalformed
	}
	values := make([]uint64, 3)
	for i, prefix := range []string{"m=", "t=", "p="} {
		s, ok := strings.CutPrefix(params[i], prefix)
		if !ok {
			return p, nil, nil, ErrMalformed
		}
		v, err := strconv.ParseUint(s, 10, 32)
		if err != nil {
			return p, nil, nil, ErrMalformed
		}
		values[i] = v
	}
	if values[0] == 0 || values[0] > maxMemory || values[1] == 0 || values[1] > maxTime || values[2] == 0 || values[2] > 255 {
		return p, nil, nil, ErrMalformed
	}
	salt, err := b64.Strict().DecodeString(parts[4])
	if err != nil || len(salt) < minSaltLen || len(salt) > maxSaltLen {
		return p, nil, nil, ErrMalformed
	}
	key, err := b64.Strict().DecodeString(parts[5])
	if err != nil || len(key) < minKeyLen || len(key) > maxKeyLen {
		return p, nil, nil, ErrMalformed
	}
	p = Params{
		Memory:  uint32(values[0]), //nolint:gosec // 已檢查在 maxMemory 以內
		Time:    uint32(values[1]), //nolint:gosec // 已檢查在 maxTime 以內
		Threads: uint8(values[2]),  //nolint:gosec // 已檢查在 255 以內
		SaltLen: uint32(len(salt)), //nolint:gosec // 長度已檢查在 maxSaltLen 以內
		KeyLen:  uint32(len(key)),  //nolint:gosec // 長度已檢查在 maxKeyLen 以內
	}
	// argon2 要求記憶體至少為 8 × 平行度（KiB）。
	if p.Memory < 8*uint32(p.Threads) {
		return p, nil, nil, ErrMalformed
	}
	return p, salt, key, nil
}
