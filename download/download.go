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

// Package download handles the downloading of packages.
package download

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	"github.com/dustin/go-humanize"
	"github.com/google/googet/v2/client"
	"github.com/google/googet/v2/goolib"
	"github.com/google/googet/v2/oswrap"
	"github.com/google/googet/v2/progress"
	"github.com/google/logger"
	"google.golang.org/api/googleapi"
)

// maxAttempts is how many times Package tries a download before giving up.
// The partial file of an HTTP download is kept, so a later run resumes it.
const maxAttempts = 3

// retryDelay returns how long to wait before the given retry, counting from 1.
var retryDelay = func(retry int) time.Duration {
	return time.Second << (retry - 1)
}

// Package downloads a package from the given url,
// the provided SHA256 checksum will be checked during download.
// A failed or stalled download is tried up to maxAttempts times in all,
// unless the failure is permanent, such as a 404. An HTTP download resumes
// from the partial file when the server supports it.
func Package(ctx context.Context, pkgURL, dst, chksum string, downloader *client.Downloader) error {
	isGCSURL, bucket, object := goolib.SplitGCSUrl(pkgURL)
	try := func() error {
		if !isGCSURL {
			return packageHTTP(ctx, pkgURL, dst, chksum, downloader)
		}
		if err := removeFile(dst); err != nil {
			return err
		}
		return packageGCS(ctx, bucket, object, dst, chksum, downloader)
	}
	for attempt := 1; ; attempt++ {
		err := try()
		if err == nil || ctx.Err() != nil || attempt == maxAttempts || IsPermanent(err) || errors.Is(err, errNotRegularFile) {
			return err
		}
		d := retryDelay(attempt)
		logger.Warningf("Downloading %s failed (attempt %d of %d), retrying in %v: %v", pkgURL, attempt, maxAttempts, d, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
		}
	}
}

// statusError is returned by packageHTTP when the server answers a GET with an
// unexpected HTTP status.
type statusError struct {
	url    string
	code   int
	status string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("downloading %s: unexpected status %s", e.url, e.status)
}

// IsPermanent reports whether a failed download attempt would fail the same
// way if tried again, so Package should not retry it. Only a 4xx status other
// than 408, 425 or 429, from an HTTP server or the GCS API, and a missing GCS
// object are permanent. Everything else, including timeouts, stalls, 5xx
// statuses, network errors and checksum mismatches, is retried.
func IsPermanent(err error) bool {
	if code, ok := httpStatusCode(err); ok {
		return permanentStatus(code)
	}
	return client.IsGCSNotFound(err)
}

// IsAuthFailure reports whether err is an HTTP 401 (Unauthorized), 403
// (Forbidden) or 407 (Proxy Authentication Required) response from an HTTP
// server or the GCS API. IsPermanent counts these as permanent, since
// retrying with the same credentials fails the same way, but fixing the
// credentials or access clears them.
func IsAuthFailure(err error) bool {
	code, ok := httpStatusCode(err)
	if !ok {
		return false
	}
	switch code {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusProxyAuthRequired:
		return true
	}
	return false
}

// httpStatusCode extracts an HTTP status code from a download statusError or
// a GCS googleapi.Error.
func httpStatusCode(err error) (int, bool) {
	var sErr *statusError
	if errors.As(err, &sErr) {
		return sErr.code, true
	}
	var gErr *googleapi.Error
	if errors.As(err, &gErr) {
		return gErr.Code, true
	}
	return 0, false
}

// permanentStatus reports whether an HTTP status code means a request would
// fail the same way if tried again: any 4xx status except 408, 425 and 429.
func permanentStatus(code int) bool {
	switch code {
	case http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
		return false
	}
	return code >= 400 && code < 500
}

// packageHTTP downloads a package from an HTTP(S) server. A failed download
// keeps a non-empty partial file so a later attempt can resume it, but never
// leaves an empty file behind.
func packageHTTP(ctx context.Context, url, dst, chksum string, downloader *client.Downloader) (err error) {
	// Try to open any already existing file, otherwise create new file.
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return err
	}
	defer f.Close()
	// The file is created, or truncated by restart, before the request is
	// sent, so a failed request can leave it empty. Check the current size
	// rather than whether the file existed before, since a partial file can
	// also be truncated before the request fails.
	defer func() {
		if err == nil {
			return
		}
		if fi, sErr := f.Stat(); sErr != nil || fi.Size() != 0 {
			return
		}
		f.Close() // Windows cannot delete an open file.
		if rErr := os.Remove(dst); rErr != nil {
			logger.Warningf("Failed to remove empty file %s: %v", dst, rErr)
		}
	}()
	// Hash the contents of the existing file.
	hash := sha256.New()
	size, err := io.Copy(hash, f)
	if err != nil {
		return err
	}
	// If the file checksum matches what we expect, then the file is already
	// downloaded and we can quit early.
	if sum := hex.EncodeToString(hash.Sum(nil)); sum == chksum {
		logger.Infof("using existing file: %s (sum = %s)", dst, sum)
		return nil
	}
	// Otherwise we have either an empty or partial download.
	// Check that the server supports ranged requests and that the
	// existing file is smaller than what we want to download.
	logger.Infof("existing file size: %d", size)
	ok, length, headErr := downloader.CanResume(ctx, url)
	if headErr != nil {
		logger.Warningf("CanResume %q: %v", url, headErr)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	req, err := downloader.NewRequest(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	// restart discards any partial download so the response body is written
	// from the beginning of the file.
	restart := func() error {
		if err := f.Truncate(0); err != nil {
			return err
		}
		if _, err := f.Seek(0, 0); err != nil {
			return err
		}
		hash.Reset()
		size = 0
		return nil
	}
	if ok && size < length {
		logger.Infof("resuming download of %s (%d bytes remaining)", url, length-size)
		req.Header.Add("Range", fmt.Sprintf("bytes=%d-", size))
	} else if headErr != nil && size > 0 {
		// Some servers reject HEAD requests, so ask for the rest of the file
		// anyway. A 200 or 416 response restarts the download below.
		logger.Infof("resuming download of %s from byte %d", url, size)
		req.Header.Add("Range", fmt.Sprintf("bytes=%d-", size))
	} else if err := restart(); err != nil {
		return err
	}
	resp, err := downloader.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && size > 0 {
		// The existing file is already at least as large as the remote file;
		// re-request without Range so the 200 OK branch below restarts cleanly.
		resp.Body.Close()
		if req, err = downloader.NewRequest(ctx, http.MethodGet, url, nil); err != nil {
			return err
		}
		if resp, err = downloader.HTTPClient.Do(req); err != nil {
			return err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return &statusError{url: url, code: resp.StatusCode, status: resp.Status}
	}
	if resp.StatusCode == http.StatusOK && size > 0 {
		// The server is sending the whole file (either it ignored Range or we
		// re-requested after 416); appending to dst would corrupt the file and
		// overstate the progress total.
		logger.Infof("restarting download of %s from byte 0", url)
		if err := restart(); err != nil {
			return err
		}
	}
	// The total is what is already on disk plus what the server will send.
	total := int64(-1)
	if resp.ContentLength >= 0 {
		total = size + resp.ContentLength
	}
	bar := progress.NewBar(fmt.Sprintf("Downloading %s", filepath.Base(dst)), total, size)
	body := client.NewStallReader(resp.Body, downloader.StallTimeout, func() { cancel(client.ErrStalled) })
	defer body.Close()
	// Continue hashing the file as we download it.
	n, err := io.Copy(io.MultiWriter(hash, f, bar), body)
	if err != nil {
		bar.Abort()
		return fmt.Errorf("downloading %s: %w", url, err)
	}
	bar.Finish()
	// Verify the checksum of the fully downloaded file.
	if sum := hex.EncodeToString(hash.Sum(nil)); sum != chksum {
		f.Close()       // Windows cannot delete an open file.
		removeFile(dst) // delete the bad file
		return fmt.Errorf("checksum doesn't match: got %s, want %s", sum, chksum)
	}
	logger.Infof("Successfully downloaded %s bytes", humanize.IBytes(uint64(n)))
	return nil
}

// packageGCS downloads a package from Google Cloud Storage.
func packageGCS(ctx context.Context, bucket, object string, dst, chksum string, downloader *client.Downloader) error {
	gcs, err := storage.NewClient(ctx)
	if err != nil {
		return err
	}
	defer gcs.Close()

	body, size, err := downloader.OpenGCS(ctx, gcs.Bucket(bucket).Object(object))
	if err != nil {
		return err
	}
	defer body.Close()

	logger.Infof("Downloading gs://%s/%s", bucket, object)
	return download(body, size, dst, chksum)
}

// FromRepo downloads a package from a repo. It returns the path to the
// downloaded file and the download URL of the package.
func FromRepo(ctx context.Context, rs goolib.RepoSpec, repo, dir string, downloader *client.Downloader) (string, string, error) {
	pkgURL, err := url.JoinPath(repo, "..", rs.Source)
	if err != nil {
		return "", "", err
	}
	pn := goolib.PackageInfo{Name: rs.PackageSpec.Name, Arch: rs.PackageSpec.Arch, Ver: rs.PackageSpec.Version}.PkgName()
	dst := filepath.Join(dir, filepath.Base(pn))
	return dst, pkgURL, Package(ctx, pkgURL, dst, rs.Checksum, downloader)
}

// Latest downloads the latest available version of the package named by
// pi.Name. If pi.Arch is set, only that architecture is considered; otherwise
// the architectures in archs are considered in order of preference. pi.Ver is
// ignored.
func Latest(ctx context.Context, pi goolib.PackageInfo, dir string, rm client.RepoMap, archs []string, downloader *client.Downloader) (string, string, error) {
	spec, repo, arch, err := client.FindRepoLatest(goolib.PackageInfo{Name: pi.Name, Arch: pi.Arch, Ver: ""}, rm, archs, "", false)
	if err != nil {
		return "", "", err
	}
	rs, err := client.FindRepoSpec(goolib.PackageInfo{Name: pi.Name, Arch: arch, Ver: spec.Version}, rm[repo])
	if err != nil {
		return "", "", err
	}
	return FromRepo(ctx, rs, repo, dir, downloader)
}

// download copies r to dst, verifying the SHA256 checksum, and renders a
// progress bar when enabled. On any error dst is removed, so a failed download
// leaves no empty, partial or corrupt file behind.
func download(r io.Reader, size int64, dst, chksum string) (err error) {
	f, err := oswrap.Create(dst)
	if err != nil {
		return err
	}
	defer func() {
		if cErr := f.Close(); cErr != nil && err == nil {
			err = cErr
		}
		if err == nil {
			return
		}
		if rErr := oswrap.Remove(dst); rErr != nil {
			logger.Warningf("Failed to remove %s after a failed download: %v", dst, rErr)
		}
	}()

	bar := progress.NewBar(fmt.Sprintf("Downloading %s", filepath.Base(dst)), size, 0)
	hash := sha256.New()
	tw := io.MultiWriter(f, hash, bar)

	b, err := io.Copy(tw, r)
	if err != nil {
		bar.Abort()
		return err
	}
	bar.Finish()

	if hex.EncodeToString(hash.Sum(nil)) != chksum {
		return errors.New("checksum of downloaded file does not match expected checksum")
	}

	logger.Infof("Successfully downloaded %s", humanize.IBytes(uint64(b)))
	return nil
}

// errNotRegularFile is returned when a download destination exists but is not
// a regular file, so it is left in place rather than replaced.
var errNotRegularFile = errors.New("not a regular file")

// checkReplaceable reports whether a download may replace dst. It returns nil
// when dst is missing or is a regular file. When dst is a directory, symlink or
// anything else other than a regular file, it returns an error wrapping
// errNotRegularFile. Any other error from Lstat is returned as is.
func checkReplaceable(dst string) error {
	fi, err := oswrap.Lstat(dst)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("not replacing download destination %s: %w", dst, errNotRegularFile)
	}
	return nil
}

// removeFile removes dst so a download can replace it. A missing dst is not an
// error. A dst that checkReplaceable refuses is left in place and its error is
// returned, so a mistaken destination is never deleted.
func removeFile(dst string) error {
	if err := checkReplaceable(dst); err != nil {
		if errors.Is(err, errNotRegularFile) {
			logger.Errorf("Refusing to remove %s: it isn't a regular file", dst)
		}
		return err
	}
	if err := oswrap.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ExtractDir returns the directory ExtractPkg extracts the package at src
// into.
func ExtractDir(src string) string {
	return strings.TrimSuffix(src, filepath.Ext(src))
}

// ExtractPkg takes a path to a package and extracts it to a directory based on the
// package name, it returns the path to the extracted directory.
func ExtractPkg(src string) (dst string, err error) {
	dst = ExtractDir(src)
	if src == "" || dst == "" {
		return "", fmt.Errorf("package extraction paths are invalid: src %s, dst %s", src, dst)
	}
	if err := oswrap.Mkdir(dst, 0755); err != nil && !os.IsExist(err) {
		return "", err
	}
	logger.Infof("Extracting %q to %q", src, dst)

	f, err := oswrap.Open(src)
	if err != nil {
		return "", fmt.Errorf("error reading zip package: %v", err)
	}
	defer f.Close()

	gr, err := gzip.NewReader(f)
	if err != nil {
		if !os.IsExist(err) {
			return "", err
		}
	}
	tr := tar.NewReader(gr)

	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("error opening file: %v", err)
		}

		path, err := goolib.JoinWithin(dst, header.Name)
		if err != nil {
			return "", fmt.Errorf("error unpacking package: %v", err)
		}
		if header.FileInfo().IsDir() {
			if err := oswrap.MkdirAll(path, 0755); err != nil {
				return "", err
			}
			continue
		}
		if err := oswrap.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return "", err
		}
		f, err := oswrap.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, os.FileMode(header.Mode))
		if err != nil {
			return "", err
		}
		if _, err := io.Copy(f, tr); err != nil {
			f.Close()
			return "", err
		}
		if err := f.Close(); err != nil {
			return "", err
		}
	}
	return dst, nil
}
