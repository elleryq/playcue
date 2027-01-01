package credential

import (
	"cmp"
	"slices"
)

// passwordNames 是啟動時詢問的欄位在 API 上的名稱，同 AWX；沒有列出的欄位使用原本的名稱。
var passwordNames = map[string]map[string]string{
	NamespaceMachine: {"password": "ssh_password"},
}

// Prompts 回傳啟動時要詢問的欄位：API 上的名稱 → 欄位。t 是 c 的類型。Vault 有 vault_id 時名稱是
// vault_password.<vault_id>。
func (c Credential) Prompts(t Type) (map[string]string, error) {
	v, err := c.decode()
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, f := range t.Inputs().Fields {
		if !f.asks(v[f.ID]) {
			continue
		}
		name := cmp.Or(passwordNames[t.NamespaceName()][f.ID], f.ID)
		if id := c.vaultID(v, t); id != "" {
			name += "." + id
		}
		out[name] = f.ID
	}
	return out, nil
}

// PromptValues 從 passwords（Prompts 的名稱 → 值）取出 c 的欄位的值，給 Service.Resolve 使用。含有明文，不可記錄。
func (c Credential) PromptValues(t Type, passwords map[string]string) (map[string]string, error) {
	names, err := c.Prompts(t)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for name, field := range names {
		if v, ok := passwords[name]; ok {
			out[field] = v
		}
	}
	return out, nil
}

func (Credential) vaultID(v map[string]any, t Type) string {
	if t.NamespaceName() != NamespaceVault {
		return ""
	}
	id, _ := v["vault_id"].(string)
	return id
}

// Slot 識別工作中只能有一個的 credential：同一種類型一個，Vault 是每個 vault_id 一個（同 Inject）。
type Slot struct {
	TypeID  int64
	VaultID string
}

// Slot 回傳 c 的 Slot。t 是 c 的類型。
func (c Credential) Slot(t Type) (Slot, error) {
	v, err := c.decode()
	return Slot{TypeID: c.CredentialTypeID, VaultID: c.vaultID(v, t)}, err
}

// Label 是錯誤訊息中的名稱，例如 Machine、Vault (id=prod)，同 AWX。
func (s Slot) Label(t Type) string {
	if s.VaultID != "" {
		return t.Name + " (id=" + s.VaultID + ")"
	}
	return t.Name
}

// ForJobs 回報這種類型的 credential 能不能用在 job template 與 job。
func (t Type) ForJobs() bool {
	return slices.Contains([]string{NamespaceMachine, NamespaceVault}, t.NamespaceName())
}
