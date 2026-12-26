package credential

import (
	"slices"
	"time"
)

// 內建 credential type 的 namespace，同 AWX。
const (
	NamespaceMachine  = "ssh"
	NamespaceSCM      = "scm"
	NamespaceVault    = "vault"
	NamespaceRegistry = "registry"
)

// ask 是「啟動時詢問」的欄位的值，只有 Field.AskAtRuntime 的欄位有這個意思。不是機密，以明文存放。
const ask = "ASK"

// Field 是 credential type 的一個輸入欄位，JSON 的格式同 AWX。
type Field struct {
	ID           string `json:"id"`
	Label        string `json:"label"`
	Type         string `json:"type"` // string 或 boolean
	Format       string `json:"format,omitempty"`
	Secret       bool   `json:"secret,omitzero"`
	Multiline    bool   `json:"multiline,omitzero"`
	AskAtRuntime bool   `json:"ask_at_runtime,omitzero"`
	HelpText     string `json:"help_text,omitempty"`
	Default      any    `json:"default,omitempty"`
}

// Definition 是 credential type 的輸入欄位。Required 同 AWX 在使用時才檢查，建立時不檢查。
type Definition struct {
	Fields   []Field  `json:"fields,omitempty"`
	Required []string `json:"required,omitempty"`
}

// field 回傳名稱為 id 的欄位；沒有時為 nil。
func (d Definition) field(id string) *Field {
	if i := slices.IndexFunc(d.Fields, func(f Field) bool { return f.ID == id }); i >= 0 {
		return &d.Fields[i]
	}
	return nil
}

// 欄位的型別與格式。
const (
	typeString  = "string"
	typeBoolean = "boolean"

	formatSSHKey  = "ssh_private_key"
	formatVaultID = "vault_id"
)

// builtins 是內建類型的輸入欄位，內容沿用 AWX。資料表 credential_types 的內容由 migration 建立，
// TestBuiltinTypes 核對兩邊。
var builtins = map[string]Definition{
	NamespaceMachine: {Fields: []Field{
		{ID: "username", Label: "Username", Type: typeString},
		{ID: "password", Label: "Password", Type: typeString, Secret: true, AskAtRuntime: true},
		{ID: "ssh_key_data", Label: "SSH Private Key", Type: typeString, Format: formatSSHKey, Secret: true, Multiline: true},
		{ID: "ssh_public_key_data", Label: "Signed SSH Certificate", Type: typeString, Secret: true, Multiline: true},
		{ID: "ssh_key_unlock", Label: "Private Key Passphrase", Type: typeString, Secret: true, AskAtRuntime: true},
		{
			ID: "become_method", Label: "Privilege Escalation Method", Type: typeString,
			HelpText: `Specify a method for "become" operations. This is equivalent to specifying the --become-method Ansible parameter.`,
		},
		{ID: "become_username", Label: "Privilege Escalation Username", Type: typeString},
		{ID: "become_password", Label: "Privilege Escalation Password", Type: typeString, Secret: true, AskAtRuntime: true},
	}},
	NamespaceSCM: {Fields: []Field{
		{ID: "username", Label: "Username", Type: typeString},
		{ID: "password", Label: "Password", Type: typeString, Secret: true},
		{ID: "ssh_key_data", Label: "SCM Private Key", Type: typeString, Format: formatSSHKey, Secret: true, Multiline: true},
		{ID: "ssh_key_unlock", Label: "Private Key Passphrase", Type: typeString, Secret: true},
	}},
	NamespaceVault: {
		Fields: []Field{
			{ID: "vault_password", Label: "Vault Password", Type: typeString, Secret: true, AskAtRuntime: true},
			{
				ID: "vault_id", Label: "Vault Identifier", Type: typeString, Format: formatVaultID,
				HelpText: "Specify an (optional) Vault ID. This is equivalent to specifying the --vault-id Ansible parameter for " +
					"providing multiple Vault passwords.  Note: this feature only works in Ansible 2.4+.",
			},
		},
		Required: []string{"vault_password"},
	},
	NamespaceRegistry: {
		Fields: []Field{
			{
				ID: "host", Label: "Authentication URL", Type: typeString,
				HelpText: "Authentication endpoint for the container registry.", Default: "quay.io",
			},
			{ID: "username", Label: "Username", Type: typeString},
			{
				ID: "password", Label: "Password or Token", Type: typeString, Secret: true,
				HelpText: "A password or token used to authenticate with",
			},
			{ID: "verify_ssl", Label: "Verify SSL", Type: typeBoolean, Default: true},
		},
		Required: []string{"host"},
	},
}

// Type 是一種 credential type。
type Type struct {
	ID          int64     `db:"id"`
	Namespace   *string   `db:"namespace"`
	Kind        string    `db:"kind"`
	Name        string    `db:"name"`
	Description string    `db:"description"`
	Managed     bool      `db:"managed"`
	Created     time.Time `db:"created"`
	Modified    time.Time `db:"modified"`
}

// Inputs 回傳類型的輸入欄位；不認得的類型（較新版本的 migration 加入）沒有欄位。
func (t Type) Inputs() Definition { return definition(t.Namespace) }

// NamespaceName 回傳 namespace，沒有時是空字串。
func (t Type) NamespaceName() string {
	if t.Namespace == nil {
		return ""
	}
	return *t.Namespace
}

func definition(namespace *string) Definition {
	if namespace == nil {
		return Definition{}
	}
	return builtins[*namespace]
}
