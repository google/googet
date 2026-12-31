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
	"cmp"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/logger"
)

// heartbeatInterval is how often the watchdog logs what a long-running
// command is doing, so that a command that something outside googet kills,
// such as a supervisor with a shorter limit than installtimeout, still leaves
// a trace. Tests lower it.
var heartbeatInterval = 15 * time.Minute

// maxHeartbeatProcesses caps the processes a heartbeat names.
const maxHeartbeatProcesses = 5

// cpuDuration returns n, a CPU time in the 100ns units Windows reports it in,
// as a duration.
func cpuDuration(n uint64) time.Duration {
	return time.Duration(n) * 100
}

// periodWork is what a heartbeat reports about one process: its image name,
// whether it had a live child in the job when last seen, the work it did in
// the current heartbeat period, its counters when last seen, and whether it
// was live in the last readable snapshot.
type periodWork struct {
	name   string
	parent bool
	sum    workCounters
	last   workCounters
	live   bool
}

// periodTracker keeps what a heartbeat reports about the processes of a job
// in the current heartbeat period: the work of each process, keyed by
// workKey, the snapshot time at which the period started, the snapshot time
// of the last readable snapshot and the number of processes running in it,
// and whether any snapshot could be read in the period. It is fed even on
// ticks where a member cannot be read, which the waiting-parent check
// discards, so those ticks lose no work.
type periodTracker struct {
	procs     map[workKey]*periodWork
	start     uint64
	lastTaken uint64
	running   int
	seen      bool
}

// account adds the work that each process in live, the readable live members
// of snap, did since it was last seen to the current period, and counts the
// members of snap that are running, including those that cannot be read. A
// new process counts from zero if it was created in the period and otherwise
// from now on, and a counter that went down counts from its new value, so
// that no work is counted twice and nothing underflows.
func (p *periodTracker) account(snap jobSnapshot, live map[uint32]procSample) {
	if p.procs == nil {
		p.procs = map[workKey]*periodWork{}
	}
	for _, w := range p.procs {
		w.live = false
	}
	g := jobGraph{parent: snap.parent, children: snap.children, names: snap.names, samples: live, taken: snap.taken}
	for pid, s := range live {
		k := workKey{pid: pid, created: s.created}
		c := workCounters{cpu: s.cpu, ops: s.ioOps, bytes: s.ioBytes}
		w, ok := p.procs[k]
		switch {
		case !ok:
			w = &periodWork{}
			p.procs[k] = w
			if s.created > p.start {
				w.sum = c
			}
		case c.cpu >= w.last.cpu && c.ops >= w.last.ops && c.bytes >= w.last.bytes:
			w.sum.cpu += c.cpu - w.last.cpu
			w.sum.ops += c.ops - w.last.ops
			w.sum.bytes += c.bytes - w.last.bytes
		}
		w.name, w.parent, w.last, w.live = snap.names[pid], g.hasLiveChild(pid, notWaitedChild), c, true
	}
	running := 0
	for pid := range snap.members {
		if snap.samples[pid].runningAt(snap.taken) {
			running++
		}
	}
	p.lastTaken, p.running, p.seen = snap.taken, running, true
}

// report returns the part of a heartbeat message about the job's processes in
// the period since the last heartbeat, which lasted period, and starts a new
// period. It ranks the processes by I/O, with CPU time and then the PID
// breaking ties, and names the first maxHeartbeatProcesses of them, except
// that the process that used the most CPU time takes the last place if it
// would otherwise be left out. It returns "" if no snapshot of the job could
// be read in the period.
func (p *periodTracker) report(period time.Duration) string {
	defer p.newPeriod()
	if !p.seen {
		return ""
	}
	keys := make([]workKey, 0, len(p.procs))
	for k := range p.procs {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b workKey) int {
		wa, wb := p.procs[a].sum, p.procs[b].sum
		return cmp.Or(
			cmp.Compare(wb.ops+wb.bytes, wa.ops+wa.bytes),
			cmp.Compare(wb.cpu, wa.cpu),
			cmp.Compare(a.pid, b.pid),
			cmp.Compare(a.created, b.created),
		)
	})
	count := fmt.Sprintf("; %s in its job", countProcesses(p.running))
	if len(keys) == 0 {
		return count
	}
	// The process that used the most CPU time, the first one in the ranking
	// on a tie, moves up to the last place shown if it would be left out.
	top := 0
	for i, k := range keys {
		if p.procs[k].sum.cpu > p.procs[keys[top]].sum.cpu {
			top = i
		}
	}
	if top >= maxHeartbeatProcesses {
		k := keys[top]
		keys = slices.Insert(slices.Delete(keys, top, top+1), maxHeartbeatProcesses-1, k)
	}
	items := make([]string, len(keys))
	for i, k := range keys {
		items[i] = p.procs[k].describe(k.pid)
	}
	return fmt.Sprintf("%s, most active in the last %v: %s", count, period.Round(time.Second), capList(items, maxHeartbeatProcesses))
}

// newPeriod starts a heartbeat period: processes that were not live in the
// last readable snapshot are dropped, and the others keep only their last
// counters.
func (p *periodTracker) newPeriod() {
	for k, w := range p.procs {
		if !w.live {
			delete(p.procs, k)
			continue
		}
		w.sum = workCounters{}
	}
	p.start, p.seen = p.lastTaken, false
}

// describe returns how a heartbeat names the process pid and its work.
func (w *periodWork) describe(pid uint32) string {
	name := w.name
	if name == "" {
		name = "unknown"
	}
	role := ""
	if w.parent {
		role = "parent; "
	}
	cpu := cpuDuration(w.sum.cpu).Round(time.Millisecond)
	return fmt.Sprintf("%s %d (%s%v CPU, %d I/O operations, %s)", name, pid, role, cpu, w.sum.ops, formatBytes(w.sum.bytes))
}

// countProcesses returns n with the noun "process" in the right number.
func countProcesses(n int) string {
	if n == 1 {
		return "1 process"
	}
	return fmt.Sprintf("%d processes", n)
}

// formatBytes returns n bytes in B, KiB, MiB or GiB.
func formatBytes(n uint64) string {
	switch {
	case n < 1<<10:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	case n < 1<<30:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	}
}

// heartbeatDecision returns the heartbeat of a tick that observed o: how long
// the command has run against its installtimeout and what the watchdog makes
// of it, checking in order for a dialog, for no activity, for only waiting
// parent processes being active, and otherwise reporting activity.
func (s *watchState) heartbeatDecision(o observation) decision {
	limit := fmt.Sprintf("of its %v installtimeout", s.timeout)
	if s.timeout <= 0 {
		limit = "with no installtimeout"
	}
	var verdict string
	switch {
	case o.dlg.shown:
		verdict = "shows " + describeDialog(o.dlg.title, o.dlg.text)
	case s.idle > 0:
		verdict = fmt.Sprintf("has had no activity for %v", time.Duration(s.idle)*s.w.interval)
	case s.wait.idle > 0:
		verdict = fmt.Sprintf("has had no activity for %v except parent processes waiting for their children", time.Duration(s.wait.idle)*s.w.interval)
	default:
		verdict = "is active"
	}
	return decision{action: actHeartbeat, format: "%s has run for %v %s and %s", args: []any{s.name, o.elapsed.Round(time.Second), limit, verdict}}
}

// limitsLog logs, through info, the limits that Run applies whenever they
// differ from the ones it logged last, so that a googet run records them
// once, and again only if a caller changes them between commands.
type limitsLog struct {
	info func(format string, v ...any)
	mu   sync.Mutex
	last string
}

// runLimits logs the limits that Run applies. Tests replace it.
var runLimits = &limitsLog{info: logger.Infof}

// log logs line unless it is the line logged last.
func (l *limitsLog) log(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if line == l.last {
		return
	}
	l.last = line
	l.info("%s", line)
}

// describeLimits returns the limits line for a command run with timeout under
// the watch w, or without one if w is nil, where dialogs reports whether
// dialogs are detected and unattended whether nobody can answer them. It uses
// the values in effect: a raised inactivity limit, and monitor for any mode
// but enforce.
func describeLimits(timeout time.Duration, w *watch, dialogs, unattended bool) string {
	t := "no installtimeout"
	if timeout > 0 {
		t = fmt.Sprintf("installtimeout %v", timeout)
	}
	if w == nil {
		return fmt.Sprintf("Running commands with %s; inactivity is not watched", t)
	}
	mode := InactivityMonitor
	if !w.monitor {
		mode = InactivityEnforce
	}
	line := fmt.Sprintf("Running commands with %s, inactivitytimeout %v and inactivitymode %s", t, w.limit, mode)
	switch {
	case !dialogs:
	case unattended:
		line += "; nobody can answer their dialogs"
	default:
		line += "; a user can answer their dialogs"
	}
	return line
}
