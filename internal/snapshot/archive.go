package snapshot

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"
)

// pack 把 fsys 的目錄、一般檔案與 symlink 寫成 gzip 壓縮的 tar。保留修改時間與是否可以執行，其他屬性不保留。
func pack(w io.Writer, fsys fs.FS) error {
	zw := gzip.NewWriter(w)
	tw := tar.NewWriter(zw)
	err := fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == "." {
			return err
		}
		return packEntry(tw, fsys, path, d)
	})
	return errors.Join(err, tw.Close(), zw.Close())
}

func packEntry(tw *tar.Writer, fsys fs.FS, path string, d fs.DirEntry) (err error) {
	info, err := d.Info()
	if err != nil {
		return err
	}
	h := &tar.Header{Name: path, Mode: 0o644, ModTime: info.ModTime().Truncate(time.Second)}
	if info.Mode()&0o111 != 0 {
		h.Mode = 0o755
	}
	switch mode := info.Mode(); {
	case mode.IsDir():
		h.Typeflag, h.Name, h.ModTime = tar.TypeDir, path+"/", time.Time{}
		return tw.WriteHeader(h)
	case mode&fs.ModeSymlink != 0:
		h.Typeflag, h.ModTime = tar.TypeSymlink, time.Time{}
		if h.Linkname, err = fs.ReadLink(fsys, path); err != nil {
			return err
		}
		return tw.WriteHeader(h)
	case !mode.IsRegular():
		return fmt.Errorf("%s: unsupported file type %s", path, mode.Type())
	}
	f, err := fsys.Open(path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	h.Typeflag, h.Size = tar.TypeReg, info.Size()
	if err := tw.WriteHeader(h); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

// blockSize 是估計佔用的磁碟空間的單位。
const blockSize = 4096

// unpack 把 pack 的結果解開到 root，回傳估計佔用的磁碟空間：每個項目（包含空檔案與目錄）至少一個區塊。
func unpack(root *os.Root, r io.Reader) (int64, error) {
	zr, err := gzip.NewReader(r)
	if err != nil {
		return 0, err
	}
	tr := tar.NewReader(zr)
	var size int64
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			// 讀到 gzip 的結尾，確認校驗碼，也讓呼叫端可以核對全部的內容。
			_, err = io.Copy(io.Discard, zr) //nolint:gosec // G110：不寫入任何地方，內容由 pack 產生
			return size, err
		}
		if err != nil {
			return 0, err
		}
		size += blockSize + (h.Size+blockSize-1)/blockSize*blockSize
		switch h.Typeflag {
		case tar.TypeDir:
			err = root.Mkdir(h.Name, 0o755)
		case tar.TypeSymlink:
			err = root.Symlink(h.Linkname, h.Name)
		case tar.TypeReg:
			err = unpackFile(root, h, tr)
		default:
			err = fmt.Errorf("%s: unsupported entry type %q", h.Name, h.Typeflag)
		}
		if err != nil {
			return 0, err
		}
	}
}

func unpackFile(root *os.Root, h *tar.Header, r io.Reader) error {
	perm := fs.FileMode(0o644)
	if h.Mode&0o111 != 0 {
		perm = 0o755
	}
	f, err := root.OpenFile(h.Name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r) // tar.Reader 只讀到這個檔案的結尾
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return root.Chtimes(h.Name, h.ModTime, h.ModTime)
}
