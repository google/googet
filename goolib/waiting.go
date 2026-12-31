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
	"slices"
	"strings"
	"time"
)

// A parent process blocked waiting for a child in the job, such as a script
// in Start-Process -Wait, typically uses about 5ms of CPU time and 25 I/O
// operations that transfer no bytes per 10s. A process with a live child in
// the job counts as working only above these amounts per floorPeriod, which
// real work such as copying, downloading or extracting files exceeds.
const (
	parentCPUFloor   = 100 * time.Millisecond
	parentOpsFloor   = 200
	parentBytesFloor = 64 << 10
	// floorPeriod is the polling interval that the parent floors above, and
	// the dialog I/O floors that also apply to other processes, are set for:
	// the longest one newWatch uses. newWorkFloors scales them to others.
	floorPeriod = maxInterval
	// maxWaitingParents caps the waiting parents named in a warning.
	maxWaitingParents = 3
)

// minLeafCPU is the CPU time per polling interval that a process without a
// live child in the job must exceed to count as working. It is 0, so any CPU
// time counts, except in tests whose idle helper processes may be charged an
// occasional clock tick.
var minLeafCPU time.Duration

// workFloors are the amounts of CPU time, in 100ns units, and of I/O
// operations and transferred bytes that a process must exceed in one polling
// interval to count as working.
type workFloors struct {
	cpu, ops, bytes uint64
}

// newWorkFloors returns the floors for processes without and with a live child
// in the job at the polling interval interval.
func newWorkFloors(interval time.Duration) (leaf, parent workFloors) {
	scale := func(v uint64) uint64 { return v * uint64(interval) / uint64(floorPeriod) }
	leaf = workFloors{cpu: uint64(minLeafCPU / 100), ops: scale(dialogIOFloorOps), bytes: scale(dialogIOFloorBytes)}
	parent = workFloors{cpu: scale(uint64(parentCPUFloor / 100)), ops: scale(parentOpsFloor), bytes: scale(parentBytesFloor)}
	return leaf, parent
}

// workKey identifies a process across ticks, so that a reused PID counts as a
// new process.
type workKey struct {
	pid     uint32
	created uint64
}

// workCounters are a process's CPU time, in 100ns units, and I/O operation and
// byte counts.
type workCounters struct {
	cpu, ops, bytes uint64
}

// workObs is what a workTracker reports about one tick. sampled is false when
// no job was sampled, so the zero value leaves the tick out of the
// waiting-parent check. failed reports a tick that cannot be compared with the
// previous one: the first sample, a failed or incomplete gather, an unreadable
// member or a counter that went down; err, when non-nil, says why the gather
// could not be used. active reports whether any work counted. parents names
// up to maxWaitingParents of the processes with a live child in the job whose
// work stayed below the parent floors, and waiting counts all of them.
type workObs struct {
	sampled, failed, active bool
	parents                 string
	waiting                 int
	err                     error
}

// workTracker tells work from waiting across ticks. It keeps the counters of
// each live job member from the last good tick, keyed by workKey, and the sum
// of the counters whose smallest change always counts as work, and feeds every
// readable snapshot to period for heartbeats.
type workTracker struct {
	leaf, parent workFloors
	last         map[workKey]workCounters
	lastStrict   uint64
	valid        bool
	period       periodTracker
}

// runningAt reports whether the process sampled in s was running when the
// snapshot taken at taken was: readable and created by then, or unreadable
// and not known to have exited.
func (s procSample) runningAt(taken uint64) bool {
	if s.ok {
		return s.created <= taken
	}
	return !s.exited
}

// liveSamples returns the samples of the members of snap that are running,
// readable and were created no later than the snapshot, which is what
// jobGraph expects, and an error naming the member with the lowest PID that is
// running but cannot be read. It returns the samples of the readable members
// even then.
func liveSamples(snap jobSnapshot) (map[uint32]procSample, error) {
	pids := make([]uint32, 0, len(snap.members))
	for pid := range snap.members {
		pids = append(pids, pid)
	}
	slices.Sort(pids)
	live := make(map[uint32]procSample, len(pids))
	var err error
	for _, pid := range pids {
		s := snap.samples[pid]
		switch {
		case !s.runningAt(snap.taken):
			// The process exited, or a process started or reused the PID
			// after the snapshot.
		case !s.ok:
			if err == nil {
				err = procReadError("job", pid, s)
			}
		case s.ioErr != nil:
			if err == nil {
				err = fmt.Errorf("reading I/O counters of job process %d: %w", pid, s.ioErr)
			}
		default:
			live[pid] = s
		}
	}
	return live, err
}

// observe compares the job snapshot snap, or the error reading it, and
// output, the number of bytes the command has written so far, with the last
// good tick. Work is any of: a process starting or exiting, where a reused PID
// counts as both; a change in the number of processes ever started in the job,
// in Windows Installer or servicing CPU time or I/O, or in output; a process
// with a live child in the job doing more than the parent floors; or any other
// process doing more than the leaf floors. Each floor is compared on its own,
// and an amount equal to it is not work.
func (t *workTracker) observe(snap jobSnapshot, err error, output uint64) workObs {
	fail := func(err error) workObs {
		t.last, t.valid = nil, false
		return workObs{sampled: true, failed: true, active: true, err: err}
	}
	if err != nil {
		return fail(err)
	}
	if !snap.complete {
		return fail(errors.New("job process list was truncated"))
	}
	live, err := liveSamples(snap)
	t.period.account(snap, live)
	if err != nil {
		return fail(err)
	}
	// A process that started after the snapshot is not in live yet, but the
	// number of processes started in the job shows it.
	strict := snap.totalProcesses + snap.serviceCPU + snap.serviceIO + output
	cur := make(map[workKey]workCounters, len(live))
	for pid, s := range live {
		cur[workKey{pid: pid, created: s.created}] = workCounters{cpu: s.cpu, ops: s.ioOps, bytes: s.ioBytes}
	}
	prev, prevStrict, first := t.last, t.lastStrict, !t.valid
	t.last, t.lastStrict, t.valid = cur, strict, true
	if first {
		return workObs{sampled: true, failed: true, active: true}
	}
	// A process missing from cur that was in prev either exited or, if the
	// counts match, implies a process in cur missing from prev, which counts
	// below.
	active := strict != prevStrict || len(cur) != len(prev)
	pids := make([]uint32, 0, len(live))
	for pid := range live {
		pids = append(pids, pid)
	}
	slices.Sort(pids)
	g := jobGraph{parent: snap.parent, children: snap.children, names: snap.names, samples: live, taken: snap.taken}
	var waiting []string
	for _, pid := range pids {
		k := workKey{pid: pid, created: live[pid].created}
		c := cur[k]
		p, ok := prev[k]
		if !ok {
			active = true
			continue
		}
		if c.cpu < p.cpu || c.ops < p.ops || c.bytes < p.bytes {
			// Counters only grow, so compare again from this tick on.
			return workObs{sampled: true, failed: true, active: true}
		}
		f, isParent := t.leaf, g.hasLiveChild(pid, notWaitedChild)
		if isParent {
			f = t.parent
		}
		switch {
		case c.cpu-p.cpu > f.cpu || c.ops-p.ops > f.ops || c.bytes-p.bytes > f.bytes:
			active = true
		case isParent:
			waiting = append(waiting, fmt.Sprintf("%s %d", snap.names[pid], pid))
		}
	}
	return workObs{sampled: true, active: active, parents: capList(waiting, maxWaitingParents), waiting: len(waiting)}
}

// capList joins the first n items of items with commas and says how many
// more there are.
func capList(items []string, n int) string {
	if len(items) <= n {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(items[:n], ", "), len(items)-n)
}

// waitStretch tracks a stretch of ticks in which the only processes in the
// job that showed activity were parent processes waiting for their children:
// the number of ticks in it, whether it was warned about, and whether the
// regular inactivity check reported the same stuck period instead.
type waitStretch struct {
	idle             int
	warned, reported bool
}

// waitStep updates the waiting-parent stretch of s with the work sample of o
// and returns its decisions. kill reports whether this tick ends in a kill,
// and resumed whether the regular check logged on this tick that activity
// resumed. Once the regular check has warned or killed during a stretch, the
// stretch gets no warning of its own, and no resume message follows on ticks
// that the regular check's messages cover. When the regular check logs that
// activity resumed although only waiting parents are active, a new stretch
// starts, so that once it lasts for the limit the log ends with a warning
// rather than that resume message, even if the stretch before it was warned
// about. It never kills. Ticks without a usable sample, ticks that show a
// dialog and ticks after the command exited end a stretch without a resume
// message.
func (s *watchState) waitStep(o observation, kill, resumed bool) []decision {
	var ds []decision
	w := o.work
	if w.sampled && w.err != nil && !s.workUnreadable {
		ds = append(ds, decision{action: actWarn, format: "Cannot tell parent processes that only wait for their children from working ones in %s, so they all count as working: %v", args: []any{s.name, w.err}})
		s.workUnreadable = true
	}
	// The regular check's own messages cover this tick.
	regularCovers := kill || resumed || s.warned
	quiet := !w.sampled || w.failed || o.dlg.shown || o.exited
	if quiet || w.active || w.waiting == 0 {
		if !quiet && w.active && s.wait.warned && !regularCovers {
			ds = append(ds, decision{action: actResume, format: "%s is active again after %v in which only parent processes waiting for their children were active", args: []any{s.name, time.Duration(s.wait.idle) * s.w.interval}})
		}
		s.wait = waitStretch{}
		return ds
	}
	switch {
	case resumed:
		s.wait = waitStretch{}
	case s.warned || kill:
		s.wait.reported = true
	}
	s.wait.idle++
	if !s.wait.reported && !s.wait.warned && time.Duration(s.wait.idle)*s.w.interval >= s.w.limit {
		ds = append(ds, decision{action: actWarn, format: "%s has had no activity for %v except parent processes waiting for their children (%s); it may be stuck, and inactivitymode does not act on this", args: []any{s.name, s.w.limit, w.parents}})
		s.wait.warned = true
	}
	return ds
}
