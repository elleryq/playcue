package jobrun

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/core/jobtemplate"
	"github.com/elleryq/playcue/internal/settings"
)

// hostIDs 取出 inventory 中每個 host 的 id。
func hostIDs(data map[string]any) map[string]int64 {
	out := map[string]int64{}
	meta, _ := data["_meta"].(map[string]any)
	vars, _ := meta["hostvars"].(map[string]map[string]any)
	for name, v := range vars {
		if id, ok := v["remote_tower_id"].(int64); ok {
			out[name] = id
		}
	}
	return out
}

// inventoryScript 產生輸出 data 的 inventory script，同 AWX。內容只有 ASCII，不受執行環境的 locale 影響。
func inventoryScript(data map[string]any) ([]byte, error) {
	b, err := json.Marshal(data)
	if err != nil {
		return nil, fmt.Errorf("encode inventory: %w", err)
	}
	var ascii strings.Builder
	for _, c := range string(b) { // 非 ASCII 的字元只會出現在字串中
		if c < 0x7f {
			ascii.WriteRune(c)
			continue
		}
		for _, u := range utf16.Encode([]rune{c}) {
			fmt.Fprintf(&ascii, `\u%04x`, u)
		}
	}
	// 可以列印的 ASCII 字串，Go 與 Python 的寫法相同。
	return []byte("#! /usr/bin/env python3\nprint(" + strconv.Quote(ascii.String()) + ")\n"), nil
}

// maxConfig 是讀取的 ansible.cfg 的大小上限。
const maxConfig = 1 << 20

// ansibleConfig 讀取 project 的 ansible.cfg 中 [defaults] 的設定。沒有檔案或不能讀取時是空的：ansible 執行時會自行回報。
func ansibleConfig(project fs.FS) map[string]string {
	out := map[string]string{}
	f, err := project.Open("ansible.cfg")
	if err != nil {
		return out
	}
	defer func() { _ = f.Close() }()
	section := ""
	lines := bufio.NewScanner(io.LimitReader(f, maxConfig))
	for lines.Scan() {
		line, _, _ := strings.Cut(lines.Text(), " ;")
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			section = strings.TrimSpace(strings.Trim(line, "[]"))
			continue
		}
		i := strings.IndexAny(line, "=:")
		if section == "defaults" && i > 0 {
			out[strings.ToLower(strings.TrimSpace(line[:i]))] = strings.TrimSpace(line[i+1:])
		}
	}
	return out
}

// extraVars 產生 env/extravars：job 的 extra vars 加上 awx_* 與 tower_* 變數（AWX 的 awx_meta_vars）。
func (h *Handler) extraVars(ctx context.Context, j jobtemplate.Job, inventoryName string, p *source, injected *credential.Injection) ([]byte, error) {
	vars, err := inventory.ParseVariables(j.ExtraVars)
	if err != nil {
		return nil, fmt.Errorf("job %d has invalid extra_vars", j.ID)
	}
	mode, err := h.Settings.String(ctx, settings.AllowJinjaInExtraVars)
	if err != nil {
		return nil, err
	}
	trusted := map[string]bool{}
	for name := range vars {
		_, prompted := j.Prompts.ExtraVars[name]
		trusted[name] = mode == settings.JinjaAlways || mode == settings.JinjaTemplate && !prompted
	}

	meta := map[string]any{
		"job_id": j.ID, "job_launch_type": j.LaunchType, "inventory_id": *j.InventoryID, "inventory_name": inventoryName,
		"project_revision": p.key.Revision, "project_scm_branch": p.SCMBranch, "execution_node": j.ExecutionNode,
	}
	if b := j.SCMBranch; b != "" {
		meta["job_scm_branch"] = b
	}
	if j.TemplateID != nil {
		found, err := h.Jobs.ByID(ctx, []int64{*j.TemplateID})
		if err != nil {
			return nil, err
		}
		if t, ok := found[*j.TemplateID]; ok {
			meta["job_template_id"], meta["job_template_name"] = t.ID, t.Name
		}
	}
	return h.finishVars(ctx, j.Job, vars, trusted, meta, injected)
}

// finishVars 把 credential 的變數、meta 與啟動 j 的使用者加入 vars，產生變數檔。加入的變數蓋過同名的，也不當作範本：
// 它們的內容來自其他使用者可以修改的物件。
func (h *Handler) finishVars(ctx context.Context, j job.Job, vars map[string]any, trusted map[string]bool, meta map[string]any,
	injected *credential.Injection,
) ([]byte, error) {
	for name, v := range injected.ExtraVars {
		vars[name] = v
		delete(trusted, name)
	}
	u, err := h.Jobs.Starter(ctx, j)
	if err != nil {
		return nil, err
	}
	if u != nil {
		meta["user_id"], meta["user_name"], meta["user_email"] = u.ID, u.Username, u.Email
		meta["user_first_name"], meta["user_last_name"] = u.FirstName, u.LastName
	}
	for name, v := range meta {
		for _, prefix := range []string{"awx_", "tower_"} {
			vars[prefix+name] = v
			delete(trusted, prefix+name)
		}
	}
	return encodeVars(vars, trusted), nil
}

// encodeVars 產生 YAML（flow style）的變數檔。不在 trusted 中的變數，內容與名稱中的字串都標為 !unsafe，ansible 不會當作
// Jinja2 範本。
func encodeVars(vars map[string]any, trusted map[string]bool) []byte {
	var b strings.Builder
	b.WriteString("{")
	for i, name := range slices.Sorted(maps.Keys(vars)) {
		if i > 0 {
			b.WriteString(",\n")
		}
		writeEntry(&b, name, vars[name], !trusted[name])
	}
	b.WriteString("}\n")
	return []byte(b.String())
}

// writeEntry 以明確的 key（?）寫出一組值，沒有這個記號時 PyYAML 的 key 不能超過 1024 個字元。
func writeEntry(b *strings.Builder, name string, v any, unsafe bool) {
	b.WriteString("? ")
	writeYAML(b, name, unsafe)
	b.WriteString(" : ")
	writeYAML(b, v, unsafe)
}

// writeYAML 寫出 v（ParseVariables 的結果，或字串與整數）。
func writeYAML(b *strings.Builder, v any, unsafe bool) {
	switch v := v.(type) {
	case nil:
		b.WriteString("null")
	case string:
		if unsafe {
			b.WriteString("!unsafe ")
		}
		writeString(b, v)
	case json.Number:
		b.WriteString(yamlNumber(v.String()))
	case []any:
		b.WriteString("[")
		for i, x := range v {
			if i > 0 {
				b.WriteString(", ")
			}
			writeYAML(b, x, unsafe)
		}
		b.WriteString("]")
	case map[string]any:
		b.WriteString("{")
		for i, name := range slices.Sorted(maps.Keys(v)) {
			if i > 0 {
				b.WriteString(", ")
			}
			writeEntry(b, name, v[name], unsafe)
		}
		b.WriteString("}")
	default: // bool、int64
		fmt.Fprint(b, v)
	}
}

// writeString 寫出雙引號的字串，ASCII 以外的字元與控制字元都跳脫（PyYAML 不接受部分字元的原文）。
func writeString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, c := range s {
		switch {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteRune(c)
		case c >= 0x20 && c < 0x7f:
			b.WriteRune(c)
		default:
			fmt.Fprintf(b, `\U%08x`, c)
		}
	}
	b.WriteByte('"')
}

// yamlNumber 把 JSON 的數字改寫成 YAML 1.1 的格式：浮點數要有小數點，指數要有正負號，否則 PyYAML 當作字串。
func yamlNumber(s string) string {
	mantissa, exp, ok := strings.Cut(strings.ToLower(s), "e")
	if !ok {
		return s
	}
	if !strings.Contains(mantissa, ".") {
		mantissa += ".0"
	}
	if exp[0] != '-' && exp[0] != '+' {
		exp = "+" + exp
	}
	return mantissa + "e" + exp
}
