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
	h := New(DefaultParams, 0)
	ok, err := h.Verify(t.Context(), "password", encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Error("reference hash does not verify")
	}
	if !h.NeedsRehash(encoded) {
		t.Error("NeedsRehash = false for different parameters")
	}
}

func TestNeedsRehash(t *testing.T) {
	ctx := t.Context()
	h := New(fast, 0)
	encoded, err := h.Hash(ctx, "x")
	if err != nil {
		t.Fatal(err)
	}
	if h.NeedsRehash(encoded) {
		t.Error("NeedsRehash = true for current parameters")
	}
	stronger := fast
	stronger.Time = 2
	if !New(stronger, 0).NeedsRehash(encoded) {
		t.Error("NeedsRehash = false after changing parameters")
	}
	if !h.NeedsRehash("pbkdf2_sha256$600000$salt$hash") {
		t.Error("NeedsRehash = false for another algorithm")
	}
}

func TestVerifyMalformed(t *testing.T) {
	h := New(fast, 0)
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
		"$argon2id$v=19$m=64,t=100,p=1$c29tZXNhbHQ$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc",
		"$argon2id$v=19$m=64,t=1,p=0$c29tZXNhbHQ$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc",
		"$argon2id$v=19$m=8,t=1,p=4$c29tZXNhbHQ$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc",
		"$argon2id$v=19$m=64,t=1,p=1$c2FsdA$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc",
		"$argon2id$v=19$m=64,t=1,p=1$c29tZXNhbHQ$aGFzaA",
		"$argon2id$v=19$m=64,t=1,p=1$c29tZXNhbHQ=$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc",
		"$argon2id$v=19$m=64,t=1,p=1$c29tZXNhbHQ$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc$",
	} {
		if _, err := h.Verify(t.Context(), "password", s); !errors.Is(err, ErrMalformed) {
			t.Errorf("Verify(%q) err = %v, want ErrMalformed", s, err)
		}
	}
}

func TestConcurrencyLimit(t *testing.T) {
	h := New(fast, 1)
	h.sem <- struct{}{} // 佔用唯一的名額
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := h.Hash(ctx, "x"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Hash err = %v, want DeadlineExceeded", err)
	}
	<-h.sem
	if _, err := h.Hash(t.Context(), "x"); err != nil {
		t.Fatal(err)
	}
}
