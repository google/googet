/*
Copyright 2026 Google Inc. All Rights Reserved.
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

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/google/go-cmp/cmp"
	"github.com/google/googet/v2/goolib"
	"github.com/google/googet/v2/testutil"
	"github.com/google/logger"
)

func TestMain(m *testing.M) {
	logger.Init("test", false, false, io.Discard)
	os.Exit(m.Run())
}

func TestRunSyncMixedCompression(t *testing.T) {
	// t.TempDir cleanup fails on Windows if runSync leaves package files open.
	root := t.TempDir()
	pkgDir := filepath.Join(root, "packages")
	if err := os.MkdirAll(pkgDir, 0755); err != nil {
		t.Fatal(err)
	}
	// Use fewer workers than packages so the concurrency limit is exercised.
	defer func(n int) { syncConcurrency = n }(syncConcurrency)
	syncConcurrency = 2
	var open inFlight
	origOpen := openPackage
	defer func() { openPackage = origOpen }()
	openPackage = func(ctx context.Context, client *storage.Client, rootLoc, packageLoc, pkgPath string) (io.ReadCloser, error) {
		r, err := getReader(ctx, client, rootLoc, packageLoc, pkgPath)
		if err != nil {
			return nil, err
		}
		open.inc()
		// Hold the package open briefly so that reads overlap if the limit
		// isn't applied.
		time.Sleep(10 * time.Millisecond)
		return &countedReader{ReadCloser: r, open: &open}, nil
	}
	formats := goolib.CompressionFormats()
	var want []goolib.RepoSpec
	for i := 0; i < 8; i++ {
		format := formats[i%len(formats)]
		ps := goolib.PkgSpec{Name: fmt.Sprintf("pkg%d", i), Version: "1.0.0@1", Arch: "noarch"}
		rs := testutil.GenGooCompressed(t, pkgDir, t.TempDir(), ps, format)
		rs.Source = filepath.Join(pkgDir, rs.Source)
		want = append(want, rs)
	}

	if err := runSync(context.Background(), root, "packages"); err != nil {
		t.Fatalf("runSync: %v", err)
	}
	got := repoContents.rs
	sort.Slice(got, func(i, j int) bool { return got[i].Source < got[j].Source })
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("indexed packages mismatch (-want +got):\n%s", diff)
	}
	if peak := open.peakValue(); peak > syncConcurrency {
		t.Errorf("runSync had %d packages open at once, want at most %d", peak, syncConcurrency)
	}
}

// inFlight counts open packages and records the most open at once.
type inFlight struct {
	mu        sync.Mutex
	cur, peak int
}

func (f *inFlight) inc() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cur++
	f.peak = max(f.peak, f.cur)
}

func (f *inFlight) dec() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cur--
}

func (f *inFlight) peakValue() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.peak
}

// countedReader decrements its inFlight count when closed.
type countedReader struct {
	io.ReadCloser
	open *inFlight
}

func (r *countedReader) Close() error {
	r.open.dec()
	return r.ReadCloser.Close()
}
