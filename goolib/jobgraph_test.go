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

package goolib

import (
	"strings"
	"testing"
)

func TestJobGraphLiveParent(t *testing.T) {
	// Process 20 is the child; process 10 is what its Toolhelp entry names
	// as its parent.
	for _, tt := range []struct {
		name       string
		parent     map[uint32]uint32
		samples    map[uint32]procSample
		taken      uint64
		wantParent uint32
		wantOK     bool
	}{
		{
			name:       "older live parent",
			parent:     map[uint32]uint32{20: 10},
			samples:    map[uint32]procSample{10: {created: 100, ok: true}, 20: {created: 200, ok: true}},
			taken:      1000,
			wantParent: 10,
			wantOK:     true,
		},
		{
			// Windows records creation times in clock ticks, so a child can
			// share its parent's.
			name:       "parent created on the same tick",
			parent:     map[uint32]uint32{20: 10},
			samples:    map[uint32]procSample{10: {created: 200, ok: true}, 20: {created: 200, ok: true}},
			taken:      1000,
			wantParent: 10,
			wantOK:     true,
		},
		{
			// The parent exited and a newer process reused its PID.
			name:    "stale link to a reused PID",
			parent:  map[uint32]uint32{20: 10},
			samples: map[uint32]procSample{10: {created: 300, ok: true}, 20: {created: 200, ok: true}},
			taken:   1000,
		},
		{
			name:    "parent created after the snapshot",
			parent:  map[uint32]uint32{20: 10},
			samples: map[uint32]procSample{10: {created: 100, ok: true}, 20: {created: 200, ok: true}},
			taken:   50,
		},
		{
			// samples holds only live members, so this covers a parent outside
			// the job and one that exited.
			name:    "parent not live in the job",
			parent:  map[uint32]uint32{20: 10},
			samples: map[uint32]procSample{20: {created: 200, ok: true}},
			taken:   1000,
		},
		{
			name:    "not in the snapshot",
			parent:  map[uint32]uint32{},
			samples: map[uint32]procSample{10: {created: 100, ok: true}, 20: {created: 200, ok: true}},
			taken:   1000,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := jobGraph{parent: tt.parent, samples: tt.samples, taken: tt.taken}
			gotParent, gotOK := g.liveParent(20, 200)
			if gotParent != tt.wantParent || gotOK != tt.wantOK {
				t.Errorf("liveParent(20, 200) = %d, %v, want %d, %v", gotParent, gotOK, tt.wantParent, tt.wantOK)
			}
		})
	}
}

func TestJobGraphHasLiveChild(t *testing.T) {
	// Process 10 is the candidate parent and process 20 its only child.
	live := func(created uint64) procSample { return procSample{created: created, ok: true} }
	for _, tt := range []struct {
		name     string
		children map[uint32][]uint32
		names    map[uint32]string
		samples  map[uint32]procSample
		taken    uint64
		want     bool
	}{
		{
			name:     "live child",
			children: map[uint32][]uint32{10: {20}},
			names:    map[uint32]string{10: "cmd.exe", 20: "setup.exe"},
			samples:  map[uint32]procSample{10: live(100), 20: live(200)},
			taken:    1000,
			want:     true,
		},
		{
			name:     "child created on the same tick",
			children: map[uint32][]uint32{10: {20}},
			names:    map[uint32]string{10: "cmd.exe", 20: "setup.exe"},
			samples:  map[uint32]procSample{10: live(100), 20: live(100)},
			taken:    1000,
			want:     true,
		},
		{
			// The child broke away from the job, or exited.
			name:     "child not live in the job",
			children: map[uint32][]uint32{10: {20}},
			names:    map[uint32]string{10: "cmd.exe", 20: "setup.exe"},
			samples:  map[uint32]procSample{10: live(100)},
			taken:    1000,
		},
		{
			name:     "child created after the snapshot",
			children: map[uint32][]uint32{10: {20}},
			names:    map[uint32]string{10: "cmd.exe", 20: "setup.exe"},
			samples:  map[uint32]procSample{10: live(100), 20: live(2000)},
			taken:    1000,
		},
		{
			// Process 10 reused the PID of the child's exited parent.
			name:     "stale link from an older child",
			children: map[uint32][]uint32{10: {20}},
			names:    map[uint32]string{10: "cmd.exe", 20: "setup.exe"},
			samples:  map[uint32]procSample{10: live(300), 20: live(200)},
			taken:    1000,
		},
		{
			name:     "console host child",
			children: map[uint32][]uint32{10: {20}},
			names:    map[uint32]string{10: "cmd.exe", 20: "ConHost.EXE"},
			samples:  map[uint32]procSample{10: live(100), 20: live(200)},
			taken:    1000,
		},
		{
			name:     "child without a name",
			children: map[uint32][]uint32{10: {20}},
			names:    map[uint32]string{10: "cmd.exe"},
			samples:  map[uint32]procSample{10: live(100), 20: live(200)},
			taken:    1000,
		},
		{
			name:     "no children",
			children: map[uint32][]uint32{},
			names:    map[uint32]string{10: "cmd.exe"},
			samples:  map[uint32]procSample{10: live(100)},
			taken:    1000,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parent := map[uint32]uint32{}
			for p, cs := range tt.children {
				for _, c := range cs {
					parent[c] = p
				}
			}
			g := jobGraph{parent: parent, children: tt.children, names: tt.names, samples: tt.samples, taken: tt.taken}
			if got := g.hasLiveChild(10, notWaitedChild); got != tt.want {
				t.Errorf("hasLiveChild(10) = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestJobGraphHasLiveChildChain(t *testing.T) {
	// A wrapper chain: 10 starts 20, which starts 30 and a console host 40.
	g := jobGraph{
		parent:   map[uint32]uint32{20: 10, 30: 20, 40: 20},
		children: map[uint32][]uint32{10: {20}, 20: {30, 40}},
		names:    map[uint32]string{10: "cmd.exe", 20: "powershell.exe", 30: "setup.exe", 40: "conhost.exe"},
		samples: map[uint32]procSample{
			10: {created: 100, ok: true},
			20: {created: 200, ok: true},
			30: {created: 300, ok: true},
			40: {created: 250, ok: true},
		},
		taken: 1000,
	}
	for pid, want := range map[uint32]bool{10: true, 20: true, 30: false, 40: false} {
		if got := g.hasLiveChild(pid, notWaitedChild); got != want {
			t.Errorf("hasLiveChild(%d) = %v, want %v", pid, got, want)
		}
	}
}

func TestNotWaitedChild(t *testing.T) {
	for name, want := range map[string]bool{
		"":                true,
		"conhost.exe":     true,
		"CONHOST.EXE":     true,
		"setup.exe":       false,
		"conhost.exe.old": false,
		"myconhost.exe":   false,
	} {
		if got := notWaitedChild(name); got != want {
			t.Errorf("notWaitedChild(%q) = %v, want %v", name, got, want)
		}
	}
}

// TestJobGraphParity checks that the dialog owner's subtree I/O and the
// waiting-parent check read the same parent links. Process 10 owns a dialog,
// process 20 is the candidate parent and process 30 its child, created after
// the owner and not its descendant. Process 5, an older member, started
// process 20, so process 20 is never an orphan itself, and subtreeIO counts
// the child's I/O only when it sees the child as orphaned.
func TestJobGraphParity(t *testing.T) {
	const taken = 1000
	for _, tt := range []struct {
		name string
		// parent is the sample of process 20, or nil if it is not a member.
		parent    *procSample
		childName string
		// wantLink is whether the child's link to process 20 is live, and
		// wantWaiting whether process 20 waits for it.
		wantLink, wantWaiting bool
	}{
		{name: "older parent", parent: &procSample{created: 50, ok: true}, childName: "setup.exe", wantLink: true, wantWaiting: true},
		{name: "parent created on the child's tick", parent: &procSample{created: 300, ok: true}, childName: "setup.exe", wantLink: true, wantWaiting: true},
		{name: "reused parent PID", parent: &procSample{created: 400, ok: true}, childName: "setup.exe"},
		{name: "parent outside the job", childName: "setup.exe"},
		{name: "exited parent", parent: &procSample{exited: true}, childName: "setup.exe"},
		{name: "parent created after the snapshot", parent: &procSample{created: taken + 1, ok: true}, childName: "setup.exe"},
		{name: "console host child", parent: &procSample{created: 50, ok: true}, childName: "conhost.exe", wantLink: true},
		{name: "child without a name", parent: &procSample{created: 50, ok: true}, wantLink: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			snap := jobSnapshot{
				members:  map[uint32]bool{5: true, 10: true, 30: true},
				complete: true,
				parent:   map[uint32]uint32{5: 1, 10: 1, 20: 5, 30: 20},
				children: map[uint32][]uint32{1: {5, 10}, 5: {20}, 20: {30}},
				names:    map[uint32]string{5: "launcher.exe", 10: "dialog.exe", 20: "cmd.exe", 30: tt.childName},
				taken:    taken,
				samples: map[uint32]procSample{
					5:  {created: 10, ok: true, ioOps: 1000},
					10: {created: 200, ok: true, ioOps: 1},
					30: {created: 300, ok: true, ioOps: 100},
				},
				totalProcesses: 4,
			}
			if tt.parent != nil {
				snap.members[20] = true
				p := *tt.parent
				p.ioOps = 10
				snap.samples[20] = p
			}
			live, err := liveSamples(snap)
			if err != nil {
				t.Fatalf("liveSamples() error = %v", err)
			}
			g := jobGraph{parent: snap.parent, children: snap.children, names: snap.names, samples: live, taken: taken}
			if _, got := g.liveParent(30, 300); got != tt.wantLink {
				t.Errorf("liveParent(30) live = %v, want %v", got, tt.wantLink)
			}
			ops, _, err := subtreeIO(10, snap.members, snap.complete, snap.parent, snap.children, snap.taken, func(pid uint32) procSample { return snap.samples[pid] })
			if err != nil {
				t.Fatalf("subtreeIO() error = %v", err)
			}
			// subtreeIO counts the child's 100 operations next to the owner's
			// one only when it sees the child as orphaned.
			wantOps := uint64(101)
			if tt.wantLink {
				wantOps = 1
			}
			if ops != wantOps {
				t.Errorf("subtreeIO() = %d ops, want %d (live link = %v)", ops, wantOps, tt.wantLink)
			}
			var tr workTracker
			tr.observe(snap, nil, 0)
			obs := tr.observe(snap, nil, 0)
			if obs.active || obs.failed {
				t.Fatalf("observe() of an unchanged job = %+v, want an idle sample", obs)
			}
			if got := strings.Contains(obs.parents, "cmd.exe 20"); got != tt.wantWaiting {
				t.Errorf("observe() waiting parents = %q, want process 20 waiting = %v", obs.parents, tt.wantWaiting)
			}
		})
	}
}
