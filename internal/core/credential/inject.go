package credential

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"

	"github.com/elleryq/playcue/internal/query"
)

// Values 是執行時使用的 credential 的明文，以 Service.Resolve 取得。不可記錄，也不可存檔。
type Values struct {
	ID        int64
	Namespace string
	v         Inputs
	secrets   []string // 機密欄位的名稱
}

// String 不輸出內容。
func (*Values) String() string { return "credential.Values" }

// GoString 不輸出內容。
func (v *Values) GoString() string { return v.String() }

// LogValue 不輸出內容。
func (v *Values) LogValue() slog.Value { return slog.StringValue(v.String()) }

// Get 回傳字串欄位的值；沒有值時是空字串。
func (v *Values) Get(field string) string {
	s, _ := v.v[field].(string)
	return s
}

// Bool 回傳布林欄位的值；沒有值時為 false。
func (v *Values) Bool(field string) bool {
	b, _ := v.v[field].(bool)
	return b
}

// Secrets 回傳有值的機密欄位的值，要在輸出中遮蔽。
func (v *Values) Secrets() []string {
	var out []string
	for _, f := range v.secrets {
		if s := v.Get(f); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// MissingInputsError 表示 credential 缺少執行需要的欄位：必填的欄位沒有值，或啟動時要詢問的欄位沒有提供。
type MissingInputsError struct {
	ID     int64
	Fields []string
}

func (e *MissingInputsError) Error() string {
	return fmt.Sprintf("credential %d is missing inputs: %s", e.ID, strings.Join(e.Fields, ", "))
}

// Resolve 解密 credential 並填入預設值。prompts 是啟動時提供的值（欄位 → 值），只用於設定為啟動時詢問
// 的欄位，其他的會被忽略。不存在時回傳 core.ErrNotFound，缺少需要的值時回傳 *MissingInputsError。
//
// 不檢查權限，由呼叫端在啟動時以 use_credential 檢查。
func (s *Service) Resolve(ctx context.Context, id int64, prompts map[string]string) (*Values, error) {
	q := query.New(Schema)
	q.And(Schema.Eq("id", id))
	c, err := one(s.List(ctx, q, 1, 0))
	if err != nil {
		return nil, err
	}
	t, err := s.GetType(ctx, c.CredentialTypeID)
	if err != nil {
		return nil, err
	}
	d := t.Inputs()
	in, err := s.open(c, d)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, f := range d.Fields {
		if f.asks(in[f.ID]) {
			v, ok := prompts[f.ID]
			if !ok || v == "" && slices.Contains(d.Required, f.ID) {
				missing = append(missing, f.ID)
			}
			in[f.ID] = v
			continue
		}
		if v := in[f.ID]; f.Default != nil && (v == nil || v == "") {
			in[f.ID] = f.Default
		}
		if v := in[f.ID]; slices.Contains(d.Required, f.ID) && (v == nil || v == "") {
			missing = append(missing, f.ID)
		}
	}
	if len(missing) > 0 {
		return nil, &MissingInputsError{ID: id, Fields: missing}
	}
	out := &Values{ID: id, Namespace: t.NamespaceName(), v: in}
	for _, f := range d.Fields {
		if f.Secret {
			out.secrets = append(out.secrets, f.ID)
		}
	}
	return out, nil
}

// SSHKeyFile 是私鑰在 private data dir 中的路徑，ansible-runner 以 ssh-agent 載入它。
const SSHKeyFile = "env/ssh_key"

// Injection 是 credential 注入到 ansible 執行環境的內容。含有明文，不可記錄。
type Injection struct {
	// Args 是 ansible-playbook 或 ansible 的參數，每個元素是一個參數；組成 cmdline 字串時要加上 shell 的引號。
	Args []string
	// Env 是環境變數，ExtraVars 是 extra vars。目前的內建類型都不使用，之後的類型（例如雲端）會使用。
	Env       map[string]string
	ExtraVars map[string]any
	// Files 是 private data dir 中的檔案（路徑 → 內容）。
	Files map[string][]byte
	// Passwords 是 ansible-runner 的 passwords：提示的正規表示式 → 輸入的值。
	Passwords map[string]string
	// SSHCertificate 是簽署過的 SSH 公鑰。ssh-add 從私鑰旁的 <私鑰>-cert.pub 載入，而 ansible-runner 把私鑰
	// 放在 artifacts/<ident>/ssh_key_data，所以由知道 ident 的呼叫端寫入 artifacts/<ident>/ssh_key_data-cert.pub。
	SSHCertificate []byte
}

// String 不輸出內容。
func (*Injection) String() string { return "credential.Injection" }

// GoString 不輸出內容。
func (i *Injection) GoString() string { return i.String() }

// LogValue 不輸出內容。
func (i *Injection) LogValue() slog.Value { return slog.StringValue(i.String()) }

// injectors 是各內建類型的注入方式。Source Control 只注入私鑰，給 project update 安裝
// requirements.yml 中私有的 git repo（ADR 0052）；Container Registry 由拉取映像檔的執行器直接使用 Values。
var injectors = map[string]func(*Injection, *Values){
	NamespaceMachine: injectMachine,
	NamespaceVault:   injectVault,
	NamespaceSCM:     injectSSHKey,
}

// Inject 合併各 credential 注入的內容。同一種類型只能有一個，Vault 則是同一個 vault_id 只能有一個。
func Inject(values ...*Values) (*Injection, error) {
	out := &Injection{Env: map[string]string{}, ExtraVars: map[string]any{}, Files: map[string][]byte{}, Passwords: map[string]string{}}
	seen := map[[2]string]bool{}
	for _, v := range values {
		inject := injectors[v.Namespace]
		if inject == nil {
			return nil, fmt.Errorf("credential %d: type %q cannot be injected", v.ID, v.Namespace)
		}
		key := [2]string{v.Namespace, v.Get("vault_id")}
		if seen[key] {
			return nil, fmt.Errorf("credential %d: another credential of type %q is already used", v.ID, v.Namespace)
		}
		seen[key] = true
		inject(out, v)
	}
	return out, nil
}

// flag 在 value 不是空的時候加上參數。以 --name=value 傳遞，值以 - 開頭時不會被當作其他參數。
func (i *Injection) flag(name, value string) {
	if value != "" {
		i.Args = append(i.Args, name+"="+value)
	}
}

func injectMachine(i *Injection, v *Values) {
	i.flag("--user", v.Get("username"))
	i.flag("--become-method", v.Get("become_method"))
	i.flag("--become-user", v.Get("become_username"))
	if p := v.Get("password"); p != "" {
		i.Args = append(i.Args, "--ask-pass")
		i.Passwords[`SSH password:\s*?$`] = p
	}
	if p := v.Get("become_password"); p != "" {
		i.Args = append(i.Args, "--ask-become-pass")
		i.Passwords[`BECOME password.*:\s*?$`] = p
	}
	injectSSHKey(i, v)
}

func injectSSHKey(i *Injection, v *Values) {
	if key := v.Get("ssh_key_data"); key != "" {
		i.Files[SSHKeyFile] = unixLines(key)
		if p := v.Get("ssh_key_unlock"); p != "" {
			i.Passwords[`Enter passphrase for .*:\s*?$`] = p
			i.Passwords[`Bad passphrase, try again for .*:\s*?$`] = "" // 密碼錯誤時放棄，不要一直等待
		}
		if cert := v.Get("ssh_public_key_data"); cert != "" {
			i.SSHCertificate = unixLines(cert)
		}
	}
}

// unixLines 把換行統一為 \n 並以一個換行結尾；OpenSSH 不能載入 CRLF 或沒有以換行結尾的私鑰。
func unixLines(s string) []byte {
	return []byte(strings.TrimRight(strings.ReplaceAll(s, "\r\n", "\n"), "\r\n") + "\n")
}

func injectVault(i *Injection, v *Values) {
	id := v.Get("vault_id")
	if id == "" {
		i.Args = append(i.Args, "--ask-vault-pass")
		i.Passwords[`Vault password:\s*?$`] = v.Get("vault_password")
		return
	}
	i.flag("--vault-id", id+"@prompt")
	i.Passwords[`Vault password \(`+regexp.QuoteMeta(id)+`\):\s*?$`] = v.Get("vault_password")
}
