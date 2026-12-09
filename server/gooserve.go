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

// The gooserve binary is used to serve GooGet repositories.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/ioutil"
	"net/http"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/storage"
	"github.com/google/googet/v3/goolib"
	"github.com/google/googet/v3/oswrap"
	"github.com/google/logger"
	"google.golang.org/api/iterator"
)

var (
	root        = flag.String("root", "", "root location")
	interval    = flag.Duration("interval", 5*time.Minute, "duration between refresh runs")
	verbose     = flag.Bool("verbose", false, "print info level logs to stdout")
	systemLog   = flag.Bool("system_log", false, "log to Linux Syslog or Windows Event Log")
	address     = flag.String("address", "", "address to listen on")
	port        = flag.Int("port", 8000, "listen port")
	repoName    = flag.String("repo_name", "repo", "name of the repo to setup")
	packagePath = flag.String("package_path", "packages", "path under both the filesystem (-root flag) and webserver root where packages are located")
	dumpIndex   = flag.Bool("dump_index", false, "dump the package index to stdout and quit")
	saveIndex   = flag.Bool("save_index", false, "save the package index file and quit")

	repoContents *repoPackages
)

// repoPackages describes a repository of packages.
type repoPackages struct {
	rs []goolib.RepoSpec
	mu sync.Mutex
}

// add provides a thread safe way to add a package to repoPackages.
func (r *repoPackages) add(src, chksum string, spec *goolib.PkgSpec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rs = append(r.rs, goolib.RepoSpec{
		Source:      src,
		Checksum:    chksum,
		PackageSpec: spec,
	})
}

func getReader(ctx context.Context, client *storage.Client, rootLoc, packageLoc, pkgPath string) (io.ReadCloser, error) {
	isGCSURL, bucket, _ := goolib.SplitGCSUrl(rootLoc)
	if isGCSURL {
		pkgURI := fmt.Sprintf("gs://%s/%s", bucket, pkgPath)
		logger.Infof("Reading package %q", pkgURI)
		return client.Bucket(bucket).Object(pkgPath).NewReader(ctx)
	} else {
		pkgPath = filepath.Join(rootLoc, packageLoc, filepath.Base(pkgPath))
		logger.Infof("Reading package %q", pkgPath)
		return oswrap.Open(pkgPath)
	}
}

// syncConcurrency bounds how many packages runSync reads at once. Reading a
// zstd package allocates its decoder window (8 MiB for goopack output, up to
// 128 MiB), so an unbounded scan could exhaust memory. GOMAXPROCS follows a
// container's CPU limit, unlike NumCPU, so a capped gooserve on a large host
// doesn't start a decoder per host core. Tests override it.
var syncConcurrency = runtime.GOMAXPROCS(0)

// openPackage opens a package for runSync. Tests replace it to observe how
// many packages are open at once.
var openPackage = getReader

// indexSource returns the Source to record in the index for the package at
// pkgPath, relative to the root that holds the repo's index directory. A local
// package is recorded as packageLoc/<file name> with forward slashes, whatever
// the local root and OS. A GCS object is recorded as its name without
// rootPrefix, the root prefix from gcsPrefixes.
func indexSource(isGCSURL bool, rootPrefix, packageLoc, pkgPath string) string {
	if isGCSURL {
		return strings.TrimPrefix(pkgPath, rootPrefix)
	}
	return path.Join(filepath.ToSlash(packageLoc), filepath.Base(pkgPath))
}

func runSync(ctx context.Context, rootLoc, packageLoc string) error {
	logger.Info("Beginning sync run")

	var pkgs []string
	var err error
	var client *storage.Client

	isGCSURL, bucket, folder := goolib.SplitGCSUrl(rootLoc)
	var rootPrefix string
	if isGCSURL {
		var listPrefix string
		rootPrefix, listPrefix = gcsPrefixes(folder, packageLoc)
		logger.Infof("Scanning GCS bucket %q, prefix %q for packages...", bucket, listPrefix)
		client, err = storage.NewClient(ctx)
		if err != nil {
			return err
		}
		defer client.Close()

		it := client.Bucket(bucket).Objects(ctx, &storage.Query{Prefix: listPrefix})
		for objAttr, err := it.Next(); err != iterator.Done; objAttr, err = it.Next() {
			if err != nil {
				return err
			}
			if objAttr.Size == 0 {
				continue
			}

			if strings.HasSuffix(objAttr.Name, ".goo") {
				pkgs = append(pkgs, objAttr.Name)
			}
		}
	} else {
		packageDir := filepath.Join(rootLoc, packageLoc)
		logger.Infof("Scanning directory %q for packages...", packageDir)
		if err := oswrap.MkdirAll(packageDir, 0774); err != nil {
			return err
		}
		pkgs, err = filepath.Glob(filepath.Join(packageDir, "*.goo"))
		if err != nil {
			return err
		}
	}

	repoContents = &repoPackages{}
	var wg sync.WaitGroup
	sem := make(chan struct{}, syncConcurrency)
	for _, pkgPath := range pkgs {
		wg.Add(1)
		sem <- struct{}{}
		go func(pkgPath string) {
			defer func() {
				<-sem
				wg.Done()
			}()

			var r io.ReadCloser

			r, err := openPackage(ctx, client, rootLoc, packageLoc, pkgPath)
			if err != nil {
				logger.Error(err)
				return
			}
			spec, err := goolib.ExtractPkgSpec(r)
			r.Close()
			if err != nil {
				logger.Error(err)
				return
			}

			// Re-get the reader so we can get the checksum, GCS does not
			// provide a seeker.
			r, err = openPackage(ctx, client, rootLoc, packageLoc, pkgPath)
			if err != nil {
				logger.Error(err)
				return
			}
			chksum := goolib.Checksum(r)
			r.Close()

			repoContents.add(indexSource(isGCSURL, rootPrefix, packageLoc, pkgPath), chksum, spec)
		}(pkgPath)
	}
	wg.Wait()
	logger.Info("Sync run completed successfully")
	return nil
}

// normalizePackagePath returns p with forward slashes and without leading,
// trailing or repeated separators or dot elements, so that the index Source,
// the URL prefix packages are served at and the directory they're read from
// all agree. The result is always under the root: ".." elements can't climb
// above it, and an empty, "." or ".." p means the root itself.
func normalizePackagePath(p string) string {
	return strings.Trim(path.Clean("/"+filepath.ToSlash(p)), "/")
}

// packagePathMoved reports whether normalizePackagePath changes which
// directory p names rather than only how it is written, as it does for an
// absolute p or one whose ".." elements climb above the root. A p with a
// volume name also counts, since it can't name a directory under the root.
func packagePathMoved(p string) bool {
	if filepath.VolumeName(p) != "" {
		return true
	}
	c := path.Clean(filepath.ToSlash(p))
	if c == "." {
		c = ""
	}
	return c != normalizePackagePath(p)
}

// gcsPrefixes returns the object prefixes of a GCS root whose folder is
// folder. root is the prefix of the root folder, which indexSource trims from
// object names. list is the prefix of the packages under packageLoc, which
// runSync lists, and starts with root, so every listed object does too. root
// is empty for a bucket-only root, and so is list if packageLoc is empty too.
// A non-empty prefix ends with a slash, which keeps sibling folders such as
// <name>_old out of the listing. packageLoc must be normalized.
func gcsPrefixes(folder, packageLoc string) (root, list string) {
	// path.Join drops trailing slashes and keeps an empty folder empty, where
	// path.Clean would return ".".
	if folder = path.Join(folder); folder != "" {
		root = folder + "/"
	}
	list = root
	if packageLoc != "" {
		list += packageLoc + "/"
	}
	return root, list
}

// indexPath returns where -save_index writes the index:
// <root>/<repoName>/index. A trailing slash on a GCS root is dropped, so the
// object name matches the repo URL clients use, as gcsPrefixes does
// for the package listing.
func indexPath(root, repoName string) string {
	if isGCSURL, _, _ := goolib.SplitGCSUrl(root); isGCSURL {
		root = strings.TrimRight(root, "/")
	}
	return fmt.Sprintf("%s/%s/index", root, repoName)
}

// newMux returns the handler gooserve serves: the index at /<repoName>/index,
// and the packages under rootLoc/packageLoc at /<packageLoc>/, which is where
// clients look for them (see indexSource). packageLoc must be normalized.
func newMux(repoName, rootLoc, packageLoc string) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc(fmt.Sprintf("/%s/index", repoName), serve)
	prefix := "/"
	if packageLoc != "" {
		prefix = "/" + packageLoc + "/"
	}
	mux.Handle(prefix, http.StripPrefix(prefix, http.FileServer(http.Dir(filepath.Join(rootLoc, packageLoc)))))
	return mux
}

func serve(w http.ResponseWriter, r *http.Request) {
	out, err := json.MarshalIndent(repoContents.rs, "", "  ")
	if err != nil {
		logger.Fatal(err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(out)
}

func main() {
	flag.Parse()
	ctx := context.Background()
	logger.Init("GooServe", *verbose, *systemLog, ioutil.Discard)

	pkgPath := normalizePackagePath(*packagePath)
	if packagePathMoved(*packagePath) {
		logger.Warningf("-package_path %q is not a path under -root; using %q, relative to -root %q", *packagePath, pkgPath, *root)
	}
	if err := runSync(ctx, *root, pkgPath); err != nil {
		logger.Error(err)
	}

	if *dumpIndex || *saveIndex {
		out, err := json.MarshalIndent(repoContents.rs, "", "  ")
		if err != nil {
			logger.Fatal(err)
		}
		if *dumpIndex {
			fmt.Println(string(out))
		}
		if *saveIndex {
			index := indexPath(*root, *repoName)
			logger.Infof("Writing index to %q", index)
			if isGCSURL, bucket, object := goolib.SplitGCSUrl(index); isGCSURL {
				client, err := storage.NewClient(ctx)
				if err != nil {
					logger.Fatal(err)
				}
				defer client.Close()

				w := client.Bucket(bucket).Object(object).NewWriter(ctx)
				if _, err := w.Write(out); err != nil {
					logger.Fatal(err)
				}
				if err := w.Close(); err != nil {
					logger.Fatal(err)
				}
			} else {
				if err := oswrap.MkdirAll(filepath.Join(*root, *repoName), 0774); err != nil {
					logger.Fatal(err)
				}
				err := ioutil.WriteFile(index, out, 0644)
				if err != nil {
					logger.Fatal(err)
				}
			}
		}
		return
	}

	mux := newMux(*repoName, *root, pkgPath)
	go func() {
		err := http.ListenAndServe(fmt.Sprintf("%s:%d", *address, *port), mux)
		if err != nil {
			logger.Fatal(err)
		}
	}()

	for range time.Tick(*interval) {
		if err := runSync(ctx, *root, pkgPath); err != nil {
			logger.Error(err)
		}
	}
}
