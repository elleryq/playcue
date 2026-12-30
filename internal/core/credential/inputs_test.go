package credential

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/elleryq/playcue/internal/secret"
)

// sshKey 以 ssh-keygen 產生私鑰；沒有 ssh-keygen 時略過測試。
func sshKey(t *testing.T, passphrase string, args ...string) string {
	t.Helper()
	bin, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("ssh-keygen is not installed")
	}
	path := filepath.Join(t.TempDir(), "key")
	cmd := exec.CommandContext(t.Context(), bin, append([]string{"-q", "-N", passphrase, "-f", path}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestParseSSHKey(t *testing.T) {
	for name, args := range map[string][]string{
		"openssh ed25519": {"-t", "ed25519"},
		"openssh rsa":     {"-t", "rsa", "-b", "2048"},
		"pem rsa":         {"-t", "rsa", "-b", "2048", "-m", "PEM"},
		"pkcs8 rsa":       {"-t", "rsa", "-b", "2048", "-m", "PKCS8"},
	} {
		for _, pass := range []string{"", "passphrase"} {
			encrypted, err := parseSSHKey(sshKey(t, pass, args...))
			if err != nil || encrypted != (pass != "") {
				t.Errorf("%s with passphrase %q: encrypted = %v, err = %v", name, pass, encrypted, err)
			}
		}
	}
	for in, want := range map[string]string{
		"topsecret": "Invalid certificate or key",
		"-----BEGIN RSA PRIVATE KEY-----\ntopsecret":                                    "Invalid certificate or key",
		"-----BEGIN RSA PRIVATE KEY-----\ntop secret!\n-----END RSA PRIVATE KEY-----":   "Invalid base64-encoded data",
		"-----BEGIN RSA PRIVATE KEY-----\n-----END RSA PRIVATE KEY-----":                "Invalid base64-encoded data",
		"-----BEGIN FOO PRIVATE KEY-----\nAAAA\n-----END FOO PRIVATE KEY-----":          `Invalid private key: unsupported type "FOO"`,
		"-----BEGIN PUBLIC KEY-----\nAAAA\n-----END PUBLIC KEY-----":                    `Unsupported PEM object type: "PUBLIC KEY"`,
		"-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----":                  "At least one private key is required.",
		"-----BEGIN RSA PRIVATE KEY-----\nAAAA\n-----END RSA PRIVATE KEY-----\ntrailer": "Invalid certificate or key",
	} {
		if _, err := parseSSHKey(in); err == nil || err.Error() != want {
			t.Errorf("%q: err = %v, want %s", in, err, want)
		}
	}
}

func TestValidate(t *testing.T) {
	const plain = "-----BEGIN RSA PRIVATE KEY-----\nAAAA\n-----END RSA PRIVATE KEY-----"
	const encrypted = "-----BEGIN ENCRYPTED PRIVATE KEY-----\nAAAA\n-----END ENCRYPTED PRIVATE KEY-----"
	for _, c := range []struct {
		namespace string
		in        Inputs
		message   string
		fields    map[string][]string
	}{
		{namespace: NamespaceMachine, in: Inputs{}},
		{namespace: NamespaceMachine, in: Inputs{"username": "u", "password": "ASK", "ssh_key_data": plain}},
		{namespace: NamespaceMachine, in: Inputs{"ssh_key_data": encrypted, "ssh_key_unlock": "ASK"}},
		{namespace: NamespaceVault, in: Inputs{}}, // 必填的欄位在使用時才檢查
		{namespace: NamespaceRegistry, in: Inputs{"verify_ssl": false}},
		{namespace: NamespaceMachine, in: Inputs{"nope": "x"}, message: "Additional properties are not allowed ('nope' was unexpected)"},
		{namespace: NamespaceMachine, in: Inputs{"username": 1.0}, fields: map[string][]string{"username": {"1 is not of type 'string'"}}},
		{namespace: NamespaceMachine, in: Inputs{"username": nil}, fields: map[string][]string{"username": {"None is not of type 'string'"}}},
		{namespace: NamespaceMachine, in: Inputs{"password": 31337.0}, fields: map[string][]string{"password": {"secret values must be of type string"}}},
		{namespace: NamespaceMachine, in: Inputs{"password": "a\x00"}, fields: map[string][]string{"password": {"Null characters are not allowed."}}},
		{namespace: NamespaceRegistry, in: Inputs{"verify_ssl": "yes"}, fields: map[string][]string{"verify_ssl": {"'yes' is not of type 'boolean'"}}},
		{namespace: NamespaceVault, in: Inputs{"vault_id": "a@b"}, fields: map[string][]string{"vault_id": {"@ is not an allowed character"}}},
		{namespace: NamespaceMachine, in: Inputs{"ssh_key_data": encrypted}, fields: map[string][]string{"ssh_key_unlock": {"must be set when SSH key is encrypted."}}},
		{namespace: NamespaceSCM, in: Inputs{"ssh_key_data": plain, "ssh_key_unlock": "x"}, fields: map[string][]string{"ssh_key_unlock": {"should not be set when SSH key is not encrypted."}}},
	} {
		err := validate(builtins[c.namespace], c.in)
		if c.message == "" && c.fields == nil {
			if err != nil {
				t.Errorf("%s: %v", c.namespace, err)
			}
			continue
		}
		ie, ok := errors.AsType[*InputError](err)
		if !ok || ie.Message != c.message || !reflect.DeepEqual(ie.Fields, c.fields) {
			t.Errorf("%s: err = %#v, want %q %v", c.namespace, err, c.message, c.fields)
		}
	}
}

func TestMerge(t *testing.T) {
	d := builtins[NamespaceMachine]
	got, err := merge(d, Inputs{"username": secret.Placeholder, "password": secret.Placeholder}, Inputs{"password": "old"})
	if err != nil || got["password"] != "old" || got["username"] != secret.Placeholder { // username 不是機密
		t.Errorf("merge = %v, %v", map[string]any(got), err)
	}
	if _, err := merge(d, Inputs{"password": secret.Placeholder}, nil); err == nil {
		t.Error("placeholder without a stored value was accepted")
	}
}

func TestInject(t *testing.T) {
	machine := &Values{ID: 1, Namespace: NamespaceMachine, v: Inputs{
		"username": "-u ser", "password": "sshpw", "become_method": "sudo", "become_username": "root", "become_password": "bpw",
		"ssh_key_data": "KEY", "ssh_key_unlock": "unlock", "ssh_public_key_data": "CERT",
	}}
	vault := &Values{ID: 2, Namespace: NamespaceVault, v: Inputs{"vault_password": "v1"}}
	dev := &Values{ID: 3, Namespace: NamespaceVault, v: Inputs{"vault_password": "v2", "vault_id": "dev.1"}}
	got, err := Inject(machine, vault, dev)
	if err != nil {
		t.Fatal(err)
	}
	want := &Injection{
		Args: []string{
			"--user=-u ser", "--become-method=sudo", "--become-user=root", "--ask-pass", "--ask-become-pass",
			"--ask-vault-pass", "--vault-id=dev.1@prompt",
		},
		Env: map[string]string{}, ExtraVars: map[string]any{},
		Files: map[string][]byte{SSHKeyFile: []byte("KEY\n")},
		Passwords: map[string]string{
			`SSH password:\s*?$`: "sshpw", `BECOME password.*:\s*?$`: "bpw",
			`Enter passphrase for .*:\s*?$`: "unlock", `Bad passphrase, try again for .*:\s*?$`: "",
			`Vault password:\s*?$`: "v1", `Vault password \(dev\.1\):\s*?$`: "v2",
		},
		SSHCertificate: []byte("CERT\n"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Error("unexpected injection") // 不輸出內容
	}
	for _, v := range []any{machine, got, machine.v} {
		for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
			if s := fmt.Sprintf(format, v); strings.Contains(s, "sshpw") {
				t.Errorf("%T printed with %s contains a secret", v, format)
			}
		}
	}
	for _, h := range []func(io.Writer) slog.Handler{
		func(w io.Writer) slog.Handler { return slog.NewJSONHandler(w, nil) },
		func(w io.Writer) slog.Handler { return slog.NewTextHandler(w, nil) },
	} {
		var b strings.Builder
		slog.New(h(&b)).Info("x", "inputs", machine.v, "changes", Changes{Inputs: machine.v}, "values", machine, "injection", got)
		if strings.Contains(b.String(), "sshpw") {
			t.Error("the log contains a secret")
		}
	}
	crlf := &Values{Namespace: NamespaceMachine, v: Inputs{"ssh_key_data": "A\r\nB\r\n"}}
	if i, err := Inject(crlf); err != nil || string(i.Files[SSHKeyFile]) != "A\nB\n" {
		t.Errorf("CRLF key was not normalized: %v", err)
	}
	// Source Control 只注入私鑰，不注入帳號密碼。
	scm := &Values{Namespace: NamespaceSCM, v: Inputs{"username": "u", "password": "p", "ssh_key_data": "KEY"}}
	if i, err := Inject(scm); err != nil || len(i.Args)+len(i.Passwords)+len(i.Env)+len(i.ExtraVars) != 0 || string(i.Files[SSHKeyFile]) != "KEY\n" {
		t.Errorf("unexpected injection of a source control credential: %v", err)
	}
	for name, values := range map[string][]*Values{
		"two machine credentials": {machine, machine},
		"same vault id":           {dev, dev},
	} {
		if _, err := Inject(values...); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
