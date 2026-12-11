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

package client

import (
	"fmt"
	"testing"

	"github.com/google/googet/v3/goolib"
	"github.com/google/googet/v3/priority"
)

// tiedRepos returns repos at the same priority that each carry an identical
// foo.noarch.1 and a provider of virt at the same version.
func tiedRepos() RepoMap {
	rm := RepoMap{}
	for _, u := range []string{"https://c.example/repo", "https://a.example/repo", "https://b.example/repo"} {
		rm[u] = Repo{Priority: priority.Default, Packages: []goolib.RepoSpec{
			{Source: u, PackageSpec: &goolib.PkgSpec{Name: "foo", Arch: "noarch", Version: "1"}},
			{Source: u, PackageSpec: &goolib.PkgSpec{Name: "prov", Arch: "noarch", Version: "1", Provides: []string{"virt"}}},
		}}
	}
	return rm
}

// TestRepoChoiceIsDeterministicOnTies checks that when several repos carry the
// same package at the same priority, FindRepoLatest and WhatRepo always pick
// the repo with the smallest URL.
func TestRepoChoiceIsDeterministicOnTies(t *testing.T) {
	const want = "https://a.example/repo"
	for i := 0; i < 50; i++ {
		rm := tiedRepos()
		for _, name := range []string{"foo", "virt"} {
			_, repo, _, err := FindRepoLatest(goolib.PackageInfo{Name: name}, rm, []string{"noarch"}, "", false)
			if err != nil {
				t.Fatalf("FindRepoLatest(%s): %v", name, err)
			}
			if repo != want {
				t.Fatalf("iteration %d: FindRepoLatest(%s) repo = %q, want %q", i, name, repo, want)
			}
		}
		repo, err := WhatRepo(goolib.PackageInfo{Name: "foo", Arch: "noarch", Ver: "1"}, rm)
		if err != nil {
			t.Fatalf("WhatRepo: %v", err)
		}
		if repo != want {
			t.Fatalf("iteration %d: WhatRepo = %q, want %q", i, repo, want)
		}
	}
}

// TestTiedProvidersKeepRepoOrder checks that when several packages in one
// repo provide a name at the same version and priority, FindRepoLatest picks
// the first of them in the repo's package list: even when another repo with
// a larger URL offers the same providers in the opposite order, and when the
// tied providers are interleaved with lower versions, so that the sort has
// to move candidates. There are enough providers that an unstable sort would
// reorder the tied ones.
func TestTiedProvidersKeepRepoOrder(t *testing.T) {
	const n = 40
	var forward, backward, interleaved []goolib.RepoSpec
	for i := range n {
		forward = append(forward, goolib.RepoSpec{PackageSpec: &goolib.PkgSpec{Name: fmt.Sprintf("prov%02d", i), Arch: "noarch", Version: "1", Provides: []string{"virt"}}})
		interleaved = append(interleaved,
			goolib.RepoSpec{PackageSpec: &goolib.PkgSpec{Name: fmt.Sprintf("old%02d", i), Arch: "noarch", Version: "1", Provides: []string{"virt"}}},
			goolib.RepoSpec{PackageSpec: &goolib.PkgSpec{Name: fmt.Sprintf("new%02d", i), Arch: "noarch", Version: "2", Provides: []string{"virt"}}},
		)
	}
	for i := n - 1; i >= 0; i-- {
		backward = append(backward, forward[i])
	}
	const wantRepo = "https://a.example/repo"
	for _, tc := range []struct {
		name string
		rm   RepoMap
		want string
	}{
		{
			name: "forward",
			rm: RepoMap{
				wantRepo:                 Repo{Priority: priority.Default, Packages: forward},
				"https://b.example/repo": Repo{Priority: priority.Default, Packages: backward},
			},
			want: "prov00",
		},
		{
			name: "backward",
			rm: RepoMap{
				wantRepo:                 Repo{Priority: priority.Default, Packages: backward},
				"https://b.example/repo": Repo{Priority: priority.Default, Packages: forward},
			},
			want: fmt.Sprintf("prov%02d", n-1),
		},
		{
			name: "interleaved with lower versions",
			rm:   RepoMap{wantRepo: Repo{Priority: priority.Default, Packages: interleaved}},
			want: "new00",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i := 0; i < 20; i++ {
				spec, repo, _, err := FindRepoLatest(goolib.PackageInfo{Name: "virt"}, tc.rm, []string{"noarch"}, "", false)
				if err != nil {
					t.Fatalf("FindRepoLatest(virt): %v", err)
				}
				if spec.Name != tc.want || repo != wantRepo {
					t.Fatalf("iteration %d: FindRepoLatest(virt) = %s from %s, want %s from %s, the first of the tied providers in the repo", i, spec.Name, repo, tc.want, wantRepo)
				}
			}
		})
	}
}

// TestRepoChoicePriorityAndVersionBeatURL checks that the URL only breaks
// exact ties: a higher priority or a higher version still wins.
func TestRepoChoicePriorityAndVersionBeatURL(t *testing.T) {
	for i := 0; i < 20; i++ {
		rm := tiedRepos()
		hi := "https://z.example/repo"
		rm[hi] = Repo{Priority: priority.Default + 1, Packages: []goolib.RepoSpec{
			{Source: hi, PackageSpec: &goolib.PkgSpec{Name: "foo", Arch: "noarch", Version: "1"}},
		}}
		newer := "https://y.example/repo"
		rm[newer] = Repo{Priority: priority.Default, Packages: []goolib.RepoSpec{
			{Source: newer, PackageSpec: &goolib.PkgSpec{Name: "prov", Arch: "noarch", Version: "2", Provides: []string{"virt"}}},
		}}
		if _, repo, _, err := FindRepoLatest(goolib.PackageInfo{Name: "foo"}, rm, []string{"noarch"}, "", false); err != nil || repo != hi {
			t.Fatalf("FindRepoLatest(foo) = %q, %v; want %q", repo, err, hi)
		}
		if repo, err := WhatRepo(goolib.PackageInfo{Name: "foo", Arch: "noarch", Ver: "1"}, rm); err != nil || repo != hi {
			t.Fatalf("WhatRepo(foo) = %q, %v; want %q", repo, err, hi)
		}
		if _, repo, _, err := FindRepoLatest(goolib.PackageInfo{Name: "virt"}, rm, []string{"noarch"}, "", false); err != nil || repo != newer {
			t.Fatalf("FindRepoLatest(virt) = %q, %v; want %q", repo, err, newer)
		}
	}
	if _, err := WhatRepo(goolib.PackageInfo{Name: "missing", Arch: "noarch", Ver: "1"}, tiedRepos()); err == nil {
		t.Errorf("WhatRepo(missing) = nil error, want an error")
	} else if want := fmt.Sprintf("package %s %s version %s not found in any repo", "noarch", "missing", "1"); err.Error() != want {
		t.Errorf("WhatRepo(missing) error = %q, want %q", err, want)
	}
}

// TestFindRepoLatestDeterministicWithUnparseableCandidate checks that an
// unparseable version in one repository never breaks strict weak ordering or
// wins over valid parseable versions when pi.Ver is empty, and that all
// unparseable candidates still tie-break deterministically.
func TestFindRepoLatestDeterministicWithUnparseableCandidate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		versions [3]string // Assigned to a.example, b.example, c.example in URL order.
		wantVer  string
		wantRepo string
	}{
		{name: "unparseable_first", versions: [3]string{"not-a-semver", "1", "2"}, wantVer: "2", wantRepo: "https://c.example/repo"},
		{name: "unparseable_middle", versions: [3]string{"1", "not-a-semver", "2"}, wantVer: "2", wantRepo: "https://c.example/repo"},
		{name: "unparseable_last", versions: [3]string{"2", "1", "not-a-semver"}, wantVer: "2", wantRepo: "https://a.example/repo"},
		{name: "all_unparseable_version_tiebreak", versions: [3]string{"bad-a", "bad-c", "bad-b"}, wantVer: "bad-c", wantRepo: "https://b.example/repo"},
		{name: "all_unparseable_equal_version_url_tiebreak", versions: [3]string{"bad-same", "bad-same", "bad-same"}, wantVer: "bad-same", wantRepo: "https://a.example/repo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rm := RepoMap{
				"https://a.example/repo": {Priority: priority.Default, Packages: []goolib.RepoSpec{{Source: "a", PackageSpec: &goolib.PkgSpec{Name: "B", Arch: "noarch", Version: tc.versions[0]}}}},
				"https://b.example/repo": {Priority: priority.Default, Packages: []goolib.RepoSpec{{Source: "b", PackageSpec: &goolib.PkgSpec{Name: "B", Arch: "noarch", Version: tc.versions[1]}}}},
				"https://c.example/repo": {Priority: priority.Default, Packages: []goolib.RepoSpec{{Source: "c", PackageSpec: &goolib.PkgSpec{Name: "B", Arch: "noarch", Version: tc.versions[2]}}}},
			}
			spec, repo, _, err := FindRepoLatest(goolib.PackageInfo{Name: "B"}, rm, []string{"noarch"}, "", false)
			if err != nil {
				t.Fatalf("FindRepoLatest(B) unexpected error: %v", err)
			}
			if spec.Version != tc.wantVer || repo != tc.wantRepo {
				t.Errorf("FindRepoLatest(B) = (%s, %s), want (%s, %s)", spec.Version, repo, tc.wantVer, tc.wantRepo)
			}
		})
	}
}

// TestRepoChoiceArchBeatsURL checks that the preferred arch wins over a
// smaller URL when priority and version tie.
func TestRepoChoiceArchBeatsURL(t *testing.T) {
	rm := RepoMap{
		"https://a.example/repo": Repo{Priority: priority.Default, Packages: []goolib.RepoSpec{
			{PackageSpec: &goolib.PkgSpec{Name: "foo", Arch: "x86_64", Version: "1"}},
		}},
		"https://b.example/repo": Repo{Priority: priority.Default, Packages: []goolib.RepoSpec{
			{PackageSpec: &goolib.PkgSpec{Name: "foo", Arch: "noarch", Version: "1"}},
		}},
	}
	for i := 0; i < 20; i++ {
		spec, repo, _, err := FindRepoLatest(goolib.PackageInfo{Name: "foo"}, rm, []string{"noarch", "x86_64"}, "", false)
		if err != nil {
			t.Fatalf("FindRepoLatest(foo): %v", err)
		}
		if spec.Arch != "noarch" || repo != "https://b.example/repo" {
			t.Fatalf("iteration %d: FindRepoLatest(foo) = %s from %s, want noarch from https://b.example/repo", i, spec.Arch, repo)
		}
	}
}

// TestFindRepoLatestUnparseableAcrossPriorities checks, for every assignment
// of the versions to repos, that priority decides before a version is
// parsed, so an unparseable version in a higher-priority repo still wins,
// and that on a priority tie a valid version beats an unparseable one.
func TestFindRepoLatestUnparseableAcrossPriorities(t *testing.T) {
	type pkg struct {
		pri priority.Value
		ver string
	}
	urls := []string{"https://a.example/repo", "https://b.example/repo", "https://c.example/repo"}
	for _, tc := range []struct {
		name string
		pkgs [3]pkg
		want pkg
	}{
		{
			name: "unparseable at higher priority wins",
			pkgs: [3]pkg{{priority.Default + 1, "not-a-semver"}, {priority.Default, "2"}, {priority.Default, "1"}},
			want: pkg{priority.Default + 1, "not-a-semver"},
		},
		{
			name: "valid beats unparseable on a priority tie",
			pkgs: [3]pkg{{priority.Default + 1, "not-a-semver"}, {priority.Default + 1, "1"}, {priority.Default + 2, "zzz"}},
			want: pkg{priority.Default + 2, "zzz"},
		},
		{
			name: "valid beats a greater unparseable string",
			pkgs: [3]pkg{{priority.Default, "zzz"}, {priority.Default, "1"}, {priority.Default, "1.0.0@bad"}},
			want: pkg{priority.Default, "1"},
		},
		{
			name: "semver order, not string order",
			pkgs: [3]pkg{{priority.Default, "10.0.0"}, {priority.Default, "9.0.0"}, {priority.Default, "bad"}},
			want: pkg{priority.Default, "10.0.0"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, perm := range [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
				rm := RepoMap{}
				for i, u := range urls {
					p := tc.pkgs[perm[i]]
					rm[u] = Repo{Priority: p.pri, Packages: []goolib.RepoSpec{{PackageSpec: &goolib.PkgSpec{Name: "B", Arch: "noarch", Version: p.ver}}}}
				}
				spec, repo, _, err := FindRepoLatest(goolib.PackageInfo{Name: "B"}, rm, []string{"noarch"}, "", false)
				if err != nil {
					t.Fatalf("permutation %v: FindRepoLatest(B): %v", perm, err)
				}
				if got := (pkg{rm[repo].Priority, spec.Version}); got != tc.want {
					t.Errorf("permutation %v: FindRepoLatest(B) = %+v, want %+v", perm, got, tc.want)
				}
			}
		})
	}
}

// TestWhatRepoPicksPriorityThenURL checks that WhatRepo picks the highest-priority repo that
// carries the exact version string, and the smallest URL among those.
func TestWhatRepoPicksPriorityThenURL(t *testing.T) {
	foo := func(ver string) []goolib.RepoSpec {
		return []goolib.RepoSpec{{PackageSpec: &goolib.PkgSpec{Name: "foo", Arch: "noarch", Version: ver}}}
	}
	for _, tc := range []struct {
		name string
		rm   RepoMap
		ver  string
		want string
	}{
		{
			name: "higher priority beats smaller URL",
			rm: RepoMap{
				"https://a.example/repo": {Priority: priority.Default, Packages: foo("1")},
				"https://b.example/repo": {Priority: priority.Default + 1, Packages: foo("1")},
				"https://c.example/repo": {Priority: priority.Default, Packages: foo("1")},
			},
			ver:  "1",
			want: "https://b.example/repo",
		},
		{
			name: "smallest URL among the highest priority",
			rm: RepoMap{
				"https://a.example/repo": {Priority: priority.Default, Packages: foo("1")},
				"https://c.example/repo": {Priority: priority.Default + 1, Packages: foo("1")},
				"https://b.example/repo": {Priority: priority.Default + 1, Packages: foo("1")},
			},
			ver:  "1",
			want: "https://b.example/repo",
		},
		{
			name: "higher-priority repo without the package is ignored",
			rm: RepoMap{
				"https://a.example/repo": {Priority: priority.Default + 1, Packages: foo("2")},
				"https://b.example/repo": {Priority: priority.Default, Packages: foo("1")},
			},
			ver:  "1",
			want: "https://b.example/repo",
		},
		{
			name: "exact version string, not semver equality",
			rm: RepoMap{
				"https://a.example/repo": {Priority: priority.Default + 1, Packages: foo("01.0.0")},
				"https://b.example/repo": {Priority: priority.Default, Packages: foo("1.0.0")},
			},
			ver:  "1.0.0",
			want: "https://b.example/repo",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i := 0; i < 20; i++ {
				got, err := WhatRepo(goolib.PackageInfo{Name: "foo", Arch: "noarch", Ver: tc.ver}, tc.rm)
				if err != nil {
					t.Fatalf("WhatRepo: %v", err)
				}
				if got != tc.want {
					t.Fatalf("iteration %d: WhatRepo = %q, want %q", i, got, tc.want)
				}
			}
		})
	}
}
