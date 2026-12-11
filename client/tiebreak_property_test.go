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
	"math/rand/v2"
	"testing"

	"github.com/google/googet/v3/goolib"
	"github.com/google/googet/v3/priority"
)

// propVersions mixes valid versions, whose string order differs from their
// semver order, with versions that don't parse.
var propVersions = []string{"1.0.0", "2.0.0", "10.0.0", "2.0.0@1", "bad", "zzz", "1.0.0@x"}

// propURLs are the repo URLs random repo maps draw from, in URL order.
var propURLs = []string{"https://a.example/r", "https://b.example/r", "https://c.example/r", "https://d.example/r"}

// repoGen describes the random repo maps that randomRepoMap generates.
type repoGen struct {
	names    []string
	archs    []string
	versions []string
	pris     []priority.Value
	// keepOneIn is how rarely a repo carries each package: it carries it
	// with probability 1/keepOneIn.
	keepOneIn int
	// provideVirt makes a random subset of name.arch.version provide virt.
	// The subset is the same in every repo, so a package with a given name,
	// arch and version has the same spec in every repo that carries it.
	provideVirt bool
}

// randomRepoMap returns a repo map over a random prefix of propURLs, where
// each repo has a random priority from g.pris and carries a random subset of
// the packages named by g.names, g.archs and g.versions.
func randomRepoMap(rng *rand.Rand, g repoGen) RepoMap {
	provides := map[string]bool{}
	if g.provideVirt {
		for _, name := range g.names {
			for _, arch := range g.archs {
				for _, ver := range g.versions {
					provides[name+"."+arch+"."+ver] = rng.IntN(3) == 0
				}
			}
		}
	}
	rm := RepoMap{}
	for _, u := range propURLs[:1+rng.IntN(len(propURLs))] {
		var pkgs []goolib.RepoSpec
		for _, name := range g.names {
			for _, arch := range g.archs {
				for _, ver := range g.versions {
					if rng.IntN(g.keepOneIn) != 0 {
						continue
					}
					ps := &goolib.PkgSpec{Name: name, Arch: arch, Version: ver}
					if provides[ps.String()] {
						ps.Provides = []string{"virt"}
					}
					pkgs = append(pkgs, goolib.RepoSpec{PackageSpec: ps})
				}
			}
		}
		rm[u] = Repo{Priority: g.pris[rng.IntN(len(g.pris))], Packages: pkgs}
	}
	return rm
}

// TestWhatRepoAgreesWithFindRepoLatest checks, over seeded random repo maps,
// that WhatRepo returns the repo FindRepoLatest picked for the package it
// picked, so that the repo googet install resolves a package to is the one
// the install then uses.
func TestWhatRepoAgreesWithFindRepoLatest(t *testing.T) {
	for _, tc := range []struct {
		name       string
		seed1      uint64
		seed2      uint64
		iterations int
		gen        repoGen
		lookups    []string // lookups lists the names passed to FindRepoLatest.
	}{
		{
			name:       "valid versions and providers",
			seed1:      3,
			seed2:      4,
			iterations: 3000,
			gen: repoGen{
				names:       []string{"foo", "bar"},
				archs:       []string{"noarch", "x86_64"},
				versions:    []string{"1", "2", "3"},
				pris:        []priority.Value{priority.Default, priority.Default + 500},
				keepOneIn:   3,
				provideVirt: true,
			},
			lookups: []string{"foo", "virt"},
		},
		{
			name:       "mixed versions and three priorities",
			seed1:      7,
			seed2:      8,
			iterations: 2000,
			gen: repoGen{
				names:     []string{"foo"},
				archs:     []string{"noarch", "x86_64"},
				versions:  propVersions,
				pris:      []priority.Value{priority.Default, priority.Default + 250, priority.Default + 500},
				keepOneIn: 3,
			},
			lookups: []string{"foo"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rng := rand.New(rand.NewPCG(tc.seed1, tc.seed2))
			for i := range tc.iterations {
				rm := randomRepoMap(rng, tc.gen)
				for _, name := range tc.lookups {
					spec, repo, arch, err := FindRepoLatest(goolib.PackageInfo{Name: name}, rm, tc.gen.archs, "", false)
					if err != nil {
						continue
					}
					got, err := WhatRepo(goolib.PackageInfo{Name: spec.Name, Arch: arch, Ver: spec.Version}, rm)
					if err != nil || got != repo {
						t.Fatalf("case %d: FindRepoLatest(%s) = %s.%s.%s from %s, but WhatRepo = %q, %v", i, name, spec.Name, arch, spec.Version, repo, got, err)
					}
				}
			}
		})
	}
}

// refCompare is an independent statement of the order FindRepoLatest
// documents: priority (high first), then version (new first; on a priority
// tie a version that parses beats one that doesn't, and two that don't are
// compared as strings, greater first), then arch preference, then URL.
func refCompare(aPri, bPri priority.Value, aVer, bVer string, aArch, bArch int, aURL, bURL string) int {
	if aPri != bPri {
		if aPri > bPri {
			return -1
		}
		return 1
	}
	_, aErr := goolib.ParseVersion(aVer)
	_, bErr := goolib.ParseVersion(bVer)
	switch {
	case aErr == nil && bErr == nil:
		c, _ := goolib.Compare(bVer, aVer)
		if c != 0 {
			return c
		}
	case aErr == nil:
		return -1
	case bErr == nil:
		return 1
	default:
		if aVer != bVer {
			if aVer > bVer {
				return -1
			}
			return 1
		}
	}
	if aArch != bArch {
		if aArch < bArch {
			return -1
		}
		return 1
	}
	if aURL < bURL {
		return -1
	}
	if aURL > bURL {
		return 1
	}
	return 0
}

// TestFindRepoLatestMatchesReferenceOrder checks, over seeded random repo
// maps with valid and unparseable versions, three priorities and three
// arches, that FindRepoLatest returns a candidate that no other candidate
// beats under refCompare, and that shuffling each repo's package list doesn't
// change the winner. A comparator that isn't a strict weak ordering would
// make the sort's result depend on the input order.
func TestFindRepoLatestMatchesReferenceOrder(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	gen := repoGen{
		names:     []string{"foo"},
		archs:     []string{"noarch", "x86_64", "x86_32"},
		versions:  propVersions,
		pris:      []priority.Value{priority.Default, priority.Default + 250, priority.Default + 500},
		keepOneIn: 4,
	}
	archPref := map[string]int{"noarch": 0, "x86_64": 1, "x86_32": 2}
	type cand struct {
		ps  *goolib.PkgSpec
		url string
	}
	for i := range 2000 {
		rm := randomRepoMap(rng, gen)
		var cands []cand
		for u, r := range rm {
			for _, rs := range r.Packages {
				cands = append(cands, cand{rs.PackageSpec, u})
			}
		}
		spec, repo, _, err := FindRepoLatest(goolib.PackageInfo{Name: "foo"}, rm, gen.archs, "", false)
		if len(cands) == 0 {
			if err == nil {
				t.Fatalf("case %d: FindRepoLatest(foo) = %v from %s with no candidates, want an error", i, spec, repo)
			}
			continue
		}
		if err != nil {
			t.Fatalf("case %d: FindRepoLatest(foo): %v", i, err)
		}
		for _, c := range cands {
			if refCompare(rm[c.url].Priority, rm[repo].Priority, c.ps.Version, spec.Version, archPref[c.ps.Arch], archPref[spec.Arch], c.url, repo) < 0 {
				t.Fatalf("case %d: FindRepoLatest(foo) = %s from %s (priority %d), but %s from %s (priority %d) ranks higher", i, spec, repo, rm[repo].Priority, c.ps, c.url, rm[c.url].Priority)
			}
		}
		for _, r := range rm {
			rng.Shuffle(len(r.Packages), func(a, b int) { r.Packages[a], r.Packages[b] = r.Packages[b], r.Packages[a] })
		}
		spec2, repo2, _, err := FindRepoLatest(goolib.PackageInfo{Name: "foo"}, rm, gen.archs, "", false)
		if err != nil || spec2.String() != spec.String() || repo2 != repo {
			t.Fatalf("case %d: after shuffling, FindRepoLatest(foo) = %v from %s, %v; want %s from %s", i, spec2, repo2, err, spec, repo)
		}
	}
}
