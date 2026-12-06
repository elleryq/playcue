package runner

import (
	"archive/zip"
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
)

// Job 是送給 ansible-runner worker 的工作。
type Job struct {
	// Kwargs 是 ansible_runner.interface.run 的參數，例如 ident、playbook、
	// extravars、envvars、cmdline。不可包含上游 transmit 會移除的
	// private_data_dir、only_transmit_kwargs、keepalive_seconds（見 reservedKwargs）；
	// keepalive 改以 worker 端的 ANSIBLE_RUNNER_KEEPALIVE_SECONDS 設定。
	Kwargs map[string]any
	// PrivateDataDir 是 private data dir 的內容（project/、inventory/、env/ 等），
	// 打包成 zip 送出。內含 symlink 時，fsys 必須實作 fs.ReadLinkFS
	// （os.DirFS 與 fstest.MapFS 都有），symlink 會以 symlink 送出。
	PrivateDataDir fs.FS
}

// reservedKwargs 是上游 Transmitter 不會送給 worker 的參數：private data dir
// 由 worker 自己決定，另外兩個只給 transmit／worker 本身使用。
var reservedKwargs = []string{"private_data_dir", "only_transmit_kwargs", "keepalive_seconds"}

// Transmit 把 job 以 ansible-runner 的串流格式寫到 w，對應 `ansible-runner transmit`。
func Transmit(w io.Writer, job Job) error {
	for _, k := range reservedKwargs {
		if _, ok := job.Kwargs[k]; ok {
			return fmt.Errorf("runner: kwargs must not contain %s", k)
		}
	}
	if job.PrivateDataDir == nil {
		return errors.New("runner: private data dir is required")
	}
	kwargs := job.Kwargs
	if kwargs == nil {
		kwargs = map[string]any{}
	}

	bw := bufio.NewWriter(w)
	if err := writeLine(bw, map[string]any{"kwargs": kwargs}); err != nil {
		return err
	}
	if err := streamDir(bw, job.PrivateDataDir); err != nil {
		return err
	}
	if err := writeLine(bw, map[string]any{"eof": true}); err != nil {
		return err
	}
	return bw.Flush()
}

func writeLine(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("runner: encode stream line: %w", err)
	}
	b = append(b, '\n')
	if _, err := w.Write(b); err != nil {
		return fmt.Errorf("runner: write stream: %w", err)
	}
	return nil
}

// streamDir 把 fsys 打包成 zip，寫出 {"zipfile": N} 與 base64 的內容。
// 需要先知道 zip 的大小，因此先寫到暫存檔。
func streamDir(w io.Writer, fsys fs.FS) (err error) {
	// 暫存目錄依 os.TempDir（TMPDIR 或 /tmp）；容器映像檔中有可寫的 /tmp。
	tmp, err := os.CreateTemp("", "playcue-runner-*.zip")
	if err != nil {
		return fmt.Errorf("runner: create temp file: %w", err)
	}
	defer func() {
		err = errors.Join(err, tmp.Close(), os.Remove(tmp.Name()))
	}()

	if err := writeZip(tmp, fsys); err != nil {
		return err
	}
	size, err := tmp.Seek(0, io.SeekCurrent)
	if err != nil {
		return fmt.Errorf("runner: zip size: %w", err)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("runner: rewind zip: %w", err)
	}

	if err := writeLine(w, map[string]any{"zipfile": size}); err != nil {
		return err
	}
	enc := base64.NewEncoder(base64.StdEncoding, w)
	if _, err := io.Copy(enc, tmp); err != nil {
		return fmt.Errorf("runner: write zip: %w", err)
	}
	if err := enc.Close(); err != nil {
		return fmt.Errorf("runner: write zip: %w", err)
	}
	return nil
}

// writeZip 依上游 stream_dir 的方式打包：路徑相對於根目錄、保留權限與修改
// 時間、一般檔案以 deflate 壓縮、symlink 以連結目標為內容；FIFO、裝置等
// 特殊檔案略過。與上游不同的是目錄一定包含擁有者的 rwx 權限。
func writeZip(w io.Writer, fsys fs.FS) error {
	zw := zip.NewWriter(w)
	err := fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == "." {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()
		switch {
		case mode.IsDir(), mode.IsRegular(), mode&fs.ModeSymlink != 0:
		default:
			return nil // FIFO、socket、裝置等
		}

		hdr, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		hdr.Name = path
		switch {
		case mode.IsDir():
			hdr.Name += "/"
			hdr.Method = zip.Store
			// worker 解開目錄後會套用這裡的權限，再寫入目錄內的檔案；
			// 唯讀的目錄會讓之後的解壓縮失敗，因此一律給擁有者 rwx。
			hdr.SetMode(mode | 0o700)
			_, err = zw.CreateHeader(hdr)
			return err
		case mode&fs.ModeSymlink != 0:
			target, err := fs.ReadLink(fsys, path)
			if err != nil {
				return err
			}
			hdr.Method = zip.Store
			fw, err := zw.CreateHeader(hdr)
			if err != nil {
				return err
			}
			_, err = io.WriteString(fw, target)
			return err
		default:
			hdr.Method = zip.Deflate
			fw, err := zw.CreateHeader(hdr)
			if err != nil {
				return err
			}
			f, err := fsys.Open(path)
			if err != nil {
				return err
			}
			_, err = io.Copy(fw, f)
			return errors.Join(err, f.Close())
		}
	})
	if err != nil {
		return fmt.Errorf("runner: zip private data dir: %w", err)
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("runner: zip private data dir: %w", err)
	}
	return nil
}
