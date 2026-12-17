/*
Copyright 2016 Google Inc. All Rights Reserved.
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at
    http://www.apache.org/licenses/LICENSE-2.0
Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package download

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/google/go-cmp/cmp"
	"github.com/google/googet/v3/client"
	"github.com/google/googet/v3/goolib"
	"github.com/google/googet/v3/oswrap"
	"github.com/google/googet/v3/testutil"
	"github.com/google/logger"
	"google.golang.org/api/googleapi"
)

// testLog receives the log output of the tests.
var testLog syncBuffer

func init() {
	logger.Init("test", true, false, &testLog)
}

// syncBuffer is a bytes.Buffer that is safe for concurrent use.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// take returns the buffered output and empties the buffer.
func (b *syncBuffer) take() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.buf.String()
	b.buf.Reset()
	return s
}

func TestDownload(t *testing.T) {
	r := bytes.NewReader([]byte("some content"))
	tempDir, err := os.MkdirTemp("", "")
	if err != nil {
		t.Fatalf("error creating temp directory: %v", err)
	}
	defer oswrap.RemoveAll(tempDir)

	chksum := goolib.Checksum(r)
	if _, err := r.Seek(0, 0); err != nil {
		t.Errorf("error seeking to front of reader: %v", err)
	}
	tempFile := path.Join(tempDir, "test")
	if err := download(r, int64(r.Len()), tempFile, chksum); err != nil {
		t.Errorf("error downloading and checking checksum: %v", err)
	}
	if err := download(r, int64(r.Len()), tempFile, "notachecksum"); err == nil {
		t.Error("wanted but did not recieve checksum error")
	}
}

func TestDownloadUnknownSize(t *testing.T) {
	content := []byte("some content")
	chksum := goolib.Checksum(bytes.NewReader(content))
	tempFile := path.Join(t.TempDir(), "test")
	// A size of 0 means the total is unknown; the checksum must still verify.
	if err := download(bytes.NewReader(content), 0, tempFile, chksum); err != nil {
		t.Errorf("error downloading with unknown size: %v", err)
	}
	got, err := os.ReadFile(tempFile)
	if err != nil {
		t.Fatalf("error reading downloaded file: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("downloaded contents = %q, want %q", got, content)
	}
}

// failingReader returns data and then err.
type failingReader struct {
	data []byte
	err  error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

// TestDownloadFailureRemovesFile checks that download, which the GCS path
// uses, removes dst on any error, so no empty, partial or corrupt file is left.
func TestDownloadFailureRemovesFile(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789"), 100)
	chksum := goolib.Checksum(bytes.NewReader(payload))
	readErr := errors.New("connection reset")
	for _, tc := range []struct {
		desc    string
		r       io.Reader
		chksum  string
		wantErr error
	}{
		{desc: "checksum mismatch", r: bytes.NewReader(payload), chksum: "badsum"},
		{desc: "read fails partway", r: &failingReader{data: payload[:400], err: readErr}, chksum: chksum, wantErr: readErr},
		{desc: "read fails before any data", r: &failingReader{err: readErr}, chksum: chksum, wantErr: readErr},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			dst := filepath.Join(t.TempDir(), "pkg.goo")
			err := download(tc.r, int64(len(payload)), dst, tc.chksum)
			if err == nil {
				t.Fatal("download() = nil, want an error")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Errorf("download() = %v, want %v", err, tc.wantErr)
			}
			assertNoFile(t, dst)
		})
	}
}

// rangeServer serves payload, advertising range support on HEAD. When
// honorRange is false it answers ranged GETs with the whole file and 200 OK,
// as some proxies do. When rejectHEAD is true it answers HEAD with 405.
func rangeServer(t *testing.T, payload []byte, honorRange, rejectHEAD bool, requests *[]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests = append(*requests, r.Method+" "+r.Header.Get("Range"))
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Method == http.MethodHead && rejectHEAD {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			return
		}
		if rng := r.Header.Get("Range"); rng != "" && honorRange {
			start, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-"))
			if err != nil {
				t.Errorf("bad Range header %q: %v", rng, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if start >= len(payload) {
				w.Header().Set("Content-Range", "bytes */"+strconv.Itoa(len(payload)))
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)-start))
			w.WriteHeader(http.StatusPartialContent)
			w.Write(payload[start:])
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Write(payload)
	}))
}

// methodServer answers HEAD requests with head and GET requests with get,
// and counts the requests it receives per method.
type methodServer struct {
	*httptest.Server
	mu     sync.Mutex
	counts map[string]int
}

func newMethodServer(t *testing.T, head, get http.HandlerFunc) *methodServer {
	t.Helper()
	s := &methodServer{counts: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.counts[r.Method]++
		s.mu.Unlock()
		switch r.Method {
		case http.MethodHead:
			head(w, r)
		case http.MethodGet:
			get(w, r)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *methodServer) count(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts[method]
}

// statusHandler answers every request with code and no body.
func statusHandler(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

// headOK answers HEAD with the payload size, advertising range support only
// when ranges is true.
func headOK(size int, ranges bool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if ranges {
			w.Header().Set("Accept-Ranges", "bytes")
		}
		w.Header().Set("Content-Length", strconv.Itoa(size))
	}
}

// resetConn closes the connection before sending any response headers.
func resetConn(w http.ResponseWriter, _ *http.Request) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		panic(err)
	}
	if tc, ok := conn.(interface{ SetLinger(int) error }); ok {
		tc.SetLinger(0) // Send RST rather than FIN.
	}
	conn.Close()
}

// assertNoFile fails the test if path exists.
func assertNoFile(t *testing.T, path string) {
	t.Helper()
	fi, err := os.Stat(path)
	if err == nil {
		t.Errorf("%s exists with %d bytes after a failed download, want no file", filepath.Base(path), fi.Size())
	} else if !os.IsNotExist(err) {
		t.Errorf("os.Stat(%s) = %v, want IsNotExist", path, err)
	}
}

func TestPackageHTTP(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789"), 100)
	chksum := goolib.Checksum(bytes.NewReader(payload))
	downloader, err := client.NewDownloader("")
	if err != nil {
		t.Fatalf("client.NewDownloader: %v", err)
	}
	for _, tc := range []struct {
		desc       string
		existing   []byte // Contents written to dst before the download.
		honorRange bool
		rejectHEAD bool
		wantGETs   []string
	}{
		{
			// An empty destination still asks for bytes=0-; the server may
			// answer 200 or 206 and either way nothing is on disk to keep.
			desc:     "fresh download",
			wantGETs: []string{"GET bytes=0-"},
		},
		{
			desc:       "resumed download",
			existing:   payload[:400],
			honorRange: true,
			wantGETs:   []string{"GET bytes=400-"},
		},
		{
			desc:     "server ignores range",
			existing: payload[:400],
			wantGETs: []string{"GET bytes=400-"},
		},
		{
			// A failed HEAD may only mean the server rejects HEAD, so the
			// partial file is still resumed.
			desc:       "HEAD rejected",
			existing:   payload[:400],
			honorRange: true,
			rejectHEAD: true,
			wantGETs:   []string{"GET bytes=400-"},
		},
		{
			desc:       "HEAD rejected and server ignores range",
			existing:   payload[:400],
			rejectHEAD: true,
			wantGETs:   []string{"GET bytes=400-"},
		},
		{
			desc:       "HEAD rejected and existing file not smaller",
			existing:   bytes.Repeat([]byte("x"), len(payload)),
			honorRange: true,
			rejectHEAD: true,
			wantGETs:   []string{"GET bytes=1000-", "GET "},
		},
		{
			desc:     "already downloaded",
			existing: payload,
			wantGETs: nil,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			var requests []string
			srv := rangeServer(t, payload, tc.honorRange, tc.rejectHEAD, &requests)
			defer srv.Close()

			dst := filepath.Join(t.TempDir(), "pkg.goo")
			if tc.existing != nil {
				if err := os.WriteFile(dst, tc.existing, 0644); err != nil {
					t.Fatalf("writing existing file: %v", err)
				}
			}
			if err := packageHTTP(context.Background(), srv.URL+"/pkg.goo", dst, chksum, downloader); err != nil {
				t.Fatalf("packageHTTP() = %v, want nil", err)
			}
			got, err := os.ReadFile(dst)
			if err != nil {
				t.Fatalf("reading downloaded file: %v", err)
			}
			if !bytes.Equal(got, payload) {
				t.Errorf("downloaded %d bytes, want %d bytes matching the payload", len(got), len(payload))
			}
			var gets []string
			for _, r := range requests {
				if strings.HasPrefix(r, "GET") {
					gets = append(gets, r)
				}
			}
			if !slices.Equal(gets, tc.wantGETs) {
				t.Errorf("GET requests = %q, want %q", gets, tc.wantGETs)
			}
		})
	}

	t.Run("checksum mismatch removes file", func(t *testing.T) {
		var requests []string
		srv := rangeServer(t, payload, true, false, &requests)
		defer srv.Close()
		dst := filepath.Join(t.TempDir(), "pkg.goo")
		if err := packageHTTP(context.Background(), srv.URL+"/pkg.goo", dst, "badsum", downloader); err == nil {
			t.Fatal("packageHTTP() with bad checksum = nil, want error")
		}
		if _, err := os.Stat(dst); !os.IsNotExist(err) {
			t.Errorf("os.Stat(dst) after checksum mismatch = %v, want IsNotExist", err)
		}
	})
}

func TestExtractPkgSiblingTraversal(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "foo.goo")
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	// ExtractPkg extracts foo.goo to dir/foo, so this entry targets the sibling
	// dir/foo-evil, whose path has dir/foo as a string prefix.
	body := []byte("escaped")
	if err := tw.WriteHeader(&tar.Header{Name: "../foo-evil/x", Mode: 0644, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := ExtractPkg(src); err == nil || !strings.Contains(err.Error(), "path traversal") {
		t.Errorf("ExtractPkg error = %v, want a path traversal error", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "foo-evil", "x")); !os.IsNotExist(err) {
		t.Errorf("ExtractPkg wrote outside the destination directory: stat error = %v", err)
	}
}

// TestPackageHTTPFailureLeavesNoEmptyFile checks that a failed HTTP download
// never leaves a 0-byte file at dst, however dst came to be empty.
func TestPackageHTTPFailureLeavesNoEmptyFile(t *testing.T) {
	setRetryDelay(t, func(int) time.Duration { return 0 })
	payload := bytes.Repeat([]byte("0123456789"), 100)
	chksum := goolib.Checksum(bytes.NewReader(payload))
	downloader, err := client.NewDownloader("")
	if err != nil {
		t.Fatalf("client.NewDownloader: %v", err)
	}
	for _, tc := range []struct {
		desc     string
		existing []byte // Written to dst before the download; nil means no file.
		head     http.HandlerFunc
		get      http.HandlerFunc
	}{
		{
			desc: "no file and 404",
			head: statusHandler(http.StatusNotFound),
			get:  statusHandler(http.StatusNotFound),
		},
		{
			desc: "no file and connection reset before headers",
			head: headOK(len(payload), true),
			get:  resetConn,
		},
		{
			// Without Accept-Ranges, restart() truncates the partial file
			// before the GET fails.
			desc:     "partial file truncated by restart then 503",
			existing: payload[:400],
			head:     headOK(len(payload), false),
			get:      statusHandler(http.StatusServiceUnavailable),
		},
		{
			// A full-size file with the wrong checksum is
			// truncated before the GET fails.
			desc:     "full-size corrupt file then 404",
			existing: bytes.Repeat([]byte("x"), len(payload)),
			head:     headOK(len(payload), true),
			get:      statusHandler(http.StatusNotFound),
		},
		{
			// An empty file left by an older googet.
			desc:     "empty file left behind then 404",
			existing: []byte{},
			head:     statusHandler(http.StatusNotFound),
			get:      statusHandler(http.StatusNotFound),
		},
		{
			desc:     "empty file left behind then connection reset",
			existing: []byte{},
			head:     headOK(len(payload), true),
			get:      resetConn,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			srv := newMethodServer(t, tc.head, tc.get)
			dst := filepath.Join(t.TempDir(), "pkg.goo")
			if tc.existing != nil {
				if err := os.WriteFile(dst, tc.existing, 0644); err != nil {
					t.Fatalf("writing existing file: %v", err)
				}
			}
			if err := Package(context.Background(), srv.URL+"/pkg.goo", dst, chksum, downloader); err == nil {
				t.Fatal("Package() = nil, want an error")
			}
			if srv.count(http.MethodGet) == 0 {
				t.Errorf("server got no GET request, want at least 1")
			}
			assertNoFile(t, dst)
		})
	}
}

func TestLatest(t *testing.T) {
	// Each package payload names its own arch so the test can tell which
	// spec was downloaded.
	payloads := map[string][]byte{
		"/pkgs/foo.x86_64.goo": []byte("foo x86_64"),
		"/pkgs/foo.arm64.goo":  []byte("foo arm64"),
		"/pkgs/bar.x86_64.goo": []byte("bar x86_64"),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, ok := payloads[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		if r.Method == http.MethodGet {
			w.Write(payload)
		}
	}))
	defer srv.Close()

	repoSpec := func(name, arch string) goolib.RepoSpec {
		return goolib.RepoSpec{
			Checksum:    goolib.Checksum(bytes.NewReader(payloads["/pkgs/"+name+"."+arch+".goo"])),
			Source:      "pkgs/" + name + "." + arch + ".goo",
			PackageSpec: &goolib.PkgSpec{Name: name, Version: "1.0.0@1", Arch: arch},
		}
	}
	rm := client.RepoMap{
		srv.URL + "/repo": client.Repo{
			Packages: []goolib.RepoSpec{
				repoSpec("foo", "arm64"),
				repoSpec("foo", "x86_64"),
				repoSpec("bar", "x86_64"),
			},
		},
	}
	downloader, err := client.NewDownloader("")
	if err != nil {
		t.Fatalf("client.NewDownloader: %v", err)
	}
	hostArchs := []string{"noarch", "x86_64"}

	for _, tc := range []struct {
		desc     string
		pi       goolib.PackageInfo
		wantArch string // Empty means an error is expected.
	}{
		{
			desc:     "requested arch differs from host",
			pi:       goolib.PackageInfo{Name: "foo", Arch: "arm64"},
			wantArch: "arm64",
		},
		{
			desc:     "requested arch matches host",
			pi:       goolib.PackageInfo{Name: "foo", Arch: "x86_64"},
			wantArch: "x86_64",
		},
		{
			desc:     "no arch uses host preference",
			pi:       goolib.PackageInfo{Name: "foo"},
			wantArch: "x86_64",
		},
		{
			desc: "requested arch unavailable",
			pi:   goolib.PackageInfo{Name: "bar", Arch: "arm64"},
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			dst, _, err := Latest(context.Background(), tc.pi, t.TempDir(), rm, hostArchs, downloader)
			if tc.wantArch == "" {
				if err == nil {
					t.Fatalf("Latest(%+v) = %q, nil; want error", tc.pi, dst)
				}
				return
			}
			if err != nil {
				t.Fatalf("Latest(%+v) = %v, want nil", tc.pi, err)
			}
			wantBase := goolib.PackageInfo{Name: tc.pi.Name, Arch: tc.wantArch, Ver: "1.0.0@1"}.PkgName()
			if got := filepath.Base(dst); got != wantBase {
				t.Errorf("Latest(%+v) saved %q, want %q", tc.pi, got, wantBase)
			}
			got, err := os.ReadFile(dst)
			if err != nil {
				t.Fatalf("reading downloaded file: %v", err)
			}
			if want := payloads["/pkgs/"+tc.pi.Name+"."+tc.wantArch+".goo"]; !bytes.Equal(got, want) {
				t.Errorf("Latest(%+v) downloaded %q, want %q", tc.pi, got, want)
			}
		})
	}
}

// step scripts one GET response of stepServer. The zero value sends the
// whole requested range.
type step struct {
	hang    bool          // Stall before sending headers.
	status  int           // If nonzero, send only this status.
	stall   int           // If nonzero, stall after sending this many bytes.
	trickle time.Duration // If nonzero, send trickleChunk-byte chunks this far apart.
}

// trickleChunk is the size of the chunks a trickle step sends.
const trickleChunk = 4

// stepServer serves payload with range support, answering the i-th GET as
// steps[i] describes and every later GET in full. It records the Range
// header of every GET in ranges, which is safe to read once the server is
// closed.
func stepServer(payload []byte, steps []step, ranges *[]string) *httptest.Server {
	var mu sync.Mutex
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			return
		}
		mu.Lock()
		var s step
		if i := len(*ranges); i < len(steps) {
			s = steps[i]
		}
		*ranges = append(*ranges, r.Header.Get("Range"))
		mu.Unlock()
		if s.hang {
			<-r.Context().Done()
			return
		}
		if s.status != 0 {
			w.WriteHeader(s.status)
			return
		}
		start, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(r.Header.Get("Range"), "bytes="), "-"))
		body := payload[start:]
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusPartialContent)
		switch {
		case s.trickle != 0:
			for chunk := range slices.Chunk(body, trickleChunk) {
				w.Write(chunk)
				w.(http.Flusher).Flush()
				time.Sleep(s.trickle)
			}
		case s.stall != 0:
			w.Write(body[:s.stall])
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			w.Write(body)
		}
	}))
}

// stallDownloader returns a Downloader whose response headers and bodies
// stall after timeout, without changing the transport of http.DefaultClient.
func stallDownloader(timeout time.Duration) *client.Downloader {
	return &client.Downloader{
		HTTPClient:   &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: timeout}},
		StallTimeout: timeout,
	}
}

// setRetryDelay replaces retryDelay for the rest of the test.
func setRetryDelay(t *testing.T, d func(int) time.Duration) {
	t.Helper()
	old := retryDelay
	retryDelay = d
	t.Cleanup(func() { retryDelay = old })
}

func TestPackageRetries(t *testing.T) {
	if d1, d2 := retryDelay(1), retryDelay(2); d1 != time.Second || d2 != 2*time.Second {
		t.Fatalf("retryDelay(1), retryDelay(2) = %v, %v; want 1s, 2s", d1, d2)
	}
	setRetryDelay(t, func(int) time.Duration { return 0 })
	payload := bytes.Repeat([]byte("0123456789"), 100)
	chksum := goolib.Checksum(bytes.NewReader(payload))
	const timeout = 400 * time.Millisecond
	downloader := stallDownloader(timeout)

	for _, tc := range []struct {
		desc       string
		timeout    time.Duration // If nonzero, overrides the stall timeout.
		steps      []step
		wantRanges []string
		wantErr    bool
	}{
		{
			desc:       "stall mid-body resumes",
			steps:      []step{{stall: 400}},
			wantRanges: []string{"bytes=0-", "bytes=400-"},
		},
		{
			desc:       "stall before headers is retried",
			steps:      []step{{hang: true}},
			wantRanges: []string{"bytes=0-", "bytes=0-"},
		},
		{
			// The whole body takes longer than the timeout, so a stall timer
			// that progress did not reset would fire, but each gap is a small
			// fraction of it, leaving slack for scheduling delays on a loaded
			// runner under -race. The subtest setup asserts that the body outlasts
			// the timeout.
			desc:       "slow but progressing body is not interrupted",
			timeout:    2 * time.Second,
			steps:      []step{{trickle: 10 * time.Millisecond}},
			wantRanges: []string{"bytes=0-"},
		},
		{
			desc:       "server error is retried until maxAttempts",
			steps:      slices.Repeat([]step{{status: http.StatusServiceUnavailable}}, maxAttempts),
			wantRanges: slices.Repeat([]string{"bytes=0-"}, maxAttempts),
			wantErr:    true,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			dl, stallTimeout := downloader, timeout
			if tc.timeout != 0 {
				dl, stallTimeout = stallDownloader(tc.timeout), tc.timeout
			}
			for _, s := range tc.steps {
				if s.trickle == 0 {
					continue
				}
				// A trickled body must outlast the stall timeout, or a timer
				// that progress did not reset would never fire. The client
				// reads the last chunk before the server's final sleep, so
				// the body lasts one gap less than the number of chunks.
				gaps := (len(payload)+trickleChunk-1)/trickleChunk - 1
				if total := time.Duration(gaps) * s.trickle; total <= stallTimeout {
					t.Fatalf("trickled body takes %v, want more than the %v stall timeout", total, stallTimeout)
				}
			}
			var ranges []string
			srv := stepServer(payload, tc.steps, &ranges)
			dst := filepath.Join(t.TempDir(), "pkg.goo")
			err := Package(context.Background(), srv.URL+"/pkg.goo", dst, chksum, dl)
			srv.Close()
			switch {
			case tc.wantErr:
				if err == nil {
					t.Error("Package() = nil, want an error")
				}
			case err != nil:
				t.Fatalf("Package() = %v, want nil", err)
			default:
				got, err := os.ReadFile(dst)
				if err != nil {
					t.Fatalf("reading downloaded file: %v", err)
				}
				if !bytes.Equal(got, payload) {
					t.Errorf("downloaded %d bytes, want %d bytes matching the payload", len(got), len(payload))
				}
			}
			if !slices.Equal(ranges, tc.wantRanges) {
				t.Errorf("GET ranges = %q, want %q", ranges, tc.wantRanges)
			}
		})
	}
}

// timeoutError is a net.Error that reports a timeout.
type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

// TestIsPermanent checks that only 4xx statuses other than 408, 425 and 429,
// and a missing GCS object, are permanent.
func TestIsPermanent(t *testing.T) {
	status := func(code int) error {
		return &statusError{url: "http://example.com/pkg.goo", code: code, status: fmt.Sprintf("%d %s", code, http.StatusText(code))}
	}
	for _, tc := range []struct {
		desc string
		err  error
		want bool
	}{
		{"400", status(http.StatusBadRequest), true},
		{"401", status(http.StatusUnauthorized), true},
		{"403", status(http.StatusForbidden), true},
		{"404", status(http.StatusNotFound), true},
		{"410", status(http.StatusGone), true},
		{"wrapped 404", fmt.Errorf("attempt: %w", status(http.StatusNotFound)), true},
		{"304", status(http.StatusNotModified), false},
		{"408", status(http.StatusRequestTimeout), false},
		{"425", status(http.StatusTooEarly), false},
		{"429", status(http.StatusTooManyRequests), false},
		{"500", status(http.StatusInternalServerError), false},
		{"503", status(http.StatusServiceUnavailable), false},
		{"GCS object not found", storage.ErrObjectNotExist, true},
		{"googleapi 403", &googleapi.Error{Code: http.StatusForbidden}, true},
		{"wrapped googleapi 403", fmt.Errorf("open: %w", &googleapi.Error{Code: http.StatusForbidden}), true},
		{"googleapi 404", &googleapi.Error{Code: http.StatusNotFound}, true},
		{"googleapi 408", &googleapi.Error{Code: http.StatusRequestTimeout}, false},
		{"googleapi 425", &googleapi.Error{Code: http.StatusTooEarly}, false},
		{"googleapi 429", &googleapi.Error{Code: http.StatusTooManyRequests}, false},
		{"googleapi 503", &googleapi.Error{Code: http.StatusServiceUnavailable}, false},
		{"net timeout", &url.Error{Op: "Get", URL: "http://example.com", Err: timeoutError{}}, false},
		{"stall", fmt.Errorf("downloading x: %w", client.ErrStalled), false},
		{"context deadline", context.DeadlineExceeded, false},
		{"checksum mismatch", errors.New("checksum doesn't match: got a, want b"), false},
		{"nil", nil, false},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			if got := IsPermanent(tc.err); got != tc.want {
				t.Errorf("IsPermanent(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestIsAuthFailure(t *testing.T) {
	status := func(code int) error {
		return &statusError{url: "http://example.com/pkg.goo", code: code, status: fmt.Sprintf("%d %s", code, http.StatusText(code))}
	}
	for _, tc := range []struct {
		desc string
		err  error
		want bool
	}{
		{"401", status(http.StatusUnauthorized), true},
		{"403", status(http.StatusForbidden), true},
		{"407", status(http.StatusProxyAuthRequired), true},
		{"wrapped 407", fmt.Errorf("attempt: %w", status(http.StatusProxyAuthRequired)), true},
		{"googleapi 401", &googleapi.Error{Code: http.StatusUnauthorized}, true},
		{"googleapi 403", &googleapi.Error{Code: http.StatusForbidden}, true},
		{"googleapi 407", &googleapi.Error{Code: http.StatusProxyAuthRequired}, true},
		{"404", status(http.StatusNotFound), false},
		{"410", status(http.StatusGone), false},
		{"googleapi 404", &googleapi.Error{Code: http.StatusNotFound}, false},
		{"other", errors.New("other"), false},
		{"nil", nil, false},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			if got := IsAuthFailure(tc.err); got != tc.want {
				t.Errorf("IsAuthFailure(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestPackageRetriesByStatus checks that Package stops after one attempt on a
// permanent GET status and retries the rest up to maxAttempts.
func TestPackageRetriesByStatus(t *testing.T) {
	setRetryDelay(t, func(int) time.Duration { return 0 })
	payload := bytes.Repeat([]byte("0123456789"), 100)
	chksum := goolib.Checksum(bytes.NewReader(payload))
	downloader, err := client.NewDownloader("")
	if err != nil {
		t.Fatalf("client.NewDownloader: %v", err)
	}
	for _, tc := range []struct {
		code     int
		wantGETs int
	}{
		{http.StatusNotFound, 1},
		{http.StatusTooManyRequests, maxAttempts},
		{http.StatusServiceUnavailable, maxAttempts},
	} {
		t.Run(strconv.Itoa(tc.code), func(t *testing.T) {
			srv := newMethodServer(t, headOK(len(payload), true), statusHandler(tc.code))
			err := Package(context.Background(), srv.URL+"/pkg.goo", filepath.Join(t.TempDir(), "pkg.goo"), chksum, downloader)
			var sErr *statusError
			if !errors.As(err, &sErr) || sErr.code != tc.code {
				t.Errorf("Package() = %v, want a *statusError with code %d", err, tc.code)
			}
			if got := srv.count(http.MethodGet); got != tc.wantGETs {
				t.Errorf("GET requests = %d, want %d", got, tc.wantGETs)
			}
		})
	}

	// Only the GET status is classified, so a 404 HEAD followed by a good
	// GET succeeds on the first attempt.
	t.Run("HEAD 404 then GET 200", func(t *testing.T) {
		srv := newMethodServer(t, statusHandler(http.StatusNotFound), func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.Write(payload)
		})
		dst := filepath.Join(t.TempDir(), "pkg.goo")
		if err := Package(context.Background(), srv.URL+"/pkg.goo", dst, chksum, downloader); err != nil {
			t.Fatalf("Package() = %v, want nil", err)
		}
		if got := srv.count(http.MethodGet); got != 1 {
			t.Errorf("GET requests = %d, want 1", got)
		}
	})
}

// TestPackageRetriesChecksumMismatch checks that a checksum mismatch is retried
// and that the retry starts from an empty file.
func TestPackageRetriesChecksumMismatch(t *testing.T) {
	setRetryDelay(t, func(int) time.Duration { return 0 })
	payload := bytes.Repeat([]byte("0123456789"), 100)
	chksum := goolib.Checksum(bytes.NewReader(payload))
	downloader, err := client.NewDownloader("")
	if err != nil {
		t.Fatalf("client.NewDownloader: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "pkg.goo")
	var gets atomic.Int32
	var sizeAtRetry atomic.Int64
	srv := newMethodServer(t, headOK(len(payload), true), func(w http.ResponseWriter, r *http.Request) {
		if gets.Add(1) == 1 {
			// A corrupt body shorter than the payload. If it were kept, the
			// retry would resume from it instead of starting from an empty
			// file; a full-length leftover would be truncated either way.
			corrupt := bytes.Repeat([]byte("x"), len(payload)/2)
			w.Header().Set("Content-Length", strconv.Itoa(len(corrupt)))
			w.Write(corrupt)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		// packageHTTP has reopened dst by now; the corrupt bytes must be gone.
		if fi, err := os.Stat(dst); err == nil {
			sizeAtRetry.Store(fi.Size())
		}
		w.Write(payload)
	})
	if err := Package(context.Background(), srv.URL+"/pkg.goo", dst, chksum, downloader); err != nil {
		t.Fatalf("Package() = %v, want nil", err)
	}
	if got := srv.count(http.MethodGet); got != 2 {
		t.Errorf("GET requests = %d, want 2", got)
	}
	if got := sizeAtRetry.Load(); got != 0 {
		t.Errorf("dst had %d bytes when the retry started, want 0", got)
	}
	if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, payload) {
		t.Errorf("downloaded file = %d bytes, %v; want the payload", len(got), err)
	}
}

func TestPackageGCSRetries(t *testing.T) {
	setRetryDelay(t, func(int) time.Duration { return 0 })
	payload := bytes.Repeat([]byte("0123456789"), 100)
	chksum := goolib.Checksum(bytes.NewReader(payload))
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		if attempts.Add(1) == 1 {
			w.Write(payload[:200])
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		w.Write(payload)
	}))
	defer srv.Close()
	t.Setenv("STORAGE_EMULATOR_HOST", srv.URL)

	dst := filepath.Join(t.TempDir(), "pkg.goo")
	if err := Package(context.Background(), "gs://bkt/pkg.goo", dst, chksum, stallDownloader(250*time.Millisecond)); err != nil {
		t.Fatalf("Package(gs://bkt/pkg.goo) = %v, want nil", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("reading downloaded file: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("downloaded %d bytes, want %d bytes matching the payload", len(got), len(payload))
	}
	if got := attempts.Load(); got != 2 {
		t.Errorf("GCS attempts = %d, want 2", got)
	}
}

// TestPackageGCSFailureLeavesNoFile checks end to end through the GCS emulator
// that dst doesn't exist after the last attempt fails.
func TestPackageGCSFailureLeavesNoFile(t *testing.T) {
	setRetryDelay(t, func(int) time.Duration { return 0 })
	payload := bytes.Repeat([]byte("0123456789"), 100)
	chksum := goolib.Checksum(bytes.NewReader(payload))
	for _, tc := range []struct {
		desc    string
		handler http.HandlerFunc
	}{
		{
			desc: "checksum mismatch on every attempt",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
				w.Write(bytes.Repeat([]byte("x"), len(payload)))
			},
		},
		{
			desc: "body cut short on every attempt",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
				w.Write(payload[:400])
				w.(http.Flusher).Flush()
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					conn.Close()
				}
			},
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()
			t.Setenv("STORAGE_EMULATOR_HOST", srv.URL)
			dst := filepath.Join(t.TempDir(), "pkg.goo")
			if err := Package(context.Background(), "gs://bkt/pkg.goo", dst, chksum, stallDownloader(2*time.Second)); err == nil {
				t.Fatal("Package(gs://bkt/pkg.goo) = nil, want an error")
			}
			assertNoFile(t, dst)
		})
	}
}

// TestPackageGCSDoesNotRetryNotFound checks that a missing GCS object is not
// retried.
func TestPackageGCSDoesNotRetryNotFound(t *testing.T) {
	setRetryDelay(t, func(int) time.Duration { return 0 })
	srv := newMethodServer(t, http.NotFound, http.NotFound)
	t.Setenv("STORAGE_EMULATOR_HOST", srv.URL)
	dst := filepath.Join(t.TempDir(), "pkg.goo")
	err := Package(context.Background(), "gs://bkt/pkg.goo", dst, "sum", stallDownloader(2*time.Second))
	if !client.IsGCSNotFound(err) {
		t.Errorf("Package(gs://bkt/pkg.goo) = %v, want an error that client.IsGCSNotFound accepts", err)
	}
	if got := srv.count(http.MethodGet) + srv.count(http.MethodHead); got != 1 {
		t.Errorf("GCS requests = %d, want 1", got)
	}
	assertNoFile(t, dst)
}

func TestPackageResumesAfterGivingUp(t *testing.T) {
	var gotRetries []int
	setRetryDelay(t, func(retry int) time.Duration {
		gotRetries = append(gotRetries, retry)
		return 0
	})
	payload := bytes.Repeat([]byte("0123456789"), 100)
	chksum := goolib.Checksum(bytes.NewReader(payload))
	downloader := stallDownloader(200 * time.Millisecond)
	var ranges []string
	srv := stepServer(payload, slices.Repeat([]step{{stall: 100}}, maxAttempts), &ranges)
	dst := filepath.Join(t.TempDir(), "pkg.goo")
	err := Package(context.Background(), srv.URL+"/pkg.goo", dst, chksum, downloader)
	if !errors.Is(err, client.ErrStalled) {
		t.Errorf("first Package() = %v, want ErrStalled", err)
	}
	if !slices.Equal(gotRetries, []int{1, 2}) {
		t.Errorf("retryDelay calls = %v, want [1 2]", gotRetries)
	}
	// The failed download keeps the non-empty partial file (#216).
	if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, payload[:300]) {
		t.Fatalf("partial file after giving up = %d bytes, %v; want the first 300 payload bytes", len(got), err)
	}
	// A later run, such as the next googet invocation, resumes the partial
	// file.
	err = Package(context.Background(), srv.URL+"/pkg.goo", dst, chksum, downloader)
	srv.Close()
	if err != nil {
		t.Fatalf("second Package() = %v, want nil", err)
	}
	wantRanges := []string{"bytes=0-", "bytes=100-", "bytes=200-", "bytes=300-"}
	if !slices.Equal(ranges, wantRanges) {
		t.Errorf("GET ranges = %q, want %q", ranges, wantRanges)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("reading downloaded file: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("downloaded %d bytes, want %d bytes matching the payload", len(got), len(payload))
	}
}

func TestPackageStopsOnCancel(t *testing.T) {
	setRetryDelay(t, func(int) time.Duration {
		t.Error("Package() retried after its context was canceled")
		return 0
	})
	var ranges []string
	srv := stepServer(nil, []step{{hang: true}}, &ranges)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	err := Package(ctx, srv.URL+"/pkg.goo", filepath.Join(t.TempDir(), "pkg.goo"), "sum", stallDownloader(time.Hour))
	srv.Close()
	if !errors.Is(err, context.Canceled) || errors.Is(err, client.ErrStalled) {
		t.Errorf("Package() = %v, want context.Canceled and not ErrStalled", err)
	}
	if len(ranges) > 1 {
		t.Errorf("got %d GET requests, want at most 1", len(ranges))
	}
}

// writePkg writes a package holding files, compressed with format, to a
// test.pkg file in a new temporary directory and returns its path.
func writePkg(t *testing.T, format string, files []testutil.File) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), "test.pkg")
	f, err := oswrap.Create(src)
	if err != nil {
		t.Fatalf("error creating temp file: %v", err)
	}
	testutil.WritePackage(t, f, format, files)
	if err := f.Close(); err != nil {
		t.Fatalf("error closing file: %v", err)
	}
	return src
}

// extractedFile describes a file written by ExtractPkg.
type extractedFile struct {
	Body string
	Mode os.FileMode
}

// readTree returns the regular files under dir, keyed by slash-separated
// relative path.
func readTree(t *testing.T, dir string) map[string]extractedFile {
	t.Helper()
	got := make(map[string]extractedFile)
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		got[filepath.ToSlash(rel)] = extractedFile{Body: string(b), Mode: fi.Mode()}
		return nil
	})
	if err != nil {
		t.Fatalf("error reading extracted files: %v", err)
	}
	return got
}

func TestExtractPkg(t *testing.T) {
	files := []testutil.File{
		{Name: "foo/../test", Mode: 0600, Body: []byte("this is a test file")},
		{Name: "dir/sub/tool.exe", Mode: 0755, Body: []byte("binary contents")},
		{Name: "empty", Mode: 0644},
	}
	wantBodies := map[string]string{
		"test":             "this is a test file",
		"dir/sub/tool.exe": "binary contents",
		"empty":            "",
	}
	trees := make(map[string]map[string]extractedFile)
	for _, format := range goolib.CompressionFormats() {
		t.Run(format, func(t *testing.T) {
			src := writePkg(t, format, files)
			dst, err := ExtractPkg(src)
			if err != nil {
				t.Fatalf("error running ExtractPkg: %v", err)
			}
			if want := ExtractDir(src); dst != want {
				t.Errorf("ExtractPkg(%q) extracted to %q, want ExtractDir's %q", src, dst, want)
			}
			got := readTree(t, dst)
			gotBodies := make(map[string]string)
			for name, f := range got {
				gotBodies[name] = f.Body
			}
			if diff := cmp.Diff(wantBodies, gotBodies); diff != "" {
				t.Errorf("extracted files mismatch (-want +got):\n%s", diff)
			}
			trees[format] = got
		})
	}
	// File sets, contents and modes must not depend on the compression format.
	if t.Failed() {
		return
	}
	if diff := cmp.Diff(trees[goolib.CompressionGzip], trees[goolib.CompressionZstd]); diff != "" {
		t.Errorf("zstd extraction differs from gzip (-gzip +zstd):\n%s", diff)
	}
}

func TestExtractPkgPathTraversal(t *testing.T) {
	// The package extracts to <tmp>/test, so these names resolve outside it.
	// Avoid names like "foo/../../test" that resolve to the destination
	// directory itself and fail for an unrelated reason.
	for _, name := range []string{"foo/../../escaped", "../escaped"} {
		files := []testutil.File{{Name: name, Mode: 0600, Body: []byte("this is a test file")}}
		for _, format := range goolib.CompressionFormats() {
			t.Run(format+" "+name, func(t *testing.T) {
				src := writePkg(t, format, files)
				_, err := ExtractPkg(src)
				if err == nil || !strings.Contains(err.Error(), "path traversal") {
					t.Fatalf("ExtractPkg error = %v, want path traversal error", err)
				}
				if _, err := os.Stat(filepath.Join(filepath.Dir(src), "escaped")); !os.IsNotExist(err) {
					t.Errorf("ExtractPkg wrote outside the destination directory: stat error = %v", err)
				}
			})
		}
	}
}

func TestExtractPkgNotCompressed(t *testing.T) {
	var rawTar bytes.Buffer
	tw := tar.NewWriter(&rawTar)
	body := "this is a test file"
	if err := tw.WriteHeader(&tar.Header{Name: "test", Mode: 0600, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		content []byte
	}{
		{"uncompressed tar", rawTar.Bytes()},
		{"garbage", []byte("this is not a package")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := filepath.Join(t.TempDir(), "test.pkg")
			if err := os.WriteFile(src, tc.content, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := ExtractPkg(src); !errors.Is(err, gzip.ErrHeader) {
				t.Errorf("ExtractPkg error = %v, want %v", err, gzip.ErrHeader)
			}
			if got := readTree(t, strings.TrimSuffix(src, ".pkg")); len(got) != 0 {
				t.Errorf("ExtractPkg extracted %v, want no files", got)
			}
		})
	}
}

// newGCSEmulator serves payload for every request through a fake GCS endpoint
// and returns the number of requests it has received.
func newGCSEmulator(t *testing.T, payload []byte) *atomic.Int32 {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Write(payload)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("STORAGE_EMULATOR_HOST", srv.URL)
	return &requests
}

func TestPackageGCSReplacesFile(t *testing.T) {
	setRetryDelay(t, func(int) time.Duration { return 0 })
	payload := []byte("package payload")
	newGCSEmulator(t, payload)
	dst := filepath.Join(t.TempDir(), "pkg.goo")
	if err := os.WriteFile(dst, []byte("old partial download"), 0644); err != nil {
		t.Fatalf("writing %q: %v", dst, err)
	}

	chksum := goolib.Checksum(bytes.NewReader(payload))
	if err := Package(context.Background(), "gs://bkt/pkg.goo", dst, chksum, stallDownloader(time.Second)); err != nil {
		t.Fatalf("Package(gs://bkt/pkg.goo) = %v, want nil", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("reading downloaded file: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("downloaded file = %q, want %q", got, payload)
	}
}

func TestPackageGCSRefusesNonRegular(t *testing.T) {
	// Count retries: a refused destination fails on the first attempt without
	// retrying.
	var retries atomic.Int32
	setRetryDelay(t, func(int) time.Duration { retries.Add(1); return 0 })
	payload := []byte("package payload")
	chksum := goolib.Checksum(bytes.NewReader(payload))
	requests := newGCSEmulator(t, payload)
	refuse := func(t *testing.T, dst string) {
		t.Helper()
		requests.Store(0)
		retries.Store(0)
		testLog.take()
		err := Package(context.Background(), "gs://bkt/pkg.goo", dst, chksum, stallDownloader(time.Second))
		if !errors.Is(err, ErrNonRegularFile) {
			t.Errorf("Package(gs://bkt/pkg.goo) = %v, want an error matching ErrNonRegularFile", err)
		}
		if n := requests.Load(); n != 0 {
			t.Errorf("Package made %d GCS requests, want 0", n)
		}
		if n := retries.Load(); n != 0 {
			t.Errorf("Package retried %d times, want 0", n)
		}
		wantLog := "Refusing to remove " + dst + ": it isn't a regular file"
		if got := testLog.take(); !strings.Contains(got, wantLog) {
			t.Errorf("log output = %q, want it to contain %q", got, wantLog)
		}
	}

	t.Run("directory", func(t *testing.T) {
		dst := filepath.Join(t.TempDir(), "pkg.goo")
		inner := filepath.Join(dst, "keep.txt")
		if err := os.Mkdir(dst, 0755); err != nil {
			t.Fatalf("creating %q: %v", dst, err)
		}
		if err := os.WriteFile(inner, []byte("keep"), 0644); err != nil {
			t.Fatalf("writing %q: %v", inner, err)
		}
		refuse(t, dst)
		if b, err := os.ReadFile(inner); err != nil || string(b) != "keep" {
			t.Errorf("file inside the destination directory = %q, %v; want %q, nil", b, err, "keep")
		}
	})

	t.Run("symlink", func(t *testing.T) {
		dir := t.TempDir()
		dst := filepath.Join(dir, "pkg.goo")
		target := filepath.Join(dir, "target")
		if err := os.WriteFile(target, []byte("target"), 0644); err != nil {
			t.Fatalf("writing %q: %v", target, err)
		}
		if err := os.Symlink(target, dst); err != nil {
			t.Skipf("can't create a symlink: %v", err)
		}
		refuse(t, dst)
		if got, err := os.Readlink(dst); err != nil || got != target {
			t.Errorf("Readlink(%q) = %q, %v; want %q, nil", dst, got, err, target)
		}
		if b, err := os.ReadFile(target); err != nil || string(b) != "target" {
			t.Errorf("symlink target = %q, %v; want %q, nil", b, err, "target")
		}
	})
}

func TestRemoveFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("x"), 0644); err != nil {
		t.Fatalf("writing %q: %v", file, err)
	}
	if err := removeFile(file); err != nil {
		t.Errorf("removeFile(regular file) = %v, want nil", err)
	}
	if _, err := os.Lstat(file); !os.IsNotExist(err) {
		t.Errorf("removeFile(regular file) left it in place (Lstat error: %v)", err)
	}
	if err := removeFile(filepath.Join(dir, "missing")); err != nil {
		t.Errorf("removeFile(missing) = %v, want nil", err)
	}
	if err := removeFile(dir); !errors.Is(err, ErrNonRegularFile) {
		t.Errorf("removeFile(directory) = %v, want an error matching ErrNonRegularFile", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("removeFile(directory) removed it: %v", err)
	}
}

func TestExtractDir(t *testing.T) {
	dir := filepath.Join("cache", "dir.d")
	for _, tc := range []struct {
		src, want string
	}{
		{filepath.Join(dir, "foo.noarch.1.0.0@1.goo"), filepath.Join(dir, "foo.noarch.1.0.0@1")},
		{filepath.Join(dir, "test.pkg"), filepath.Join(dir, "test")},
		// With no extension, the directory is the package path itself.
		{filepath.Join(dir, "foo"), filepath.Join(dir, "foo")},
		{"", ""},
	} {
		if got := ExtractDir(tc.src); got != tc.want {
			t.Errorf("ExtractDir(%q) = %q, want %q", tc.src, got, tc.want)
		}
	}
}

// writeTarPkg writes rawTar compressed with format to test.pkg in a fresh
// temporary directory and returns its path.
func writeTarPkg(t *testing.T, format string, rawTar []byte) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), "test.pkg")
	f, err := oswrap.Create(src)
	if err != nil {
		t.Fatalf("oswrap.Create(%q) failed: %v", src, err)
	}
	cw, err := goolib.NewPackageWriter(f, format)
	if err != nil {
		f.Close()
		t.Fatalf("goolib.NewPackageWriter(%s) failed: %v", format, err)
	}
	if _, err := cw.Write(rawTar); err != nil {
		cw.Close()
		f.Close()
		t.Fatalf("writing compressed tar failed: %v", err)
	}
	if err := errors.Join(cw.Close(), f.Close()); err != nil {
		t.Fatalf("closing package %q failed: %v", src, err)
	}
	return src
}

func TestExtractRegularFileModeNormalization(t *testing.T) {
	umask := testutil.Umask(t)
	tests := []struct {
		name     string
		mode     os.FileMode
		wantUnix os.FileMode
	}{
		{name: "mode_0555", mode: 0555, wantUnix: 0755},
		{name: "mode_0444", mode: 0444, wantUnix: 0644},
		{name: "mode_0000", mode: 0000, wantUnix: 0600},
		{name: "mode_0111", mode: 0111, wantUnix: 0711},
		{name: "mode_0750", mode: 0750, wantUnix: 0750},
		{name: "setuid_0555_stripped", mode: os.ModeSetuid | 0555, wantUnix: 0755},
		{name: "setgid_0444_stripped", mode: os.ModeSetgid | 0444, wantUnix: 0644},
		{name: "sticky_0555_stripped", mode: os.ModeSticky | 0555, wantUnix: 0755},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sub", "file.bin")
			const wantBody = "extracted payload"
			if err := ExtractRegularFile(path, tc.mode, strings.NewReader(wantBody)); err != nil {
				t.Fatalf("ExtractRegularFile(%q, %v) error = %v", path, tc.mode, err)
			}
			gotBody, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("os.ReadFile(%q) failed: %v", path, err)
			}
			if string(gotBody) != wantBody {
				t.Errorf("ExtractRegularFile(%q, %v) body = %q, want %q", path, tc.mode, gotBody, wantBody)
			}
			fi, err := os.Lstat(path)
			if err != nil {
				t.Fatalf("os.Lstat(%q) failed: %v", path, err)
			}
			if fi.Mode().Perm()&0600 != 0600 {
				t.Errorf("ExtractRegularFile(%q, %v) mode = %04o, want owner read+write (0600) set", path, tc.mode, fi.Mode().Perm())
			}
			if runtime.GOOS != "windows" {
				if fi.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
					t.Errorf("ExtractRegularFile(%q, %v) mode = %v, want special bits stripped", path, tc.mode, fi.Mode())
				}
				want := tc.wantUnix &^ umask
				if got := fi.Mode().Perm(); got != want {
					t.Errorf("ExtractRegularFile(%q, %v) perm = %04o, want %04o", path, tc.mode, got, want)
				}
			}
		})
	}
}

func TestExtractRegularFileOverReadOnly(t *testing.T) {
	umask := testutil.Umask(t)
	tests := []struct {
		name         string
		existingMode os.FileMode
		tarMode      os.FileMode
		wantUnix     os.FileMode
	}{
		{name: "readonly_0444_with_0444", existingMode: 0444, tarMode: 0444, wantUnix: 0644},
		{name: "readonly_0555_with_0555", existingMode: 0555, tarMode: 0555, wantUnix: 0755},
		{name: "readonly_0444_with_0555", existingMode: 0444, tarMode: 0555, wantUnix: 0755},
		{name: "zero_0000_with_0000", existingMode: 0000, tarMode: 0000, wantUnix: 0600},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "script")
			if err := os.WriteFile(path, []byte("old"), 0644); err != nil {
				t.Fatalf("os.WriteFile(%q) failed: %v", path, err)
			}
			t.Cleanup(func() { os.Chmod(path, 0644) })
			if err := os.Chmod(path, tc.existingMode); err != nil {
				t.Fatalf("os.Chmod(%q, %04o) setup failed: %v", path, tc.existingMode, err)
			}

			// Guard against vacuous passes by verifying the file starts
			// non-writable (and triggers ErrPermission on raw OpenFile for
			// non-root Unix and Windows).
			preStat, err := os.Lstat(path)
			if err != nil {
				t.Fatalf("pre-extract os.Lstat(%q) failed: %v", path, err)
			}
			if preStat.Mode().Perm()&0200 != 0 {
				t.Fatalf("pre-extract mode = %04o, want write bit cleared", preStat.Mode().Perm())
			}
			if runtime.GOOS == "windows" || os.Geteuid() != 0 {
				if f, openErr := os.OpenFile(path, os.O_RDWR|os.O_TRUNC, 0644); openErr == nil {
					f.Close()
					t.Fatalf("raw os.OpenFile(%q, O_RDWR|O_TRUNC) succeeded on read-only file, want ErrPermission", path)
				} else if !errors.Is(openErr, os.ErrPermission) {
					t.Fatalf("raw os.OpenFile(%q) error = %v, want ErrPermission", path, openErr)
				}
			}

			if err := ExtractRegularFile(path, tc.tarMode, strings.NewReader("updated")); err != nil {
				t.Fatalf("ExtractRegularFile(%q, %04o) over %04o failed: %v", path, tc.tarMode, tc.existingMode, err)
			}
			gotBody, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("os.ReadFile(%q) after extract failed: %v", path, err)
			}
			if string(gotBody) != "updated" {
				t.Errorf("ExtractRegularFile(%q, %04o) over %04o body = %q, want %q", path, tc.tarMode, tc.existingMode, gotBody, "updated")
			}
			postStat, err := os.Lstat(path)
			if err != nil {
				t.Fatalf("post-extract os.Lstat(%q) failed: %v", path, err)
			}
			if postStat.Mode().Perm()&0600 != 0600 {
				t.Errorf("ExtractRegularFile(%q, %04o) over %04o mode = %04o, want owner read+write (0600) set", path, tc.tarMode, tc.existingMode, postStat.Mode().Perm())
			}
			if runtime.GOOS != "windows" {
				want := tc.wantUnix &^ umask
				if postStat.Mode().Perm() != want {
					t.Errorf("ExtractRegularFile(%q, %04o) over %04o perm = %04o, want %04o", path, tc.tarMode, tc.existingMode, postStat.Mode().Perm(), want)
				}
			}
		})
	}
}

func TestExtractRegularFileReplacesHardLink(t *testing.T) {
	dir := t.TempDir()
	peer := filepath.Join(dir, "peer.txt")
	target := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(peer, []byte("original"), 0644); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", peer, err)
	}
	if err := os.Link(peer, target); err != nil {
		t.Skipf("os.Link unsupported: %v", err)
	}
	if err := ExtractRegularFile(target, 0644, strings.NewReader("replaced")); err != nil {
		t.Fatalf("ExtractRegularFile(%q) failed: %v", target, err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "replaced" {
		t.Errorf("ReadFile(%q) = (%q, %v), want (%q, nil)", target, got, err, "replaced")
	}
	if got, err := os.ReadFile(peer); err != nil || string(got) != "original" {
		t.Errorf("hard-linked peer %q = (%q, %v), want (%q, nil) (must not truncate in place)", peer, got, err, "original")
	}
}

func TestExtractRegularFileConvergesExistingUnixMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission and special mode bits do not apply on Windows")
	}
	umask := testutil.Umask(t)
	tests := []struct {
		name         string
		existingMode os.FileMode
		tarMode      os.FileMode
		wantMode     os.FileMode
		special      bool
	}{
		{name: "writable_0644_to_exec_0755", existingMode: 0644, tarMode: 0555, wantMode: 0755},
		{name: "writeonly_0200_to_0644", existingMode: 0200, tarMode: 0444, wantMode: 0644},
		{name: "windows_pkg_0666_honors_umask", existingMode: 0644, tarMode: 0666, wantMode: 0666},
		{name: "world_writable_0777_honors_umask", existingMode: 0755, tarMode: 0777, wantMode: 0777},
		{name: "setuid_0755_cleared_to_0644", existingMode: os.ModeSetuid | 0755, tarMode: 0644, wantMode: 0644, special: true},
		{name: "sticky_0644_cleared_to_0644", existingMode: os.ModeSticky | 0644, tarMode: 0644, wantMode: 0644, special: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "file")
			if err := os.WriteFile(path, []byte("old"), 0644); err != nil {
				t.Fatalf("os.WriteFile(%q) failed: %v", path, err)
			}
			t.Cleanup(func() { os.Chmod(path, 0644) })
			if err := os.Chmod(path, tc.existingMode); err != nil {
				if tc.special {
					t.Skipf("filesystem does not allow chmod %v: %v", tc.existingMode, err)
				}
				t.Fatalf("os.Chmod(%q, %v) setup failed: %v", path, tc.existingMode, err)
			}
			if tc.special {
				fi, err := os.Lstat(path)
				if err != nil {
					t.Fatalf("pre-extract os.Lstat(%q) failed: %v", path, err)
				}
				if fi.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) == 0 {
					t.Skipf("filesystem stripped special bits from %v (got %v)", tc.existingMode, fi.Mode())
				}
			}

			if err := ExtractRegularFile(path, tc.tarMode, strings.NewReader("updated")); err != nil {
				t.Fatalf("ExtractRegularFile(%q, %04o) over %v failed: %v", path, tc.tarMode, tc.existingMode, err)
			}
			postStat, err := os.Lstat(path)
			if err != nil {
				t.Fatalf("post-extract os.Lstat(%q) failed: %v", path, err)
			}
			want := tc.wantMode &^ umask
			if postStat.Mode() != want {
				t.Errorf("ExtractRegularFile(%q, %04o) over %v mode = %v, want %v", path, tc.tarMode, tc.existingMode, postStat.Mode(), want)
			}
		})
	}
}

func TestExtractRegularFileRefusesInvalidPath(t *testing.T) {
	tests := []struct {
		name string
		path func(base string) string
	}{
		{name: "empty", path: func(string) string { return "" }},
		{name: "dot", path: func(string) string { return "." }},
		{name: "dotdot", path: func(string) string { return ".." }},
		{name: "trailing_separator", path: func(base string) string { return filepath.Join(base, "newdir") + string(filepath.Separator) }},
		{name: "nested_dot", path: func(base string) string { return filepath.Join(base, "newdir") + string(filepath.Separator) + "." }},
		{name: "nested_dotdot", path: func(base string) string { return filepath.Join(base, "newdir") + string(filepath.Separator) + ".." }},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			target := tc.path(base)
			if err := ExtractRegularFile(target, 0644, strings.NewReader("x")); !errors.Is(err, ErrNonRegularFile) {
				t.Errorf("ExtractRegularFile(%q) = %v, want %v", target, err, ErrNonRegularFile)
			}
			newDir := filepath.Join(base, "newdir")
			if _, err := os.Lstat(newDir); !os.IsNotExist(err) {
				t.Errorf("ExtractRegularFile(%q) created %q on disk (Lstat err = %v)", target, newDir, err)
			}
		})
	}
}

func TestExtractRegularFileRefusesSymlink(t *testing.T) {
	tests := []struct {
		name       string
		targetMode os.FileMode
	}{
		{name: "writable_target", targetMode: 0644},
		{name: "readonly_target", targetMode: 0444},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "target")
			if err := os.WriteFile(target, []byte("original"), 0644); err != nil {
				t.Fatalf("os.WriteFile(%q) failed: %v", target, err)
			}
			t.Cleanup(func() { os.Chmod(target, 0644) })
			if err := os.Chmod(target, tc.targetMode); err != nil {
				t.Fatalf("os.Chmod(%q, %04o) failed: %v", target, tc.targetMode, err)
			}
			link := filepath.Join(dir, "link")
			if err := os.Symlink(target, link); err != nil {
				t.Skipf("os.Symlink unsupported: %v", err)
			}

			err := ExtractRegularFile(link, 0644, strings.NewReader("overwritten"))
			if !errors.Is(err, ErrNonRegularFile) {
				t.Fatalf("ExtractRegularFile(%q) = %v, want %v", link, err, ErrNonRegularFile)
			}
			gotLink, err := os.Readlink(link)
			if err != nil || gotLink != target {
				t.Errorf("os.Readlink(%q) = %q, %v; want %q, nil", link, gotLink, err, target)
			}
			gotBody, err := os.ReadFile(target)
			if err != nil || string(gotBody) != "original" {
				t.Errorf("symlink target body = %q, %v; want %q, nil", gotBody, err, "original")
			}
			fi, err := os.Lstat(target)
			if err != nil {
				t.Fatalf("os.Lstat(%q) failed: %v", target, err)
			}
			if runtime.GOOS != "windows" && fi.Mode().Perm() != tc.targetMode {
				t.Errorf("symlink target perm = %04o, want unchanged %04o", fi.Mode().Perm(), tc.targetMode)
			}
		})
	}
}

func TestExtractRegularFileRefusesDanglingSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "missing-target")
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("os.Symlink unsupported: %v", err)
	}
	if err := ExtractRegularFile(link, 0644, strings.NewReader("overwritten")); !errors.Is(err, ErrNonRegularFile) {
		t.Fatalf("ExtractRegularFile(%q) = %v, want %v", link, err, ErrNonRegularFile)
	}
	if gotLink, err := os.Readlink(link); err != nil || gotLink != target {
		t.Errorf("os.Readlink(%q) = %q, %v; want %q, nil", link, gotLink, err, target)
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Errorf("dangling symlink target was created (Lstat err = %v)", err)
	}
}

func TestExtractRegularFileRefusesDirectory(t *testing.T) {
	tests := []struct {
		name    string
		dirMode os.FileMode
	}{
		{name: "writable_dir", dirMode: 0755},
		{name: "readonly_dir", dirMode: 0555},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dirPath := filepath.Join(t.TempDir(), "existing_dir")
			if err := os.Mkdir(dirPath, 0755); err != nil {
				t.Fatalf("os.Mkdir(%q) failed: %v", dirPath, err)
			}
			t.Cleanup(func() { os.Chmod(dirPath, 0755) })
			inner := filepath.Join(dirPath, "keep.txt")
			if err := os.WriteFile(inner, []byte("keep"), 0644); err != nil {
				t.Fatalf("os.WriteFile(%q) failed: %v", inner, err)
			}
			if err := os.Chmod(dirPath, tc.dirMode); err != nil {
				t.Fatalf("os.Chmod(%q, %04o) failed: %v", dirPath, tc.dirMode, err)
			}

			err := ExtractRegularFile(dirPath, 0644, strings.NewReader("payload"))
			if !errors.Is(err, ErrNonRegularFile) {
				t.Fatalf("ExtractRegularFile(%q) = %v, want %v", dirPath, err, ErrNonRegularFile)
			}
			fi, err := os.Lstat(dirPath)
			if err != nil {
				t.Fatalf("os.Lstat(%q) failed: %v", dirPath, err)
			}
			if !fi.IsDir() {
				t.Errorf("os.Lstat(%q).IsDir() = false, want true", dirPath)
			}
			// Verifies the non-regular directory's mode was not changed.
			if runtime.GOOS != "windows" && fi.Mode().Perm() != tc.dirMode {
				t.Errorf("directory perm after refused extract = %04o, want unchanged %04o", fi.Mode().Perm(), tc.dirMode)
			}
			if got, err := os.ReadFile(inner); err != nil || string(got) != "keep" {
				t.Errorf("inner file = %q, %v; want %q, nil", got, err, "keep")
			}
		})
	}
}

func TestExtractRegularFileReaderError(t *testing.T) {
	readErr := errors.New("read boom")
	path := filepath.Join(t.TempDir(), "file")
	err := ExtractRegularFile(path, 0644, &failingReader{data: []byte("part"), err: readErr})
	if !errors.Is(err, readErr) {
		t.Errorf("ExtractRegularFile(%q) = %v, want %v", path, err, readErr)
	}
}

func TestExtractRegularFileParentIsFile(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "notadir")
	if err := os.WriteFile(parent, []byte("x"), 0644); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", parent, err)
	}
	target := filepath.Join(parent, "child")
	if err := ExtractRegularFile(target, 0644, strings.NewReader("x")); err == nil {
		t.Errorf("ExtractRegularFile(%q) with regular file parent = nil, want error", target)
	}
}

func TestExtractRegularFileUnsearchableParent(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs non-root Unix permission enforcement")
	}
	parent := filepath.Join(t.TempDir(), "locked")
	if err := os.Mkdir(parent, 0755); err != nil {
		t.Fatalf("os.Mkdir(%q) failed: %v", parent, err)
	}
	t.Cleanup(func() { os.Chmod(parent, 0755) })
	if err := os.Chmod(parent, 0000); err != nil {
		t.Fatalf("os.Chmod(%q, 0000) failed: %v", parent, err)
	}
	target := filepath.Join(parent, "child")
	if err := ExtractRegularFile(target, 0644, strings.NewReader("x")); !errors.Is(err, os.ErrPermission) {
		t.Errorf("ExtractRegularFile(%q) in 0000 parent = %v, want %v", target, err, os.ErrPermission)
	}
}

func TestExtractRegularFileUnwritableParent(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs non-root Unix permission enforcement")
	}
	parent := filepath.Join(t.TempDir(), "readonly_parent")
	if err := os.Mkdir(parent, 0755); err != nil {
		t.Fatalf("os.Mkdir(%q) failed: %v", parent, err)
	}
	existing := filepath.Join(parent, "existing")
	if err := os.WriteFile(existing, []byte("old"), 0644); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", existing, err)
	}
	t.Cleanup(func() { os.Chmod(parent, 0755) })
	if err := os.Chmod(parent, 0555); err != nil {
		t.Fatalf("os.Chmod(%q, 0555) failed: %v", parent, err)
	}
	for _, target := range []string{
		filepath.Join(parent, "newfile"),
		filepath.Join(parent, "nested", "newfile"),
		existing,
	} {
		if err := ExtractRegularFile(target, 0644, strings.NewReader("x")); !errors.Is(err, os.ErrPermission) {
			t.Errorf("ExtractRegularFile(%q) in 0555 parent = %v, want %v", target, err, os.ErrPermission)
		}
	}
}

func TestExtractPkgReadOnlyRetry(t *testing.T) {
	umask := testutil.Umask(t)
	rawTar := testutil.BuildTar(t, func(t *testing.T, tw *tar.Writer) {
		entries := []struct {
			name string
			mode int64
			body string
		}{
			{name: "scripts/run.sh", mode: 0555, body: "#!/bin/sh\nexit 0\n"},
			{name: "config.txt", mode: 0444, body: "readonly config"},
			{name: "zero.dat", mode: 0000, body: "zero mode"},
			{name: "suid.bin", mode: 04555, body: "special bits"},
			{name: "winpkg.txt", mode: 0666, body: "windows packaged mode"},
		}
		for _, e := range entries {
			if err := tw.WriteHeader(&tar.Header{
				Name:     e.name,
				Typeflag: tar.TypeReg,
				Mode:     e.mode,
				Size:     int64(len(e.body)),
			}); err != nil {
				t.Fatalf("WriteHeader(%q) failed: %v", e.name, err)
			}
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("Write(%q) failed: %v", e.name, err)
			}
		}
	})
	wantModes := map[string]os.FileMode{
		"scripts/run.sh": 0755,
		"config.txt":     0644,
		"zero.dat":       0600,
		"suid.bin":       0755,
		"winpkg.txt":     0666,
	}

	for _, format := range goolib.CompressionFormats() {
		t.Run(format, func(t *testing.T) {
			src := writeTarPkg(t, format, rawTar)

			dst, err := ExtractPkg(src)
			if err != nil {
				t.Fatalf("initial ExtractPkg(%q) failed: %v", src, err)
			}
			for rel, wantUnix := range wantModes {
				p := filepath.Join(dst, filepath.FromSlash(rel))
				fi, err := os.Lstat(p)
				if err != nil {
					t.Errorf("initial os.Lstat(%q) failed: %v", p, err)
					continue
				}
				if fi.Mode().Perm()&0600 != 0600 {
					t.Errorf("initial ExtractPkg(%q) %q mode = %04o, want owner read+write (0600) set", format, rel, fi.Mode().Perm())
				}
				if runtime.GOOS != "windows" {
					if fi.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
						t.Errorf("initial ExtractPkg(%q) %q mode = %v, want special bits stripped", format, rel, fi.Mode())
					}
					want := wantUnix &^ umask
					if fi.Mode().Perm() != want {
						t.Errorf("initial ExtractPkg(%q) %q perm = %04o, want %04o", format, rel, fi.Mode().Perm(), want)
					}
				}
			}

			// Simulate pre-existing read-only files from an older client and
			// confirm retry extraction recovers cleanly.
			for _, rel := range []string{"scripts/run.sh", "config.txt", "zero.dat"} {
				p := filepath.Join(dst, filepath.FromSlash(rel))
				t.Cleanup(func() { os.Chmod(p, 0644) })
				roMode := os.FileMode(0555)
				if rel == "config.txt" {
					roMode = 0444
				} else if rel == "zero.dat" && runtime.GOOS != "windows" {
					roMode = 0000
				}
				if err := os.Chmod(p, roMode); err != nil {
					t.Fatalf("os.Chmod(%q, %04o) setup failed: %v", p, roMode, err)
				}
			}

			if _, err := ExtractPkg(src); err != nil {
				t.Fatalf("retry ExtractPkg(%q) over read-only files failed: %v", src, err)
			}
			for rel, wantUnix := range wantModes {
				p := filepath.Join(dst, filepath.FromSlash(rel))
				fi, err := os.Lstat(p)
				if err != nil {
					t.Errorf("retry os.Lstat(%q) failed: %v", p, err)
					continue
				}
				if fi.Mode().Perm()&0600 != 0600 {
					t.Errorf("retry ExtractPkg(%q) %q mode = %04o, want owner read+write (0600) set", format, rel, fi.Mode().Perm())
				}
				if runtime.GOOS != "windows" {
					want := wantUnix &^ umask
					if fi.Mode().Perm() != want {
						t.Errorf("retry ExtractPkg(%q) %q perm = %04o, want %04o", format, rel, fi.Mode().Perm(), want)
					}
				}
			}
		})
	}
}

func TestExtractPkgDirAndReg(t *testing.T) {
	rawTar := testutil.BuildTar(t, func(t *testing.T, tw *tar.Writer) {
		if err := tw.WriteHeader(&tar.Header{Name: "nested/", Typeflag: tar.TypeDir, Mode: 0755}); err != nil {
			t.Fatalf("WriteHeader(dir) failed: %v", err)
		}
		body := []byte("regular body")
		if err := tw.WriteHeader(&tar.Header{Name: "nested/file.txt", Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(body))}); err != nil {
			t.Fatalf("WriteHeader(reg) failed: %v", err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatalf("Write(reg) failed: %v", err)
		}
	})
	dst, err := ExtractPkg(writeTarPkg(t, goolib.CompressionGzip, rawTar))
	if err != nil {
		t.Fatalf("ExtractPkg() error = %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dst, "nested", "file.txt")); err != nil || string(got) != "regular body" {
		t.Errorf("extracted nested/file.txt = %q, %v; want %q, nil", got, err, "regular body")
	}
}

func TestExtractPkgRegularEntryFormats(t *testing.T) {
	tests := []struct {
		name          string
		hdr           tar.Header
		body          string
		patchTypeRegA bool
	}{
		{
			name:          "legacy_type_reg_a",
			hdr:           tar.Header{Name: "legacy.txt", Typeflag: tar.TypeReg, Mode: 0644},
			body:          "legacy regular",
			patchTypeRegA: true,
		},
		{
			name: "pax_extended_header",
			hdr: tar.Header{
				Name:       "pax/" + strings.Repeat("a", 120) + ".txt",
				Typeflag:   tar.TypeReg,
				Mode:       0644,
				Format:     tar.FormatPAX,
				PAXRecords: map[string]string{"comment": "pax-metadata"},
			},
			body: "pax body",
		},
		{
			name: "gnu_long_name",
			hdr: tar.Header{
				Name:     "gnu/" + strings.Repeat("b", 120) + ".txt",
				Typeflag: tar.TypeReg,
				Mode:     0644,
				Format:   tar.FormatGNU,
			},
			body: "gnu body",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rawTar := testutil.BuildTar(t, func(t *testing.T, tw *tar.Writer) {
				hdr := tc.hdr
				hdr.Size = int64(len(tc.body))
				if err := tw.WriteHeader(&hdr); err != nil {
					t.Fatalf("WriteHeader(%s) failed: %v", tc.name, err)
				}
				if _, err := tw.Write([]byte(tc.body)); err != nil {
					t.Fatalf("Write(%s) failed: %v", tc.name, err)
				}
			})
			if tc.patchTypeRegA {
				rawTar = testutil.PatchFirstTarTypeflag(t, rawTar, tar.TypeRegA)
			}
			dst, err := ExtractPkg(writeTarPkg(t, goolib.CompressionGzip, rawTar))
			if err != nil {
				t.Fatalf("ExtractPkg(%s) error = %v", tc.name, err)
			}
			got, err := os.ReadFile(filepath.Join(dst, filepath.FromSlash(tc.hdr.Name)))
			if err != nil || string(got) != tc.body {
				t.Errorf("ExtractPkg(%s) file %q = %q, %v; want %q, nil", tc.name, tc.hdr.Name, got, err, tc.body)
			}
		})
	}
}

func TestExtractPkgRejectsDisallowedTypes(t *testing.T) {
	tests := []struct {
		name      string
		hdr       tar.Header
		patchFlag byte // Non-zero patches byte 156 directly for unknown typeflags.
		wantEntry string
	}{
		{
			name:      "symlink",
			hdr:       tar.Header{Name: "badlink", Typeflag: tar.TypeSymlink, Linkname: "target", Mode: 0777},
			wantEntry: "badlink",
		},
		{
			name:      "hardlink",
			hdr:       tar.Header{Name: "badhard", Typeflag: tar.TypeLink, Linkname: "target", Mode: 0644},
			wantEntry: "badhard",
		},
		{
			name:      "fifo",
			hdr:       tar.Header{Name: "badfifo", Typeflag: tar.TypeFifo, Mode: 0644},
			wantEntry: "badfifo",
		},
		{
			name:      "char_device",
			hdr:       tar.Header{Name: "badchar", Typeflag: tar.TypeChar, Mode: 0600, Devmajor: 1, Devminor: 3},
			wantEntry: "badchar",
		},
		{
			name:      "block_device",
			hdr:       tar.Header{Name: "badblock", Typeflag: tar.TypeBlock, Mode: 0600, Devmajor: 8, Devminor: 0},
			wantEntry: "badblock",
		},
		{
			name:      "unknown_typeflag",
			hdr:       tar.Header{Name: "badunknown", Typeflag: tar.TypeReg, Mode: 0644, Size: 0},
			patchFlag: 'Z',
			wantEntry: "badunknown",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rawTar := testutil.BuildTar(t, func(t *testing.T, tw *tar.Writer) {
				hdr := tc.hdr
				if err := tw.WriteHeader(&hdr); err != nil {
					t.Fatalf("WriteHeader(%s) failed: %v", tc.name, err)
				}
			})
			if tc.patchFlag != 0 {
				rawTar = testutil.PatchFirstTarTypeflag(t, rawTar, tc.patchFlag)
			}
			src := writeTarPkg(t, goolib.CompressionGzip, rawTar)
			_, err := ExtractPkg(src)
			if !errors.Is(err, ErrUnsupportedTarEntry) {
				t.Fatalf("ExtractPkg(%s) = %v, want %v", tc.name, err, ErrUnsupportedTarEntry)
			}
			if _, statErr := os.Lstat(filepath.Join(ExtractDir(src), tc.wantEntry)); !os.IsNotExist(statErr) {
				t.Errorf("ExtractPkg(%s) created disallowed entry %q (Lstat err = %v)", tc.name, tc.wantEntry, statErr)
			}
		})
	}
}

func TestExtractPkgSkipsPAXGlobalHeader(t *testing.T) {
	const body = "payload"
	rawTar := testutil.BuildTar(t, func(t *testing.T, tw *tar.Writer) {
		if err := tw.WriteHeader(&tar.Header{Name: "GlobalHead.0.0", Typeflag: tar.TypeXGlobalHeader, Format: tar.FormatPAX, PAXRecords: map[string]string{"comment": "global"}}); err != nil {
			t.Fatalf("WriteHeader(global) failed: %v", err)
		}
		if err := tw.WriteHeader(&tar.Header{Name: "file.txt", Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(body))}); err != nil {
			t.Fatalf("WriteHeader(reg) failed: %v", err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatalf("Write(reg) failed: %v", err)
		}
	})
	src := writeTarPkg(t, goolib.CompressionGzip, rawTar)
	dst, err := ExtractPkg(src)
	if err != nil {
		t.Fatalf("ExtractPkg() with PAX global header = %v, want nil", err)
	}
	if got, err := os.ReadFile(filepath.Join(dst, "file.txt")); err != nil || string(got) != body {
		t.Errorf("ExtractPkg() file.txt = %q, %v; want %q, nil", got, err, body)
	}
	if _, statErr := os.Lstat(filepath.Join(dst, "GlobalHead.0.0")); !os.IsNotExist(statErr) {
		t.Errorf("ExtractPkg() created an entry for the PAX global header (Lstat err = %v)", statErr)
	}
}

func TestExtractPkgDirBlockedByFile(t *testing.T) {
	rawTar := testutil.BuildTar(t, func(t *testing.T, tw *tar.Writer) {
		if err := tw.WriteHeader(&tar.Header{Name: "blocked/", Typeflag: tar.TypeDir, Mode: 0755}); err != nil {
			t.Fatalf("WriteHeader(dir) failed: %v", err)
		}
	})
	src := writeTarPkg(t, goolib.CompressionGzip, rawTar)
	dst := ExtractDir(src)
	if err := os.MkdirAll(dst, 0755); err != nil {
		t.Fatalf("os.MkdirAll(%q) failed: %v", dst, err)
	}
	if err := os.WriteFile(filepath.Join(dst, "blocked"), []byte("file"), 0644); err != nil {
		t.Fatalf("os.WriteFile(blocked) failed: %v", err)
	}
	if _, err := ExtractPkg(src); err == nil {
		t.Error("ExtractPkg() with regular file blocking TypeDir = nil, want error")
	}
}

func TestExtractPkgRegBlockedBySymlink(t *testing.T) {
	rawTar := testutil.BuildTar(t, func(t *testing.T, tw *tar.Writer) {
		body := []byte("overwritten")
		if err := tw.WriteHeader(&tar.Header{Name: "link.txt", Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(body))}); err != nil {
			t.Fatalf("WriteHeader(reg) failed: %v", err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatalf("Write(reg) failed: %v", err)
		}
	})
	src := writeTarPkg(t, goolib.CompressionGzip, rawTar)
	dst := ExtractDir(src)
	if err := os.MkdirAll(dst, 0755); err != nil {
		t.Fatalf("os.MkdirAll(%q) failed: %v", dst, err)
	}
	target := filepath.Join(filepath.Dir(src), "outside.txt")
	if err := os.WriteFile(target, []byte("original"), 0644); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", target, err)
	}
	if err := os.Symlink(target, filepath.Join(dst, "link.txt")); err != nil {
		t.Skipf("os.Symlink unsupported: %v", err)
	}
	_, err := ExtractPkg(src)
	if !errors.Is(err, ErrNonRegularFile) {
		t.Fatalf("ExtractPkg() over pre-existing symlink = %v, want %v", err, ErrNonRegularFile)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "original" {
		t.Errorf("symlink target body = %q, %v; want %q, nil", got, err, "original")
	}
}

func TestExtractPkgRefusesRootRegularEntry(t *testing.T) {
	tests := []struct {
		name      string
		entryName string
	}{
		{name: "dot", entryName: "."},
		{name: "dot_slash_dot", entryName: "./."},
		{name: "nested_dotdot", entryName: "sub/.."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rawTar := testutil.BuildTar(t, func(t *testing.T, tw *tar.Writer) {
				body := []byte("overwritten")
				if err := tw.WriteHeader(&tar.Header{Name: tc.entryName, Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(body))}); err != nil {
					t.Fatalf("WriteHeader(%q) failed: %v", tc.entryName, err)
				}
				if _, err := tw.Write(body); err != nil {
					t.Fatalf("Write(%q) failed: %v", tc.entryName, err)
				}
			})
			src := writeTarPkg(t, goolib.CompressionGzip, rawTar)
			dst := ExtractDir(src)
			if err := os.WriteFile(dst, []byte("original"), 0644); err != nil {
				t.Fatalf("os.WriteFile(%q) failed: %v", dst, err)
			}
			if _, err := ExtractPkg(src); !errors.Is(err, ErrNonRegularFile) {
				t.Fatalf("ExtractPkg(entry=%q) = %v, want %v", tc.entryName, err, ErrNonRegularFile)
			}
			if got, err := os.ReadFile(dst); err != nil || string(got) != "original" {
				t.Errorf("pre-existing dst %q body = %q, %v; want %q, nil", dst, got, err, "original")
			}
		})
	}
}
