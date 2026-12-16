/*
Copyright 2018 Google Inc. All Rights Reserved.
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

// Package verify handles verifying of googet packages.
package verify

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/google/googet/v3/client"
	"github.com/google/googet/v3/download"
	"github.com/google/googet/v3/goolib"
	"github.com/google/googet/v3/oswrap"
	"github.com/google/googet/v3/system"
	"github.com/google/logger"
)

var (
	errCommandNotRegular   = errors.New("verify command is not a regular file")
	errMissingDownloadURL  = errors.New("DownloadURL not saved")
	errMissingChecksum     = errors.New("checksum not saved")
	errLocalPackageMissing = errors.New("local package not found")
	errChecksumMismatch    = errors.New("package checksum mismatch")
)

// Files compares the checksum of all files that got installed from the package,
// returning true if all files match.
func Files(ps client.PackageState) (bool, error) {
	if len(ps.InstalledFiles) == 0 {
		return true, nil
	}
	pkg := fmt.Sprintf("%s.%s.%s", ps.PackageSpec.Name, ps.PackageSpec.Arch, ps.PackageSpec.Version)
	logger.Infof("Running file verification for %s", pkg)
	fmt.Printf("Running file verification for %s...\n", pkg)
	for file, wantChksm := range ps.InstalledFiles {
		fstat, err := os.Stat(file)
		if os.IsNotExist(err) {
			logger.Errorf("%q: verify file %q failed, file does not exist", pkg, file)
			return false, nil
		}
		if err != nil {
			return false, err
		}
		// Only calculate/ check the checksum for file, not folder. Directories
		// are never opened, so no handle to them can leak.
		if fstat.IsDir() {
			continue
		}
		f, err := os.Open(file)
		if err != nil {
			return false, err
		}
		chksm := goolib.Checksum(f)
		f.Close()
		if wantChksm != chksm {
			logger.Errorf("%q: verify file %q failed, checksum does not match", pkg, file)
			return false, nil
		}
	}
	return true, nil
}

// Command runs a packages verify command.
// Will only return true if the verify command exits with 0 or an approved
// return code.
func Command(ctx context.Context, ps client.PackageState, downloader *client.Downloader) (bool, error) {
	if ps.PackageSpec.Verify.Path == "" {
		return true, nil
	}
	if goolib.Interrupted() != nil {
		return false, goolib.ErrInterrupted
	}
	pkg := fmt.Sprintf("%s.%s.%s", ps.PackageSpec.Name, ps.PackageSpec.Arch, ps.PackageSpec.Version)
	logger.Infof("Running verification command for %s", pkg)
	fmt.Printf("Running verification command for %s...\n", pkg)

	dir := download.ExtractDir(ps.LocalPath)
	if err := ensureAndExtractVerify(ctx, ps, pkg, dir, downloader); err != nil {
		return false, err
	}

	// Try running just the extracted verify command, and run it again from the
	// full package if that is worth it.
	err := system.Verify(dir, ps.PackageSpec)
	if retryFromFullPackage(err) {
		if goolib.Interrupted() != nil {
			return false, goolib.ErrInterrupted
		}
		dir, err = download.ExtractPkg(ps.LocalPath)
		if err != nil {
			return false, err
		}
		err = system.Verify(dir, ps.PackageSpec)
	}
	if errors.Is(err, goolib.ErrInterrupted) {
		return false, err
	}
	// Any other error is deemed a verification failure.
	if err != nil {
		logger.Errorf("%q: verify command failed: %v", pkg, err)
		return false, nil
	}
	return true, nil
}

// ensureAndExtractVerify extracts ps.PackageSpec.Verify.Path from ps.LocalPath
// into dir. If ps.LocalPath is missing or fails checksum verification, it
// redownloads the package via download.Package and tries once more.
func ensureAndExtractVerify(ctx context.Context, ps client.PackageState, pkg, dir string, downloader *client.Downloader) error {
	err := extractVerifiedCommand(ps, dir)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errLocalPackageMissing):
		logger.Infof("Local package does not exist for %s, pulling from repo...", pkg)
	case errors.Is(err, errChecksumMismatch):
		logger.Info("Local package checksum does not match, pulling from repo...")
	default:
		return err
	}
	if ps.DownloadURL == "" {
		return fmt.Errorf("can not pull package %s from repo: %w", pkg, errMissingDownloadURL)
	}
	if ps.Checksum == "" {
		return fmt.Errorf("can not pull package %s from repo: %w", pkg, errMissingChecksum)
	}
	if err := oswrap.MkdirAll(filepath.Dir(ps.LocalPath), 0755); err != nil {
		return err
	}
	if err := download.Package(ctx, ps.DownloadURL, ps.LocalPath, ps.Checksum, downloader); err != nil {
		return fmt.Errorf("redownloading package: %w", err)
	}
	return extractVerifiedCommand(ps, dir)
}

// readErrTracker records the first non-EOF read error returned by r so callers
// reading through decoders can distinguish I/O failures from data corruption.
type readErrTracker struct {
	r   io.Reader
	err error
}

func (t *readErrTracker) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil && err != io.EOF && t.err == nil {
		t.err = err
	}
	return n, err
}

// extractVerifiedCommand opens ps.LocalPath once and extracts
// ps.PackageSpec.Verify.Path into dir. When ps.Checksum is set, the whole
// package is streamed once through SHA-256 while only the verify entry is
// copied to a temporary staging file next to the destination (so staging stays
// in the same directory and on the same volume as the final file), and the
// command is placed at its destination only after the full-file checksum
// matches, so the extracted bytes are the exact bytes checked. It returns an
// error wrapping errLocalPackageMissing or errChecksumMismatch when a caller
// should redownload the package. The handle is closed before returning so
// Windows never keeps ps.LocalPath locked.
func extractVerifiedCommand(ps client.PackageState, dir string) (retErr error) {
	path, err := verifyTargetPath(dir, ps.PackageSpec.Verify.Path)
	if err != nil {
		return err
	}
	f, err := oswrap.Open(ps.LocalPath)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %w", errLocalPackageMissing, err)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if ps.Checksum == "" {
		return extractVerify(f, ps.PackageSpec.Verify.Path, dir)
	}
	targetDir := filepath.Dir(path)
	cleanDir := filepath.Clean(dir)
	var createdDirs []string
	for d := targetDir; ; d = filepath.Dir(d) {
		if _, statErr := oswrap.Lstat(d); statErr == nil {
			break
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
		createdDirs = append(createdDirs, d)
		if d == cleanDir || d == filepath.Dir(d) {
			break
		}
	}
	// Register before MkdirAll so partial creation and CreateTemp failures both
	// roll back; LIFO ordering closes and removes tmp before these directories.
	defer func() {
		if retErr != nil {
			for _, d := range createdDirs {
				if fi, sErr := oswrap.Lstat(d); sErr == nil && fi.IsDir() {
					oswrap.Remove(d)
				}
			}
		}
	}()
	if err := oswrap.MkdirAll(targetDir, 0755); err != nil {
		return err
	}
	// Stage next to path instead of os.TempDir; oswrap has no CreateTemp, and
	// os handles long absolute Windows paths itself.
	tmp, err := os.CreateTemp(targetDir, "googet-verify-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		tmp.Close()
		oswrap.Remove(tmpName)
	}()
	h := sha256.New()
	tracked := &readErrTracker{r: f}
	var mode os.FileMode
	extractErr := withVerifyEntry(io.TeeReader(tracked, h), ps.PackageSpec.Verify.Path, func(m os.FileMode, body io.Reader) error {
		mode = m
		_, err := io.Copy(tmp, body)
		return err
	})
	// Surface underlying read errors before draining, and finish hashing before
	// checking extractErr so a corrupt or truncated cache triggers a redownload
	// instead of failing permanently with a decode error.
	if tracked.err != nil {
		return tracked.err
	}
	if _, err := io.Copy(h, tracked); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != ps.Checksum {
		return fmt.Errorf("%w: %s has checksum %s, want %s", errChecksumMismatch, ps.LocalPath, got, ps.Checksum)
	}
	if extractErr != nil {
		return extractErr
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return download.ExtractRegularFile(path, mode, tmp)
}

func verifyTargetPath(dir, verify string) (string, error) {
	path, err := goolib.JoinWithin(dir, verify)
	if err != nil {
		return "", fmt.Errorf("invalid verify command: %v", err)
	}
	if path == filepath.Clean(dir) {
		return "", fmt.Errorf("invalid verify command %q: %w", verify, download.ErrNonRegularFile)
	}
	return path, nil
}

func withVerifyEntry(r io.Reader, verify string, fn func(os.FileMode, io.Reader) error) error {
	zr, err := goolib.NewPackageReader(r)
	if err != nil {
		return err
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return fmt.Errorf("verify command %q not found in package", verify)
		}
		if err != nil {
			return err
		}
		// PAX global headers hold metadata, not files; ExtractPkg skips them too.
		if header.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		if filepath.Clean(header.Name) != filepath.Clean(verify) {
			continue
		}
		// archive/tar's Reader.Next normalizes legacy TypeRegA headers to
		// TypeReg (or TypeDir for names ending in "/").
		if header.Typeflag != tar.TypeReg {
			return fmt.Errorf("%w: %w: %q (type %q)", errCommandNotRegular, download.ErrUnsupportedTarEntry, verify, header.Typeflag)
		}
		return fn(header.FileInfo().Mode(), tr)
	}
}

func extractVerify(r io.Reader, verify, dir string) error {
	path, err := verifyTargetPath(dir, verify)
	if err != nil {
		return err
	}
	return withVerifyEntry(r, verify, func(mode os.FileMode, body io.Reader) error {
		return download.ExtractRegularFile(path, mode, body)
	})
}

// retryFromFullPackage reports whether a verify command that failed with err
// when run alone should run again from the full package, for example because
// it needs other files from it. A command that timed out, went inactive or
// blocked on a dialog would likely hang again, and one that was interrupted
// must not run again since googet is stopping.
func retryFromFullPackage(err error) bool {
	return err != nil && !errors.Is(err, goolib.ErrInterrupted) && !errors.Is(err, goolib.ErrTimeout) && !errors.Is(err, goolib.ErrInactive) && !errors.Is(err, goolib.ErrDialog)
}
