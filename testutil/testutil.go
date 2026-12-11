// Package testutil provides common helper functions for tests.
package testutil

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/googet/v3/goolib"
)

// GenGoo creates a name.noarch.version.goo package file in directory dir for
// the package with given pkgspec. When installed name.goo writes a file having
// same name as the package to the dst directory. The contents of this file is
// "name.noarch.version". Returns a RepoSpec for the goo package.
func GenGoo(t *testing.T, dir, dst string, ps goolib.PkgSpec) goolib.RepoSpec {
	t.Helper()
	return GenGooCompressed(t, dir, dst, ps, goolib.CompressionGzip)
}

// GenGooCompressed is like GenGoo, but compresses the package with format,
// which must be one of goolib.CompressionFormats().
func GenGooCompressed(t *testing.T, dir, dst string, ps goolib.PkgSpec, format string) goolib.RepoSpec {
	t.Helper()
	ps.Files = map[string]string{ps.Name: filepath.Join(dst, ps.Name)}
	b, err := json.Marshal(ps)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, ps.String()+".goo"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	modTime := time.Now()
	WritePackage(t, io.MultiWriter(h, f), format, []File{
		{Name: ps.Name, Mode: 0644, Body: []byte(ps.String()), ModTime: modTime},
		{Name: ps.Name + ".pkgspec", Mode: 0644, Body: b, ModTime: modTime},
	})
	return goolib.RepoSpec{
		Checksum:    fmt.Sprintf("%x", h.Sum(nil)),
		Source:      filepath.Base(f.Name()),
		PackageSpec: &ps,
	}
}

// File is a regular file entry in a package archive written by WritePackage.
type File struct {
	Name    string
	Mode    int64
	Body    []byte
	ModTime time.Time
}

// WritePackage writes files to w as a tar archive compressed with format,
// which must be one of goolib.CompressionFormats().
func WritePackage(t *testing.T, w io.Writer, format string, files []File) {
	t.Helper()
	cw, err := goolib.NewPackageWriter(w, format)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(cw)
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f.Name, Mode: f.Mode, Size: int64(len(f.Body)), ModTime: f.ModTime}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(f.Body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("error closing tar writer: %v", err)
	}
	if err := cw.Close(); err != nil {
		t.Fatalf("error closing %s writer: %v", format, err)
	}
}

// ServeGoo returns an HTTP server that serves files from dir.
func ServeGoo(t *testing.T, dir string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		absDir, err := filepath.Abs(dir)
		if err != nil {
			t.Fatal(err)
		}
		absPath, err := filepath.Abs(filepath.Join(absDir, r.URL.Path))
		if err != nil || !strings.HasPrefix(absPath, absDir) {
			http.Error(w, "Invalid file name", http.StatusBadRequest)
			return
		}
		f, err := os.Open(absPath)
		if err != nil {
			t.Logf("couldn't find file: %v", r.URL.Path)
			http.Error(w, "couldn't find requested file", http.StatusNotFound)
		} else {
			io.Copy(w, f)
			f.Close()
		}
	}))
}

// TreeSnapshot records every path under root, including root itself as ".",
// with its mode, size, modification time and, for a regular file, the SHA-256
// of its contents. It returns nil if root doesn't exist, so comparing two
// snapshots also shows whether root was created or removed.
//
// Each path's metadata comes from os.Lstat, not from the directory listing.
// On Windows a listing reports the copy of an entry's metadata that NTFS
// keeps in the parent directory, which can lag the entry itself: after a
// file is created in a directory, the parent can keep listing the
// directory's older modification time until something, such as this walk,
// opens the directory. Two listing-based snapshots of an unchanged tree
// could then differ.
func TreeSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	if _, err := os.Lstat(root); os.IsNotExist(err) {
		return nil
	}
	s := map[string]string{}
	err := filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		v := fmt.Sprintf("%v %d %d", fi.Mode(), fi.Size(), fi.ModTime().UnixNano())
		if fi.Mode().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			v += fmt.Sprintf(" %x", sha256.Sum256(b))
		}
		s[filepath.ToSlash(rel)] = v
		return nil
	})
	if err != nil {
		t.Fatalf("walking %q: %v", root, err)
	}
	return s
}

// BuildTar writes entries via fn into a raw tar byte slice.
func BuildTar(t *testing.T, fn func(t *testing.T, tw *tar.Writer)) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	fn(t, tw)
	if err := tw.Close(); err != nil {
		t.Fatalf("tar.Writer.Close() failed: %v", err)
	}
	return buf.Bytes()
}

// PatchFirstTarTypeflag replaces the typeflag byte of the first tar header
// block in rawTar and recomputes its octal checksum.
func PatchFirstTarTypeflag(t *testing.T, rawTar []byte, typeflag byte) []byte {
	t.Helper()
	const (
		tarBlockSize      = 512
		tarChecksumStart  = 148
		tarChecksumEnd    = 156
		tarTypeflagOffset = 156
	)
	if len(rawTar) < tarBlockSize {
		t.Fatalf("rawTar length = %d, want at least %d bytes", len(rawTar), tarBlockSize)
	}
	out := bytes.Clone(rawTar)
	out[tarTypeflagOffset] = typeflag
	// POSIX tar computes the octal checksum over the 512-byte header with the
	// 8-byte checksum field filled with ASCII spaces.
	for i := tarChecksumStart; i < tarChecksumEnd; i++ {
		out[i] = ' '
	}
	var sum int
	for _, b := range out[:tarBlockSize] {
		sum += int(b)
	}
	copy(out[tarChecksumStart:tarChecksumEnd], fmt.Sprintf("%06o\x00 ", sum))
	return out
}

// ServeBytes returns an httptest.Server that serves payload on GET and answers
// HEAD with Content-Length without incrementing the returned GET counter.
func ServeBytes(t *testing.T, payload []byte) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		if r.Method == http.MethodHead {
			return
		}
		gets.Add(1)
		w.Write(payload)
	}))
	t.Cleanup(srv.Close)
	return srv, &gets
}

// Umask returns the process umask on Unix by creating a probe file with mode
// 0777 in a temporary directory. On Windows it returns 0.
func Umask(t *testing.T) os.FileMode {
	t.Helper()
	if runtime.GOOS == "windows" {
		return 0
	}
	probe := filepath.Join(t.TempDir(), "umask-probe")
	f, err := os.OpenFile(probe, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0777)
	if err != nil {
		t.Fatalf("os.OpenFile(%q) failed: %v", probe, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close(%q) failed: %v", probe, err)
	}
	fi, err := os.Lstat(probe)
	if err != nil {
		t.Fatalf("os.Lstat(%q) failed: %v", probe, err)
	}
	return 0777 &^ fi.Mode().Perm()
}
