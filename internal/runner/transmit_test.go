package runner

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"
)

var testTime = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

func testPDD() fstest.MapFS {
	return fstest.MapFS{
		"project":           {Mode: fs.ModeDir | 0o755, ModTime: testTime},
		"project/hello.yml": {Data: []byte("- hosts: all\n"), Mode: 0o644, ModTime: testTime},
		"project/run.sh":    {Data: []byte("#!/bin/sh\n"), Mode: 0o755, ModTime: testTime},
		"project/link.yml":  {Data: []byte("hello.yml"), Mode: fs.ModeSymlink | 0o777, ModTime: testTime},
		"inventory/hosts":   {Data: []byte("localhost\n"), Mode: 0o600, ModTime: testTime},
		"env/fifo":          {Mode: fs.ModeNamedPipe | 0o600},
	}
}

// decodeTransmit 依上游 Worker 的方式讀回 Transmit 的輸出。
func decodeTransmit(t *testing.T, stream []byte) (kwargs map[string]any, zr *zip.Reader) {
	t.Helper()
	br := bufio.NewReader(bytes.NewReader(stream))
	line := func() map[string]json.RawMessage {
		t.Helper()
		b, err := br.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read line: %v", err)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("line %q: %v", b, err)
		}
		return m
	}

	if err := json.Unmarshal(line()["kwargs"], &kwargs); err != nil {
		t.Fatal(err)
	}
	var size int
	if err := json.Unmarshal(line()["zipfile"], &size); err != nil {
		t.Fatal(err)
	}
	enc := make([]byte, base64.StdEncoding.EncodedLen(size))
	if _, err := io.ReadFull(br, enc); err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(string(enc))
	if err != nil || len(raw) != size {
		t.Fatalf("decode zip: %v (len %d, want %d)", err, len(raw), size)
	}
	// 上游沒有在 base64 之後寫換行，下一行緊接著開始。
	if eof := line(); string(eof["eof"]) != "true" {
		t.Fatalf("last line = %v", eof)
	}
	if _, err := br.ReadByte(); err != io.EOF {
		t.Fatal("unexpected data after eof")
	}
	zr, err = zip.NewReader(bytes.NewReader(raw), int64(size))
	if err != nil {
		t.Fatal(err)
	}
	return kwargs, zr
}

func TestTransmit(t *testing.T) {
	var buf bytes.Buffer
	err := Transmit(&buf, Job{
		Kwargs:         map[string]any{"ident": "job1", "playbook": "hello.yml", "extravars": map[string]any{"x": 1}},
		PrivateDataDir: testPDD(),
	})
	if err != nil {
		t.Fatal(err)
	}
	kwargs, zr := decodeTransmit(t, buf.Bytes())
	if kwargs["ident"] != "job1" || kwargs["playbook"] != "hello.yml" {
		t.Errorf("kwargs = %v", kwargs)
	}

	type entry struct {
		mode    fs.FileMode
		method  uint16
		content string
	}
	got := map[string]entry{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		got[f.Name] = entry{f.Mode(), f.Method, string(b)}
		if !f.Modified.Equal(testTime) && !f.Mode().IsDir() {
			t.Errorf("%s modified = %v", f.Name, f.Modified)
		}
	}
	want := map[string]entry{
		// MapFS 的隱含目錄是 0555；目錄一定加上擁有者的 rwx，worker 才能寫入。
		"env/":              {fs.ModeDir | 0o755, zip.Store, ""},
		"inventory/":        {fs.ModeDir | 0o755, zip.Store, ""},
		"inventory/hosts":   {0o600, zip.Deflate, "localhost\n"},
		"project/":          {fs.ModeDir | 0o755, zip.Store, ""},
		"project/hello.yml": {0o644, zip.Deflate, "- hosts: all\n"},
		"project/link.yml":  {fs.ModeSymlink | 0o777, zip.Store, "hello.yml"},
		"project/run.sh":    {0o755, zip.Deflate, "#!/bin/sh\n"},
	}
	for name, w := range want {
		if g, ok := got[name]; !ok || g != w {
			t.Errorf("%s = %+v (present %v), want %+v", name, g, ok, w)
		}
	}
	if _, ok := got["env/fifo"]; ok {
		t.Error("FIFO must be skipped")
	}
	for name := range got {
		if strings.HasPrefix(name, "/") || strings.Contains(name, "..") {
			t.Errorf("unsafe name %q", name)
		}
	}
}

func TestTransmitEmptyDir(t *testing.T) {
	var buf bytes.Buffer
	if err := Transmit(&buf, Job{PrivateDataDir: fstest.MapFS{}}); err != nil {
		t.Fatal(err)
	}
	kwargs, zr := decodeTransmit(t, buf.Bytes())
	if len(kwargs) != 0 || len(zr.File) != 0 {
		t.Errorf("kwargs = %v, files = %d", kwargs, len(zr.File))
	}
}

func TestTransmitValidates(t *testing.T) {
	if err := Transmit(io.Discard, Job{}); err == nil {
		t.Error("expected error without private data dir")
	}
	for _, k := range []string{"private_data_dir", "only_transmit_kwargs", "keepalive_seconds"} {
		err := Transmit(io.Discard, Job{Kwargs: map[string]any{k: 1}, PrivateDataDir: fstest.MapFS{}})
		if err == nil || !strings.Contains(err.Error(), k) {
			t.Errorf("%s in kwargs: err = %v", k, err)
		}
	}
}

// Transmit 的輸出經過 Process 的 zip 解析邏輯後，內容不變（不同大小涵蓋 base64 的各種 padding）。
func TestZipPayloadRoundTrip(t *testing.T) {
	for _, n := range []int{0, 1, 2, 3, 4, 5, 100_000} {
		data := bytes.Repeat([]byte{'x'}, n)
		var stream bytes.Buffer
		if err := streamDir(&stream, fstest.MapFS{"rc": {Data: []byte("0")}, "f": {Data: data}}); err != nil {
			t.Fatal(err)
		}
		stream.WriteString(`{"eof": true}` + "\n")

		var got []byte
		res, err := Process(&stream, Handler{Artifacts: func(zr *zip.Reader) error {
			f, err := zr.Open("f")
			if err != nil {
				return err
			}
			defer func() { _ = f.Close() }()
			got, err = io.ReadAll(f)
			return err
		}})
		if err != nil {
			t.Fatalf("n=%d: %v", n, err)
		}
		if !bytes.Equal(got, data) || res.RC == nil || *res.RC != 0 {
			t.Errorf("n=%d: round trip mismatch (rc %v)", n, res.RC)
		}
	}
}

// 以真實的檔案系統（os.DirFS）確認 symlink 與 FIFO 的判斷。
func TestTransmitDirFS(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "project"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "project", "hello.yml"), []byte("- hosts: all\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("hello.yml", filepath.Join(dir, "project", "site.yml")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "project", "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := Transmit(&buf, Job{PrivateDataDir: os.DirFS(dir)}); err != nil {
		t.Fatal(err)
	}
	_, zr := decodeTransmit(t, buf.Bytes())
	got := map[string]fs.FileMode{}
	for _, f := range zr.File {
		got[f.Name] = f.Mode()
	}
	want := map[string]fs.FileMode{
		"project/":          fs.ModeDir | 0o750,
		"project/hello.yml": 0o640,
		"project/site.yml":  fs.ModeSymlink | 0o777,
	}
	if len(got) != len(want) {
		t.Errorf("entries = %v, want %v", got, want)
	}
	for name, mode := range want {
		if got[name] != mode {
			t.Errorf("%s mode = %v, want %v", name, got[name], mode)
		}
	}
}
