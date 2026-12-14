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
	errCommandNotRegular  = errors.New("verify command is not a regular file")
	errMissingDownloadURL = errors.New("DownloadURL not saved")
	errMissingChecksum    = errors.New("checksum not saved")
	errPackageChanged     = errors.New("package changed after it was verified")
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

	if err := ensureVerifiedPackage(ctx, ps, pkg, downloader); err != nil {
		return false, err
	}

	dir := download.ExtractDir(ps.LocalPath)
	if err := extractVerifiedCommand(ps, dir); err != nil {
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

// ensureVerifiedPackage verifies the cached package at ps.LocalPath or
// redownloads it with checksum verification via download.Package.
func ensureVerifiedPackage(ctx context.Context, ps client.PackageState, pkg string, downloader *client.Downloader) error {
	cached, err := cachedPackageMatches(ps, pkg)
	if err != nil {
		return err
	}
	if cached {
		return nil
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
	return nil
}

// cachedPackageMatches reports whether ps.LocalPath exists on disk and matches
// ps.Checksum (or has no saved checksum from a local install). The file handle
// is closed before returning so Windows never keeps ps.LocalPath locked.
func cachedPackageMatches(ps client.PackageState, pkg string) (bool, error) {
	f, err := oswrap.Open(ps.LocalPath)
	if os.IsNotExist(err) {
		logger.Infof("Local package does not exist for %s, pulling from repo...", pkg)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	// Force redownload if checksum does not match. If checksum is empty, this
	// was a local install so ignore.
	if ps.Checksum != "" && goolib.Checksum(f) != ps.Checksum {
		logger.Info("Local package checksum does not match, pulling from repo...")
		return false, nil
	}
	return true, nil
}

// extractVerifiedCommand extracts ps.PackageSpec.Verify.Path from the package
// at ps.LocalPath into dir. ensureVerifiedPackage only decides whether to
// redownload; this function checks ps.Checksum, if set, again and extracts from
// the same open handle, so the bytes it extracts are the bytes it checked. Do
// not drop the second check. The handle is closed before returning so Windows
// never keeps ps.LocalPath locked while the command runs.
func extractVerifiedCommand(ps client.PackageState, dir string) error {
	f, err := oswrap.Open(ps.LocalPath)
	if err != nil {
		return err
	}
	defer f.Close()
	if ps.Checksum != "" {
		if got := goolib.Checksum(f); got != ps.Checksum {
			return fmt.Errorf("%w: %s has checksum %s, want %s", errPackageChanged, ps.LocalPath, got, ps.Checksum)
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
	}
	return extractVerify(f, ps.PackageSpec.Verify.Path, dir)
}

func extractVerify(r io.Reader, verify, dir string) error {
	path, err := goolib.JoinWithin(dir, verify)
	if err != nil {
		return fmt.Errorf("invalid verify command: %v", err)
	}
	if path == filepath.Clean(dir) {
		return fmt.Errorf("invalid verify command %q: %w", verify, download.ErrNonRegularFile)
	}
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
		if header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeRegA {
			return fmt.Errorf("%w: %q (type %q)", errCommandNotRegular, verify, header.Typeflag)
		}
		return download.ExtractRegularFile(path, header.FileInfo().Mode(), tr)
	}
}

// retryFromFullPackage reports whether a verify command that failed with err
// when run alone should run again from the full package, for example because
// it needs other files from it. A command that timed out, went inactive or
// blocked on a dialog would likely hang again, and one that was interrupted
// must not run again since googet is stopping.
func retryFromFullPackage(err error) bool {
	return err != nil && !errors.Is(err, goolib.ErrInterrupted) && !errors.Is(err, goolib.ErrTimeout) && !errors.Is(err, goolib.ErrInactive) && !errors.Is(err, goolib.ErrDialog)
}
