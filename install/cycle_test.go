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

package install

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/googet/v3/goolib"
)

// repo returns the URL of the fixture's only repo.
func (f *relFixture) repo(t *testing.T) string {
	t.Helper()
	if len(f.rm) != 1 {
		t.Fatalf("fixture has %d repos, want 1", len(f.rm))
	}
	for r := range f.rm {
		return r
	}
	return ""
}

// listDeps returns the dependency listing for A.noarch.1, as name.arch.version
// strings in the order ListDeps returns them.
func (f *relFixture) listDeps(t *testing.T, archs ...string) []string {
	t.Helper()
	dl, err := ListDeps(goolib.PackageInfo{Name: "A", Arch: "noarch", Ver: "1"}, f.rm, f.repo(t), archs, f.db)
	if err != nil {
		t.Fatalf("ListDeps(A): %v", err)
	}
	var got []string
	for _, d := range dl {
		got = append(got, d.String())
	}
	return got
}

// TestListDepsListsEachPackageOnce checks that the dependency listing shown
// before an install names each package once, depth first and in name order,
// for a shared dependency and for a dependency cycle.
func TestListDepsListsEachPackageOnce(t *testing.T) {
	for _, tc := range []struct {
		name     string
		packages []goolib.PkgSpec
		want     []string
	}{
		{
			name: "shared dependency",
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"B": "1", "C": "1"}},
				{Name: "B", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"D": "1"}},
				{Name: "C", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"D": "1"}},
				{Name: "D", Arch: "noarch", Version: "1"},
			},
			want: []string{"A.noarch.1", "B.noarch.1", "D.noarch.1", "C.noarch.1"},
		},
		{
			name: "cycle",
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"B": "1"}},
				{Name: "B", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"A": "1"}},
			},
			want: []string{"A.noarch.1", "B.noarch.1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRelFixture(t, nil, tc.packages)
			got := f.listDeps(t, "noarch")
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("ListDeps(A) (-want +got):\n%s", diff)
			}
		})
	}
}

// TestReplaceCycleWithoutArch checks that replacing a package that is in a
// dependency cycle, when the Replaces entry doesn't name an arch, removes the
// package and the dependent on the cycle, as googet remove does, and then
// installs the replacing package. The entry is resolved to the installed
// package's arch, so the cycle back to it is recognized.
func TestReplaceCycleWithoutArch(t *testing.T) {
	f := newRelFixture(t,
		[]goolib.PkgSpec{
			{Name: "P", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"D": "1"}},
			{Name: "D", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"P": "1"}},
		},
		[]goolib.PkgSpec{{Name: "R", Arch: "noarch", Version: "1", Replaces: []string{"P"}}})
	if err := f.install(t, "R"); err != nil {
		t.Fatalf("install R: %v", err)
	}
	if diff := cmp.Diff([]string{"R.noarch.1"}, f.installed(t)); diff != "" {
		t.Errorf("installed packages (-want +got):\n%s", diff)
	}
	for _, name := range []string{"P", "D"} {
		if f.fileExists(name) {
			t.Errorf("%s's file is still installed, want it removed", name)
		}
	}
	if !f.fileExists("R") {
		t.Errorf("R's file isn't installed")
	}
}

// fromRepoWithTimeout runs FromRepo for name, with arch if it isn't empty,
// and fails the test instead of hanging if FromRepo doesn't return.
func fromRepoWithTimeout(t *testing.T, f *relFixture, name, arch string) error {
	t.Helper()
	return fromRepoInfoWithTimeout(t, f, goolib.PackageInfo{Name: name, Arch: arch}, "")
}

// fromRepoInfoWithTimeout calls FromRepo for pi from repo, failing the test
// if it doesn't return within 30 seconds. A version in pi needs a repo.
func fromRepoInfoWithTimeout(t *testing.T, f *relFixture, pi goolib.PackageInfo, repo string) error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		done <- FromRepo(t.Context(), pi, repo, f.cache, f.rm, []string{"noarch", "x86_64"}, false, false, f.downloader, f.db)
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(30 * time.Second):
		t.Fatalf("FromRepo(%s) didn't return", pi.Name)
		return nil
	}
}

// downloadedArchives returns the base names of the archives in the cache.
func (f *relFixture) downloadedArchives(t *testing.T) []string {
	t.Helper()
	goos, err := filepath.Glob(filepath.Join(f.cache, "*.goo"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, g := range goos {
		names = append(names, filepath.Base(g))
	}
	return names
}

// TestFromRepoAnnouncesResolvedPackages checks that FromRepo announces each
// package with its resolved version, and doesn't announce the package that
// closes a dependency cycle.
func TestFromRepoAnnouncesResolvedPackages(t *testing.T) {
	f := newRelFixture(t, nil, []goolib.PkgSpec{
		{Name: "A", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"B": "1"}},
		{Name: "B", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"A": "1"}},
	})
	var err error
	out := captureStdout(t, func() { err = fromRepoWithTimeout(t, f, "A", "") })
	if err == nil || !strings.Contains(err.Error(), "dependency cycle") {
		t.Fatalf("install A = %v, want a dependency cycle error", err)
	}
	var got []string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "Installing ") {
			got = append(got, l)
		}
	}
	want := []string{"Installing A.noarch.1 and dependencies...", "Installing B.noarch.1 and dependencies..."}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("FromRepo announcements mismatch (-want +got):\n%s", diff)
	}
}

// TestFromRepoDependencyCycles checks that cycles back to the package being
// installed, longer cycles, cycles through a Provides entry, cycles that
// don't pass through the package being installed, cycles that come back
// through an arch-less dependency, and dependencies back to the same or a
// different version of the package being installed all fail with an error
// naming the packages and versions, before any package is downloaded or
// installed.
func TestFromRepoDependencyCycles(t *testing.T) {
	for _, tc := range []struct {
		name     string
		packages []goolib.PkgSpec
		arch     string // arch passed to FromRepo for A.
		version  string // version passed to FromRepo for A.
		want     string
	}{
		{
			name: "two packages",
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"B": "1"}},
				{Name: "B", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"A": "1"}},
			},
			want: "cannot install A.noarch: dependency cycle A.noarch.1 -> B.noarch.1 -> A.noarch.1",
		},
		{
			name: "three packages",
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"B": "1"}},
				{Name: "B", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"C": "1"}},
				{Name: "C", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"A": "1"}},
			},
			want: "cannot install A.noarch: dependency cycle A.noarch.1 -> B.noarch.1 -> C.noarch.1 -> A.noarch.1",
		},
		{
			name: "through a provider",
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"virt": "1"}},
				{Name: "P", Arch: "noarch", Version: "1", Provides: []string{"virt=1"}, PkgDependencies: map[string]string{"A": "1"}},
			},
			want: "cannot install A.noarch: dependency cycle A.noarch.1 -> P.noarch.1 -> A.noarch.1",
		},
		{
			name: "not through the installed package",
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"B": "1"}},
				{Name: "B", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"C": "1"}},
				{Name: "C", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"B": "1"}},
			},
			want: "cannot install A.noarch: dependency cycle B.noarch.1 -> C.noarch.1 -> B.noarch.1",
		},
		{
			name: "back to the root through an arch-less dependency",
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "x86_64", Version: "1", PkgDependencies: map[string]string{"B": "1"}},
				{Name: "B", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"A": "1"}},
			},
			want: "cannot install A.x86_64: dependency cycle A.x86_64.1 -> B.noarch.1 -> A.x86_64.1",
		},
		{
			// B's arch-less dependency on A is met by the A.x86_64 being
			// installed, as it would be by an installed A.x86_64, even
			// though the repo prefers A.noarch.
			name: "arch-less dependency met by the arch being installed",
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "x86_64", Version: "1", PkgDependencies: map[string]string{"B": "1"}},
				{Name: "A", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"B": "1"}},
				{Name: "B", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"A": "1"}},
			},
			arch: "x86_64",
			want: "cannot install A.x86_64: dependency cycle A.x86_64.1 -> B.noarch.1 -> A.x86_64.1",
		},
		{
			// A dependency on the package itself keeps its own error.
			name: "depends on itself",
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"A": "1"}},
			},
			want: "dependency A of A.noarch resolves to the package itself",
		},
		{
			// The A being installed meets B's dependency, so the cycle
			// ends there rather than at the newer A in the repo.
			name: "back to the installed version when a newer one exists",
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "2", PkgDependencies: map[string]string{"B": "1"}},
				{Name: "A", Arch: "noarch", Version: "3"},
				{Name: "B", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"A": "1"}},
			},
			arch:    "noarch",
			version: "2",
			want:    "cannot install A.noarch: dependency cycle A.noarch.2 -> B.noarch.1 -> A.noarch.2",
		},
		{
			// B needs a newer A than the one being installed, so both
			// versions of A would have to be installed at once.
			name: "back to a different version of the installed package",
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "2", PkgDependencies: map[string]string{"B": "1"}},
				{Name: "A", Arch: "noarch", Version: "3"},
				{Name: "B", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"A": "3"}},
			},
			arch:    "noarch",
			version: "2",
			want:    "cannot install A.noarch: dependency cycle A.noarch.2 -> B.noarch.1 -> A.noarch.3",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRelFixture(t, nil, tc.packages)
			// A version needs the repo to install it from.
			repo := ""
			if tc.version != "" {
				repo = f.repo(t)
			}
			err := fromRepoInfoWithTimeout(t, f, goolib.PackageInfo{Name: "A", Arch: tc.arch, Ver: tc.version}, repo)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("install A = %v, want %q", err, tc.want)
			}
			if got := f.installed(t); len(got) != 0 {
				t.Errorf("installed packages = %v, want none", got)
			}
			if got := f.downloadedArchives(t); len(got) != 0 {
				t.Errorf("downloaded archives = %v, want none", got)
			}
			for _, ps := range tc.packages {
				if f.fileExists(ps.Name) {
					t.Errorf("%s's file is installed, want it not installed", ps.Name)
				}
			}
		})
	}
}

// TestFromRepoSharedAndSatisfiedDependencies checks that a dependency shared
// by two packages is installed once and that an installed dependency that
// meets the required version isn't upgraded, now that FromRepo tracks the
// packages above it.
func TestFromRepoSharedAndSatisfiedDependencies(t *testing.T) {
	f := newRelFixture(t,
		[]goolib.PkgSpec{{Name: "E", Arch: "noarch", Version: "1"}},
		[]goolib.PkgSpec{
			{Name: "A", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"B": "1", "C": "1", "E": "1"}},
			{Name: "B", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"D": "1"}},
			{Name: "C", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"D": "1"}},
			{Name: "D", Arch: "noarch", Version: "1"},
			{Name: "E", Arch: "noarch", Version: "2"},
		})
	if err := fromRepoWithTimeout(t, f, "A", ""); err != nil {
		t.Fatalf("install A: %v", err)
	}
	want := []string{"A.noarch.1", "B.noarch.1", "C.noarch.1", "D.noarch.1", "E.noarch.1"}
	if diff := cmp.Diff(want, f.installed(t)); diff != "" {
		t.Errorf("installed packages (-want +got):\n%s", diff)
	}
}

// TestListDepsCycleNotThroughRoot checks that the dependency listing ends on
// a cycle that doesn't include the package being installed, and lists that
// package first.
func TestListDepsCycleNotThroughRoot(t *testing.T) {
	f := newRelFixture(t, nil, []goolib.PkgSpec{
		{Name: "A", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"B": "1"}},
		{Name: "B", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"C": "1"}},
		{Name: "C", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"B": "1"}},
	})
	if diff := cmp.Diff([]string{"A.noarch.1", "B.noarch.1", "C.noarch.1"}, f.listDeps(t, "noarch")); diff != "" {
		t.Errorf("ListDeps(A) (-want +got):\n%s", diff)
	}
}

// TestListDepsKeepsEachArch checks that the dependency listing keys packages
// by name and arch, so a dependency on two arches of one package lists both.
func TestListDepsKeepsEachArch(t *testing.T) {
	f := newRelFixture(t, nil, []goolib.PkgSpec{
		{Name: "A", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"B.noarch": "1", "B.x86_64": "1"}},
		{Name: "B", Arch: "noarch", Version: "1"},
		{Name: "B", Arch: "x86_64", Version: "1"},
	})
	if diff := cmp.Diff([]string{"A.noarch.1", "B.noarch.1", "B.x86_64.1"}, f.listDeps(t, "noarch", "x86_64")); diff != "" {
		t.Errorf("ListDeps(A) (-want +got):\n%s", diff)
	}
}

// TestPreviewDoesNotDetectCycle pins that the install preview (ListDeps,
// used for the prompt and -dry_run) of a package on a dependency cycle
// succeeds, while the install itself refuses the cycle.
//
// Known gap: a fix should make the preview report the cycle error that the
// install returns.
func TestPreviewDoesNotDetectCycle(t *testing.T) {
	f := newRelFixture(t, nil, []goolib.PkgSpec{
		{Name: "A", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"B": "1"}},
		{Name: "B", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"A": "1"}},
	})
	if _, err := ListDeps(goolib.PackageInfo{Name: "A", Arch: "noarch", Ver: "1"}, f.rm, f.repo(t), []string{"noarch"}, f.db); err != nil {
		t.Errorf("ListDeps(A) = %v, want no error", err)
	}
	if err := fromRepoWithTimeout(t, f, "A", ""); err == nil || !strings.Contains(err.Error(), "dependency cycle") {
		t.Errorf("install A = %v, want a dependency cycle error", err)
	}
}

// TestCharacterizeCycleLeavesOffCycleDependencies pins that an install that
// fails on a dependency cycle never installs a package on the cycle, but
// installs the dependencies that aren't on it and come before it in name
// order: B is installed, while D, which comes after C, is not.
//
// Known wrong: a fix should detect the cycle before installing anything, and
// then assert that nothing is installed.
func TestCharacterizeCycleLeavesOffCycleDependencies(t *testing.T) {
	f := newRelFixture(t, nil, []goolib.PkgSpec{
		{Name: "A", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"D": "1", "C": "1", "B": "1"}},
		{Name: "B", Arch: "noarch", Version: "1"},
		{Name: "C", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"A": "1"}},
		{Name: "D", Arch: "noarch", Version: "1"},
	})
	if err := fromRepoWithTimeout(t, f, "A", ""); err == nil || !strings.Contains(err.Error(), "dependency cycle A.noarch.1 -> C.noarch.1 -> A.noarch.1") {
		t.Fatalf("install A = %v, want a dependency cycle error", err)
	}
	if diff := cmp.Diff([]string{"B.noarch.1"}, f.installed(t)); diff != "" {
		t.Errorf("installed packages (-want +got):\n%s", diff)
	}
	for _, name := range []string{"A", "C", "D"} {
		if f.fileExists(name) {
			t.Errorf("%s's file is installed, want it not installed", name)
		}
	}
}

// TestListDepsAndFromRepoCycleParity checks that ListDeps and FromRepo agree
// on dependency cycles when an installed package already satisfies a cycle
// edge, while keeping preview behavior consistent on unsatisfied cycles.
func TestListDepsAndFromRepoCycleParity(t *testing.T) {
	for _, tc := range []struct {
		name           string
		installed      []goolib.PkgSpec
		available      []goolib.PkgSpec
		target         goolib.PackageInfo
		wantListDeps   []string
		wantInstallErr string
		wantInstalled  []string
	}{
		{
			name:      "cycle_dep_already_installed",
			installed: []goolib.PkgSpec{{Name: "B", Arch: "noarch", Version: "1"}},
			available: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"B": "1"}},
				{Name: "B", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"A": "1"}},
			},
			target:        goolib.PackageInfo{Name: "A", Arch: "noarch", Ver: "1"},
			wantListDeps:  []string{"A.noarch.1"},
			wantInstalled: []string{"A.noarch.1", "B.noarch.1"},
		},
		{
			name:      "cycle_dep_already_installed_absent_from_repo",
			installed: []goolib.PkgSpec{{Name: "B", Arch: "noarch", Version: "1"}},
			available: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"B": "1"}},
			},
			target:        goolib.PackageInfo{Name: "A", Arch: "noarch", Ver: "1"},
			wantListDeps:  []string{"A.noarch.1"},
			wantInstalled: []string{"A.noarch.1", "B.noarch.1"},
		},
		{
			name:      "upgrade_cycle_satisfied_by_installed_root",
			installed: []goolib.PkgSpec{{Name: "A", Arch: "noarch", Version: "1"}},
			available: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "2", PkgDependencies: map[string]string{"B": "1"}},
				{Name: "B", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"A": "1"}},
			},
			target:        goolib.PackageInfo{Name: "A", Arch: "noarch", Ver: "2"},
			wantListDeps:  []string{"A.noarch.2", "B.noarch.1"},
			wantInstalled: []string{"A.noarch.2", "B.noarch.1"},
		},
		{
			name:      "off_root_cycle_broken_by_installed_dep",
			installed: []goolib.PkgSpec{{Name: "B", Arch: "noarch", Version: "1"}},
			available: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"B": "1"}},
				{Name: "B", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"C": "1"}},
				{Name: "C", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"B": "1"}},
			},
			target:        goolib.PackageInfo{Name: "A", Arch: "noarch", Ver: "1"},
			wantListDeps:  []string{"A.noarch.1"},
			wantInstalled: []string{"A.noarch.1", "B.noarch.1"},
		},
		{
			name:      "upgrade_cycle_unsatisfied_by_older_installed_root",
			installed: []goolib.PkgSpec{{Name: "A", Arch: "noarch", Version: "1"}},
			available: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "2", PkgDependencies: map[string]string{"B": "1"}},
				{Name: "B", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"A": "2"}},
			},
			target:         goolib.PackageInfo{Name: "A", Arch: "noarch", Ver: "2"},
			wantListDeps:   []string{"A.noarch.2", "B.noarch.1"},
			wantInstallErr: "cannot install A.noarch: dependency cycle A.noarch.2 -> B.noarch.1 -> A.noarch.2",
			wantInstalled:  []string{"A.noarch.1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRelFixture(t, tc.installed, tc.available)
			dl, err := ListDeps(tc.target, f.rm, f.repo(t), []string{"noarch"}, f.db)
			if err != nil {
				t.Fatalf("ListDeps(%v) unexpected error: %v", tc.target, err)
			}
			gotListDeps := make([]string, 0, len(dl))
			for _, d := range dl {
				gotListDeps = append(gotListDeps, d.String())
			}
			if diff := cmp.Diff(tc.wantListDeps, gotListDeps); diff != "" {
				t.Errorf("ListDeps(%v) mismatch (-want +got):\n%s", tc.target, diff)
			}

			err = fromRepoInfoWithTimeout(t, f, tc.target, f.repo(t))
			if tc.wantInstallErr != "" {
				if err == nil || err.Error() != tc.wantInstallErr {
					t.Errorf("FromRepo(%v) = %v, want %q", tc.target, err, tc.wantInstallErr)
				}
			} else if err != nil {
				t.Errorf("FromRepo(%v) unexpected error: %v", tc.target, err)
			}
			if diff := cmp.Diff(tc.wantInstalled, f.installed(t)); diff != "" {
				t.Errorf("installed packages after FromRepo(%v) (-want +got):\n%s", tc.target, diff)
			}
		})
	}
}

// TestListDepsAndFromRepoSelfDepParity checks that ListDeps and FromRepo both
// reject unsatisfied self-dependencies in empty and partially installed
// databases.
func TestListDepsAndFromRepoSelfDepParity(t *testing.T) {
	for _, tc := range []struct {
		name          string
		installed     []goolib.PkgSpec
		available     []goolib.PkgSpec
		target        goolib.PackageInfo
		wantErr       string
		wantInstalled []string
	}{
		{
			name: "empty_db_direct_self_dep",
			available: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"A": "1"}},
			},
			target:  goolib.PackageInfo{Name: "A", Arch: "noarch", Ver: "1"},
			wantErr: "dependency A of A.noarch resolves to the package itself",
		},
		{
			name: "empty_db_provides_self_dep",
			available: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1", Provides: []string{"virt"}, PkgDependencies: map[string]string{"virt": "1"}},
			},
			target:  goolib.PackageInfo{Name: "A", Arch: "noarch", Ver: "1"},
			wantErr: "dependency virt of A.noarch resolves to the package itself",
		},
		{
			name:      "installed_below_required_self_dep",
			installed: []goolib.PkgSpec{{Name: "A", Arch: "noarch", Version: "1"}},
			available: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "2", PkgDependencies: map[string]string{"A": "2"}},
			},
			target:        goolib.PackageInfo{Name: "A", Arch: "noarch", Ver: "2"},
			wantErr:       "dependency A of A.noarch resolves to the package itself",
			wantInstalled: []string{"A.noarch.1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRelFixture(t, tc.installed, tc.available)
			dl, listErr := ListDeps(tc.target, f.rm, f.repo(t), []string{"noarch"}, f.db)
			installErr := fromRepoInfoWithTimeout(t, f, tc.target, f.repo(t))
			if listErr == nil || !strings.Contains(listErr.Error(), tc.wantErr) {
				t.Errorf("ListDeps(%v) = (%v, %v), want error containing %q", tc.target, dl, listErr, tc.wantErr)
			}
			if installErr == nil || !strings.Contains(installErr.Error(), tc.wantErr) {
				t.Errorf("FromRepo(%v) = %v, want error containing %q", tc.target, installErr, tc.wantErr)
			}
			if diff := cmp.Diff(tc.wantInstalled, f.installed(t)); diff != "" {
				t.Errorf("installed packages after rejected FromRepo(%v) (-want +got):\n%s", tc.target, diff)
			}
		})
	}
}

// TestListDepsAndFromRepoSatisfiedSelfDep checks that an already-installed
// package satisfying a self-dependency allows both ListDeps and FromRepo to
// succeed.
func TestListDepsAndFromRepoSatisfiedSelfDep(t *testing.T) {
	target := goolib.PackageInfo{Name: "A", Arch: "noarch", Ver: "2"}
	f := newRelFixture(t,
		[]goolib.PkgSpec{{Name: "A", Arch: "noarch", Version: "1"}},
		[]goolib.PkgSpec{{Name: "A", Arch: "noarch", Version: "2", PkgDependencies: map[string]string{"A": "1"}}},
	)
	dl, err := ListDeps(target, f.rm, f.repo(t), []string{"noarch"}, f.db)
	if err != nil {
		t.Fatalf("ListDeps(%v) unexpected error: %v", target, err)
	}
	gotListDeps := make([]string, 0, len(dl))
	for _, d := range dl {
		gotListDeps = append(gotListDeps, d.String())
	}
	if diff := cmp.Diff([]string{"A.noarch.2"}, gotListDeps); diff != "" {
		t.Errorf("ListDeps(%v) mismatch (-want +got):\n%s", target, diff)
	}
	if err := fromRepoInfoWithTimeout(t, f, target, f.repo(t)); err != nil {
		t.Errorf("FromRepo(%v) unexpected error: %v", target, err)
	}
	if diff := cmp.Diff([]string{"A.noarch.2"}, f.installed(t)); diff != "" {
		t.Errorf("installed packages after FromRepo(%v) (-want +got):\n%s", target, diff)
	}
}
