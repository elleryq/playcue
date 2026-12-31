package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/secret"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/storetest"
)

func testKey(n byte) string {
	return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{n}, 32))
}

func TestEncryptionKeysFromFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys")
	if err := os.WriteFile(path, []byte(testKey(2)+"\n"+testKey(1)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLAYCUE_ENCRYPTION_KEYS_FILE", path)
	cli, ctx := mustParse(t, "secret", "reencrypt")
	if ctx.Command() != "secret reencrypt" {
		t.Errorf("command = %q", ctx.Command())
	}
	if _, err := cli.keyring(); err != nil {
		t.Error(err)
	}
}

// 沒有金鑰，或金鑰與資料庫登記的不同時，serve 拒絕啟動。
func TestServeChecksEncryptionKeys(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	g := &Globals{DatabaseURL: storetest.NewDatabase(t)}
	if err := (&MigrateCmd{}).Run(g, logger); err != nil {
		t.Fatal(err) // migrate 不需要金鑰
	}
	serve := &ServeCmd{Role: RoleAPI, NodeName: "n", Listen: "127.0.0.1:0"}
	if err := serve.Run(g, logger); !errors.Is(err, secret.ErrNoKey) {
		t.Errorf("err = %v, want ErrNoKey", err)
	}
	g.EncryptionKeys = testKey(1)
	if err := (&SecretReencryptCmd{}).Run(g, logger); err != nil { // 登記金鑰 1
		t.Fatal(err)
	}
	g.EncryptionKeys = testKey(2)
	if _, ok := errors.AsType[*secret.MissingKeysError](serve.Run(g, logger)); !ok {
		t.Error("serve started with a key that differs from the database")
	}
}

// 失敗時保留舊金鑰的登記；成功之後只需要新的金鑰。
func TestReencrypt(t *testing.T) {
	ctx := t.Context()
	logger := slog.New(slog.DiscardHandler)
	g := &Globals{DatabaseURL: storetest.NewDatabase(t)}
	if err := (&MigrateCmd{}).Run(g, logger); err != nil {
		t.Fatal(err)
	}
	pool, err := store.Open(ctx, g.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	keyring := func(s string) *secret.Keyring {
		t.Helper()
		k, err := (&Globals{EncryptionKeys: s}).keyring()
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	reg := settings.NewDefaultRegistry()
	reg.MustRegister(settings.Definition{Key: "SECRET", Category: settings.CategorySystem, Type: settings.String, Default: "", Encrypted: true})
	k1, k21, k2 := keyring(testKey(1)), keyring(testKey(2)+","+testKey(1)), keyring(testKey(2))
	for _, k := range []*secret.Keyring{k1, k21} {
		if err := secret.RegisterKeys(ctx, pool, k); err != nil {
			t.Fatal(err)
		}
	}
	if err := settings.NewStore(reg, pool, k1, logger).Set(ctx, map[string]json.RawMessage{"SECRET": json.RawMessage(`"s3cret"`)}); err != nil {
		t.Fatal(err)
	}

	types, err := credential.New(pool, k1).ListTypes(ctx, query.New(credential.TypeSchema), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	cred, err := credential.New(pool, k1).Create(ctx, nil, credential.Credential{Name: "c", CredentialTypeID: types[0].ID}, credential.Inputs{"password": "s3cret"}, 0)
	if err != nil {
		t.Fatal(err)
	}

	// 啟動時輸入的密碼，job 還沒結束。
	var jobID int64
	if err := pool.QueryRow(ctx, "INSERT INTO unified_jobs (type, name, launch_type, status) VALUES ('job', 'j', 'manual', 'pending') RETURNING id").Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	ref := secret.Ref{Type: "job", ID: strconv.FormatInt(jobID, 10), Field: "passwords"}
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		data, err := k1.Encrypt(ctx, tx, ref, []byte("{}"))
		if err == nil {
			_, err = tx.Exec(ctx, "INSERT INTO job_passwords (job_id, data) VALUES ($1, $2)", jobID, data)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := reencrypt(ctx, pool, k2, reg, logger); err == nil {
		t.Error("reencrypt succeeded without the old key")
	}
	if _, ok := errors.AsType[*secret.MissingKeysError](secret.RegisterKeys(ctx, pool, k2)); !ok {
		t.Error("the old key was forgotten although re-encryption failed")
	}
	if err := reencrypt(ctx, pool, k21, reg, logger); err != nil {
		t.Fatal(err)
	}
	if err := secret.RegisterKeys(ctx, pool, k2); err != nil {
		t.Error(err)
	}
	if v, err := settings.NewStore(reg, pool, k2, logger).String(ctx, "SECRET"); err != nil || v != "s3cret" {
		t.Errorf("String = %q, %v", v, err)
	}
	if v, err := credential.New(pool, k2).Resolve(ctx, cred.ID, nil); err != nil || v.Get("password") != "s3cret" {
		t.Errorf("credential was not re-encrypted: %v", err)
	}
	var data string
	if err := pool.QueryRow(ctx, "SELECT data FROM job_passwords").Scan(&data); err != nil {
		t.Fatal(err)
	}
	if _, err := k2.Decrypt(ref, data); err != nil {
		t.Errorf("job passwords were not re-encrypted: %v", err)
	}
}
