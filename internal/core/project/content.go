package project

import (
	"bufio"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// playbookLine 是 playbook 的內容中會出現的行，同 AWX 的 valid_playbook_re。以正規表示式判斷，格式不正確的 YAML 也會列出。
var playbookLine = regexp.MustCompile(`^\s*?-?\s*?(?:hosts|(ansible\.builtin\.)?include|(ansible\.builtin\.)?import_playbook):\s*?.*?$`)

// maxPlaybook 是判斷是不是 playbook 時最多讀取的大小。
const maxPlaybook = 10 << 20

// FindPlaybooks 回傳 fsys 中可能是 playbook 的檔案，規則與順序同 AWX。不包含 symlink 與名稱不是 UTF-8 的檔案。
func FindPlaybooks(fsys fs.FS) ([]string, error) {
	found := []string{}
	err := fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			base := d.Name()
			if name != "." && (strings.HasPrefix(base, ".") || slices.Contains([]string{"roles", "tasks", "group_vars", "host_vars"}, base)) {
				return fs.SkipDir
			}
			return nil
		}
		if ext := path.Ext(name); !d.Type().IsRegular() || ext != ".yml" && ext != ".yaml" || !utf8.ValidString(name) {
			return nil
		}
		ok, err := isPlaybook(fsys, name)
		if ok {
			found = append(found, name)
		}
		return err
	})
	slices.SortFunc(found, func(a, b string) int {
		return cmp.Or(cmp.Compare(strings.ToLower(a), strings.ToLower(b)), cmp.Compare(a, b))
	})
	return found, err
}

func isPlaybook(fsys fs.FS, name string) (bool, error) {
	f, err := fsys.Open(name)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	r := bufio.NewReader(io.LimitReader(f, maxPlaybook))
	for first := true; ; first = false {
		line, err := r.ReadString('\n')
		if first && strings.HasPrefix(line, "$ANSIBLE_VAULT;") || playbookLine.MatchString(strings.TrimRight(line, "\r\n")) {
			return true, nil
		}
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// RequirementsFile 是要安裝的 requirements.yml。
type RequirementsFile struct {
	// Path 是在 project 中的路徑。
	Path string
	// Command 是 ansible-galaxy 的子指令，例如 collection install。
	Command []string
}

// requirementSources 是 requirements.yml 的位置與需要的設定，順序同 AWX。
var requirementSources = []struct {
	names              []string
	command            []string
	roles, collections bool
}{
	{[]string{"roles/requirements.yml", "roles/requirements.yaml"}, []string{"role", "install"}, true, false},
	{[]string{"collections/requirements.yml", "collections/requirements.yaml"}, []string{"collection", "install"}, false, true},
	// 根目錄的可以同時有 role 與 collection。
	{[]string{"requirements.yaml", "requirements.yml"}, []string{"install"}, true, true},
}

const maxRequirements = 1 << 20

// isDir 回報 name 是不是可以讀取的目錄。無法跟隨的 symlink（例如指向 repo 之外）不是。
func isDir(fsys fs.FS, name string) (bool, error) {
	info, err := fs.Lstat(fsys, name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", name, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		if info, err = fs.Stat(fsys, name); err != nil {
			return false, nil //nolint:nilerr // 見上面的說明
		}
	}
	return info.IsDir(), nil
}

// Requirements 找出 fsys 中要安裝的 requirements.yml，並回傳它們的路徑與內容的雜湊；沒有時是空字串。roles 與
// collections 是設定允許安裝的內容。
func Requirements(fsys fs.FS, roles, collections bool) (files []RequirementsFile, hash string, err error) {
	sum := sha256.New()
	for _, src := range requirementSources {
		if src.roles && !roles || src.collections && !collections {
			continue
		}
		if ok, err := isDir(fsys, path.Dir(src.names[0])); err != nil {
			return nil, "", err
		} else if !ok {
			continue
		}
		for _, name := range src.names {
			info, err := fs.Stat(fsys, name)
			if errors.Is(err, fs.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
				continue
			}
			if err != nil {
				return nil, "", fmt.Errorf("read %s: %w", name, err)
			}
			if info.Size() > maxRequirements {
				return nil, "", fmt.Errorf("%s is larger than %d bytes", name, maxRequirements)
			}
			b, err := fs.ReadFile(fsys, name)
			if err != nil {
				return nil, "", fmt.Errorf("read %s: %w", name, err)
			}
			fmt.Fprintf(sum, "%s\x00%d\x00", name, len(b))
			sum.Write(b)
			files = append(files, RequirementsFile{Path: name, Command: src.command})
			break
		}
	}
	if len(files) == 0 {
		return nil, "", nil
	}
	return files, hex.EncodeToString(sum.Sum(nil)), nil
}
