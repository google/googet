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

package remove

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/googet/v2/client"
	"github.com/google/googet/v2/googetdb"
	"github.com/google/googet/v2/goolib"
	"github.com/google/googet/v2/settings"
)

// noarch returns an installed noarch package with the given dependencies,
// each on any version.
func noarch(name string, deps ...string) client.PackageState {
	pd := map[string]string{}
	for _, d := range deps {
		pd[d] = "0.0.0"
	}
	return client.PackageState{PackageSpec: &goolib.PkgSpec{Name: name, Arch: "noarch", Version: "1", PkgDependencies: pd}}
}

// sortedDeps returns deps with each list of dependents sorted, so that maps
// built in a different order compare equal.
func sortedDeps(deps DepMap) DepMap {
	out := DepMap{}
	for k, v := range deps {
		out[k] = slices.Sorted(slices.Values(v))
	}
	return out
}

func TestBuildCycle(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state client.GooGetState
		want  DepMap
	}{
		{
			name:  "two packages",
			state: client.GooGetState{noarch("A", "B"), noarch("B", "A")},
			want:  DepMap{"A.noarch": {"B.noarch"}, "B.noarch": {"A.noarch"}},
		},
		{
			name:  "three packages",
			state: client.GooGetState{noarch("A", "C"), noarch("B", "A"), noarch("C", "B")},
			want:  DepMap{"A.noarch": {"B.noarch"}, "B.noarch": {"C.noarch"}, "C.noarch": {"A.noarch"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := DepMap{}
			deps.build("A", "noarch", tc.state)
			if diff := cmp.Diff(tc.want, deps); diff != "" {
				t.Errorf("build(A) (-want +got):\n%s", diff)
			}
		})
	}
}

func TestBuildDuplicateKeys(t *testing.T) {
	// D names A both without and with its arch.
	state := client.GooGetState{noarch("A"), noarch("D", "A", "A.noarch")}
	deps := DepMap{}
	deps.build("A", "noarch", state)
	want := DepMap{"A.noarch": {"D.noarch"}, "D.noarch": nil}
	if diff := cmp.Diff(want, deps); diff != "" {
		t.Errorf("build(A) (-want +got):\n%s", diff)
	}
}

// oldBuild is build as it was before it tracked visited packages, kept to
// check that the two agree on graphs without cycles.
func (deps DepMap) oldBuild(name, arch string, state client.GooGetState) {
	deps[name+"."+arch] = nil
	for _, p := range state {
		if p.PackageSpec.Name == name && p.PackageSpec.Arch == arch {
			continue
		}
		for d := range p.PackageSpec.PkgDependencies {
			di := goolib.PkgNameSplit(d)
			if di.Name == name && (di.Arch == arch || di.Arch == "") {
				n, a := p.PackageSpec.Name, p.PackageSpec.Arch
				deps[name+"."+arch] = append(deps[name+"."+arch], n+"."+a)
				deps.oldBuild(n, a, state)
			}
		}
	}
}

// TestBuildMatchesOldBuildWithoutCycles checks build against oldBuild on
// random dependency graphs without cycles, where each dependent names each of
// its dependencies once. Pairs of packages share a name across two arches,
// and dependency keys are arch-less, name the dependency's arch, or name the
// other arch.
func TestBuildMatchesOldBuildWithoutCycles(t *testing.T) {
	archs := []string{"noarch", "x86_64"}
	rng := rand.New(rand.NewSource(1))
	for i := range 1000 {
		n := 1 + rng.Intn(10)
		var state client.GooGetState
		for j := range n {
			name, arch := fmt.Sprintf("p%d", j/2), archs[j%2]
			// Packages only depend on names with a lower index, so there
			// are no cycles.
			pd := map[string]string{}
			for k := range j / 2 {
				if rng.Intn(3) != 0 {
					continue
				}
				switch dep := fmt.Sprintf("p%d", k); rng.Intn(3) {
				case 0:
					pd[dep] = "0.0.0"
				default:
					pd[dep+"."+archs[rng.Intn(2)]] = "0.0.0"
				}
			}
			state = append(state, client.PackageState{PackageSpec: &goolib.PkgSpec{Name: name, Arch: arch, Version: "1", PkgDependencies: pd}})
		}
		root := state[rng.Intn(n)].PackageSpec
		rootArch := root.Arch
		if rng.Intn(4) == 0 {
			rootArch = "" // as for a Replaces entry without an arch.
		}
		got, want := DepMap{}, DepMap{}
		got.build(root.Name, rootArch, state)
		want.oldBuild(root.Name, rootArch, state)
		if diff := cmp.Diff(sortedDeps(want), sortedDeps(got)); diff != "" {
			t.Fatalf("graph %d, root %s.%s: build differs from oldBuild (-old +new):\n%s", i, root.Name, rootArch, diff)
		}
	}
}

// TestRemovalOrder covers chains, diamonds and cycles, including no map at
// all, layers whose input isn't sorted, several packages in a cycle with
// root, and cycle errors that must leave out the packages that are only
// blocked by the cycle. It also checks that removalOrder doesn't modify
// deps.
func TestRemovalOrder(t *testing.T) {
	for _, tc := range []struct {
		name          string
		deps          DepMap
		root          string
		want          []string
		wantRootCycle []string
		wantErr       string
	}{
		{name: "nil", deps: nil, root: "A"},
		{name: "empty", deps: DepMap{}, root: "A"},
		{
			name: "no dependents",
			deps: DepMap{"A": nil},
			root: "A",
		},
		{
			name: "chain",
			deps: DepMap{"A": {"B"}, "B": {"C"}, "C": nil},
			root: "A",
			want: []string{"C", "B"},
		},
		{
			name: "diamond",
			deps: DepMap{"A": {"B", "C"}, "B": {"D"}, "C": {"D"}, "D": nil},
			root: "A",
			want: []string{"D", "B", "C"},
		},
		{
			name:          "cycle through root",
			deps:          DepMap{"A": {"B"}, "B": {"A"}},
			root:          "A",
			want:          []string{"B"},
			wantRootCycle: []string{"B"},
		},
		{
			name:          "longer cycle through root",
			deps:          DepMap{"A": {"B"}, "B": {"C"}, "C": {"A"}},
			root:          "A",
			want:          []string{"C", "B"},
			wantRootCycle: []string{"C"},
		},
		{
			// Replaces entries without an arch name the root without one.
			name: "root that isn't a key",
			deps: DepMap{"A.": {"B"}, "B": {"C"}, "C": nil},
			root: "A.noarch",
			want: []string{"C", "B", "A."},
		},
		{
			name:    "cycle not through root",
			deps:    DepMap{"A": {"B", "L"}, "B": {"C"}, "C": {"B"}, "L": nil},
			root:    "A",
			wantErr: "cannot remove A: these packages depend on each other in a cycle: B, C; remove one of them first",
		},
		{
			name: "dependent that isn't a key",
			deps: DepMap{"A": {"B"}},
			root: "A",
			want: []string{"B"},
		},
		{
			name: "independent dependents in alphabetical order",
			deps: DepMap{"A": {"D", "B", "C"}},
			root: "A",
			want: []string{"B", "C", "D"},
		},
		{
			name: "each layer in alphabetical order",
			deps: DepMap{"A": {"Z", "Y"}, "Z": {"N", "M"}, "Y": {"M"}},
			root: "A",
			want: []string{"M", "N", "Y", "Z"},
		},
		{
			name: "several packages in a cycle with root",
			// B depends on C, so B goes first.
			deps:          DepMap{"A": {"C", "B"}, "B": {"A"}, "C": {"A", "B"}},
			root:          "A",
			want:          []string{"B", "C"},
			wantRootCycle: []string{"B", "C"},
		},
		{
			// B depends on A and C depends on B, but only C and D are
			// on the cycle; removing B first would fail the same way.
			name:    "packages blocked by a cycle aren't named",
			deps:    DepMap{"A": {"B"}, "B": {"C"}, "C": {"D"}, "D": {"C"}},
			root:    "A",
			wantErr: "cannot remove A: these packages depend on each other in a cycle: C, D; remove one of them first",
		},
		{
			name:    "package that depends on itself",
			deps:    DepMap{"A": {"B"}, "B": {"C", "B"}, "C": nil},
			root:    "A",
			wantErr: "cannot remove A: these packages depend on each other in a cycle: B; remove one of them first",
		},
		{
			name:    "two separate cycles",
			deps:    DepMap{"A": {"B", "D"}, "B": {"C"}, "C": {"B"}, "D": {"E"}, "E": {"F"}, "F": {"D"}},
			root:    "A",
			wantErr: "cannot remove A: these packages depend on each other in a cycle: B, C, D, E, F; remove one of them first",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := fmt.Sprint(tc.deps)
			got, gotRootCycle, err := removalOrder(tc.deps, tc.root)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("removalOrder() = %v, %v; want error %q", got, err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatalf("removalOrder(): %v", err)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("removalOrder() order (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantRootCycle, gotRootCycle); diff != "" {
				t.Errorf("removalOrder() rootCycle (-want +got):\n%s", diff)
			}
			if after := fmt.Sprint(tc.deps); after != before {
				t.Errorf("removalOrder() modified deps: before %s, after %s", before, after)
			}
		})
	}
}

// allWithTimeout runs All for the noarch package name with -db_only, and
// fails the test instead of hanging if All doesn't return.
func allWithTimeout(t *testing.T, db *googetdb.GooDB, name string) error {
	t.Helper()
	pi := goolib.PackageInfo{Name: name, Arch: "noarch"}
	deps, _, err := EnumerateDeps(pi, db)
	if err != nil {
		t.Fatalf("EnumerateDeps(%s): %v", name, err)
	}
	done := make(chan error, 1)
	go func() { done <- All(t.Context(), pi, deps, DBOnly, nil, db) }()
	select {
	case err := <-done:
		return err
	case <-time.After(30 * time.Second):
		t.Fatalf("All(%s) didn't return", name)
		return nil
	}
}

func newDB(t *testing.T, state client.GooGetState) *googetdb.GooDB {
	t.Helper()
	settings.Initialize(t.TempDir(), false)
	db, err := googetdb.NewDB(settings.DBFile())
	if err != nil {
		t.Fatalf("googetdb.NewDB: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.WriteStateToDB(state); err != nil {
		t.Fatalf("WriteStateToDB: %v", err)
	}
	return db
}

func installedNames(t *testing.T, db *googetdb.GooDB) []string {
	t.Helper()
	state, err := db.FetchPkgs("")
	if err != nil {
		t.Fatalf("FetchPkgs: %v", err)
	}
	var names []string
	for _, ps := range state {
		names = append(names, ps.PackageSpec.Name)
	}
	slices.Sort(names)
	return names
}

func TestAll(t *testing.T) {
	for _, tc := range []struct {
		name    string
		state   client.GooGetState
		remove  string
		want    []string // want lists the packages still installed afterwards.
		wantErr string
	}{
		{
			// D lists A twice in A's dependents. Before dependents were
			// deduplicated, removing D dropped only one of them, so A never
			// became removable and All looped forever.
			name:   "dependent names a dependency twice",
			state:  client.GooGetState{noarch("R"), noarch("A", "R"), noarch("D", "A", "A.noarch")},
			remove: "R",
		},
		{
			name:   "cycle through the removed package",
			state:  client.GooGetState{noarch("A", "B"), noarch("B", "A")},
			remove: "A",
		},
		{
			name:    "cycle among dependents removes nothing",
			state:   client.GooGetState{noarch("A"), noarch("L", "A"), noarch("B", "A", "C"), noarch("C", "B")},
			remove:  "A",
			want:    []string{"A", "B", "C", "L"},
			wantErr: "B.noarch, C.noarch",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newDB(t, tc.state)
			err := allWithTimeout(t, db, tc.remove)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("All(%s): %v", tc.remove, err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("All(%s) = %v, want an error containing %q", tc.remove, err, tc.wantErr)
			}
			if diff := cmp.Diff(tc.want, installedNames(t, db)); diff != "" {
				t.Errorf("installed packages (-want +got):\n%s", diff)
			}
		})
	}
}

// TestRemovalOrderLeavesBackingArrays checks that removalOrder doesn't write
// to deps' slices, including the capacity beyond their length, on success and
// on error.
func TestRemovalOrderLeavesBackingArrays(t *testing.T) {
	for _, tc := range []struct {
		name string
		deps map[string][]string
	}{
		{name: "success", deps: map[string][]string{"A": {"B", "C"}, "B": {"C", "A"}, "C": nil}},
		{name: "error", deps: map[string][]string{"A": {"B"}, "B": {"C", "D"}, "C": {"B"}, "D": nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := DepMap{}
			want := map[string][]string{}
			for k, v := range tc.deps {
				s := make([]string, len(v), len(v)+2)
				copy(s, v)
				s = append(s[:len(v)], "spare1", "spare2")[:len(v)]
				deps[k] = s
				want[k] = slices.Clone(s[:cap(s)])
			}
			removalOrder(deps, "A")
			got := map[string][]string{}
			for k, v := range deps {
				got[k] = v[:cap(v)]
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("removalOrder() modified deps (-want +got):\n%s", diff)
			}
		})
	}
}

// onCycle returns, sorted, the packages other than root that can reach
// themselves through deps without passing through root.
func onCycle(deps DepMap, root string) []string {
	var nodes []string
	for k, v := range deps {
		nodes = append(nodes, k)
		nodes = append(nodes, v...)
	}
	slices.Sort(nodes)
	nodes = slices.Compact(nodes)
	var on []string
	for _, n := range nodes {
		if n == root {
			continue
		}
		seen := map[string]bool{}
		stack := slices.Clone(deps[n])
		for len(stack) > 0 {
			d := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if d == root || seen[d] {
				continue
			}
			seen[d] = true
			stack = append(stack, deps[d]...)
		}
		if seen[n] {
			on = append(on, n)
		}
	}
	return on
}

// TestRemovalOrderProperties checks removalOrder over seeded random graphs
// without cycles, with cycles through root and with cycles that don't pass
// through root: every package but root is ordered once, after every package
// that depends on it; rootCycle lists the packages root depends on; deps
// isn't modified; the result doesn't depend on map order; and a cycle that
// doesn't pass through root is an error naming exactly the packages on it.
func TestRemovalOrderProperties(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	var cycleErrors, withRootCycle int
	for i := range 3000 {
		n := 1 + rng.Intn(8)
		name := func(j int) string { return fmt.Sprintf("p%d", j) }
		root := name(0)
		deps := DepMap{}
		for j := range n {
			// Leave some packages out of the keys, as for a dependent
			// that isn't a key.
			if j > 0 && rng.Intn(5) == 0 {
				continue
			}
			deps[name(j)] = nil
			for k := j + 1; k < n; k++ {
				if rng.Intn(3) == 0 {
					deps[name(j)] = append(deps[name(j)], name(k))
				}
			}
		}
		mode := i % 3
		for j := 1; j < n; j++ {
			if _, ok := deps[name(j)]; !ok {
				continue
			}
			switch {
			case mode >= 1 && rng.Intn(3) == 0:
				deps[name(j)] = append(deps[name(j)], root)
			case mode == 2 && j > 1 && rng.Intn(3) == 0:
				deps[name(j)] = append(deps[name(j)], name(1+rng.Intn(j-1)))
			}
		}
		before := map[string][]string{}
		for k, v := range deps {
			before[k] = slices.Clone(v)
		}

		order, rootCycle, err := removalOrder(deps, root)
		if diff := cmp.Diff(before, map[string][]string(deps)); diff != "" {
			t.Fatalf("graph %d %v: removalOrder modified deps (-before +after):\n%s", i, before, diff)
		}
		if wantOn := onCycle(deps, root); len(wantOn) > 0 {
			want := fmt.Sprintf("cannot remove %s: these packages depend on each other in a cycle: %s; remove one of them first", root, strings.Join(wantOn, ", "))
			if err == nil || err.Error() != want {
				t.Fatalf("graph %d %v: removalOrder() = %v, %v; want error %q", i, deps, order, err, want)
			}
			cycleErrors++
			continue
		}
		if err != nil {
			t.Fatalf("graph %d %v: removalOrder(): %v", i, deps, err)
		}
		pos := map[string]int{}
		for p, pkg := range order {
			if _, dup := pos[pkg]; dup || pkg == root {
				t.Fatalf("graph %d %v: order %v lists %s more than once or lists root", i, deps, order, pkg)
			}
			pos[pkg] = p
		}
		var wantRootCycle []string
		for pkg, dependents := range deps {
			if pkg != root {
				if _, ok := pos[pkg]; !ok {
					t.Fatalf("graph %d %v: order %v leaves out %s", i, deps, order, pkg)
				}
				if slices.Contains(dependents, root) {
					wantRootCycle = append(wantRootCycle, pkg)
				}
			}
			for _, d := range dependents {
				if d == root {
					continue
				}
				if _, ok := pos[d]; !ok {
					t.Fatalf("graph %d %v: order %v leaves out %s", i, deps, order, d)
				}
				if pkg != root && pos[d] > pos[pkg] {
					t.Fatalf("graph %d %v: order %v removes %s before its dependent %s", i, deps, order, pkg, d)
				}
			}
		}
		slices.Sort(wantRootCycle)
		if diff := cmp.Diff(wantRootCycle, rootCycle); diff != "" {
			t.Fatalf("graph %d %v: rootCycle (-want +got):\n%s", i, deps, diff)
		}
		if len(rootCycle) > 0 {
			withRootCycle++
		}
		again := DepMap{}
		for k, v := range before {
			again[k] = slices.Clone(v)
		}
		order2, rootCycle2, err := removalOrder(again, root)
		if err != nil || !slices.Equal(order, order2) || !slices.Equal(rootCycle, rootCycle2) {
			t.Fatalf("graph %d %v: second removalOrder() = %v, %v, %v; want %v, %v", i, deps, order2, rootCycle2, err, order, rootCycle)
		}
	}
	t.Logf("%d graphs with a cycle error, %d with a cycle through root", cycleErrors, withRootCycle)
	if cycleErrors == 0 || withRootCycle == 0 {
		t.Errorf("generated %d graphs with a cycle error and %d with a cycle through root, want some of each", cycleErrors, withRootCycle)
	}
}

// TestAllFollowingCycleAdvice checks that when removing A fails because C
// and D depend on each other, the error names only C and D, and that
// removing C, as the error advises, then succeeds and removes D first.
func TestAllFollowingCycleAdvice(t *testing.T) {
	db := newDB(t, client.GooGetState{noarch("A"), noarch("B", "A"), noarch("C", "B", "D"), noarch("D", "C")})
	err := allWithTimeout(t, db, "A")
	if want := "cannot remove A.noarch: these packages depend on each other in a cycle: C.noarch, D.noarch; remove one of them first"; err == nil || err.Error() != want {
		t.Fatalf("All(A) = %v, want %q", err, want)
	}
	if diff := cmp.Diff([]string{"A", "B", "C", "D"}, installedNames(t, db)); diff != "" {
		t.Errorf("installed packages after All(A) (-want +got):\n%s", diff)
	}
	if err := allWithTimeout(t, db, "C"); err != nil {
		t.Fatalf("All(C): %v", err)
	}
	if diff := cmp.Diff([]string{"A", "B"}, installedNames(t, db)); diff != "" {
		t.Errorf("installed packages after All(C) (-want +got):\n%s", diff)
	}
}

// TestAllStopsAtFailedRemoval checks that All removes packages in order and
// stops at the first one it can't remove, leaving that package, the ones
// after it and root installed.
func TestAllStopsAtFailedRemoval(t *testing.T) {
	db := newDB(t, client.GooGetState{noarch("R"), noarch("A", "R"), noarch("B", "R"), noarch("C", "R")})
	pi := goolib.PackageInfo{Name: "R", Arch: "noarch"}
	deps, _, err := EnumerateDeps(pi, db)
	if err != nil {
		t.Fatalf("EnumerateDeps(R): %v", err)
	}
	// B disappears after the removal is planned, so removing it fails.
	if err := db.RemovePkg("B", "noarch"); err != nil {
		t.Fatalf("RemovePkg(B): %v", err)
	}
	if err := All(t.Context(), pi, deps, DBOnly, nil, db); err == nil || !strings.Contains(err.Error(), "B.noarch is not installed") {
		t.Fatalf("All(R) = %v, want an error saying B.noarch is not installed", err)
	}
	if diff := cmp.Diff([]string{"C", "R"}, installedNames(t, db)); diff != "" {
		t.Errorf("installed packages (-want +got):\n%s", diff)
	}
}
