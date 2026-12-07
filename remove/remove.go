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

// Package remove handles the removal of packages.
package remove

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/google/googet/v3/client"
	"github.com/google/googet/v3/download"
	"github.com/google/googet/v3/googetdb"
	"github.com/google/googet/v3/goolib"
	"github.com/google/googet/v3/oswrap"
	"github.com/google/googet/v3/system"
	"github.com/google/logger"
)

// Mode selects how much of a package's removal is carried out.
type Mode int

const (
	// RunUninstaller runs the package's uninstall command, then removes its
	// files, cached package and database entry.
	RunUninstaller Mode = iota
	// SkipUninstaller removes the package's files, cached package, googet's
	// "Add or remove programs" entry and database entry without running its
	// uninstall command, so the package is never read or downloaded. Software
	// that the uninstall command would have removed, such as an MSI product,
	// stays installed but is no longer tracked by googet.
	SkipUninstaller
	// DBOnly only removes the database entry. It doesn't run the uninstall
	// command, and leaves the files and the cached package in place.
	DBOnly
)

// valid reports whether m is one of the defined modes.
func (m Mode) valid() bool {
	return m >= RunUninstaller && m <= DBOnly
}

// String returns the mode's name, or Mode(N) for a value outside the enum.
func (m Mode) String() string {
	switch m {
	case RunUninstaller:
		return "RunUninstaller"
	case SkipUninstaller:
		return "SkipUninstaller"
	case DBOnly:
		return "DBOnly"
	}
	return fmt.Sprintf("Mode(%d)", int(m))
}

// ErrPackageUnavailable is returned when a package's uninstall command needs
// the package itself, and the package is neither in the cache nor available
// for download.
var ErrPackageUnavailable = errors.New("package needed by its uninstall command is not available")

// systemUninstall runs a package's uninstall command. Tests replace it.
var systemUninstall = system.Uninstall

// runUninstall runs the uninstall command for ps, if it has one. The package
// is only read from the cache, or downloaded again, when the command needs
// it.
func runUninstall(ctx context.Context, ps *client.PackageState, downloader *client.Downloader) error {
	name := ps.PackageSpec.String()
	if !system.UninstallNeedsPackage(ps.PackageSpec) {
		// The command doesn't use the package, but system.Uninstall still
		// needs a directory for its log.
		dir, err := os.MkdirTemp("", "googet-remove-")
		if err != nil {
			return err
		}
		return uninstallIn(dir, ps)
	}

	if ps.LocalPath == "" {
		return fmt.Errorf("%w: no local path saved for %s", ErrPackageUnavailable, name)
	}
	f, err := os.Open(ps.LocalPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var rd bool
	if os.IsNotExist(err) {
		logger.Infof("Local package does not exist for %s, redownloading...", name)
		rd = true
	}
	// Force redownload if checksum does not match.
	// If checksum is empty this was a local install so ignore.
	if !rd && ps.Checksum != "" && goolib.Checksum(f) != ps.Checksum {
		logger.Info("Local package checksum does not match, redownloading...")
		rd = true
	}
	f.Close()

	if rd {
		if ps.DownloadURL == "" {
			return fmt.Errorf("%w: %s is not cached and its DownloadURL was not saved", ErrPackageUnavailable, name)
		}
		if err := download.Package(ctx, ps.DownloadURL, ps.LocalPath, ps.Checksum, downloader); err != nil {
			if download.IsPermanent(err) && !download.IsAuthFailure(err) {
				return fmt.Errorf("%w: redownloading %s failed, it may no longer exist in the repo: %w", ErrPackageUnavailable, name, err)
			}
			// A cancelled run, a proxy or network error, a repo or proxy
			// that denies access with the current credentials or a server
			// error doesn't show that the package is gone, so a later run
			// may still download it.
			return fmt.Errorf("redownloading %s failed: %w", name, err)
		}
	}

	eDir, err := download.ExtractPkg(ps.LocalPath)
	if err != nil {
		// Remove whatever a partial extraction left, which holds no logs. A
		// cached path with no extension would name the package itself,
		// which must be kept.
		if dir := download.ExtractDir(ps.LocalPath); dir != ps.LocalPath {
			removeDir(dir)
		}
		return err
	}
	return uninstallIn(eDir, ps)
}

// uninstallIn runs the uninstall command for ps in dir, which also holds its
// logs. dir is removed when the command succeeds. When it fails, dir is kept
// if it holds any logs, and the returned error names them.
//
// A kept dir is either the package's extraction directory in the cache
// (<cache>/<name>.<arch>.<version>, next to the cached package) or, when the
// command doesn't need the package, a googet-remove-* directory under the
// system temp directory. The package stays installed. A later remove of the
// same package extracts into the same cache directory, replacing its files,
// and removes it once the uninstall succeeds. A successful reinstall of the
// same version also removes it, and so does googet clean, which only keeps
// the cached packages of installed packages. googet never removes a kept temp
// directory.
func uninstallIn(dir string, ps *client.PackageState) error {
	err := systemUninstall(dir, ps)
	if err == nil {
		removeDir(dir)
		return nil
	}
	logs := findLogs(dir)
	if len(logs) == 0 {
		removeDir(dir)
		return err
	}
	return fmt.Errorf("%w; uninstall logs kept at %s", err, strings.Join(logs, ", "))
}

// findLogs returns the paths of the .log files under dir, in lexical order.
func findLogs(dir string) []string {
	var logs []string
	// The callback never returns an error, so WalkDir doesn't either: an
	// unreadable entry is logged and the rest are still listed.
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			logger.Errorf("Listing uninstall logs: %v", err)
			return nil
		}
		if !d.IsDir() && strings.EqualFold(filepath.Ext(path), ".log") {
			logs = append(logs, path)
		}
		return nil
	})
	return logs
}

// removeDir removes dir and everything in it, logging any error.
func removeDir(dir string) {
	if err := oswrap.RemoveAll(dir); err != nil {
		logger.Error(err)
	}
}

// removeInstalledFiles removes the files and then the directories a package
// installed. Directories are removed deepest first, and only once empty.
func removeInstalledFiles(files map[string]string) {
	var dirs []string
	for file, chksum := range files {
		if chksum == "" {
			dirs = append(dirs, file)
			continue
		}
		logger.Infof("Removing %q", file)
		if _, err := client.RemoveOrRename(file); err != nil {
			logger.Error(err)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(dirs)))
	for _, dir := range dirs {
		logger.Infof("Removing %q", dir)
		if _, err := client.RemoveOrRename(dir); err != nil {
			logger.Info(err)
		}
	}
}

// uninstallPkg removes a package as mode describes.
func uninstallPkg(ctx context.Context, pi goolib.PackageInfo, mode Mode, downloader *client.Downloader, db *googetdb.GooDB) error {
	if goolib.Interrupted() != nil {
		return goolib.ErrInterrupted
	}
	if !mode.valid() {
		return fmt.Errorf("invalid removal mode %v", mode)
	}
	logger.Infof("Executing removal of package %q (%v)", pi.Name, mode)
	ps, err := db.FetchPkg(pi)
	if err != nil {
		return fmt.Errorf("package not found in state file: %v", err)
	}
	if ps.PackageSpec == nil {
		return fmt.Errorf("package %s.%s is not installed", pi.Name, pi.Arch)
	}

	if mode != DBOnly {
		// Fix for package install by older versions of GooGet.
		if ps.LocalPath == "" && ps.UnpackDir != "" {
			ps.LocalPath = ps.UnpackDir + ".goo"
		}

		if mode == SkipUninstaller {
			logger.Infof("Not running the uninstall command for %s", ps.PackageSpec)
			// The uninstall command would have removed this entry.
			if err := system.RemoveUninstallEntry(ps.PackageSpec.Name); err != nil {
				logger.Error(err)
			}
		} else if err := runUninstall(ctx, &ps, downloader); err != nil {
			return err
		}

		removeInstalledFiles(ps.InstalledFiles)
		if ps.LocalPath != "" {
			if err := oswrap.RemoveAll(ps.LocalPath); err != nil {
				logger.Errorf("error removing package data from cache directory: %v", err)
			}
		}
	}
	return db.RemovePkg(ps.PackageSpec.Name, ps.PackageSpec.Arch)
}

// DepMap is a map of packages to dependant packages.
type DepMap map[string][]string

// remove deletes name from the map and from every list of dependents.
func (deps DepMap) remove(name string) {
	for dep, s := range deps {
		deps[dep] = slices.DeleteFunc(s, func(d string) bool { return d == name })
	}
	delete(deps, name)
}

// build adds name.arch and, transitively, every installed package that
// depends on it. Each package is visited once, so a dependency cycle ends,
// and each dependent is listed once per package even if it names the
// package by more than one dependency key.
func (deps DepMap) build(name, arch string, state client.GooGetState) {
	key := name + "." + arch
	if _, ok := deps[key]; ok {
		return
	}
	logger.Infof("Building dependency map for %q", name)
	deps[key] = nil
	for _, p := range state {
		if p.PackageSpec.Name == name && p.PackageSpec.Arch == arch {
			continue
		}
		for d := range p.PackageSpec.PkgDependencies {
			di := goolib.PkgNameSplit(d)
			if di.Name == name && (di.Arch == arch || di.Arch == "") {
				n, a := p.PackageSpec.Name, p.PackageSpec.Arch
				if dep := n + "." + a; !slices.Contains(deps[key], dep) {
					deps[key] = append(deps[key], dep)
				}
				deps.build(n, a, state)
			}
		}
	}
}

// removalOrder returns the packages in deps other than root, ordered so that
// each one comes after every package that depends on it. deps maps each
// package to its dependents, starting from root, so these are root's
// transitive dependents. Root is removed last by contract, so a dependent of
// root that root also depends on is removed before root; rootCycle lists the
// dependents that root depends on directly. Every package is removed anyway,
// so a cycle that doesn't include root is broken the same way: of a cycle
// whose members have no dependents outside it, the first member by name is
// removed before the rest. deps is not modified.
func removalOrder(deps DepMap, root string) (order, rootCycle []string) {
	pending := make(DepMap, len(deps))
	for pkg, dependents := range deps {
		pending[pkg] = slices.Clone(dependents)
		// A dependent that isn't a key would otherwise never be removed.
		for _, d := range dependents {
			if _, ok := deps[d]; !ok {
				pending[d] = nil
			}
		}
	}
	if _, ok := pending[root]; ok {
		for _, pkg := range slices.Sorted(maps.Keys(pending)) {
			if slices.Contains(pending[pkg], root) {
				rootCycle = append(rootCycle, pkg)
			}
		}
		pending.remove(root)
	}
	for len(pending) > 0 {
		var ready []string
		for pkg, dependents := range pending {
			if len(dependents) == 0 {
				ready = append(ready, pkg)
			}
		}
		if len(ready) == 0 {
			cycle := cycleToBreak(pending)
			logger.Infof("Breaking the dependency cycle among %s by removing %s first", strings.Join(cycle, ", "), cycle[0])
			ready = cycle[:1]
		}
		slices.Sort(ready)
		for _, pkg := range ready {
			pending.remove(pkg)
		}
		order = append(order, ready...)
	}
	return order, rootCycle
}

// cycleToBreak returns, sorted, the members of a dependency cycle in deps, or
// nil if there is none. It finds strongly connected components with Tarjan's
// algorithm, which finishes a component only after every component that
// depends on it, and returns the first one it finishes that is a cycle: more
// than one package, or a package that lists itself as a dependent. When every
// package in deps has a dependent, that component has no dependents outside
// itself, so removing it first keeps every other package after its
// dependents. Dependents that aren't keys are ignored.
func cycleToBreak(deps DepMap) []string {
	index := make(map[string]int, len(deps))
	low := make(map[string]int, len(deps))
	onStack := make(map[string]bool, len(deps))
	var stack, cycle []string
	var visit func(pkg string)
	visit = func(pkg string) {
		index[pkg] = len(index)
		low[pkg] = index[pkg]
		stack = append(stack, pkg)
		onStack[pkg] = true
		for _, d := range deps[pkg] {
			if cycle != nil {
				return
			}
			if _, ok := deps[d]; !ok {
				continue
			}
			if _, seen := index[d]; !seen {
				visit(d)
				low[pkg] = min(low[pkg], low[d])
			} else if onStack[d] {
				low[pkg] = min(low[pkg], index[d])
			}
		}
		if cycle != nil || low[pkg] != index[pkg] {
			return
		}
		i := slices.Index(stack, pkg)
		component := stack[i:]
		stack = stack[:i]
		for _, c := range component {
			onStack[c] = false
		}
		if len(component) > 1 || slices.Contains(deps[pkg], pkg) {
			cycle = slices.Sorted(slices.Values(component))
		}
	}
	for _, pkg := range slices.Sorted(maps.Keys(deps)) {
		if cycle != nil {
			break
		}
		if _, seen := index[pkg]; !seen {
			visit(pkg)
		}
	}
	return cycle
}

// EnumerateDeps returns a DepMap and list of dependencies for a package.
func EnumerateDeps(pi goolib.PackageInfo, db *googetdb.GooDB) (DepMap, []string, error) {
	dm := make(DepMap)
	state, err := db.FetchPkgs("")
	if err != nil {
		return nil, nil, fmt.Errorf("Error connecting to state database while building dependency map: %v", err)
	}
	dm.build(pi.Name, pi.Arch, state)
	var dl []string
	for k := range dm {
		di := goolib.PkgNameSplit(k)
		ps, err := state.GetPackageState(di)
		if err != nil {
			return nil, nil, fmt.Errorf("error finding package in state file, even though the dependancy map was just built: %v", err)
		}
		dl = append(dl, k+" "+ps.PackageSpec.Version)
	}
	return dm, dl, nil
}

// All removes a package and all dependent packages, each as mode describes.
// Packages with no dependent packages will be removed first, and packages
// that depend on each other in a cycle are ordered as removalOrder describes.
// deps is not modified.
func All(ctx context.Context, pi goolib.PackageInfo, deps DepMap, mode Mode, downloader *client.Downloader, db *googetdb.GooDB) error {
	if !mode.valid() {
		return fmt.Errorf("invalid removal mode %v", mode)
	}
	if goolib.Interrupted() != nil {
		return goolib.ErrInterrupted
	}
	// deps includes an entry for pi itself, which removalOrder leaves out
	// because pi is always uninstalled at the end.
	root := pi.Name + "." + pi.Arch
	order, rootCycle := removalOrder(deps, root)
	for _, pkg := range rootCycle {
		logger.Infof("%s, which %s depends on, also depends on %s; removing %s first", pkg, root, root, pkg)
	}
	for _, dep := range order {
		if err := uninstallPkg(ctx, goolib.PkgNameSplit(dep), mode, downloader, db); err != nil {
			return err
		}
	}
	return uninstallPkg(ctx, pi, mode, downloader, db)
}
