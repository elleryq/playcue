package password

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// fast 是測試用的小參數，避免測試太慢。
var fast = Params{Memory: 64, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}

func TestHashAndVerify(t *testing.T) {
	ctx := t.Context()
	h := New(fast, 0)
	encoded, err := h.Hash(ctx, "s3cret")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(encoded, "$argon2id$v=19$m=64,t=1,p=1$") {
		t.Errorf("encoded = %q", encoded)
	}
	if strings.Contains(encoded, "s3cret") {
		t.Error("hash contains the password")
	}
	for _, tt := range []struct {
		password string
		want     bool
	}{{"s3cret", true}, {"S3cret", false}, {"", false}, {"s3cret ", false}} {
		ok, err := h.Verify(ctx, tt.password, encoded)
		if err != nil {
			t.Fatal(err)
		}
		if ok != tt.want {
			t.Errorf("Verify(%q) = %v, want %v", tt.password, ok, tt.want)
		}
	}

	again, err := h.Hash(ctx, "s3cret")
	if err != nil {
		t.Fatal(err)
	}
	if again == encoded {
		t.Error("two hashes of the same password are identical; salt is not random")
	}
}

// 以 argon2-cffi（包裝 argon2 參考實作 libargon2）產生的雜湊：
//
//	hash_secret(b"password", b"somesalt", time_cost=2, memory_cost=65536,
//	            parallelism=4, hash_len=32, type=Type.ID)
func TestVerifyReferenceVector(t *testing.T) {
	const encoded = "$argon2id$v=19$m=65536,t=2,p=4$c29tZXNhbHQ$GpZ3sK/oH9p7VIiV56G/64Zo/8GaUw434IimaPqxwCo"
	h := New(DefaultParams(), 0)
	ok, err := h.Verify(t.Context(), "password", encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Error("reference hash does not verify")
	}
	// 參考向量的記憶體比 DefaultParams 大，不降回目前的參數。
	if h.NeedsRehash(encoded) {
		t.Error("NeedsRehash = true for stronger parameters")
	}
}

func TestNeedsRehash(t *testing.T) {
	encoded, err := New(fast, 0).Hash(t.Context(), "x")
	if err != nil {
		t.Fatal(err)
	}
	with := func(f func(*Params)) *Hasher {
		p := fast
		f(&p)
		return New(p, 0)
	}
	tests := []struct {
		name string
		h    *Hasher
		want bool
	}{
		{"same", New(fast, 0), false},
		{"more time", with(func(p *Params) { p.Time = 2 }), true},
		{"more memory", with(func(p *Params) { p.Memory = 128 }), true},
		{"longer key", with(func(p *Params) { p.KeyLen = 64 }), true},
		{"longer salt", with(func(p *Params) { p.SaltLen = 32 }), true},
		{"more threads only", with(func(p *Params) { p.Threads = 2 }), false},
		// 目前的參數較弱（例如升級期間的舊版本）：不降回去。
		{"less memory", with(func(p *Params) { p.Memory = 32 }), false},
		// 有增有減：不重新雜湊，避免兩個版本來回改寫。
		{"mixed", with(func(p *Params) { p.Time = 2; p.Memory = 32 }), false},
	}
	for _, tt := range tests {
		if got := tt.h.NeedsRehash(encoded); got != tt.want {
			t.Errorf("%s: NeedsRehash = %v, want %v", tt.name, got, tt.want)
		}
	}
	if !New(fast, 0).NeedsRehash("pbkdf2_sha256$600000$salt$hash") {
		t.Error("NeedsRehash = false for another algorithm")
	}
}

func TestVerifyMalformed(t *testing.T) {
	h := New(fast, 0)
	const salt, key = "c29tZXNhbHQ", "CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc"
	tooLong := b64.EncodeToString(make([]byte, maxSaltLen+1)) // maxKeyLen 也是 64
	for _, s := range []string{
		"",
		"plain",
		"pbkdf2_sha256$600000$c2FsdA$aGFzaA",
		"$argon2i$v=19$m=64,t=1,p=1$c29tZXNhbHQ$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc",
		"$argon2id$v=16$m=64,t=1,p=1$c29tZXNhbHQ$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc",
		"$argon2id$v=19$t=1,m=64,p=1$c29tZXNhbHQ$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc",
		"$argon2id$v=19$m=64,t=1$c29tZXNhbHQ$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc",
		"$argon2id$v=19$m=0,t=1,p=1$c29tZXNhbHQ$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc",
		"$argon2id$v=19$m=4194304,t=1,p=1$c29tZXNhbHQ$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc",
		"$argon2id$v=19$m=64,t=0,p=1$c29tZXNhbHQ$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc",
		"$argon2id$v=19$m=64,t=100,p=1$c29tZXNhbHQ$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc",
		"$argon2id$v=19$m=1024,t=1,p=17$c29tZXNhbHQ$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc",
		"$argon2id$v=19$m=64,t=1,p=0$c29tZXNhbHQ$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc",
		"$argon2id$v=19$m=8,t=1,p=4$c29tZXNhbHQ$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc",
		"$argon2id$v=19$m=64,t=1,p=1$c2FsdA$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc",
		"$argon2id$v=19$m=64,t=1,p=1$c29tZXNhbHQ$aGFzaA",
		"$argon2id$v=19$m=64,t=1,p=1$$" + key,
		"$argon2id$v=19$m=64,t=1,p=1$" + salt + "$",
		"$argon2id$v=19$m=64,t=1,p=1$" + tooLong + "$" + key,
		"$argon2id$v=19$m=64,t=1,p=1$" + salt + "$" + tooLong,
		"$argon2id$v=19$m=64,t=1,p=1$c29tZXNhbHQ=$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc",
		"$argon2id$v=19$m=64,t=1,p=1$c29tZXNhbHQ$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc$",
	} {
		if _, err := h.Verify(t.Context(), "password", s); !errors.Is(err, ErrMalformed) {
			t.Errorf("Verify(%q) err = %v, want ErrMalformed", s, err)
		}
	}
}

func TestConcurrencyLimit(t *testing.T) {
	h := New(fast, 2)
	// 佔滿兩個名額（以目前的參數計算）。
	if err := h.sem.Acquire(t.Context(), h.weight(fast)*2); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := h.Hash(ctx, "x"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Hash err = %v, want DeadlineExceeded", err)
	}
	h.sem.Release(h.weight(fast) * 2)
	if _, err := h.Hash(t.Context(), "x"); err != nil {
		t.Fatal(err)
	}
}

// 字串中的參數用到較多記憶體時，佔用較多的名額；超過總量時單獨進行，不會一直等待。
func TestWeightByMemory(t *testing.T) {
	h := New(fast, 2) // 總量 128 KiB
	if got := h.weight(fast); got != 64 {
		t.Errorf("weight(current) = %d, want 64", got)
	}
	big := fast
	big.Memory = 1024
	if got := h.weight(big); got != 128 {
		t.Errorf("weight(larger than capacity) = %d, want 128 (capacity)", got)
	}
	encoded, err := New(big, 0).Hash(t.Context(), "x")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if ok, err := h.Verify(ctx, "x", encoded); err != nil || !ok {
		t.Errorf("Verify with larger memory = %v, %v", ok, err)
	}
}

// 參數超出驗證時接受的範圍是程式錯誤：New 會 panic，而不是產生驗證不過的雜湊。
func TestNewRejectsInvalidParams(t *testing.T) {
	for name, modify := range map[string]func(*Params){
		"zero memory":            func(p *Params) { p.Memory = 0 },
		"memory too large":       func(p *Params) { p.Memory = maxMemory + 1 },
		"zero time":              func(p *Params) { p.Time = 0 },
		"time too large":         func(p *Params) { p.Time = maxTime + 1 },
		"zero threads":           func(p *Params) { p.Threads = 0 },
		"threads too large":      func(p *Params) { p.Threads = maxThreads + 1 },
		"salt too short":         func(p *Params) { p.SaltLen = minSaltLen - 1 },
		"salt too long":          func(p *Params) { p.SaltLen = maxSaltLen + 1 },
		"key too short":          func(p *Params) { p.KeyLen = minKeyLen - 1 },
		"key too long":           func(p *Params) { p.KeyLen = maxKeyLen + 1 },
		"memory below 8×threads": func(p *Params) { p.Threads = 16; p.Memory = 127 },
	} {
		t.Run(name, func(t *testing.T) {
			p := fast
			modify(&p)
			defer func() {
				if recover() == nil {
					t.Errorf("New(%+v) did not panic", p)
				}
			}()
			New(p, 0)
		})
	}
}

// New 接受的參數產生的雜湊都能通過 decode（兩者共用 validate）。
func TestHashDecodes(t *testing.T) {
	for name, p := range map[string]Params{
		"default": DefaultParams(),
		"fast":    fast,
		"minimum": {Memory: 8, Time: 1, Threads: 1, SaltLen: minSaltLen, KeyLen: minKeyLen},
	} {
		t.Run(name, func(t *testing.T) {
			encoded, err := New(p, 0).Hash(t.Context(), "x")
			if err != nil {
				t.Fatal(err)
			}
			got, _, _, err := decode(encoded)
			if err != nil {
				t.Fatalf("decode(%q) = %v", encoded, err)
			}
			if got != p {
				t.Errorf("decode params = %+v, want %+v", got, p)
			}
		})
	}
}

// Placeholder 產生的字串以目前的參數解析成功，不對應任何密碼，也不需要重新雜湊。
func TestPlaceholder(t *testing.T) {
	h := New(fast, 0)
	a, b := h.Placeholder(), h.Placeholder()
	if a == b {
		t.Error("Placeholder returned the same string twice")
	}
	p, _, _, err := decode(a)
	if err != nil {
		t.Fatal(err)
	}
	if p != fast {
		t.Errorf("params = %+v, want %+v", p, fast)
	}
	if ok, err := h.Verify(t.Context(), "", a); err != nil || ok {
		t.Errorf("Verify = %v, %v; want false, nil", ok, err)
	}
	if h.NeedsRehash(a) {
		t.Error("NeedsRehash = true")
	}
	// 不取得名額：名額全部被佔住時也能產生。
	if err := h.sem.Acquire(t.Context(), h.capacity); err != nil {
		t.Fatal(err)
	}
	defer h.sem.Release(h.capacity)
	_ = h.Placeholder()
}
