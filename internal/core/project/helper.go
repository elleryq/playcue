package project

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/elleryq/playcue/internal/tempdir"
)

// HelperCommand 是子行程的參數。go-git 處理不可信任的內容時不看 context，也沒有限制記憶體，所以在子行程中執行：
// 超過上限或取消時可以直接結束它，而且它的環境變數中沒有資料庫連線與加密金鑰。
//
// 使用 Fetcher 的執行檔（包含測試）在參數是 HelperCommand 時要呼叫 Helper。
const HelperCommand = "git-helper"

// 子行程的結束碼。
const exitMemory = 3

// maxMessage 是錯誤訊息的長度上限，其中可能有遠端回應的內容。
const maxMessage = 2048

// request 是交給子行程的工作，含有憑證，從 stdin 傳入。
type request struct {
	// Dir 是 Checkout 的目錄，空字串時是 Resolve。
	Dir     string
	Fetcher Fetcher
	Source  Source
}

type response struct {
	Revision string
	Error    string
	NotFound bool // Error 是 ErrRefNotFound
}

// helperEnv 是傳給子行程的環境變數。
var helperEnv = []string{
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR",
	"GORACE", // 只有以 -race 建置的測試使用
}

// run 在子行程中執行。
func (f *Fetcher) run(ctx context.Context, dir string, src Source) (revision string, err error) {
	tmp, err := tempdir.New(f.TempDir)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, tmp.Close()) }()
	req := request{Dir: dir, Fetcher: *f, Source: src}
	req.Fetcher.TempDir = tmp.Path()
	req.Fetcher.MaxSize = cmp.Or(f.MaxSize, defaultMaxSize)
	req.Fetcher.MaxFiles = cmp.Or(f.MaxFiles, defaultMaxFiles)
	req.Fetcher.MaxDownload = cmp.Or(f.MaxDownload, defaultMaxDownload)
	req.Fetcher.MaxMemory = cmp.Or(f.MaxMemory, defaultMaxMemory)
	input, err := json.Marshal(req)
	if err != nil {
		return "", errors.New("encode the git helper request") // err 可能含有憑證
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, exe, HelperCommand) //nolint:gosec // G204：執行自己
	cmd.Env = []string{}
	for _, name := range helperEnv {
		if v, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+v)
		}
	}
	cmd.WaitDelay = 5 * time.Second
	stdout, stderr := &limitedBuffer{max: 64 << 10}, &limitedBuffer{max: 64 << 10}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// stdin 保持開啟到子行程結束；這個行程結束時它會關閉，子行程因此跟著結束。
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start the git helper: %w", err)
	}
	_, _ = stdin.Write(input) // 失敗表示子行程已結束，原因由 Wait 與輸出判斷
	err = cmd.Wait()
	if ctx.Err() != nil {
		return "", fmt.Errorf("fetch the git repository: %w", ctx.Err())
	}
	if cmd.ProcessState.ExitCode() == exitMemory {
		return "", fmt.Errorf("the repository is too large: processing it needs more than %d MiB of memory", req.Fetcher.MaxMemory>>20)
	}
	var resp response
	if err != nil || json.Unmarshal(stdout.Bytes(), &resp) != nil {
		first, _, _ := strings.Cut(stderr.String(), "\n")
		return "", fmt.Errorf("the git helper failed: %s: %s", cmd.ProcessState, clean(first))
	}
	if resp.Error != "" {
		return "", &helperError{resp}
	}
	return resp.Revision, nil
}

type helperError struct{ response }

func (e *helperError) Error() string { return e.response.Error }

func (e *helperError) Unwrap() error {
	if e.NotFound {
		return ErrRefNotFound
	}
	return nil
}

// limitedBuffer 只保留前 max 個位元組。
type limitedBuffer struct {
	bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	_, _ = b.Buffer.Write(p[:min(len(p), b.max-b.Len())])
	return len(p), nil
}

// clean 限制訊息的長度並去掉控制字元。
func clean(s string) string {
	if len(s) > maxMessage {
		s = s[:maxMessage] + "..."
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "\uFFFD"))
}

// Helper 是子行程的主程式：從 stdin 讀取一個工作，把結果寫到 stdout，回傳結束碼。
func Helper(stdin io.Reader, stdout io.Writer) int {
	var req request
	if err := json.NewDecoder(stdin).Decode(&req); err != nil {
		fmt.Fprintln(os.Stderr, "invalid request")
		return 2
	}
	go func() {
		_, _ = io.Copy(io.Discard, stdin)
		os.Exit(1) // 上層的行程已經結束
	}()
	limitMemory(req.Fetcher.MaxMemory)
	installTransports(req.Fetcher.AllowLocal)

	f := &worker{Fetcher: &req.Fetcher}
	f.download.Store(f.MaxDownload)
	var resp response
	var err error
	if req.Dir == "" {
		resp.Revision, err = f.resolve(context.Background(), req.Source)
	} else {
		resp.Revision, err = f.checkout(context.Background(), req.Source, req.Dir)
	}
	if err != nil {
		resp = response{Error: clean(err.Error()), NotFound: errors.Is(err, ErrRefNotFound)}
	}
	if err := json.NewEncoder(stdout).Encode(resp); err != nil {
		return 1
	}
	return 0
}

// limitMemory 在使用的記憶體超過 limit 時結束行程。Go 沒有硬性的上限，RLIMIT_AS 又會把只保留、沒有使用的位址空間算進去，
// 所以定期檢查 RSS。只支援 Linux，其他系統沒有限制。
func limitMemory(limit int64) {
	debug.SetMemoryLimit(limit / 4 * 3) // 接近上限時先回收
	go func() {
		for range time.Tick(10 * time.Millisecond) {
			b, err := os.ReadFile("/proc/self/statm")
			if err != nil {
				return
			}
			fields := strings.Fields(string(b))
			if len(fields) < 2 {
				return
			}
			if pages, _ := strconv.ParseInt(fields[1], 10, 64); pages*int64(os.Getpagesize()) > limit {
				os.Exit(exitMemory)
			}
		}
	}()
}
