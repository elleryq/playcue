package runner

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// 串流的大小上限，避免異常的 worker 讓控制平面耗盡記憶體或磁碟。
const (
	maxLineSize     = 64 << 20 // 單一行 JSON（event 的 stdout 可能很長）
	maxArtifactSize = 1 << 30  // artifacts zip
)

// Status 是 worker 回報的狀態，例如 starting、running、successful、failed、
// canceled、timeout、error。
type Status struct {
	Status      string `json:"status"`
	RunnerIdent string `json:"runner_ident"`
	// starting 時帶有實際執行的指令、環境變數與工作目錄。
	Command []string          `json:"command,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Cwd     string            `json:"cwd,omitempty"`
	// worker 本身出錯（例如無法解開 private data dir）時的說明。
	JobExplanation  string `json:"job_explanation,omitempty"`
	ResultTraceback string `json:"result_traceback,omitempty"`
}

// Event 是 ansible 的 callback event。Raw 是 worker 送來的完整 JSON，
// 寫入資料庫時以它為準；其他欄位是常用欄位的解析結果。
type Event struct {
	Event       string `json:"event"`
	Counter     int64  `json:"counter"`
	UUID        string `json:"uuid"`
	ParentUUID  string `json:"parent_uuid"`
	RunnerIdent string `json:"runner_ident"`
	Stdout      string `json:"stdout"`
	StartLine   int64  `json:"start_line"`
	EndLine     int64  `json:"end_line"`
	Created     string `json:"created"`

	Raw json.RawMessage `json:"-"`
}

// Handler 接收 Process 解析出的內容。欄位為 nil 時略過該類內容。
// 任一個函式回傳錯誤時，Process 停止並回傳該錯誤。
type Handler struct {
	Status func(Status) error
	Event  func(Event) error
	// Artifacts 收到 artifacts（artifacts/<ident> 的內容）。zip.Reader 只在
	// 呼叫期間有效。解開到檔案系統時必須自行檢查路徑，上游沒有檢查。
	Artifacts func(*zip.Reader) error
}

// Result 是一次執行的結果。
type Result struct {
	// Status 是最後一個 status，例如 successful、failed、error。
	Status Status
	// RC 是 ansible-playbook 的結束碼，取自 artifacts 中的 rc 檔；
	// 沒有 artifacts 或沒有 rc 時為 nil（例如 worker 在執行前就失敗）。
	RC *int
}

// Process 解析 `ansible-runner worker` 的輸出直到 {"eof": true}，
// 對應 `ansible-runner process`。
//
// worker 回報的失敗（status 為 failed、error 等）以 Result 回傳，不是 error；
// error 表示串流本身有問題（提早結束、格式錯誤）或 Handler 回傳了錯誤。
func Process(r io.Reader, h Handler) (Result, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	var res Result
	for {
		line, err := readLine(br)
		if err != nil {
			return res, err
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var msg map[string]json.RawMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			return res, fmt.Errorf("runner: invalid JSON from worker stream: %w (line: %.200q)", err, line)
		}

		// 判斷順序與上游 Processor.run 相同。
		switch {
		case has(msg, "status"):
			var st Status
			if err := json.Unmarshal(line, &st); err != nil {
				return res, fmt.Errorf("runner: invalid status line: %w", err)
			}
			res.Status = st
			if h.Status != nil {
				if err := h.Status(st); err != nil {
					return res, err
				}
			}
		case has(msg, "zipfile"):
			var size int64
			if err := json.Unmarshal(msg["zipfile"], &size); err != nil {
				return res, fmt.Errorf("runner: invalid zipfile line: %w", err)
			}
			rc, err := readArtifacts(br, size, h.Artifacts)
			if err != nil {
				return res, err
			}
			res.RC = rc
		case has(msg, "eof"):
			return res, nil
		case string(msg["event"]) == `"keepalive"`:
			continue
		default:
			var ev Event
			if err := json.Unmarshal(line, &ev); err != nil {
				return res, fmt.Errorf("runner: invalid event line: %w", err)
			}
			// 與上游相同，略過沒有 counter 或 uuid 的 event。
			if ev.Counter == 0 || ev.UUID == "" {
				continue
			}
			ev.Raw = bytes.Clone(line)
			if h.Event != nil {
				if err := h.Event(ev); err != nil {
					return res, err
				}
			}
		}
	}
}

func has(m map[string]json.RawMessage, key string) bool {
	_, ok := m[key]
	return ok
}

// readLine 讀取一行（不含換行）。串流在 {"eof": true} 之前結束時回傳錯誤。
func readLine(br *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := br.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > maxLineSize {
			return nil, fmt.Errorf("runner: worker stream line exceeds %d bytes", maxLineSize)
		}
		switch {
		case err == nil:
			return bytes.TrimSuffix(line, []byte("\n")), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			return nil, errors.New("runner: worker stream ended before eof; the worker did not finish or streaming was aborted")
		default:
			return nil, fmt.Errorf("runner: read worker stream: %w", err)
		}
	}
}

// readArtifacts 讀取緊接在 {"zipfile": size} 之後的 base64 內容，交給 fn，
// 並回傳其中 rc 檔的結束碼。
func readArtifacts(br *bufio.Reader, size int64, fn func(*zip.Reader) error) (rc *int, err error) {
	if size < 0 || size > maxArtifactSize {
		return nil, fmt.Errorf("runner: invalid artifacts size %d", size)
	}
	tmp, err := os.CreateTemp("", "playcue-artifacts-*.zip")
	if err != nil {
		return nil, fmt.Errorf("runner: create temp file: %w", err)
	}
	defer func() {
		err = errors.Join(err, tmp.Close(), os.Remove(tmp.Name()))
	}()

	encLen := base64.StdEncoding.EncodedLen(int(size))
	dec := base64.NewDecoder(base64.StdEncoding, io.LimitReader(br, int64(encLen)))
	if _, err := io.CopyN(tmp, dec, size); err != nil {
		return nil, fmt.Errorf("runner: read artifacts: %w", err)
	}
	// base64 的 padding 也要讀完，下一行才會從正確的位置開始。
	if n, err := io.Copy(io.Discard, dec); err != nil || n > 0 {
		return nil, fmt.Errorf("runner: artifacts payload does not match size %d: %w", size, errors.Join(err, errors.New("extra data")))
	}

	zr, err := zip.NewReader(tmp, size)
	if err != nil {
		return nil, fmt.Errorf("runner: open artifacts: %w", err)
	}
	rc, err = readRC(zr)
	if err != nil {
		return nil, err
	}
	if fn != nil {
		if err := fn(zr); err != nil {
			return nil, err
		}
	}
	return rc, nil
}

func readRC(zr *zip.Reader) (*int, error) {
	f, err := zr.Open("rc")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("runner: read rc: %w", err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, 64))
	if err != nil {
		return nil, fmt.Errorf("runner: read rc: %w", err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return nil, fmt.Errorf("runner: invalid rc %q: %w", b, err)
	}
	return &n, nil
}
