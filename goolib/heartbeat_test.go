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
	"io"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// hbProc is a readable process in a job built by hbJob, with its CPU time in
// milliseconds.
type hbProc struct {
	pid, ppid       uint32
	name            string
	created         uint64
	cpuMs, ops, bys uint64
}

// proc returns a process pid with the image name name, started by ppid at
// created, that has used cpuMs milliseconds of CPU time and done ops I/O
// operations transferring bys bytes.
func proc(pid, ppid uint32, name string, created, cpuMs, ops, bys uint64) hbProc {
	return hbProc{pid: pid, ppid: ppid, name: name, created: created, cpuMs: cpuMs, ops: ops, bys: bys}
}

// hbJob returns a complete snapshot, taken at taken, of a job whose members
// are procs.
func hbJob(taken uint64, procs ...hbProc) jobSnapshot {
	j := jobSnapshot{
		members:        map[uint32]bool{},
		complete:       true,
		parent:         map[uint32]uint32{},
		children:       map[uint32][]uint32{},
		names:          map[uint32]string{},
		taken:          taken,
		samples:        map[uint32]procSample{},
		totalProcesses: uint64(len(procs)),
	}
	for _, p := range procs {
		j.members[p.pid] = true
		j.parent[p.pid] = p.ppid
		j.children[p.ppid] = append(j.children[p.ppid], p.pid)
		j.names[p.pid] = p.name
		j.samples[p.pid] = procSample{created: p.created, cpu: p.cpuMs * 10000, ioOps: p.ops, ioBytes: p.bys, ok: true}
	}
	return j
}

// withUnreadable returns j with a running member pid, created at created,
// whose times cannot be read.
func withUnreadable(j jobSnapshot, pid uint32, created uint64) jobSnapshot {
	j.members[pid] = true
	j.samples[pid] = procSample{created: created, readErr: errors.New("access denied")}
	return j
}

// withExited returns j with a member pid, created at created, that exited.
func withExited(j jobSnapshot, pid uint32, created uint64) jobSnapshot {
	j.members[pid] = true
	j.samples[pid] = procSample{created: created, exited: true}
	return j
}

// beatLine returns the process part of a heartbeat for a 15-minute period in
// which the job had count, naming items.
func beatLine(count string, items ...string) string {
	return fmt.Sprintf("; %s in its job, most active in the last 15m0s: %s", count, strings.Join(items, ", "))
}

func TestPeriodReport(t *testing.T) {
	cmd := func(cpuMs, ops, bys uint64) hbProc { return proc(1200, 4, "cmd.exe", 100, cpuMs, ops, bys) }
	setup := func(cpuMs, ops, bys uint64) hbProc { return proc(1300, 1200, "setup.exe", 200, cpuMs, ops, bys) }
	for _, tt := range []struct {
		name string
		// run observes snapshots with tr and returns what each heartbeat
		// that it asserts returned.
		run  func(tr *workTracker) []string
		want []string
	}{
		{
			// The first period starts with the command, so it counts each
			// process's work since it was created.
			name: "first period counts from creation and later ones from their start",
			run: func(tr *workTracker) []string {
				tr.observe(hbJob(1000, cmd(1, 10, 0), setup(2, 20, 2048)), nil, 0)
				tr.observe(hbJob(2000, cmd(2, 15, 0), setup(5, 50, 4096)), nil, 0)
				first := tr.period.report(15 * time.Minute)
				tr.observe(hbJob(3000, cmd(3, 18, 0), setup(9, 80, 6144)), nil, 0)
				return []string{first, tr.period.report(15 * time.Minute)}
			},
			want: []string{
				beatLine("2 processes", "setup.exe 1300 (5ms CPU, 50 I/O operations, 4.0 KiB)", "cmd.exe 1200 (parent; 2ms CPU, 15 I/O operations, 0 B)"),
				beatLine("2 processes", "setup.exe 1300 (4ms CPU, 30 I/O operations, 2.0 KiB)", "cmd.exe 1200 (parent; 1ms CPU, 3 I/O operations, 0 B)"),
			},
		},
		{
			name: "process started in the period counts from zero",
			run: func(tr *workTracker) []string {
				tr.observe(hbJob(1000, cmd(1, 10, 0)), nil, 0)
				first := tr.period.report(15 * time.Minute)
				tr.observe(hbJob(2000, cmd(1, 10, 0), proc(1300, 1200, "setup.exe", 1500, 3, 7, 100)), nil, 0)
				return []string{first, tr.period.report(15 * time.Minute)}
			},
			want: []string{
				beatLine("1 process", "cmd.exe 1200 (1ms CPU, 10 I/O operations, 0 B)"),
				beatLine("2 processes", "setup.exe 1300 (3ms CPU, 7 I/O operations, 100 B)", "cmd.exe 1200 (parent; 0s CPU, 0 I/O operations, 0 B)"),
			},
		},
		{
			// late.exe started before the period but could not be read
			// until then, so its earlier work is unknown.
			name: "process first seen late in the period counts from then",
			run: func(tr *workTracker) []string {
				tr.observe(withUnreadable(hbJob(1000, cmd(1, 10, 0)), 1500, 500), nil, 0)
				tr.period.report(15 * time.Minute)
				tr.observe(hbJob(2000, cmd(1, 10, 0), proc(1500, 1200, "late.exe", 500, 50, 500, 1<<20)), nil, 0)
				tr.observe(hbJob(3000, cmd(1, 10, 0), proc(1500, 1200, "late.exe", 500, 60, 600, 1<<20+1024)), nil, 0)
				return []string{tr.period.report(15 * time.Minute)}
			},
			want: []string{
				beatLine("2 processes", "late.exe 1500 (10ms CPU, 100 I/O operations, 1.0 KiB)", "cmd.exe 1200 (parent; 0s CPU, 0 I/O operations, 0 B)"),
			},
		},
		{
			name: "process that left the job is reported until the next heartbeat",
			run: func(tr *workTracker) []string {
				tr.observe(hbJob(1000, cmd(1, 10, 0), setup(2, 20, 0)), nil, 0)
				tr.observe(hbJob(2000, cmd(2, 12, 0), setup(100, 5000, 10<<20)), nil, 0)
				tr.observe(hbJob(3000, cmd(3, 14, 0)), nil, 0)
				first := tr.period.report(15 * time.Minute)
				tr.observe(hbJob(4000, cmd(4, 16, 0)), nil, 0)
				return []string{first, tr.period.report(15 * time.Minute)}
			},
			want: []string{
				beatLine("1 process", "setup.exe 1300 (100ms CPU, 5000 I/O operations, 10.0 MiB)", "cmd.exe 1200 (3ms CPU, 14 I/O operations, 0 B)"),
				beatLine("1 process", "cmd.exe 1200 (1ms CPU, 2 I/O operations, 0 B)"),
			},
		},
		{
			// The two processes tie on everything but their creation time.
			name: "reused PID counts as two processes",
			run: func(tr *workTracker) []string {
				tr.observe(hbJob(1000, cmd(1, 10, 0), setup(2, 20, 0)), nil, 0)
				tr.observe(withExited(hbJob(2000, cmd(1, 10, 0)), 1300, 200), nil, 0)
				tr.observe(hbJob(3000, cmd(1, 10, 0), proc(1300, 1200, "other.exe", 2500, 2, 20, 0)), nil, 0)
				return []string{tr.period.report(15 * time.Minute)}
			},
			want: []string{
				beatLine("2 processes", "setup.exe 1300 (2ms CPU, 20 I/O operations, 0 B)", "other.exe 1300 (2ms CPU, 20 I/O operations, 0 B)", "cmd.exe 1200 (parent; 1ms CPU, 10 I/O operations, 0 B)"),
			},
		},
		{
			// setup.exe exits right after a tick on which another member
			// cannot be read, so only that tick shows its last work.
			name: "failed ticks neither lose nor double-count work",
			run: func(tr *workTracker) []string {
				tr.observe(hbJob(1000, cmd(1, 10, 0), setup(2, 20, 0)), nil, 0)
				truncated := hbJob(2000, cmd(2, 20, 0), setup(5, 50, 0))
				truncated.complete = false
				tr.observe(truncated, nil, 0)
				tr.observe(jobSnapshot{}, errors.New("gather failed"), 0)
				tr.observe(withUnreadable(hbJob(3000, cmd(2, 25, 0), setup(7, 70, 0)), 1400, 300), nil, 0)
				tr.observe(withExited(hbJob(4000, cmd(3, 30, 0)), 1300, 200), nil, 0)
				return []string{tr.period.report(15 * time.Minute)}
			},
			want: []string{
				beatLine("1 process", "setup.exe 1300 (7ms CPU, 70 I/O operations, 0 B)", "cmd.exe 1200 (3ms CPU, 30 I/O operations, 0 B)"),
			},
		},
		{
			// A sample in which any counter went down adds nothing, and later
			// ones count from it.
			name: "counter that went down counts from its new value",
			run: func(tr *workTracker) []string {
				tr.observe(hbJob(1000, cmd(1, 10, 0), setup(6, 95, 0)), nil, 0)
				tr.period.report(15 * time.Minute)
				tr.observe(hbJob(2000, cmd(1, 10, 0), setup(4, 90, 0)), nil, 0)
				tr.observe(hbJob(3000, cmd(1, 10, 0), setup(6, 95, 0)), nil, 0)
				tr.observe(hbJob(4000, cmd(1, 10, 0), setup(9, 85, 0)), nil, 0)
				tr.observe(hbJob(5000, cmd(1, 10, 0), setup(10, 86, 0)), nil, 0)
				return []string{tr.period.report(15 * time.Minute)}
			},
			want: []string{
				beatLine("2 processes", "setup.exe 1300 (3ms CPU, 6 I/O operations, 0 B)", "cmd.exe 1200 (parent; 0s CPU, 0 I/O operations, 0 B)"),
			},
		},
		{
			name: "nothing known",
			run: func(tr *workTracker) []string {
				none := tr.period.report(15 * time.Minute)
				tr.observe(hbJob(1000, cmd(1, 10, 0)), nil, 0)
				tr.period.report(15 * time.Minute)
				truncated := hbJob(2000, cmd(2, 20, 0))
				truncated.complete = false
				tr.observe(truncated, nil, 0)
				tr.observe(jobSnapshot{}, errors.New("gather failed"), 0)
				return []string{none, tr.period.report(15 * time.Minute)}
			},
			want: []string{"", ""},
		},
		{
			// A running member that cannot be read is counted but not named.
			name: "unreadable member counts as running",
			run: func(tr *workTracker) []string {
				tr.observe(withUnreadable(hbJob(1000, cmd(1, 10, 0), setup(2, 20, 0)), 1400, 300), nil, 0)
				return []string{tr.period.report(15 * time.Minute)}
			},
			want: []string{
				beatLine("3 processes", "setup.exe 1300 (2ms CPU, 20 I/O operations, 0 B)", "cmd.exe 1200 (parent; 1ms CPU, 10 I/O operations, 0 B)"),
			},
		},
		{
			// A readable process created after the snapshot was not running
			// in it.
			name: "process created after the snapshot is not counted",
			run: func(tr *workTracker) []string {
				tr.observe(hbJob(1000, cmd(1, 10, 0), setup(2, 20, 0), proc(1400, 1200, "late.exe", 5000, 9, 90, 0)), nil, 0)
				return []string{tr.period.report(15 * time.Minute)}
			},
			want: []string{
				beatLine("2 processes", "setup.exe 1300 (2ms CPU, 20 I/O operations, 0 B)", "cmd.exe 1200 (parent; 1ms CPU, 10 I/O operations, 0 B)"),
			},
		},
		{
			name: "job without processes",
			run: func(tr *workTracker) []string {
				tr.observe(hbJob(1000), nil, 0)
				return []string{tr.period.report(15 * time.Minute)}
			},
			want: []string{"; 0 processes in its job"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.run(productionTracker()); !slices.Equal(got, tt.want) {
				t.Errorf("period.report() results = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPeriodReportOrder(t *testing.T) {
	tr := productionTracker()
	tr.observe(hbJob(1000,
		proc(1010, 4, "copy.exe", 110, 1, 100, 0),
		proc(1011, 4, "unzip.exe", 111, 2, 0, 100),
		proc(1012, 4, "reg.exe", 112, 2, 50, 50),
		proc(1013, 4, "msiexec.exe", 113, 0, 1000, 0),
		proc(1014, 4, "setup.exe", 114, 50, 0, 0),
		proc(1015, 4, "sleep.exe", 115, 0, 0, 0),
		proc(1016, 4, "", 116, 0, 1, 0),
	), nil, 0)
	// I/O operations and bytes add up, the most CPU time breaks ties, and
	// the lowest PID breaks the rest; setup.exe, which used the most CPU time
	// but did no I/O, takes the last place from unknown 1016.
	want := "; 7 processes in its job, most active in the last 15m0s: " +
		"msiexec.exe 1013 (0s CPU, 1000 I/O operations, 0 B), " +
		"unzip.exe 1011 (2ms CPU, 0 I/O operations, 100 B), " +
		"reg.exe 1012 (2ms CPU, 50 I/O operations, 50 B), " +
		"copy.exe 1010 (1ms CPU, 100 I/O operations, 0 B), " +
		"setup.exe 1014 (50ms CPU, 0 I/O operations, 0 B) and 2 more"
	if got := tr.period.report(14*time.Minute + 59600*time.Millisecond); got != want {
		t.Errorf("period.report() = %q, want %q", got, want)
	}
}

func TestPeriodReportTopCPU(t *testing.T) {
	for _, tt := range []struct {
		name string
		// cpu gives the CPU time in milliseconds of the processes a.exe to
		// f.exe, which are ranked in that order by I/O.
		cpu [6]uint64
		// want lists the indexes in cpu of the processes shown.
		want []int
	}{
		{name: "already shown", cpu: [6]uint64{1, 90, 2, 3, 4, 5}, want: []int{0, 1, 2, 3, 4}},
		// The first of the processes that tie on CPU time in the ranking
		// counts as the top one.
		{name: "tie with a shown process", cpu: [6]uint64{1, 50, 2, 3, 4, 50}, want: []int{0, 1, 2, 3, 4}},
		{name: "left out", cpu: [6]uint64{1, 2, 3, 4, 5, 90}, want: []int{0, 1, 2, 3, 5}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var procs []hbProc
			var described []string
			for i, cpu := range tt.cpu {
				p := proc(uint32(1001+i), 4, fmt.Sprintf("%c.exe", 'a'+i), 100, cpu, uint64(100*(6-i)), 0)
				procs = append(procs, p)
				described = append(described, fmt.Sprintf("%s %d (%dms CPU, %d I/O operations, 0 B)", p.name, p.pid, p.cpuMs, p.ops))
			}
			var items []string
			for _, i := range tt.want {
				items = append(items, described[i])
			}
			want := "; 6 processes in its job, most active in the last 15m0s: " + strings.Join(items, ", ") + " and 1 more"
			tr := productionTracker()
			tr.observe(hbJob(1000, procs...), nil, 0)
			if got := tr.period.report(15 * time.Minute); got != want {
				t.Errorf("period.report() = %q, want %q", got, want)
			}
		})
	}
}

func TestPeriodReportKeepsOnlyLiveProcesses(t *testing.T) {
	tr := productionTracker()
	created := uint64(1000)
	for period := range 4 {
		for tick := range 10 {
			created++
			// Each tick a new tool starts and the one before it exits.
			tool := proc(uint32(2000+10*period+tick), 1200, "tool.exe", created, 1, 1, 1)
			tr.observe(hbJob(created+1, proc(1200, 4, "cmd.exe", 100, 1, 1, 1), tool), nil, 0)
		}
		if period == 0 && len(tr.period.procs) != 11 {
			t.Errorf("processes kept in the first period = %d, want 11", len(tr.period.procs))
		}
		tr.period.report(15 * time.Minute)
		if len(tr.period.procs) != 2 {
			t.Errorf("processes kept after heartbeat %d = %d, want the 2 live ones", period+1, len(tr.period.procs))
		}
	}
}

func TestPeriodWorkDescribe(t *testing.T) {
	for _, tt := range []struct {
		w    periodWork
		pid  uint32
		want string
	}{
		{
			w:    periodWork{name: "setup.exe", sum: workCounters{cpu: 15000, ops: 3, bytes: 1536}},
			pid:  1300,
			want: "setup.exe 1300 (2ms CPU, 3 I/O operations, 1.5 KiB)",
		},
		{
			w:    periodWork{name: "cmd.exe", parent: true, sum: workCounters{cpu: 12345678}},
			pid:  1200,
			want: "cmd.exe 1200 (parent; 1.235s CPU, 0 I/O operations, 0 B)",
		},
		{
			w:    periodWork{sum: workCounters{cpu: 4999}},
			pid:  1400,
			want: "unknown 1400 (0s CPU, 0 I/O operations, 0 B)",
		},
	} {
		if got := tt.w.describe(tt.pid); got != tt.want {
			t.Errorf("%+v.describe(%d) = %q, want %q", tt.w, tt.pid, got, tt.want)
		}
	}
}

func TestFormatBytes(t *testing.T) {
	for _, tt := range []struct {
		n    uint64
		want string
	}{
		{0, "0 B"},
		{1023, "1023 B"},
		{1024, "1.0 KiB"},
		{1536, "1.5 KiB"},
		{1 << 20, "1.0 MiB"},
		{5<<20 + 1<<19, "5.5 MiB"},
		{1 << 30, "1.0 GiB"},
		{3 << 40, "3072.0 GiB"},
	} {
		if got := formatBytes(tt.n); got != tt.want {
			t.Errorf("formatBytes(%d) = %q, want %q", tt.n, got, tt.want)
		}
	}
}

func TestCountProcesses(t *testing.T) {
	for n, want := range []string{"0 processes", "1 process", "2 processes"} {
		if got := countProcesses(n); got != want {
			t.Errorf("countProcesses(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestNewWatchHeartbeatTicks(t *testing.T) {
	orig := heartbeatInterval
	t.Cleanup(func() { heartbeatInterval = orig })
	activity := func() (uint64, uint64, error) { return 0, 0, nil }
	for _, tt := range []struct {
		every time.Duration
		limit time.Duration
		want  int
	}{
		{every: 15 * time.Minute, limit: 5 * time.Minute, want: 90},
		{every: 15 * time.Minute, limit: time.Minute, want: 90},
		{every: 30 * time.Second, limit: time.Minute, want: 3},
		{every: 25 * time.Second, limit: time.Minute, want: 2},
		{every: 5 * time.Second, limit: time.Minute, want: 1},
		{every: 0, limit: time.Minute, want: 0},
		{every: -time.Minute, limit: time.Minute, want: 0},
	} {
		heartbeatInterval = tt.every
		w := newWatch(activity, nil, &byteCounter{}, tt.limit, InactivityMonitor)
		if w.heartbeatTicks != tt.want {
			t.Errorf("newWatch(limit %v) with heartbeatInterval %v: heartbeatTicks = %d, want %d", tt.limit, tt.every, w.heartbeatTicks, tt.want)
		}
	}
}

func TestHeartbeatDecision(t *testing.T) {
	w := &watch{limit: time.Minute, interval: 10 * time.Second}
	dlg := dialogObs{shown: true, title: "Setup", text: "Click OK"}
	for _, tt := range []struct {
		name           string
		timeout        time.Duration
		idle, waitIdle int
		o              observation
		want           string
	}{
		{
			name:    "active",
			timeout: 4 * time.Hour,
			o:       observation{elapsed: 25 * time.Minute},
			want:    "fake has run for 25m0s of its 4h0m0s installtimeout and is active",
		},
		{
			name: "no installtimeout",
			o:    observation{elapsed: 25 * time.Minute},
			want: "fake has run for 25m0s with no installtimeout and is active",
		},
		{
			name:    "negative installtimeout",
			timeout: -time.Second,
			o:       observation{elapsed: 25 * time.Minute},
			want:    "fake has run for 25m0s with no installtimeout and is active",
		},
		{
			name:    "elapsed time rounded",
			timeout: 4 * time.Hour,
			o:       observation{elapsed: 14*time.Minute + 59600*time.Millisecond},
			want:    "fake has run for 15m0s of its 4h0m0s installtimeout and is active",
		},
		{
			name:     "dialog before no activity",
			timeout:  4 * time.Hour,
			idle:     3,
			waitIdle: 5,
			o:        observation{elapsed: 15 * time.Minute, dlg: dlg},
			want:     `fake has run for 15m0s of its 4h0m0s installtimeout and shows "Setup" ("Click OK")`,
		},
		{
			name:     "no activity before waiting parents",
			timeout:  4 * time.Hour,
			idle:     3,
			waitIdle: 5,
			o:        observation{elapsed: 15 * time.Minute},
			want:     "fake has run for 15m0s of its 4h0m0s installtimeout and has had no activity for 30s",
		},
		{
			name:     "one tick without activity",
			timeout:  4 * time.Hour,
			idle:     1,
			waitIdle: 5,
			o:        observation{elapsed: 15 * time.Minute},
			want:     "fake has run for 15m0s of its 4h0m0s installtimeout and has had no activity for 10s",
		},
		{
			name:     "only waiting parents active",
			timeout:  4 * time.Hour,
			waitIdle: 5,
			o:        observation{elapsed: 15 * time.Minute},
			want:     "fake has run for 15m0s of its 4h0m0s installtimeout and has had no activity for 50s except parent processes waiting for their children",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := watchState{w: w, name: "fake", idle: tt.idle, wait: waitStretch{idle: tt.waitIdle}, timeout: tt.timeout}
			d := s.heartbeatDecision(tt.o)
			if got := render([]decision{d}); !slices.Equal(got, []string{"heartbeat: " + tt.want}) {
				t.Errorf("heartbeatDecision() = %q, want a heartbeat %q", got, tt.want)
			}
		})
	}
}

// runBeatTicks steps a watch with a one-minute limit and dialog grace, sampled
// every 10s and with a heartbeat every every ticks, for a command with a
// four-hour installtimeout through ticks, stopping at a kill. Tick n has run
// for n*10s. It returns each decision as "tick action: message" and fails the
// test if a kill is not the last decision of its tick.
func runBeatTicks(t *testing.T, monitor bool, every int, ticks []waitTick) []string {
	t.Helper()
	w := &watch{limit: time.Minute, interval: 10 * time.Second, grace: time.Minute, monitor: monitor, heartbeatTicks: every}
	s := watchState{w: w, name: "fake", lastCPU: 100, lastIO: 100, timeout: 4 * time.Hour}
	cpu := uint64(100)
	var got []string
	for i, tick := range ticks {
		if tick.moved {
			cpu++
		}
		o := observation{cpu: cpu, io: 100, work: tick.work, dlg: tick.dlg, unattended: tick.unattended, exited: tick.exited, elapsed: time.Duration(i+1) * w.interval}
		ds := s.step(o)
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

func TestWatchStateHeartbeat(t *testing.T) {
	beat := func(tick int, verdict string) string {
		return fmt.Sprintf("%d heartbeat: fake has run for %v of its 4h0m0s installtimeout and %s", tick, time.Duration(tick)*10*time.Second, verdict)
	}
	const (
		parentsOnly = " except parent processes waiting for their children"
		regularWarn = "6 warn: fake has had no activity for 1m0s; it would have been killed with inactivitymode enforce"
		regularKill = "6 kill: command inactive: fake was killed after 1m0s without activity"
	)
	waiting := workObs{sampled: true, parents: "cmd.exe 1200", waiting: 1}
	dialog := dialogObs{shown: true, title: "Setup"}
	for _, tt := range []struct {
		name  string
		every int
		ticks []waitTick
		// wantMonitor and wantEnforce are the decisions in each mode.
		wantMonitor, wantEnforce []string
	}{
		{
			name:        "active",
			every:       3,
			ticks:       repeatTick(9, waitTick{moved: true}),
			wantMonitor: []string{beat(3, "is active"), beat(6, "is active"), beat(9, "is active")},
			wantEnforce: []string{beat(3, "is active"), beat(6, "is active"), beat(9, "is active")},
		},
		{
			name:        "no activity",
			every:       3,
			ticks:       repeatTick(9, waitTick{}),
			wantMonitor: []string{beat(3, "has had no activity for 30s"), regularWarn, beat(6, "has had no activity for 1m0s"), beat(9, "has had no activity for 1m30s")},
			wantEnforce: []string{beat(3, "has had no activity for 30s"), beat(6, "has had no activity for 1m0s"), regularKill},
		},
		{
			name:        "no activity with heartbeats off the kill tick",
			every:       4,
			ticks:       repeatTick(9, waitTick{}),
			wantMonitor: []string{beat(4, "has had no activity for 40s"), regularWarn, beat(8, "has had no activity for 1m20s")},
			wantEnforce: []string{beat(4, "has had no activity for 40s"), regularKill},
		},
		{
			name:  "dialog",
			every: 3,
			ticks: repeatTick(9, waitTick{moved: true, dlg: dialog, unattended: true}),
			wantMonitor: []string{
				beat(3, `shows "Setup"`),
				`6 warn: fake has shown "Setup" for 1m0s with nobody to answer it; it would have been killed with inactivitymode enforce`,
				beat(6, `shows "Setup"`),
				beat(9, `shows "Setup"`),
			},
			wantEnforce: []string{
				beat(3, `shows "Setup"`),
				beat(6, `shows "Setup"`),
				`6 kill: command blocked on a dialog: fake was killed after showing a dialog for 1m0s: "Setup"`,
			},
		},
		{
			name:  "only waiting parents active",
			every: 3,
			ticks: repeatTick(9, waitTick{moved: true, work: waiting}),
			wantMonitor: []string{
				beat(3, "has had no activity for 30s"+parentsOnly),
				"6 warn: fake has had no activity for 1m0s except parent processes waiting for their children (cmd.exe 1200); it may be stuck, and inactivitymode does not act on this",
				beat(6, "has had no activity for 1m0s"+parentsOnly),
				beat(9, "has had no activity for 1m30s"+parentsOnly),
			},
			wantEnforce: []string{
				beat(3, "has had no activity for 30s"+parentsOnly),
				"6 warn: fake has had no activity for 1m0s except parent processes waiting for their children (cmd.exe 1200); it may be stuck, and inactivitymode does not act on this",
				beat(6, "has had no activity for 1m0s"+parentsOnly),
				beat(9, "has had no activity for 1m30s"+parentsOnly),
			},
		},
		{
			// A command that exited may still be draining output.
			name:        "after the command exited",
			every:       3,
			ticks:       repeatTick(9, waitTick{exited: true}),
			wantMonitor: []string{beat(3, "has had no activity for 30s"), beat(6, "has had no activity for 1m0s"), beat(9, "has had no activity for 1m30s")},
			wantEnforce: []string{beat(3, "has had no activity for 30s"), beat(6, "has had no activity for 1m0s"), beat(9, "has had no activity for 1m30s")},
		},
		{
			name:        "every tick",
			every:       1,
			ticks:       repeatTick(2, waitTick{moved: true}),
			wantMonitor: []string{beat(1, "is active"), beat(2, "is active")},
			wantEnforce: []string{beat(1, "is active"), beat(2, "is active")},
		},
		{
			name:  "no heartbeat",
			every: 0,
			ticks: repeatTick(200, waitTick{moved: true}),
		},
	} {
		for _, mode := range []struct {
			monitor bool
			want    []string
		}{{true, tt.wantMonitor}, {false, tt.wantEnforce}} {
			t.Run(fmt.Sprintf("%s/monitor=%v", tt.name, mode.monitor), func(t *testing.T) {
				if got := runBeatTicks(t, mode.monitor, tt.every, tt.ticks); !slices.Equal(got, mode.want) {
					t.Errorf("decisions = %q, want %q", got, mode.want)
				}
			})
		}
	}
}

func TestWatchStateHeartbeatElapsed(t *testing.T) {
	w := &watch{limit: time.Minute, interval: 10 * time.Second, grace: time.Minute, monitor: true, heartbeatTicks: 90}
	s := watchState{w: w, name: "fake", lastCPU: 100, lastIO: 100, timeout: 4 * time.Hour}
	var got []string
	// Ticks were dropped, so 90 of them took 25 minutes.
	for i := 1; i <= 90; i++ {
		ds := s.step(observation{cpu: uint64(100 + i), io: 100, elapsed: time.Duration(i) * 25 * time.Minute / 90})
		for _, line := range render(ds) {
			got = append(got, fmt.Sprintf("%d %s", i, line))
		}
	}
	want := []string{"90 heartbeat: fake has run for 25m0s of its 4h0m0s installtimeout and is active"}
	if !slices.Equal(got, want) {
		t.Errorf("decisions = %q, want %q", got, want)
	}
}

// beatCmd is a command supervised with fake counters, whose CPU time moves on
// every sample, and a fake job, which started at start.
type beatCmd struct {
	start  time.Time
	ticks  chan time.Time
	done   chan error
	result chan error
	// mu guards infos and killed.
	mu     sync.Mutex
	infos  []string
	killed bool
}

// superviseBeats supervises a beatCmd in monitor mode with installtimeout
// timeout and a heartbeat every heartbeat. Before tick n, or before the first
// tick for n = 0, its job is job(n).
func superviseBeats(t *testing.T, timeout, heartbeat time.Duration, job func(n int) jobSnapshot) *beatCmd {
	t.Helper()
	orig := heartbeatInterval
	t.Cleanup(func() { heartbeatInterval = orig })
	heartbeatInterval = heartbeat
	f := &beatCmd{start: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), ticks: make(chan time.Time), done: make(chan error, 1), result: make(chan error, 1)}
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
	w := newWatch(p.activity, nil, &byteCounter{}, time.Minute, InactivityMonitor)
	if w == nil {
		t.Fatal("newWatch() = nil, want a watch")
	}
	w.now = func() time.Time { return f.start }
	w.work = func() (jobSnapshot, error) { return job(samples - 1), nil }
	w.ticks = f.ticks
	w.warn = func(string, ...any) {}
	w.info = func(format string, v ...any) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.infos = append(f.infos, fmt.Sprintf(format, v...))
	}
	w.unattended = func() bool { return true }
	go func() { f.result <- supervise("fake", f.done, p, timeout, w) }()
	return f
}

// tick sends a tick at which the command has run for elapsed. The send
// completes only once supervise has handled the previous tick.
func (f *beatCmd) tick(t *testing.T, elapsed time.Duration) {
	t.Helper()
	select {
	case f.ticks <- f.start.Add(elapsed):
	case err := <-f.result:
		t.Fatalf("supervise() = %v, want it still running", err)
	case <-time.After(10 * time.Second):
		t.Fatal("supervise() blocked, want it handling ticks")
	}
}

// finish makes the command exit and returns the info messages logged.
func (f *beatCmd) finish(t *testing.T) []string {
	t.Helper()
	f.done <- nil
	select {
	case err := <-f.result:
		if err != nil {
			t.Errorf("supervise() = %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("supervise() did not return")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.killed {
		t.Error("supervise() killed the command, want only messages")
	}
	return slices.Clone(f.infos)
}

func TestSuperviseHeartbeat(t *testing.T) {
	// The command runs for 10s per tick, and setup.exe does work on every
	// tick and has exited by the fifth.
	f := superviseBeats(t, 4*time.Hour, 30*time.Second, func(n int) jobSnapshot {
		procs := []hbProc{proc(1200, 4, "cmd.exe", 100, 1, 10, 0)}
		if n < 5 {
			procs = append(procs, proc(1300, 1200, "setup.exe", 200, 2*uint64(n), 100*uint64(n), 1024*uint64(n)))
		}
		return hbJob(uint64(1000*(n+1)), procs...)
	})
	for n := 1; n <= 6; n++ {
		f.tick(t, time.Duration(n)*10*time.Second)
	}
	want := []string{
		"fake has run for 30s of its 4h0m0s installtimeout and is active; 2 processes in its job, most active in the last 30s: setup.exe 1300 (6ms CPU, 300 I/O operations, 3.0 KiB), cmd.exe 1200 (parent; 1ms CPU, 10 I/O operations, 0 B)",
		"fake has run for 1m0s of its 4h0m0s installtimeout and is active; 1 process in its job, most active in the last 30s: setup.exe 1300 (2ms CPU, 100 I/O operations, 1.0 KiB), cmd.exe 1200 (0s CPU, 0 I/O operations, 0 B)",
	}
	if got := f.finish(t); !slices.Equal(got, want) {
		t.Errorf("info messages = %q, want %q", got, want)
	}
}

func TestSuperviseHeartbeatPeriod(t *testing.T) {
	// Ticks came late, so the command has run for 25s at the first and 32s
	// at the second. The first heartbeat's period starts with supervise, and
	// the second one's with the first heartbeat.
	f := superviseBeats(t, 0, 10*time.Second, func(int) jobSnapshot {
		return hbJob(1000, proc(1200, 4, "cmd.exe", 100, 1, 10, 0))
	})
	f.tick(t, 25*time.Second)
	f.tick(t, 32*time.Second)
	want := []string{
		"fake has run for 25s with no installtimeout and is active; 1 process in its job, most active in the last 25s: cmd.exe 1200 (1ms CPU, 10 I/O operations, 0 B)",
		"fake has run for 32s with no installtimeout and is active; 1 process in its job, most active in the last 7s: cmd.exe 1200 (0s CPU, 0 I/O operations, 0 B)",
	}
	if got := f.finish(t); !slices.Equal(got, want) {
		t.Errorf("info messages = %q, want %q", got, want)
	}
}

func TestSuperviseHeartbeatBeforeKill(t *testing.T) {
	orig := heartbeatInterval
	t.Cleanup(func() { heartbeatInterval = orig })
	heartbeatInterval = 30 * time.Second
	// Without a job snapshot, a heartbeat has only the verdict.
	f := superviseFake(t, InactivityEnforce, 0)
	f.tick(t, inactiveTicks)
	if err := f.wait(t); !errors.Is(err, ErrInactive) {
		t.Errorf("supervise() = %v, want %v", err, ErrInactive)
	}
	want := []string{
		"fake has run for 30s with no installtimeout and has had no activity for 30s",
		"fake has run for 1m0s with no installtimeout and has had no activity for 1m0s",
	}
	if got := f.infoMessages(); !slices.Equal(got, want) {
		t.Errorf("info messages = %q, want %q", got, want)
	}
}

func TestDescribeLimits(t *testing.T) {
	activity := func() (uint64, uint64, error) { return 0, 0, nil }
	watchFor := func(limit time.Duration, mode string) *watch {
		return newWatch(activity, nil, &byteCounter{}, limit, mode)
	}
	for _, tt := range []struct {
		name                string
		timeout             time.Duration
		w                   *watch
		dialogs, unattended bool
		want                string
	}{
		{
			name:    "not watched",
			timeout: 4 * time.Hour,
			want:    "Running commands with installtimeout 4h0m0s; inactivity is not watched",
		},
		{
			name:    "inactivitymode off",
			timeout: 4 * time.Hour,
			w:       watchFor(5*time.Minute, InactivityOff),
			want:    "Running commands with installtimeout 4h0m0s; inactivity is not watched",
		},
		{
			name: "no installtimeout",
			want: "Running commands with no installtimeout; inactivity is not watched",
		},
		{
			name:    "negative installtimeout",
			timeout: -time.Hour,
			w:       watchFor(5*time.Minute, InactivityMonitor),
			want:    "Running commands with no installtimeout, inactivitytimeout 5m0s and inactivitymode monitor",
		},
		{
			name:       "nobody can answer dialogs",
			timeout:    4 * time.Hour,
			w:          watchFor(5*time.Minute, InactivityMonitor),
			dialogs:    true,
			unattended: true,
			want:       "Running commands with installtimeout 4h0m0s, inactivitytimeout 5m0s and inactivitymode monitor; nobody can answer their dialogs",
		},
		{
			name:    "a user can answer dialogs",
			timeout: 4 * time.Hour,
			w:       watchFor(5*time.Minute, InactivityEnforce),
			dialogs: true,
			want:    "Running commands with installtimeout 4h0m0s, inactivitytimeout 5m0s and inactivitymode enforce; a user can answer their dialogs",
		},
		{
			name:       "dialogs not detected",
			timeout:    4 * time.Hour,
			w:          watchFor(5*time.Minute, InactivityEnforce),
			unattended: true,
			want:       "Running commands with installtimeout 4h0m0s, inactivitytimeout 5m0s and inactivitymode enforce",
		},
		{
			name:    "mode typo monitors",
			timeout: 4 * time.Hour,
			w:       watchFor(5*time.Minute, "enforced"),
			want:    "Running commands with installtimeout 4h0m0s, inactivitytimeout 5m0s and inactivitymode monitor",
		},
		{
			name:    "raised limit",
			timeout: 4 * time.Hour,
			w:       watchFor(10*time.Second, InactivityEnforce),
			want:    "Running commands with installtimeout 4h0m0s, inactivitytimeout 1m0s and inactivitymode enforce",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := describeLimits(tt.timeout, tt.w, tt.dialogs, tt.unattended); got != tt.want {
				t.Errorf("describeLimits() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLimitsLog(t *testing.T) {
	var got []string
	l := limitsLog{info: func(format string, v ...any) { got = append(got, fmt.Sprintf(format, v...)) }}
	for _, line := range []string{"a", "a", "b", "b", "a", "100% %v", "100% %v"} {
		l.log(line)
	}
	if want := []string{"a", "b", "a", "100% %v"}; !slices.Equal(got, want) {
		t.Errorf("logged lines = %q, want %q", got, want)
	}
}

func TestLimitsLogConcurrent(t *testing.T) {
	var n atomic.Int32
	l := limitsLog{info: func(string, ...any) { n.Add(1) }}
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() { l.log("same") })
	}
	wg.Wait()
	if got := n.Load(); got != 1 {
		t.Errorf("concurrent calls logged the same line %d times, want 1", got)
	}
}

func TestRunLogsLimits(t *testing.T) {
	var mu sync.Mutex
	var got []string
	orig := runLimits
	t.Cleanup(func() { runLimits = orig })
	runLimits = &limitsLog{info: func(format string, v ...any) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, fmt.Sprintf(format, v...))
	}}
	origMode := InactivityMode
	t.Cleanup(func() { InactivityMode = origMode })
	notWatched := fmt.Sprintf("Running commands with installtimeout %v; inactivity is not watched", Timeout)
	want := []string{notWatched}
	if runtime.GOOS == "windows" {
		// Commands run in a job there, whose activity and dialogs are
		// watched until inactivitymode is off.
		w := newWatch(func() (uint64, uint64, error) { return 0, 0, nil }, nil, &byteCounter{}, InactivityTimeout, InactivityMode)
		want = []string{describeLimits(Timeout, w, true, isUnattended()), notWatched}
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := Run(helperCmd("true"), nil, io.Discard); err != nil {
				t.Errorf("Run(true helper) = %v, want nil", err)
			}
		})
	}
	wg.Wait()
	InactivityMode = InactivityOff
	if err := Run(helperCmd("true"), nil, io.Discard); err != nil {
		t.Errorf("Run(true helper) with inactivitymode off = %v, want nil", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(got, want) {
		t.Errorf("limits logged = %q, want %q", got, want)
	}
}
