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

import "strings"

// This file has no build tag, unlike the Windows code that fills these types,
// so that the code reading them is tested on every OS.

// jobSnapshot is what one gather reads about a command's Job Object: the
// listed members and whether that list is complete, the parent and child
// links and image names of every process in one Toolhelp snapshot, the time
// right after that snapshot, a sample of every listed member, the number of
// processes ever started in the job, and the CPU time and I/O count of the
// Windows Installer and servicing processes.
type jobSnapshot struct {
	members        map[uint32]bool
	complete       bool
	parent         map[uint32]uint32
	children       map[uint32][]uint32
	names          map[uint32]string
	taken          uint64
	samples        map[uint32]procSample
	totalProcesses uint64
	serviceCPU     uint64
	serviceIO      uint64
}

// jobGraph answers parent and child questions about the live members of a
// job. samples holds only members that are running and whose times could be
// read, parent and children come from the Toolhelp snapshot taken at taken,
// and names maps PIDs to Toolhelp image names. A link from a child to its
// parent is live only when the parent is in samples, was not created after
// taken, and was created no later than the child. Equal creation times are
// allowed because Windows records them in clock ticks, and a stale parent PID
// that a newer process reused is never followed.
type jobGraph struct {
	parent   map[uint32]uint32
	children map[uint32][]uint32
	names    map[uint32]string
	samples  map[uint32]procSample
	taken    uint64
}

// liveParent returns the parent of pid, a process created at created, if the
// link to it is live.
func (g jobGraph) liveParent(pid uint32, created uint64) (uint32, bool) {
	ppid, ok := g.parent[pid]
	if !ok {
		return 0, false
	}
	ps, ok := g.samples[ppid]
	if !ok || ps.created > g.taken || ps.created > created {
		return 0, false
	}
	return ppid, true
}

// hasLiveChild reports whether pid has a child in samples, created no later
// than taken, whose link to pid is live and whose image name exclude does not
// reject.
func (g jobGraph) hasLiveChild(pid uint32, exclude func(name string) bool) bool {
	for _, c := range g.children[pid] {
		cs, ok := g.samples[c]
		if !ok || cs.created > g.taken || exclude(g.names[c]) {
			continue
		}
		if p, ok := g.liveParent(c, cs.created); ok && p == pid {
			return true
		}
	}
	return false
}

// notWaitedChild reports whether a child with the Toolhelp image name name
// must not make its parent count as a parent waiting for it: a console host,
// which serves its parent's console rather than doing work the parent waits
// for, or a process whose name is unknown, so that a missing name leads to
// fewer warnings rather than more.
func notWaitedChild(name string) bool {
	return name == "" || strings.EqualFold(name, "conhost.exe")
}
