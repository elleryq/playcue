package secret

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/store/storetest/migrated"
)

// testKey 回傳固定的金鑰，n 不同時金鑰不同。
func testKey(n byte) string {
	return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{n}, keySize))
}

func ring(t *testing.T, keys ...string) *Keyring {
	t.Helper()
	k, err := ParseKeys(strings.Join(keys, ","))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

var ref = Ref{Type: "credential", ID: "12", Field: "password"}

func TestParseKeys(t *testing.T) {
	for _, s := range []string{"", " \n,"} {
		if _, err := ParseKeys(s); !errors.Is(err, ErrNoKey) {
			t.Errorf("ParseKeys(%q) err = %v, want ErrNoKey", s, err)
		}
	}
	for name, s := range map[string]string{
		"not base64": "not-a-key!",
		"too short":  base64.StdEncoding.EncodeToString([]byte("short")),
		"too long":   base64.StdEncoding.EncodeToString(make([]byte, 33)),
		"second bad": testKey(1) + ",passphrase",
		"duplicate":  testKey(1) + " " + testKey(1),
	} {
		_, err := ParseKeys(s)
		if err == nil {
			t.Errorf("%s: expected error", name)
			continue
		}
		for f := range strings.FieldsFuncSeq(s, func(r rune) bool { return r == ',' || r == ' ' }) {
			if strings.Contains(err.Error(), f) {
				t.Errorf("%s: error leaks the key: %v", name, err)
			}
		}
	}
	k := ring(t, testKey(1)+"\n"+testKey(2)+" , "+testKey(3))
	if len(k.keys) != 3 || k.active != ring(t, testKey(1)).active {
		t.Errorf("keys = %d, active = %s", len(k.keys), k.active)
	}
	var log bytes.Buffer
	slog.New(slog.NewTextHandler(&log, nil)).Info("x", "keys", k)
	for _, out := range []string{fmt.Sprintf("%v %+v %#v %s", k, k, k, k), log.String()} {
		if strings.Contains(out, k.active) || strings.Contains(out, "AEAD") {
			t.Errorf("output exposes the keyring: %s", out)
		}
	}
}

func TestEncryptDecrypt(t *testing.T) {
	k := ring(t, testKey(1))
	for _, plain := range []string{"", "s3cret", "密碼\x00\n" + strings.Repeat("x", 10000)} {
		c := k.seal(ref, []byte(plain))
		if !IsCiphertext(c) || (plain != "" && strings.Contains(c, plain)) {
			t.Errorf("ciphertext = %.60s", c)
		}
		if got, err := k.Decrypt(ref, c); err != nil || string(got) != plain {
			t.Errorf("Decrypt = %.20q, %v", got, err)
		}
	}
	a, b := k.seal(ref, []byte("same")), k.seal(ref, []byte("same"))
	if a == b {
		t.Error("encrypting the same value twice gives the same ciphertext")
	}
}

// 密文只能在原本的欄位解密，修改過或格式不正確時也失敗。
func TestDecryptRejects(t *testing.T) {
	k := ring(t, testKey(1))
	c := k.seal(ref, []byte("s3cret"))
	for _, other := range []Ref{
		{Type: "setting", ID: "12", Field: "password"},
		{Type: "credential", ID: "13", Field: "password"},
		{Type: "credential", ID: "12", Field: "ssh_key"},
		{Type: "credential", ID: "1", Field: "2password"}, // 串接後相同
		{Type: "credential1", ID: "2", Field: "password"},
	} {
		if _, err := k.Decrypt(other, c); !errors.Is(err, ErrDecrypt) {
			t.Errorf("Decrypt as %+v err = %v, want ErrDecrypt", other, err)
		}
	}
	i := strings.LastIndex(c, ":") + 1
	sealed, _ := base64.StdEncoding.DecodeString(c[i:])
	sealed[len(sealed)-1] ^= 1
	for name, bad := range map[string]string{
		"modified":    c[:i] + base64.StdEncoding.EncodeToString(sealed),
		"truncated":   c[:i] + "AAAA",
		"not base64":  c[:i] + "!",
		"no key id":   prefix + "abc",
		"plaintext":   "s3cret",
		"version":     strings.Replace(c, "v1", "v2", 1),
		"placeholder": Placeholder,
		"empty":       "",
	} {
		if _, err := k.Decrypt(ref, bad); !errors.Is(err, ErrDecrypt) {
			t.Errorf("%s: err = %v, want ErrDecrypt", name, err)
		}
	}
	if _, err := ring(t, testKey(2)).Decrypt(ref, c); !errors.Is(err, ErrUnknownKey) {
		t.Errorf("other key: err = %v, want ErrUnknownKey", err)
	}
	var none *Keyring
	if _, err := none.Decrypt(ref, c); !errors.Is(err, ErrNoKey) {
		t.Errorf("nil Decrypt err = %v, want ErrNoKey", err)
	}
	if _, err := none.Encrypt(t.Context(), nil, ref, nil); !errors.Is(err, ErrNoKey) {
		t.Errorf("nil Encrypt err = %v, want ErrNoKey", err)
	}
}

func TestReencrypt(t *testing.T) {
	old := ring(t, testKey(1))
	c := old.seal(ref, []byte("s3cret"))
	both := ring(t, testKey(2), testKey(1))
	out, changed, err := both.Reencrypt(ref, c)
	if err != nil || !changed {
		t.Fatalf("Reencrypt = %v, %v", changed, err)
	}
	if got, err := ring(t, testKey(2)).Decrypt(ref, out); err != nil || string(got) != "s3cret" {
		t.Errorf("Decrypt with the new key = %q, %v", got, err)
	}
	if again, changed, err := both.Reencrypt(ref, out); err != nil || changed || again != out {
		t.Errorf("second Reencrypt changed = %v, %v", changed, err)
	}
	if _, _, err := both.Reencrypt(Ref{}, out); !errors.Is(err, ErrDecrypt) {
		t.Errorf("Reencrypt with another ref err = %v, want ErrDecrypt", err)
	}
}

func TestRegisterKeys(t *testing.T) {
	pool := migrated.NewPool(t)
	ctx := t.Context()
	k1, k12, k21, k2 := ring(t, testKey(1)), ring(t, testKey(1), testKey(2)), ring(t, testKey(2), testKey(1)), ring(t, testKey(2))
	missing := func(k *Keyring, id string) {
		t.Helper()
		err, ok := errors.AsType[*MissingKeysError](RegisterKeys(ctx, pool, k))
		if !ok || !slices.Equal(err.IDs, []string{id}) {
			t.Errorf("RegisterKeys err = %v, want missing %s", err, id)
		}
	}
	for _, k := range []*Keyring{k1, k1, k12} {
		if err := RegisterKeys(ctx, pool, k); err != nil {
			t.Fatal(err)
		}
	}
	missing(k2, k1.active) // 沒有保留舊的金鑰
	if err := RegisterKeys(ctx, pool, k21); err != nil {
		t.Fatal(err)
	}
	missing(k1, k2.active) // 還沒有更新的副本
	// 失敗時保留登記。
	errFail := errors.New("fail")
	if _, err := Rotate(ctx, pool, k21, func(context.Context, pgx.Tx) error { return errFail }); !errors.Is(err, errFail) {
		t.Errorf("Rotate err = %v, want %v", err, errFail)
	}
	missing(k2, k1.active)
	removed, err := Rotate(ctx, pool, k21, noop)
	if err != nil || !slices.Equal(removed, []string{k1.active}) {
		t.Errorf("Rotate = %v, %v", removed, err)
	}
	if err := RegisterKeys(ctx, pool, k2); err != nil {
		t.Error(err)
	}
	if err := RegisterKeys(ctx, pool, nil); !errors.Is(err, ErrNoKey) {
		t.Errorf("nil err = %v, want ErrNoKey", err)
	}
}

func noop(context.Context, pgx.Tx) error { return nil }

// Rotate 之後，還在使用舊金鑰的副本不能再加密；進行中的加密會先完成，Rotate 才開始重新加密。
func TestRotateStopsOldKey(t *testing.T) {
	pool := migrated.NewPool(t)
	ctx := t.Context()
	k12, k21 := ring(t, testKey(1), testKey(2)), ring(t, testKey(2), testKey(1))
	for _, k := range []*Keyring{k12, k21} {
		if err := RegisterKeys(ctx, pool, k); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := k12.Encrypt(ctx, tx, ref, []byte("x")); err != nil {
		t.Fatal(err)
	}
	var committed atomic.Bool
	done := make(chan error, 1)
	go func() {
		_, err := Rotate(ctx, pool, k21, func(context.Context, pgx.Tx) error {
			if !committed.Load() {
				return errors.New("re-encryption started before the write finished")
			}
			return nil
		})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("Rotate did not wait for the write: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	committed.Store(true)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	encrypt := func(k *Keyring) error {
		return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			_, err := k.Encrypt(ctx, tx, ref, []byte("x"))
			return err
		})
	}
	if err := encrypt(k12); !errors.Is(err, ErrKeyRetired) {
		t.Errorf("old key err = %v, want ErrKeyRetired", err)
	}
	if err := encrypt(k21); err != nil {
		t.Errorf("new key err = %v", err)
	}
	// 以相反的順序執行時，登記不會變成空的。
	if _, err := Rotate(ctx, pool, k12, noop); err != nil {
		t.Fatal(err)
	}
	if err := encrypt(k12); err != nil {
		t.Errorf("active key after the second rotation err = %v", err)
	}
	if err := encrypt(k21); !errors.Is(err, ErrKeyRetired) {
		t.Errorf("retired key err = %v, want ErrKeyRetired", err)
	}
}

// 以不同金鑰同時第一次啟動的副本，只有一個成功。
func TestRegisterKeysConcurrent(t *testing.T) {
	pool := migrated.NewPool(t)
	// 先建立所有連線並同時放行，否則會被建立連線的時間錯開，沒有鎖也不會重疊。
	n := int(pool.Config().MaxConns)
	conns := make([]*pgxpool.Conn, n)
	for i := range conns {
		var err error
		if conns[i], err = pool.Acquire(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range conns {
		c.Release()
	}
	begin := make(chan struct{})
	errs := make(chan error, n)
	for i := range n {
		k := ring(t, testKey(byte(i+1)))
		go func() {
			<-begin
			errs <- RegisterKeys(t.Context(), pool, k)
		}()
	}
	close(begin)
	ok := 0
	for range n {
		err := <-errs
		if err == nil {
			ok++
		} else if _, is := errors.AsType[*MissingKeysError](err); !is {
			t.Errorf("err = %v", err)
		}
	}
	if ok != 1 {
		t.Errorf("%d replicas registered different keys, want 1", ok)
	}
}
