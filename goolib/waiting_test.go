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
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNewWorkFloors(t *testing.T) {
	for _, tt := range []struct {
		name                 string
		interval, leafCPU    time.Duration
		wantLeaf, wantParent workFloors
	}{
		{
			name:       "production interval",
			interval:   10 * time.Second,
			wantLeaf:   workFloors{cpu: 0, ops: 2, bytes: 4096},
			wantParent: workFloors{cpu: 1000000, ops: 200, bytes: 65536},
		},
		{
			name:       "shorter interval",
			interval:   time.Second,
			wantLeaf:   workFloors{cpu: 0, ops: 0, bytes: 409},
			wantParent: workFloors{cpu: 100000, ops: 20, bytes: 6553},
		},
		{
			// The leaf CPU floor is an amount per interval and is not scaled.
			name:       "raised leaf CPU floor",
			interval:   2 * time.Second,
			leafCPU:    50 * time.Millisecond,
			wantLeaf:   workFloors{cpu: 500000, ops: 0, bytes: 819},
			wantParent: workFloors{cpu: 200000, ops: 40, bytes: 13107},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			orig := minLeafCPU
			t.Cleanup(func() { minLeafCPU = orig })
			minLeafCPU = tt.leafCPU
			leaf, parent := newWorkFloors(tt.interval)
			if leaf != tt.wantLeaf || parent != tt.wantParent {
				t.Errorf("newWorkFloors(%v) = %+v, %+v, want %+v, %+v", tt.interval, leaf, parent, tt.wantLeaf, tt.wantParent)
			}
		})
	}
}

func TestNewWatchWorkFloors(t *testing.T) {
	activity := func() (uint64, uint64, error) { return 0, 0, nil }
	var out byteCounter
	w := newWatch(activity, nil, &out, time.Minute, InactivityMonitor)
	if w == nil {
		t.Fatal("newWatch() = nil, want a watch")
	}
	wantLeaf, wantParent := newWorkFloors(10 * time.Second)
	if w.leafFloor != wantLeaf || w.parentFloor != wantParent {
		t.Errorf("newWatch() floors = %+v, %+v, want %+v, %+v", w.leafFloor, w.parentFloor, wantLeaf, wantParent)
	}
	out.Write([]byte("output"))
	if got := w.outputBytes(); got != 6 {
		t.Errorf("outputBytes() after writing 6 bytes = %d, want 6", got)
	}
	if got := (&watch{}).outputBytes(); got != 0 {
		t.Errorf("outputBytes() without an output counter = %d, want 0", got)
	}
}

// waitingJob returns a job in which cmd.exe 1200 started setup.exe 1300.
func waitingJob() jobSnapshot {
	return jobSnapshot{
		members:  map[uint32]bool{1200: true, 1300: true},
		complete: true,
		parent:   map[uint32]uint32{1200: 4, 1300: 1200},
		children: map[uint32][]uint32{4: {1200}, 1200: {1300}},
		names:    map[uint32]string{1200: "cmd.exe", 1300: "setup.exe"},
		taken:    10000,
		samples: map[uint32]procSample{
			1200: {created: 100, cpu: 5000, ioOps: 50, ioBytes: 1000, ok: true},
			1300: {created: 200, cpu: 7000, ioOps: 70, ioBytes: 2000, ok: true},
		},
		totalProcesses: 2,
	}
}

// cloneJob returns a copy of j whose maps can be changed without changing j.
func cloneJob(j jobSnapshot) jobSnapshot {
	j.members = maps.Clone(j.members)
	j.parent = maps.Clone(j.parent)
	j.children = maps.Clone(j.children)
	j.names = maps.Clone(j.names)
	j.samples = maps.Clone(j.samples)
	return j
}

// addWork returns change, which adds cpu, ops and bytes to the counters of
// process pid.
func addWork(pid uint32, cpu, ops, bytes uint64) func(j *jobSnapshot) {
	return func(j *jobSnapshot) {
		s := j.samples[pid]
		s.cpu += cpu
		s.ioOps += ops
		s.ioBytes += bytes
		j.samples[pid] = s
	}
}

// productionTracker returns a tracker with the floors of a 10s interval.
func productionTracker() *workTracker {
	leaf, parent := newWorkFloors(10 * time.Second)
	return &workTracker{leaf: leaf, parent: parent}
}

func TestWorkTrackerObserve(t *testing.T) {
	const parentCPU, parentOps, parentBytes = 1000000, 200, 64 << 10
	waiting := workObs{sampled: true, parents: "cmd.exe 1200", waiting: 1}
	// working is a tick with work while cmd.exe 1200 waits, and
	// activeNoWaiting one with work and no waiting parent.
	working := workObs{sampled: true, active: true, parents: "cmd.exe 1200", waiting: 1}
	activeNoWaiting := workObs{sampled: true, active: true}
	// failedSample is a tick that cannot be compared with the one before.
	failedSample := workObs{sampled: true, failed: true, active: true}
	for _, tt := range []struct {
		name   string
		change func(j *jobSnapshot)
		output uint64
		err    error
		want   workObs
		// wantErr is a substring of the error the sample reports, if any.
		wantErr string
	}{
		{name: "unchanged", change: func(*jobSnapshot) {}, want: waiting},
		{name: "parent CPU at the floor", change: addWork(1200, parentCPU, 0, 0), want: waiting},
		{name: "parent CPU above the floor", change: addWork(1200, parentCPU+1, 0, 0), want: activeNoWaiting},
		{name: "parent operations at the floor", change: addWork(1200, 0, parentOps, 0), want: waiting},
		{name: "parent operations above the floor", change: addWork(1200, 0, parentOps+1, 0), want: activeNoWaiting},
		{name: "parent bytes at the floor", change: addWork(1200, 0, 0, parentBytes), want: waiting},
		{name: "parent bytes above the floor", change: addWork(1200, 0, 0, parentBytes+1), want: activeNoWaiting},
		{name: "parent at every floor", change: addWork(1200, parentCPU, parentOps, parentBytes), want: waiting},
		{name: "child CPU", change: addWork(1300, 1, 0, 0), want: working},
		{name: "child operations at the floor", change: addWork(1300, 0, 2, 0), want: waiting},
		{name: "child operations above the floor", change: addWork(1300, 0, 3, 0), want: working},
		{name: "child bytes at the floor", change: addWork(1300, 0, 0, 4096), want: waiting},
		{name: "child bytes above the floor", change: addWork(1300, 0, 0, 4097), want: working},
		{name: "process started in the job", change: func(j *jobSnapshot) { j.totalProcesses++ }, want: working},
		{name: "service activity", change: func(j *jobSnapshot) { j.serviceIO++ }, want: working},
		{name: "service CPU time", change: func(j *jobSnapshot) { j.serviceCPU++ }, want: working},
		{name: "output", change: func(*jobSnapshot) {}, output: 1, want: working},
		{
			name:   "child exited",
			change: func(j *jobSnapshot) { j.samples[1300] = procSample{exited: true} },
			want:   activeNoWaiting,
		},
		{
			name:   "child left the job list",
			change: func(j *jobSnapshot) { delete(j.members, 1300) },
			want:   activeNoWaiting,
		},
		{
			name: "new member",
			change: func(j *jobSnapshot) {
				j.members[1400] = true
				j.parent[1400] = 1200
				j.children[1200] = []uint32{1300, 1400}
				j.names[1400] = "tool.exe"
				j.samples[1400] = procSample{created: 500, ok: true}
			},
			want: working,
		},
		{
			// The child exited and a new process reused its PID.
			name: "reused PID",
			change: func(j *jobSnapshot) {
				s := j.samples[1300]
				s.created = 300
				j.samples[1300] = s
			},
			want: working,
		},
		{
			name: "member created after the snapshot",
			change: func(j *jobSnapshot) {
				s := j.samples[1300]
				s.created = j.taken + 1
				j.samples[1300] = s
			},
			want: activeNoWaiting,
		},
		{
			name: "unreadable child image",
			change: func(j *jobSnapshot) {
				s := j.samples[1300]
				s.image, s.imageErr = "", errors.New("access denied")
				j.samples[1300] = s
			},
			want: waiting,
		},
		{
			name: "counter went down",
			change: func(j *jobSnapshot) {
				s := j.samples[1300]
				s.ioOps--
				j.samples[1300] = s
			},
			want: failedSample,
		},
		{
			name:    "truncated job list",
			change:  func(j *jobSnapshot) { j.complete = false },
			want:    failedSample,
			wantErr: "job process list was truncated",
		},
		{
			name:    "unreadable member",
			change:  func(j *jobSnapshot) { j.samples[1300] = procSample{readErr: errors.New("access denied")} },
			want:    failedSample,
			wantErr: "reading job process 1300: access denied",
		},
		{
			name:    "unreadable member without an error",
			change:  func(j *jobSnapshot) { j.samples[1300] = procSample{} },
			want:    failedSample,
			wantErr: "cannot read job process 1300",
		},
		{
			name:    "member without a sample",
			change:  func(j *jobSnapshot) { delete(j.samples, 1300) },
			want:    failedSample,
			wantErr: "cannot read job process 1300",
		},
		{
			name: "unreadable member I/O counters",
			change: func(j *jobSnapshot) {
				s := j.samples[1300]
				s.ioErr = errors.New("access denied")
				j.samples[1300] = s
			},
			want:    failedSample,
			wantErr: "reading I/O counters of job process 1300: access denied",
		},
		{
			name:    "gather error",
			change:  func(*jobSnapshot) {},
			err:     errors.New("listing job processes: access denied"),
			want:    failedSample,
			wantErr: "listing job processes: access denied",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tr := productionTracker()
			base := waitingJob()
			if first := tr.observe(base, nil, 10); !first.failed || !first.active || first.err != nil {
				t.Fatalf("first observe() = %+v, want a failed, active sample without an error", first)
			}
			next := cloneJob(base)
			tt.change(&next)
			got := tr.observe(next, tt.err, 10+tt.output)
			gotErr := got.err
			got.err = nil
			if got != tt.want {
				t.Errorf("observe() = %+v, want %+v", got, tt.want)
			}
			switch {
			case tt.wantErr == "" && gotErr != nil:
				t.Errorf("observe() error = %v, want nil", gotErr)
			case tt.wantErr != "" && (gotErr == nil || !strings.Contains(gotErr.Error(), tt.wantErr)):
				t.Errorf("observe() error = %v, want one containing %q", gotErr, tt.wantErr)
			}
		})
	}
}

func TestWorkTrackerNoWaitingParent(t *testing.T) {
	consoleHost := waitingJob()
	consoleHost.names[1300] = "conhost.exe"
	for _, tt := range []struct {
		name string
		job  jobSnapshot
	}{
		{
			name: "single process",
			job: jobSnapshot{
				members:        map[uint32]bool{1200: true},
				complete:       true,
				parent:         map[uint32]uint32{1200: 4},
				children:       map[uint32][]uint32{4: {1200}},
				names:          map[uint32]string{1200: "setup.exe"},
				taken:          10000,
				samples:        map[uint32]procSample{1200: {created: 100, ok: true}},
				totalProcesses: 1,
			},
		},
		{
			// A console host does not make its parent a waiting one.
			name: "console host child",
			job:  consoleHost,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Each tick, process 1200 does housekeeping I/O at the leaf floors.
			tr := productionTracker()
			tr.observe(tt.job, nil, 0)
			for i := range 10 {
				next := cloneJob(tt.job)
				addWork(1200, 0, uint64(2*(i+1)), uint64(4096*(i+1)))(&next)
				if got, want := tr.observe(next, nil, 0), (workObs{sampled: true}); got != want {
					t.Fatalf("observe() on tick %d = %+v, want %+v", i+1, got, want)
				}
			}
		})
	}
}

func TestWorkTrackerResumesAfterFailure(t *testing.T) {
	waiting := workObs{sampled: true, parents: "cmd.exe 1200", waiting: 1}
	truncated := waitingJob()
	truncated.complete = false
	lower := waitingJob()
	s := lower.samples[1300]
	s.cpu--
	lower.samples[1300] = s
	for _, tt := range []struct {
		name string
		// fail is the snapshot or error that cannot be compared, and next the
		// unchanged snapshot of the ticks after it.
		fail    jobSnapshot
		failErr error
		next    jobSnapshot
		// wantNext is what the first tick after fail reports: a first sample
		// if the baseline was dropped, or a comparison with fail if not.
		wantNext workObs
	}{
		{name: "truncated job list", fail: truncated, next: waitingJob(), wantNext: workObs{sampled: true, failed: true, active: true}},
		{name: "gather error", failErr: errors.New("access denied"), next: waitingJob(), wantNext: workObs{sampled: true, failed: true, active: true}},
		{name: "counter went down", fail: lower, next: lower, wantNext: waiting},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tr := productionTracker()
			tr.observe(waitingJob(), nil, 0)
			if got := tr.observe(tt.fail, tt.failErr, 0); !got.failed || !got.active {
				t.Fatalf("observe() of a tick that cannot be compared = %+v, want a failed, active sample", got)
			}
			if got := tr.observe(tt.next, nil, 0); got != tt.wantNext {
				t.Errorf("observe() on the next tick = %+v, want %+v", got, tt.wantNext)
			}
			if got := tr.observe(tt.next, nil, 0); got != waiting {
				t.Errorf("observe() on the tick after that = %+v, want %+v", got, waiting)
			}
		})
	}
}

func TestWorkTrackerStartAfterSnapshot(t *testing.T) {
	// tool.exe 1400 starts after the Toolhelp snapshot of one tick, so only
	// the next one can tell its parent, and it counts as starting then.
	tr := productionTracker()
	tr.observe(waitingJob(), nil, 0)
	late := cloneJob(waitingJob())
	late.members[1400] = true
	late.samples[1400] = procSample{created: late.taken + 1, ok: true}
	late.totalProcesses++
	if got, want := tr.observe(late, nil, 0), (workObs{sampled: true, active: true, parents: "cmd.exe 1200", waiting: 1}); got != want {
		t.Errorf("observe() with a process started after the snapshot = %+v, want %+v", got, want)
	}
	next := cloneJob(late)
	next.taken = late.taken + 10
	next.parent[1400] = 1200
	next.children[1200] = []uint32{1300, 1400}
	next.names[1400] = "tool.exe"
	if got, want := tr.observe(next, nil, 0), (workObs{sampled: true, active: true, parents: "cmd.exe 1200", waiting: 1}); got != want {
		t.Errorf("observe() on the next tick = %+v, want %+v", got, want)
	}
	if got, want := tr.observe(next, nil, 0), (workObs{sampled: true, parents: "cmd.exe 1200", waiting: 1}); got != want {
		t.Errorf("observe() on the tick after that = %+v, want %+v", got, want)
	}
}

func TestWorkTrackerRaisedLeafCPUFloor(t *testing.T) {
	orig := minLeafCPU
	t.Cleanup(func() { minLeafCPU = orig })
	minLeafCPU = 50 * time.Millisecond
	leaf, parent := newWorkFloors(10 * time.Second)
	for _, tt := range []struct {
		name string
		cpu  uint64
		want workObs
	}{
		{name: "at the floor", cpu: 500000, want: workObs{sampled: true, parents: "cmd.exe 1200", waiting: 1}},
		{name: "above the floor", cpu: 500001, want: workObs{sampled: true, active: true, parents: "cmd.exe 1200", waiting: 1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tr := &workTracker{leaf: leaf, parent: parent}
			tr.observe(waitingJob(), nil, 0)
			next := cloneJob(waitingJob())
			addWork(1300, tt.cpu, 0, 0)(&next)
			if got := tr.observe(next, nil, 0); got != tt.want {
				t.Errorf("observe() with %d of child CPU = %+v, want %+v", tt.cpu, got, tt.want)
			}
		})
	}
}

func TestWorkTrackerKeepsOnlyLiveMembers(t *testing.T) {
	// Each tick, cmd.exe 1200 starts a new child and the previous one exits.
	tr := productionTracker()
	job := waitingJob()
	tr.observe(job, nil, 0)
	prev := uint32(1300)
	for i := range 200 {
		next := cloneJob(job)
		pid := uint32(2000 + i)
		delete(next.members, prev)
		delete(next.samples, prev)
		prev = pid
		next.members[pid] = true
		next.parent[pid] = 1200
		next.children[1200] = []uint32{pid}
		next.names[pid] = "tool.exe"
		next.samples[pid] = procSample{created: uint64(300 + i), ok: true}
		next.totalProcesses = uint64(3 + i)
		job = next
		if got := tr.observe(job, nil, 0); !got.active || got.failed {
			t.Fatalf("observe() on tick %d = %+v, want an active sample", i+1, got)
		}
		if len(tr.last) != 2 {
			t.Fatalf("tracker holds %d processes after tick %d, want the 2 live ones", len(tr.last), i+1)
		}
	}
}

func TestWorkTrackerCapsWaitingParents(t *testing.T) {
	// Five wrappers each wait for their own child.
	job := jobSnapshot{
		members:  map[uint32]bool{},
		complete: true,
		parent:   map[uint32]uint32{},
		children: map[uint32][]uint32{},
		names:    map[uint32]string{},
		taken:    10000,
		samples:  map[uint32]procSample{},
	}
	for i := range uint32(5) {
		p, c := 1201+i, 1301+i
		job.members[p], job.members[c] = true, true
		job.parent[c] = p
		job.children[p] = []uint32{c}
		job.names[p], job.names[c] = "cmd.exe", "setup.exe"
		job.samples[p] = procSample{created: 100, ok: true}
		job.samples[c] = procSample{created: 200, ok: true}
	}
	tr := productionTracker()
	tr.observe(job, nil, 0)
	want := workObs{sampled: true, parents: "cmd.exe 1201, cmd.exe 1202, cmd.exe 1203 and 2 more", waiting: 5}
	if got := tr.observe(job, nil, 0); got != want {
		t.Errorf("observe() = %+v, want %+v", got, want)
	}
}

func TestCapList(t *testing.T) {
	for _, tt := range []struct {
		items []string
		want  string
	}{
		{nil, ""},
		{[]string{"a 1"}, "a 1"},
		{[]string{"a 1", "b 2", "c 3"}, "a 1, b 2, c 3"},
		{[]string{"a 1", "b 2", "c 3", "d 4"}, "a 1, b 2, c 3 and 1 more"},
	} {
		if got := capList(tt.items, 3); got != tt.want {
			t.Errorf("capList(%q, 3) = %q, want %q", tt.items, got, tt.want)
		}
	}
}

// waitTick describes one tick of TestWatchStateWaitStep: whether the job-wide
// counters moved, the work sample, and any dialog or exit.
type waitTick struct {
	moved      bool
	work       workObs
	dlg        dialogObs
	unattended bool
	exited     bool
}

// repeatTick returns n copies of tick.
func repeatTick(n int, tick waitTick) []waitTick {
	return slices.Repeat([]waitTick{tick}, n)
}

// runWaitTicks steps a watch with a one-minute limit, sampled every 10s, and
// a one-minute dialog grace through ticks, stopping at a kill, and returns
// each decision as "tick action: message". It fails the test if a kill is not
// the last decision of its tick.
func runWaitTicks(t *testing.T, monitor bool, ticks []waitTick) []string {
	t.Helper()
	w := &watch{limit: time.Minute, interval: 10 * time.Second, grace: time.Minute, monitor: monitor}
	s := watchState{w: w, name: "fake", lastCPU: 100, lastIO: 100}
	cpu := uint64(100)
	var got []string
	for i, tick := range ticks {
		if tick.moved {
			cpu++
		}
		ds := s.step(observation{cpu: cpu, io: 100, work: tick.work, dlg: tick.dlg, unattended: tick.unattended, exited: tick.exited})
		for _, line := range render(ds) {
			got = append(got, fmt.Sprintf("%d %s", i+1, line))
		}
		if k := slices.IndexFunc(ds, func(d decision) bool { return d.action == actKill }); k >= 0 {
			if k != len(ds)-1 {
				t.Errorf("tick %d decisions = %q, want the kill last", i+1, render(ds))
			}
			break
		}
	}
	return got
}

func TestWatchStateWaitStep(t *testing.T) {
	const (
		waitWarn    = "warn: fake has had no activity for 1m0s except parent processes waiting for their children (cmd.exe 1200); it may be stuck, and inactivitymode does not act on this"
		regularWarn = "warn: fake has had no activity for 1m0s; it would have been killed with inactivitymode enforce"
		regularKill = "kill: command inactive: fake was killed after 1m0s without activity"
		cannotTell  = "warn: Cannot tell parent processes that only wait for their children from working ones in fake, so they all count as working: job process list was truncated"
	)
	waiting := workObs{sampled: true, parents: "cmd.exe 1200", waiting: 1}
	working := workObs{sampled: true, active: true, parents: "cmd.exe 1200", waiting: 1}
	truncated := workObs{sampled: true, failed: true, active: true, err: errors.New("job process list was truncated")}
	firstSample := workObs{sampled: true, failed: true, active: true}
	parentless := workObs{sampled: true}
	unattendedDialog := dialogObs{shown: true, title: "Setup"}
	// pollingParents is a tick in which only the waiting parent moved the
	// job-wide counters, and stuckJob one in which nothing moved them.
	pollingParents := waitTick{moved: true, work: waiting}
	stuckJob := waitTick{work: waiting}
	for _, tt := range []struct {
		name  string
		ticks []waitTick
		// wantMonitor and wantEnforce are the decisions in each mode.
		wantMonitor, wantEnforce []string
	}{
		{
			name:        "only waiting parents active",
			ticks:       repeatTick(30, pollingParents),
			wantMonitor: []string{"6 " + waitWarn},
			wantEnforce: []string{"6 " + waitWarn},
		},
		{
			name:        "both checks reach the limit on the same tick",
			ticks:       repeatTick(12, stuckJob),
			wantMonitor: []string{"6 " + regularWarn},
			wantEnforce: []string{"6 " + regularKill},
		},
		{
			// The regular check's resume starts a new stretch, so the period
			// in which only the parent moves the counters is warned about.
			name:        "regular check warned, then a parent moved the counters",
			ticks:       slices.Concat(repeatTick(6, stuckJob), repeatTick(20, pollingParents)),
			wantMonitor: []string{"6 " + regularWarn, "7 resume: fake is active again after 1m0s without activity", "12 " + waitWarn},
			wantEnforce: []string{"6 " + regularKill},
		},
		{
			name:        "waiting-parent check warned, then the job went idle",
			ticks:       slices.Concat(repeatTick(6, pollingParents), repeatTick(8, stuckJob)),
			wantMonitor: []string{"6 " + waitWarn, "12 " + regularWarn},
			wantEnforce: []string{"6 " + waitWarn, "12 " + regularKill},
		},
		{
			name:        "both checks warned, then work resumed",
			ticks:       slices.Concat(repeatTick(6, pollingParents), repeatTick(6, stuckJob), []waitTick{{moved: true, work: working}}),
			wantMonitor: []string{"6 " + waitWarn, "12 " + regularWarn, "13 resume: fake is active again after 1m0s without activity"},
			wantEnforce: []string{"6 " + waitWarn, "12 " + regularKill},
		},
		{
			// The regular check's resume makes the log say the command is
			// active, so a new waiting-parent stretch is warned about again.
			name:        "waiting-parent check warned, then the regular check warned and resumed",
			ticks:       slices.Concat(repeatTick(6, pollingParents), repeatTick(6, stuckJob), repeatTick(7, pollingParents)),
			wantMonitor: []string{"6 " + waitWarn, "12 " + regularWarn, "13 resume: fake is active again after 1m0s without activity", "18 " + waitWarn},
			wantEnforce: []string{"6 " + waitWarn, "12 " + regularKill},
		},
		{
			// A child exiting moves no job-wide counter but counts as work, so
			// the regular check still reaches its limit; its messages cover the
			// stuck period, without a contradicting waiting-parent resume.
			name:        "waiting-parent check warned, then a child exited on the regular limit tick",
			ticks:       slices.Concat(repeatTick(6, pollingParents), repeatTick(5, stuckJob), []waitTick{{work: working}}, []waitTick{{moved: true, work: working}}),
			wantMonitor: []string{"6 " + waitWarn, "12 " + regularWarn, "13 resume: fake is active again after 1m0s without activity"},
			wantEnforce: []string{"6 " + waitWarn, "12 " + regularKill},
		},
		{
			name:        "waiting-parent check warned, then work resumed",
			ticks:       slices.Concat(repeatTick(7, pollingParents), []waitTick{{moved: true, work: working}}, repeatTick(5, pollingParents)),
			wantMonitor: []string{"6 " + waitWarn, "8 resume: fake is active again after 1m10s in which only parent processes waiting for their children were active"},
			wantEnforce: []string{"6 " + waitWarn, "8 resume: fake is active again after 1m10s in which only parent processes waiting for their children were active"},
		},
		{
			// The first failure is logged once; neither failure logs a resume.
			name:        "failed sample after a warning",
			ticks:       slices.Concat(repeatTick(7, pollingParents), []waitTick{{moved: true, work: truncated}}, repeatTick(6, pollingParents), []waitTick{{moved: true, work: truncated}}),
			wantMonitor: []string{"6 " + waitWarn, "8 " + cannotTell, "14 " + waitWarn},
			wantEnforce: []string{"6 " + waitWarn, "8 " + cannotTell, "14 " + waitWarn},
		},
		{
			name:        "first sample after a warning",
			ticks:       slices.Concat(repeatTick(7, pollingParents), []waitTick{{moved: true, work: firstSample}}, repeatTick(6, pollingParents)),
			wantMonitor: []string{"6 " + waitWarn, "14 " + waitWarn},
			wantEnforce: []string{"6 " + waitWarn, "14 " + waitWarn},
		},
		{
			name:        "unsampled tick after a warning",
			ticks:       slices.Concat(repeatTick(7, pollingParents), []waitTick{{moved: true}}, repeatTick(6, pollingParents)),
			wantMonitor: []string{"6 " + waitWarn, "14 " + waitWarn},
			wantEnforce: []string{"6 " + waitWarn, "14 " + waitWarn},
		},
		{
			name:        "parentless tick after a warning",
			ticks:       slices.Concat(repeatTick(7, pollingParents), []waitTick{{moved: true, work: parentless}}, repeatTick(6, pollingParents)),
			wantMonitor: []string{"6 " + waitWarn, "14 " + waitWarn},
			wantEnforce: []string{"6 " + waitWarn, "14 " + waitWarn},
		},
		{
			name:        "unattended dialog after a warning",
			ticks:       slices.Concat(repeatTick(7, pollingParents), []waitTick{{moved: true, work: waiting, dlg: unattendedDialog, unattended: true}}, repeatTick(6, pollingParents)),
			wantMonitor: []string{"6 " + waitWarn, "14 " + waitWarn},
			wantEnforce: []string{"6 " + waitWarn, "14 " + waitWarn},
		},
		{
			name:        "answerable dialog after a warning",
			ticks:       slices.Concat(repeatTick(7, pollingParents), []waitTick{{moved: true, work: waiting, dlg: unattendedDialog}}, repeatTick(6, pollingParents)),
			wantMonitor: []string{"6 " + waitWarn, "14 " + waitWarn},
			wantEnforce: []string{"6 " + waitWarn, "14 " + waitWarn},
		},
		{
			name:        "exit after a warning",
			ticks:       slices.Concat(repeatTick(7, pollingParents), []waitTick{{moved: true, work: waiting, exited: true}}, repeatTick(6, pollingParents)),
			wantMonitor: []string{"6 " + waitWarn, "14 " + waitWarn},
			wantEnforce: []string{"6 " + waitWarn, "14 " + waitWarn},
		},
		{
			name:  "after the command exited",
			ticks: repeatTick(12, waitTick{moved: true, work: waiting, exited: true}),
		},
		{
			// The dialog's message loop moves the job's CPU time, which does
			// not count, and the dialog decisions are those without a work
			// sample.
			name:        "dialog with waiting parents",
			ticks:       repeatTick(12, waitTick{moved: true, work: waiting, dlg: unattendedDialog, unattended: true}),
			wantMonitor: []string{`6 warn: fake has shown "Setup" for 1m0s with nobody to answer it; it would have been killed with inactivitymode enforce`},
			wantEnforce: []string{`6 kill: command blocked on a dialog: fake was killed after showing a dialog for 1m0s: "Setup"`},
		},
		{
			name:  "answerable dialog with waiting parents",
			ticks: repeatTick(12, waitTick{moved: true, work: waiting, dlg: unattendedDialog}),
			wantMonitor: []string{
				`6 info: fake shows "Setup", which a user can answer`,
			},
			wantEnforce: []string{
				`6 info: fake shows "Setup", which a user can answer`,
			},
		},
		{
			name:  "no work samples",
			ticks: repeatTick(20, waitTick{moved: true}),
		},
		{
			name:  "parentless job",
			ticks: repeatTick(20, waitTick{moved: true, work: parentless}),
		},
		{
			name:        "failures logged once",
			ticks:       []waitTick{{moved: true, work: truncated}, pollingParents, {moved: true, work: truncated}},
			wantMonitor: []string{"1 " + cannotTell},
			wantEnforce: []string{"1 " + cannotTell},
		},
		{
			// The failure is logged before the dialog is acted on.
			name: "failure on a dialog's last tick",
			ticks: slices.Concat(
				repeatTick(5, waitTick{moved: true, work: waiting, dlg: unattendedDialog, unattended: true}),
				[]waitTick{{moved: true, work: truncated, dlg: unattendedDialog, unattended: true}},
			),
			wantMonitor: []string{
				`6 warn: fake has shown "Setup" for 1m0s with nobody to answer it; it would have been killed with inactivitymode enforce`,
				"6 " + cannotTell,
			},
			wantEnforce: []string{
				"6 " + cannotTell,
				`6 kill: command blocked on a dialog: fake was killed after showing a dialog for 1m0s: "Setup"`,
			},
		},
	} {
		for _, mode := range []struct {
			monitor bool
			want    []string
		}{{true, tt.wantMonitor}, {false, tt.wantEnforce}} {
			t.Run(fmt.Sprintf("%s/monitor=%v", tt.name, mode.monitor), func(t *testing.T) {
				if got := runWaitTicks(t, mode.monitor, tt.ticks); !slices.Equal(got, mode.want) {
					t.Errorf("decisions = %q, want %q", got, mode.want)
				}
			})
		}
	}
}

func TestWatchStateWaitStepState(t *testing.T) {
	w := &watch{limit: time.Minute, interval: 10 * time.Second, grace: time.Minute, monitor: true}
	s := watchState{w: w, name: "fake", lastCPU: 100, lastIO: 100}
	waiting := workObs{sampled: true, parents: "cmd.exe 1200", waiting: 1}
	for i := range 7 {
		s.step(observation{cpu: uint64(101 + i), io: 100, work: waiting})
	}
	if want := (waitStretch{idle: 7, warned: true}); s.wait != want {
		t.Errorf("stretch after 7 ticks with only waiting parents active = %+v, want %+v", s.wait, want)
	}
	s.step(observation{cpu: 108, io: 100})
	if want := (waitStretch{}); s.wait != want {
		t.Errorf("stretch after an unsampled tick = %+v, want %+v", s.wait, want)
	}
}

// waitingCmd is a command supervised with fake counters whose job has
// cmd.exe 1200 waiting for setup.exe 1300.
type waitingCmd struct {
	ticks  chan time.Time
	done   chan error
	result chan error
	out    byteCounter
	// mu guards warns and killed.
	mu     sync.Mutex
	warns  []string
	killed bool
}

// superviseWaiting supervises a waitingCmd in mode whose job-wide CPU time
// moves on every sample and whose parent does perTick I/O operations per
// tick. The command writes output on tick outputAt, if positive. Each logged
// warning is prefixed with the number of the tick that logged it.
func superviseWaiting(t *testing.T, mode string, perTick uint64, outputAt int) *waitingCmd {
	t.Helper()
	f := &waitingCmd{ticks: make(chan time.Time), done: make(chan error, 1), result: make(chan error, 1)}
	// samples counts the calls of activity: one for the baseline, then one
	// per tick. Only the supervise goroutine uses it.
	samples := 0
	p := &contained{
		kill: func() error {
			f.mu.Lock()
			f.killed = true
			f.mu.Unlock()
			f.done <- errors.New("killed")
			return nil
		},
		exited: func() bool { return false },
		activity: func() (uint64, uint64, error) {
			samples++
			return uint64(samples), 0, nil
		},
	}
	w := newWatch(p.activity, nil, &f.out, time.Minute, mode)
	if w == nil {
		t.Fatalf("newWatch(mode %q) = nil, want a watch", mode)
	}
	w.work = func() (jobSnapshot, error) {
		tick := samples - 1
		if tick == outputAt {
			f.out.Write([]byte("x"))
		}
		j := cloneJob(waitingJob())
		addWork(1200, 0, perTick*uint64(tick), 0)(&j)
		return j, nil
	}
	w.ticks = f.ticks
	w.warn = func(format string, v ...any) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.warns = append(f.warns, fmt.Sprintf("%d %s", samples-1, fmt.Sprintf(format, v...)))
	}
	w.info = func(string, ...any) {}
	w.unattended = func() bool { return true }
	go func() { f.result <- supervise("fake", f.done, p, 0, w) }()
	return f
}

// tickAndFinish sends n ticks, makes the command exit and returns the
// warnings logged and what supervise returned. Each send completes only once
// supervise has handled the previous tick.
func (f *waitingCmd) tickAndFinish(t *testing.T, n int) ([]string, error) {
	t.Helper()
	for i := range n {
		select {
		case f.ticks <- time.Time{}:
		case err := <-f.result:
			t.Fatalf("supervise() = %v after %d ticks, want it still running", err, i)
		case <-time.After(10 * time.Second):
			t.Fatalf("supervise() blocked after %d ticks, want it handling ticks", i)
		}
	}
	f.done <- nil
	var err error
	select {
	case err = <-f.result:
	case <-time.After(10 * time.Second):
		t.Fatal("supervise() did not return")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.killed {
		t.Error("supervise() killed the command, want only warnings")
	}
	return slices.Clone(f.warns), err
}

func TestSuperviseWaitingParents(t *testing.T) {
	// The baseline is sampled before the first tick, so the sixth one reaches
	// the limit, output on the thirteenth counts as work, and a new stretch
	// starts after it. Neither mode kills.
	stuck := []string{
		"6 fake has had no activity for 1m0s except parent processes waiting for their children (cmd.exe 1200); it may be stuck, and inactivitymode does not act on this",
		"13 fake is active again after 2m0s in which only parent processes waiting for their children were active",
		"19 fake has had no activity for 1m0s except parent processes waiting for their children (cmd.exe 1200); it may be stuck, and inactivitymode does not act on this",
	}
	for _, tt := range []struct {
		name string
		mode string
		// perTick is the parent's I/O operations per tick, and outputAt the
		// tick on which the command writes output.
		perTick  uint64
		outputAt int
		want     []string
	}{
		{name: "monitor", mode: InactivityMonitor, perTick: 200, outputAt: 13, want: stuck},
		{name: "enforce", mode: InactivityEnforce, perTick: 200, outputAt: 13, want: stuck},
		{
			// One I/O operation per tick above the floor of a 10s interval
			// counts as work.
			name:    "parent above the floor",
			mode:    InactivityEnforce,
			perTick: 201,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := superviseWaiting(t, tt.mode, tt.perTick, tt.outputAt)
			// The last tick sent may still be in progress when the command
			// exits, so only the first 19 are known to be handled.
			got, err := f.tickAndFinish(t, 20)
			if err != nil {
				t.Errorf("supervise() = %v, want nil", err)
			}
			if len(got) > 0 && strings.HasPrefix(got[len(got)-1], "20 ") {
				got = got[:len(got)-1]
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("warnings = %q, want %q", got, tt.want)
			}
		})
	}
}
