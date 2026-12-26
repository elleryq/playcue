package settings

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/secret"
	"github.com/elleryq/playcue/internal/store/storetest/migrated"
)

func testKeys(t *testing.T, ns ...byte) *secret.Keyring {
	t.Helper()
	var keys []string
	for _, n := range ns {
		keys = append(keys, base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{n}, 32)))
	}
	k, err := secret.ParseKeys(strings.Join(keys, ","))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func encryptedRegistry(t *testing.T) *Registry {
	t.Helper()
	r := newTestRegistry(t)
	r.MustRegister(
		Definition{Key: "BIND_PASSWORD", Category: "system", Type: String, Default: "", Encrypted: true},
		Definition{Key: "OTHER_PASSWORD", Category: "system", Type: String, Default: nil, AllowNull: true, Encrypted: true},
	)
	return r
}

func stored(t *testing.T, pool *pgxpool.Pool, key string) (v string) {
	t.Helper()
	if err := pool.QueryRow(t.Context(), "SELECT value::text FROM settings WHERE key = $1", key).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func listed(t *testing.T, s *Store, key string) Value {
	t.Helper()
	values, err := s.List(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range values {
		if v.Key == key {
			return v
		}
	}
	t.Fatalf("%s is not listed", key)
	return Value{}
}

func TestEncryptedSetting(t *testing.T) {
	pool := migrated.NewPool(t)
	ctx := t.Context()
	var log bytes.Buffer
	s := NewStore(encryptedRegistry(t), pool, testKeys(t, 1), slog.New(slog.NewTextHandler(&log, nil)))
	set := func(key, value string) {
		t.Helper()
		if err := s.Set(ctx, map[string]json.RawMessage{key: raw(value)}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(want string) {
		t.Helper()
		if v, err := s.String(ctx, "BIND_PASSWORD"); err != nil || v != want {
			t.Errorf("String = %q, %v; want %q", v, err, want)
		}
	}

	get("")
	if v := listed(t, s, "BIND_PASSWORD"); v.Value != "" || !v.IsDefault() {
		t.Errorf("default = %+v", v)
	}
	// 沒有修改過時寫入 $encrypted$：不變。
	set("BIND_PASSWORD", `"$encrypted$"`)
	get("")

	set("BIND_PASSWORD", `"s3cret"`)
	get("s3cret")
	cipher := stored(t, pool, "BIND_PASSWORD")
	if strings.Contains(cipher, "s3cret") || !strings.HasPrefix(cipher, `"enc:v1:`) {
		t.Errorf("stored = %s", cipher)
	}
	if v := listed(t, s, "BIND_PASSWORD"); v.Value != secret.Placeholder || v.IsDefault() {
		t.Errorf("listed = %+v", v)
	}
	set("BIND_PASSWORD", `"$encrypted$"`)
	if got := stored(t, pool, "BIND_PASSWORD"); got != cipher {
		t.Error("$encrypted$ changed the stored value")
	}

	// 沒有值時不加密。
	set("OTHER_PASSWORD", `null`)
	if v := listed(t, s, "OTHER_PASSWORD"); v.Value != nil || v.IsDefault() {
		t.Errorf("listed null = %+v", v)
	}
	set("OTHER_PASSWORD", `""`)
	if v := listed(t, s, "OTHER_PASSWORD"); v.Value != "" {
		t.Errorf("listed empty = %+v", v)
	}

	// 密文搬到其他設定、明文、沒有金鑰：回傳錯誤，不改用預設值。
	if _, err := pool.Exec(ctx, "UPDATE settings SET value = $1::jsonb WHERE key = 'OTHER_PASSWORD'", cipher); err != nil {
		t.Fatal(err)
	}
	if _, err := s.String(ctx, "OTHER_PASSWORD"); !errors.Is(err, secret.ErrDecrypt) {
		t.Errorf("moved ciphertext err = %v, want ErrDecrypt", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE settings SET value = '"plain-s3cret"' WHERE key = 'OTHER_PASSWORD'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.String(ctx, "OTHER_PASSWORD"); !errors.Is(err, secret.ErrDecrypt) || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("plaintext err = %v, want ErrDecrypt without the value", err)
	}
	if v := listed(t, s, "OTHER_PASSWORD"); v.Value != secret.Placeholder {
		t.Errorf("listed plaintext = %+v", v)
	}
	none := NewStore(encryptedRegistry(t), pool, nil, slog.New(slog.DiscardHandler))
	if _, err := none.String(ctx, "BIND_PASSWORD"); !errors.Is(err, secret.ErrNoKey) {
		t.Errorf("Get without keys err = %v, want ErrNoKey", err)
	}
	if err := none.Set(ctx, map[string]json.RawMessage{"BIND_PASSWORD": raw(`"x"`)}); !errors.Is(err, secret.ErrNoKey) {
		t.Errorf("Set without keys err = %v, want ErrNoKey", err)
	}
	get("s3cret")
	if strings.Contains(log.String(), "s3cret") {
		t.Errorf("log leaks the value: %s", log.String())
	}
}

func TestReencryptSettings(t *testing.T) {
	pool := migrated.NewPool(t)
	ctx := t.Context()
	logger := slog.New(slog.DiscardHandler)
	old := NewStore(encryptedRegistry(t), pool, testKeys(t, 1), logger)
	// LOG_AGGREGATOR_LEVEL 等沒有加密的設定不受影響，即使內容像密文。
	if err := old.Set(ctx, map[string]json.RawMessage{
		"BIND_PASSWORD": raw(`"s3cret"`), "OTHER_PASSWORD": raw(`""`), "TOWER_URL_BASE": raw(`"enc:v1:x:y"`),
	}); err != nil {
		t.Fatal(err)
	}
	var before, after string
	const modified = "SELECT modified::text FROM settings WHERE key = 'BIND_PASSWORD'"
	if err := pool.QueryRow(ctx, modified).Scan(&before); err != nil {
		t.Fatal(err)
	}

	// 目前的版本沒有註冊的設定（newTestRegistry 沒有 BIND_PASSWORD）也要重新加密。
	both := NewStore(newTestRegistry(t), pool, testKeys(t, 2, 1), logger)
	for _, want := range []int{1, 0} {
		if n, err := both.Reencrypt(ctx); err != nil || n != want {
			t.Errorf("Reencrypt = %d, %v; want %d", n, err, want)
		}
	}
	if err := pool.QueryRow(ctx, modified).Scan(&after); err != nil || after != before {
		t.Errorf("modified = %s, %v; want %s", after, err, before)
	}
	newOnly := NewStore(encryptedRegistry(t), pool, testKeys(t, 2), logger)
	if v, err := newOnly.String(ctx, "BIND_PASSWORD"); err != nil || v != "s3cret" {
		t.Errorf("String with the new key = %q, %v", v, err)
	}
	if v, err := newOnly.String(ctx, "TOWER_URL_BASE"); err != nil || v != "enc:v1:x:y" {
		t.Errorf("unencrypted setting = %q, %v", v, err)
	}
	if _, err := old.Reencrypt(ctx); !errors.Is(err, secret.ErrUnknownKey) {
		t.Errorf("Reencrypt without the key err = %v, want ErrUnknownKey", err)
	}
}

func TestRegisterRejectsInvalidEncrypted(t *testing.T) {
	for name, d := range map[string]Definition{
		"not a string": {Key: "X", Category: "jobs", Type: Int, Default: 0, Encrypted: true},
		"choices":      {Key: "X", Category: "jobs", Type: String, Default: "", Choices: []string{""}, Encrypted: true},
		"default":      {Key: "X", Category: "jobs", Type: String, Default: "changeme", Encrypted: true},
	} {
		if err := newTestRegistry(t).Register(d); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}
