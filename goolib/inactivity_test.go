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
	"sync/atomic"
	"testing"
	"time"
)

// inactiveTicks is how many ticks without activity make a fake command
// inactive: newWatch samples its one-minute limit every 10s.
const inactiveTicks = 6

// fakeCmd is a command supervised with fake activity counters and clock.
type fakeCmd struct {
	ticks  chan time.Time
	done   chan error
	result chan error
	out    byteCounter
	// cpu and io are the counters of CPU time and of other activity.
	cpu, io atomic.Uint64
	// unreadable makes the activity counters fail.
	unreadable atomic.Bool
	exited     atomic.Bool
	killed     atomic.Bool
	// resumes counts the warnings that activity resumed, and resumedAfter
	// holds the idle time the last one reported. warnings counts the others.
	resumes      atomic.Int32
	resumedAfter atomic.Int64
	warnings     atomic.Int32
	// dialog makes the command show a dialog, and answerable lets someone
	// answer it.
	dialog, answerable atomic.Bool
	infos              atomic.Int32
	// probedUnattended is what supervise last told the dialog probe.
	probedUnattended atomic.Bool
}

// superviseFake starts supervising a fake command with the given inactivity
// mode and timeout.
func superviseFake(t *testing.T, mode string, timeout time.Duration) *fakeCmd {
	t.Helper()
	f := &fakeCmd{ticks: make(chan time.Time), done: make(chan error, 1), result: make(chan error, 1)}
	p := &contained{
		kill: func() error {
			f.killed.Store(true)
			f.done <- errors.New("killed")
			return nil
		},
		exited: f.exited.Load,
		activity: func() (uint64, uint64, error) {
			if f.unreadable.Load() {
				return 0, 0, errors.New("unreadable")
			}
			return f.cpu.Load(), f.io.Load(), nil
		},
		dialog: func(unattended bool) (string, bool) {
			f.probedUnattended.Store(unattended)
			return "Setup", f.dialog.Load()
		},
	}
	w := newWatch(p.activity, &f.out, time.Minute, mode)
	if w == nil {
		t.Fatalf("newWatch(mode %q) = nil, want a watch", mode)
	}
	w.ticks = f.ticks
	w.warn = func(format string, v ...any) {
		if !strings.Contains(format, "active again") {
			f.warnings.Add(1)
			return
		}
		f.resumes.Add(1)
		if d, ok := v[len(v)-1].(time.Duration); ok {
			f.resumedAfter.Store(int64(d))
		}
	}
	w.info = func(string, ...any) { f.infos.Add(1) }
	w.unattended = func() bool { return !f.answerable.Load() }
	// Non-zero starting counters make supervise's baseline sample matter.
	f.cpu.Store(42)
	f.io.Store(42)
	go func() { f.result <- supervise("fake", f.done, p, timeout, w) }()
	return f
}

// tick sends n ticks. Each send completes only once supervise has handled the
// previous tick.
func (f *fakeCmd) tick(t *testing.T, n int) {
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
}

// wait returns what supervise returned.
func (f *fakeCmd) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-f.result:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("supervise() did not return")
		return nil
	}
}

// tickUntilReturn sends up to n ticks, stopping early once supervise returns,
// and returns what supervise returned.
func (f *fakeCmd) tickUntilReturn(t *testing.T, n int) error {
	t.Helper()
	for i := range n {
		select {
		case f.ticks <- time.Time{}:
		case err := <-f.result:
			return err
		case <-time.After(10 * time.Second):
			t.Fatalf("supervise() blocked after %d ticks, want it handling ticks", i)
		}
	}
	return f.wait(t)
}

// finish makes the command exit successfully and returns what supervise
// returned.
func (f *fakeCmd) finish(t *testing.T) error {
	t.Helper()
	f.done <- nil
	return f.wait(t)
}

func TestSuperviseEnforceKillsWhenInactive(t *testing.T) {
	f := superviseFake(t, InactivityEnforce, 0)
	f.tick(t, inactiveTicks)
	if err := f.wait(t); !errors.Is(err, ErrInactive) {
		t.Errorf("supervise() = %v, want %v", err, ErrInactive)
	}
	if !f.killed.Load() {
		t.Error("supervise() killed = false for an inactive command, want true")
	}
}

func TestSuperviseActivityPreventsKill(t *testing.T) {
	for _, tt := range []struct {
		name   string
		active func(f *fakeCmd)
		// wantWarnings is 1 when the activity counter cannot be read.
		wantWarnings int32
	}{
		{"output", func(f *fakeCmd) { f.out.Write([]byte("x")) }, 0},
		{"cpu", func(f *fakeCmd) { f.cpu.Add(1) }, 0},
		{"io", func(f *fakeCmd) { f.io.Add(1) }, 0},
		{"unreadable activity", func(f *fakeCmd) { f.unreadable.Store(true) }, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := superviseFake(t, InactivityEnforce, 0)
			for range 3 {
				f.tick(t, inactiveTicks-1)
				tt.active(f)
			}
			f.tick(t, inactiveTicks-1)
			if err := f.finish(t); err != nil {
				t.Errorf("supervise() = %v, want nil", err)
			}
			if f.killed.Load() {
				t.Error("supervise() killed = true for an active command, want false")
			}
			if got := f.warnings.Load(); got != tt.wantWarnings {
				t.Errorf("supervise() warnings = %d, want %d", got, tt.wantWarnings)
			}
		})
	}
}

func TestSuperviseMonitorWarnsOncePerInactivity(t *testing.T) {
	f := superviseFake(t, InactivityMonitor, 0)
	// Activity that ends a stretch too short to warn about is not logged.
	f.tick(t, inactiveTicks-1)
	f.cpu.Add(1)
	f.tick(t, 3*inactiveTicks)
	if got := f.warnings.Load(); got != 1 {
		t.Errorf("supervise() warnings = %d after one stretch of inactivity, want 1", got)
	}
	f.io.Add(1)
	// The send of the last tick returned before supervise sampled for it, so
	// this activity races with that sample and is seen on it or on the next
	// tick. Either way the second warning comes by tick inactiveTicks+1 and has
	// been handled once inactiveTicks+2 ticks are sent.
	f.tick(t, inactiveTicks+2)
	if got := f.warnings.Load(); got != 2 {
		t.Errorf("supervise() warnings = %d after two stretches of inactivity, want 2", got)
	}
	// Only the end of the first warned stretch is logged.
	if got := f.resumes.Load(); got != 1 {
		t.Errorf("supervise() resumed warnings = %d, want 1", got)
	}
	if got := time.Duration(f.resumedAfter.Load()); got < time.Minute {
		t.Errorf("supervise() reported activity again after %v, want at least the 1m limit", got)
	}
	if err := f.finish(t); err != nil {
		t.Errorf("supervise() = %v, want nil", err)
	}
	if f.killed.Load() {
		t.Error("supervise() killed = true in monitor mode, want false")
	}
}

func TestSuperviseInactiveAfterExit(t *testing.T) {
	// The command exited but is draining output held open by a descendant.
	for _, mode := range []string{InactivityEnforce, InactivityMonitor} {
		t.Run(mode, func(t *testing.T) {
			f := superviseFake(t, mode, 0)
			f.exited.Store(true)
			f.tick(t, inactiveTicks+2)
			if err := f.finish(t); err != nil {
				t.Errorf("supervise() = %v, want nil", err)
			}
			if f.killed.Load() {
				t.Error("supervise() killed = true for a command that exited, want false")
			}
			if got := f.warnings.Load(); got != 0 {
				t.Errorf("supervise() warnings = %d for a command that exited, want 0", got)
			}
		})
	}
}

func TestSuperviseTimeoutInMonitorMode(t *testing.T) {
	// The hard timeout applies whatever the inactivity mode.
	f := superviseFake(t, InactivityMonitor, 50*time.Millisecond)
	if err := f.wait(t); !errors.Is(err, ErrTimeout) {
		t.Errorf("supervise() = %v, want %v", err, ErrTimeout)
	}
	if !f.killed.Load() {
		t.Error("supervise() killed = false after the timeout, want true")
	}
}

func TestNewWatch(t *testing.T) {
	activity := func() (uint64, uint64, error) { return 0, 0, nil }
	for _, tt := range []struct {
		name         string
		activity     func() (uint64, uint64, error)
		limit        time.Duration
		mode         string
		dialogGrace  time.Duration
		wantNil      bool
		wantLimit    time.Duration
		wantInterval time.Duration
		wantGrace    time.Duration
		wantMonitor  bool
	}{
		{name: "enforce", activity: activity, limit: 5 * time.Minute, mode: InactivityEnforce, wantLimit: 5 * time.Minute, wantGrace: 5 * time.Minute, wantInterval: 10 * time.Second},
		{name: "monitor", activity: activity, limit: 5 * time.Minute, mode: InactivityMonitor, wantLimit: 5 * time.Minute, wantGrace: 5 * time.Minute, wantInterval: 10 * time.Second, wantMonitor: true},
		{name: "unknown mode", activity: activity, limit: 5 * time.Minute, mode: "bogus", wantLimit: 5 * time.Minute, wantGrace: 5 * time.Minute, wantInterval: 10 * time.Second, wantMonitor: true},
		{name: "empty mode", activity: activity, limit: 5 * time.Minute, mode: "", wantLimit: 5 * time.Minute, wantGrace: 5 * time.Minute, wantInterval: 10 * time.Second, wantMonitor: true},
		{name: "mixed case enforce", activity: activity, limit: 5 * time.Minute, mode: "Enforce", wantLimit: 5 * time.Minute, wantGrace: 5 * time.Minute, wantInterval: 10 * time.Second, wantMonitor: true},
		{name: "short limit", activity: activity, limit: 10 * time.Second, mode: InactivityEnforce, wantLimit: time.Minute, wantGrace: time.Minute, wantInterval: 10 * time.Second},
		// Without an override, the grace follows the effective limit.
		{name: "long limit", activity: activity, limit: 10 * time.Minute, mode: InactivityEnforce, wantLimit: 10 * time.Minute, wantGrace: 10 * time.Minute, wantInterval: 10 * time.Second},
		{name: "dialogGrace override", activity: activity, limit: 10 * time.Minute, mode: InactivityEnforce, dialogGrace: 20 * time.Second, wantLimit: 10 * time.Minute, wantGrace: 20 * time.Second, wantInterval: 10 * time.Second},
		{name: "off", activity: activity, limit: 5 * time.Minute, mode: InactivityOff, wantNil: true},
		{name: "zero limit", activity: activity, limit: 0, mode: InactivityEnforce, wantNil: true},
		{name: "negative limit", activity: activity, limit: -time.Second, mode: InactivityEnforce, wantNil: true},
		{name: "no activity counter", limit: 5 * time.Minute, mode: InactivityEnforce, wantNil: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			orig := dialogGrace
			t.Cleanup(func() { dialogGrace = orig })
			dialogGrace = tt.dialogGrace
			w := newWatch(tt.activity, &byteCounter{}, tt.limit, tt.mode)
			if tt.wantNil {
				if w != nil {
					t.Errorf("newWatch() = %+v, want nil", w)
				}
				return
			}
			if w == nil {
				t.Fatal("newWatch() = nil, want a watch")
			}
			if w.limit != tt.wantLimit || w.interval != tt.wantInterval || w.grace != tt.wantGrace || w.monitor != tt.wantMonitor {
				t.Errorf("newWatch() limit, interval, grace, monitor = %v, %v, %v, %v, want %v, %v, %v, %v",
					w.limit, w.interval, w.grace, w.monitor, tt.wantLimit, tt.wantInterval, tt.wantGrace, tt.wantMonitor)
			}
		})
	}
}

func TestNewWatchIntervalFloor(t *testing.T) {
	orig := minInactivity
	t.Cleanup(func() { minInactivity = orig })
	minInactivity = 0
	for _, tt := range []struct {
		limit, wantInterval time.Duration
	}{
		{3 * time.Second, time.Second},
		{30 * time.Second, 5 * time.Second},
	} {
		w := newWatch(func() (uint64, uint64, error) { return 0, 0, nil }, &byteCounter{}, tt.limit, InactivityEnforce)
		if w == nil || w.limit != tt.limit || w.interval != tt.wantInterval {
			t.Errorf("newWatch(%v limit) = %+v, want limit %v and interval %v", tt.limit, w, tt.limit, tt.wantInterval)
		}
	}
}

func TestSuperviseRealTicker(t *testing.T) {
	origMin, origInterval := minInactivity, minInterval
	t.Cleanup(func() { minInactivity, minInterval = origMin, origInterval })
	minInactivity, minInterval = 0, 10*time.Millisecond

	done := make(chan error, 1)
	var killed atomic.Bool
	p := &contained{
		kill: func() error {
			killed.Store(true)
			done <- errors.New("killed")
			return nil
		},
		exited:   func() bool { return false },
		activity: func() (uint64, uint64, error) { return 7, 3, nil },
	}
	w := newWatch(p.activity, &byteCounter{}, 30*time.Millisecond, InactivityEnforce)
	if err := supervise("fake", done, p, time.Hour, w); !errors.Is(err, ErrInactive) {
		t.Errorf("supervise() = %v, want %v", err, ErrInactive)
	}
	if !killed.Load() {
		t.Error("supervise() killed = false, want true")
	}
}

// render returns ds as "action: message" strings.
func render(ds []decision) []string {
	var got []string
	for _, d := range ds {
		switch d.action {
		case actKill:
			got = append(got, "kill: "+d.error().Error())
		case actInfo:
			got = append(got, "info: "+fmt.Sprintf(d.format, d.args...))
		case actResume:
			got = append(got, "resume: "+fmt.Sprintf(d.format, d.args...))
		default:
			got = append(got, "warn: "+fmt.Sprintf(d.format, d.args...))
		}
	}
	return got
}

func TestWatchStateStep(t *testing.T) {
	// With a one-minute limit sampled every 10s, the sixth idle tick reaches
	// the limit.
	unreadable := errors.New("unreadable")
	for _, tt := range []struct {
		name    string
		monitor bool
		before  watchState
		obs     observation
		want    []string
		after   watchState
	}{
		{
			name:   "activity",
			before: watchState{lastCPU: 42, lastIO: 42, idle: 3},
			obs:    observation{cpu: 43, io: 43},
			after:  watchState{lastCPU: 43, lastIO: 43},
		},
		{
			name:   "idle below the limit",
			before: watchState{lastCPU: 42, lastIO: 42, idle: 4},
			obs:    observation{cpu: 42, io: 42},
			after:  watchState{lastCPU: 42, lastIO: 42, idle: 5},
		},
		{
			name:   "enforce at the limit",
			before: watchState{lastCPU: 42, lastIO: 42, idle: 5},
			obs:    observation{cpu: 42, io: 42},
			want:   []string{"kill: command inactive: fake was killed after 1m0s without activity"},
			after:  watchState{lastCPU: 42, lastIO: 42, idle: 6},
		},
		{
			// An already-exited command is neither warned about nor killed.
			name:   "enforce at the limit after exit",
			before: watchState{lastCPU: 42, lastIO: 42, idle: 5},
			obs:    observation{cpu: 42, io: 42, exited: true},
			after:  watchState{lastCPU: 42, lastIO: 42, idle: 6},
		},
		{
			name:    "monitor at the limit",
			monitor: true,
			before:  watchState{lastCPU: 42, lastIO: 42, idle: 5},
			obs:     observation{cpu: 42, io: 42},
			want:    []string{"warn: fake has had no activity for 1m0s; it would have been killed with inactivitymode enforce"},
			after:   watchState{lastCPU: 42, lastIO: 42, idle: 6, warned: true},
		},
		{
			name:    "monitor past the limit",
			monitor: true,
			before:  watchState{lastCPU: 42, lastIO: 42, idle: 6, warned: true},
			obs:     observation{cpu: 42, io: 42},
			after:   watchState{lastCPU: 42, lastIO: 42, idle: 7, warned: true},
		},
		{
			name:    "monitor at the limit after exit",
			monitor: true,
			before:  watchState{lastCPU: 42, lastIO: 42, idle: 5},
			obs:     observation{cpu: 42, io: 42, exited: true},
			after:   watchState{lastCPU: 42, lastIO: 42, idle: 6},
		},
		{
			name:    "activity after a warned stretch",
			monitor: true,
			before:  watchState{lastCPU: 42, lastIO: 42, idle: 7, warned: true},
			obs:     observation{cpu: 43, io: 43},
			want:    []string{"resume: fake is active again after 1m10s without activity"},
			after:   watchState{lastCPU: 43, lastIO: 43},
		},
		{
			name:   "first unreadable sample",
			before: watchState{lastCPU: 42, lastIO: 42, idle: 3},
			obs:    observation{err: unreadable},
			want:   []string{"warn: Cannot read the activity of fake, so it always counts as active: unreadable"},
			after:  watchState{unreadable: true},
		},
		{
			name:   "later unreadable sample",
			before: watchState{idle: 3, unreadable: true},
			obs:    observation{err: unreadable},
			after:  watchState{unreadable: true},
		},
		{
			// A failed sample ends the stretch but is not reported as activity.
			name:    "first unreadable sample after a warned stretch",
			monitor: true,
			before:  watchState{lastCPU: 42, lastIO: 42, idle: 7, warned: true},
			obs:     observation{err: unreadable},
			want:    []string{"warn: Cannot read the activity of fake, so it always counts as active: unreadable"},
			after:   watchState{unreadable: true},
		},
		{
			name:    "later unreadable sample after a warned stretch",
			monitor: true,
			before:  watchState{lastCPU: 42, lastIO: 42, idle: 7, warned: true, unreadable: true},
			obs:     observation{err: unreadable},
			after:   watchState{unreadable: true},
		},
		{
			// The dialog's message loop uses CPU time, which does not count.
			name:   "unanswerable dialog below the grace",
			before: watchState{lastCPU: 42, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 4}},
			obs:    observation{cpu: 43, io: 42, title: "Setup", dialog: true, unattended: true},
			after:  watchState{lastCPU: 43, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 5}},
		},
		{
			name:   "enforce at the dialog grace",
			before: watchState{lastCPU: 42, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 5}},
			obs:    observation{cpu: 43, io: 42, title: "Setup", dialog: true, unattended: true},
			want:   []string{`kill: command blocked on a dialog: fake was killed after showing a dialog for 1m0s: "Setup"`},
			after:  watchState{lastCPU: 43, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 6, dialogHandled: true}},
		},
		{
			name:    "monitor at the dialog grace",
			monitor: true,
			before:  watchState{lastCPU: 42, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 5}},
			obs:     observation{cpu: 43, io: 42, title: "Setup", dialog: true, unattended: true},
			want:    []string{`warn: fake has shown "Setup" for 1m0s with nobody to answer it; it would have been killed with inactivitymode enforce`},
			after:   watchState{lastCPU: 43, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 6, dialogHandled: true, dialogWarned: true, warnedTitle: "Setup"}},
		},
		{
			name:    "monitor at the dialog grace after exit",
			monitor: true,
			before:  watchState{lastCPU: 42, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 5}},
			obs:     observation{cpu: 43, io: 42, title: "Setup", dialog: true, unattended: true, exited: true},
			after:   watchState{lastCPU: 43, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 6}},
		},
		{
			// Monitor mode logs when a dialog it warned about goes away, so
			// that the logs show which ones enforce would have killed.
			name:    "warned dialog closed",
			monitor: true,
			before:  watchState{lastCPU: 42, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 8, dialogHandled: true, dialogWarned: true, warnedTitle: "Setup"}},
			obs:     observation{cpu: 43, io: 42, unattended: true},
			want:    []string{`resume: fake no longer shows "Setup" after 1m20s with nobody to answer it`},
			after:   watchState{lastCPU: 43, lastIO: 42},
		},
		{
			name:    "warned dialog with I/O",
			monitor: true,
			before:  watchState{lastCPU: 42, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 8, dialogHandled: true, dialogWarned: true, warnedTitle: "Setup"}},
			obs:     observation{cpu: 42, io: 43, title: "Setup", dialog: true, unattended: true},
			want:    []string{`resume: fake did I/O again after showing "Setup" for 1m20s with nobody to answer it`},
			after:   watchState{lastCPU: 42, lastIO: 43},
		},
		{
			// A failed sample ends the stretch but is not reported as I/O.
			name:    "warned dialog with an unreadable sample",
			monitor: true,
			before:  watchState{lastCPU: 42, lastIO: 42, unreadable: true, dialogStretch: dialogStretch{dialogSeen: 8, dialogHandled: true, dialogWarned: true, warnedTitle: "Setup"}},
			obs:     observation{err: unreadable, title: "Setup", dialog: true, unattended: true},
			after:   watchState{unreadable: true},
		},
		{
			name:    "warned dialog closed with an unreadable sample",
			monitor: true,
			before:  watchState{lastCPU: 42, lastIO: 42, unreadable: true, dialogStretch: dialogStretch{dialogSeen: 8, dialogHandled: true, dialogWarned: true, warnedTitle: "Setup"}},
			obs:     observation{err: unreadable, unattended: true},
			want:    []string{`resume: fake no longer shows "Setup" after 1m20s with nobody to answer it`},
			after:   watchState{unreadable: true},
		},
		{
			name:   "dialog with I/O",
			before: watchState{lastCPU: 42, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 6, dialogHandled: true}},
			obs:    observation{cpu: 42, io: 43, title: "Setup", dialog: true, unattended: true},
			after:  watchState{lastCPU: 42, lastIO: 43},
		},
		{
			// The error names the dialog.
			name:   "enforce at the dialog grace and the limit",
			before: watchState{lastCPU: 42, lastIO: 42, idle: 5, dialogStretch: dialogStretch{dialogSeen: 5}},
			obs:    observation{cpu: 42, io: 42, title: "Setup", dialog: true, unattended: true},
			want:   []string{`kill: command blocked on a dialog: fake was killed after showing a dialog for 1m0s: "Setup"`},
			after:  watchState{lastCPU: 42, lastIO: 42, idle: 5, dialogStretch: dialogStretch{dialogSeen: 6, dialogHandled: true}},
		},
		{
			name:    "monitor at the dialog grace and the limit",
			monitor: true,
			before:  watchState{lastCPU: 42, lastIO: 42, idle: 5, dialogStretch: dialogStretch{dialogSeen: 5}},
			obs:     observation{cpu: 42, io: 42, title: "Setup", dialog: true, unattended: true},
			want: []string{
				`warn: fake has shown "Setup" for 1m0s with nobody to answer it; it would have been killed with inactivitymode enforce`,
				"warn: fake has had no activity for 1m0s; it would have been killed with inactivitymode enforce",
			},
			after: watchState{lastCPU: 42, lastIO: 42, idle: 6, warned: true, dialogStretch: dialogStretch{dialogSeen: 6, dialogHandled: true, dialogWarned: true, warnedTitle: "Setup"}},
		},
		{
			// The dialog came too late to reach its grace before the limit.
			name:   "late dialog at the limit",
			before: watchState{lastCPU: 42, lastIO: 42, idle: 5},
			obs:    observation{cpu: 42, io: 42, title: "Setup", dialog: true, unattended: true},
			want:   []string{"kill: command inactive: fake was killed after 1m0s without activity"},
			after:  watchState{lastCPU: 42, lastIO: 42, idle: 6, dialogStretch: dialogStretch{dialogSeen: 1}},
		},
		{
			name:   "answerable dialog at the grace",
			before: watchState{lastCPU: 42, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 5, wasAnswerable: true}},
			obs:    observation{cpu: 43, io: 42, title: "Setup", dialog: true},
			want:   []string{`info: fake shows "Setup", which a user can answer`},
			after:  watchState{lastCPU: 43, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 6, dialogHandled: true, wasAnswerable: true}},
		},
		{
			// From the first tick that sees it, an answerable dialog prevents the
			// kill.
			name:   "answerable dialog at the limit",
			before: watchState{lastCPU: 42, lastIO: 42, idle: 5},
			obs:    observation{cpu: 42, io: 42, title: "Setup", dialog: true},
			want:   []string{`warn: fake has had no activity for 1m0s but shows "Setup", which a user can answer`},
			after:  watchState{lastCPU: 42, lastIO: 42, idle: 6, warned: true, dialogStretch: dialogStretch{dialogSeen: 1, wasAnswerable: true}},
		},
		{
			// Closing the dialog starts a fresh inactivity window.
			name:   "answerable dialog closed",
			before: watchState{lastCPU: 42, lastIO: 42, idle: 7, warned: true, dialogStretch: dialogStretch{dialogSeen: 8, dialogHandled: true, wasAnswerable: true}},
			obs:    observation{cpu: 42, io: 42},
			after:  watchState{lastCPU: 42, lastIO: 42, idle: 1},
		},
		{
			name:   "answerable dialog closed with activity",
			before: watchState{lastCPU: 42, lastIO: 42, idle: 7, warned: true, dialogStretch: dialogStretch{dialogSeen: 8, dialogHandled: true, wasAnswerable: true}},
			obs:    observation{cpu: 43, io: 42},
			want:   []string{"resume: fake is active again after 1m10s without activity"},
			after:  watchState{lastCPU: 43, lastIO: 42},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := &watch{limit: time.Minute, interval: 10 * time.Second, grace: time.Minute, monitor: tt.monitor}
			s := tt.before
			s.w, s.name = w, "fake"
			got := render(s.step(tt.obs))
			if !slices.Equal(got, tt.want) {
				t.Errorf("step(%+v) = %q, want %q", tt.obs, got, tt.want)
			}
			want := tt.after
			want.w, want.name = w, "fake"
			if s != want {
				t.Errorf("step(%+v) left state %+v, want %+v", tt.obs, s, want)
			}
		})
	}
}

func TestAddActivity(t *testing.T) {
	errA, errB := errors.New("a failed"), errors.New("b failed")
	counters := func(cpu, io uint64, err error) func() (uint64, uint64, error) {
		return func() (uint64, uint64, error) { return cpu, io, err }
	}
	for _, tt := range []struct {
		name            string
		a, b            func() (uint64, uint64, error)
		wantCPU, wantIO uint64
		wantErrs        []error
	}{
		{name: "sum", a: counters(1, 2, nil), b: counters(10, 20, nil), wantCPU: 11, wantIO: 22},
		{name: "a fails", a: counters(0, 0, errA), b: counters(10, 20, nil), wantCPU: 10, wantIO: 20, wantErrs: []error{errA}},
		{name: "b fails", a: counters(1, 2, nil), b: counters(0, 0, errB), wantCPU: 1, wantIO: 2, wantErrs: []error{errB}},
		{name: "both fail", a: counters(0, 0, errA), b: counters(0, 0, errB), wantErrs: []error{errA, errB}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cpu, io, err := addActivity(tt.a, tt.b)()
			if cpu != tt.wantCPU || io != tt.wantIO {
				t.Errorf("addActivity()() = %d, %d, want %d, %d", cpu, io, tt.wantCPU, tt.wantIO)
			}
			if (err != nil) != (len(tt.wantErrs) > 0) {
				t.Errorf("addActivity()() error = %v, want errors %v", err, tt.wantErrs)
			}
			for _, want := range tt.wantErrs {
				if !errors.Is(err, want) {
					t.Errorf("addActivity()() error = %v, want it to wrap %v", err, want)
				}
			}
		})
	}
}

func TestWalkServiceTree(t *testing.T) {
	// 1 (created 100) started 2 (200), which started 3 (300) and 4 (200);
	// a reused PID makes 4 the parent of 2 with equal creation times, closing
	// a cycle. 1 also appears as the stale Toolhelp parent of 7 (created 50,
	// older than 1), whose child 8 (created 600) must not be reached through 7.
	// 5 (created 100) and its child 6 (created 150) form a second tree; 9 is
	// unreadable (ok=false) so its child 10 is not reached. 11 has a service
	// name but not a service image, so neither it nor its child 12 counts
	// unless reached from a root. 13 and 18 were created after the snapshot,
	// so neither they nor child 14 count. 15 and 17 fail image lookup, so
	// neither they nor child 16 count and only one warning is logged.
	const root = `C:\Windows\System32\msiexec.exe`
	errDenied := errors.New("access denied")
	procs := map[uint32]procSample{
		1:  {created: 100, cpu: 1, io: 10, ok: true, image: root},
		2:  {created: 200, cpu: 2, io: 20, ok: true},
		3:  {created: 300, cpu: 4, io: 40, ok: true},
		4:  {created: 200, cpu: 8, io: 80, ok: true},
		5:  {created: 100, cpu: 16, io: 160, ok: true, image: root},
		6:  {created: 150, cpu: 32, io: 320, ok: true},
		7:  {created: 50, cpu: 64, io: 640, ok: true, image: root},
		8:  {created: 600, cpu: 128, io: 1280, ok: true},
		9:  {ok: false, image: root},
		10: {created: 500, cpu: 256, io: 2560, ok: true},
		11: {created: 100, cpu: 512, io: 5120, ok: true, image: `C:\Temp\msiexec.exe`},
		12: {created: 200, cpu: 1024, io: 10240, ok: true},
		13: {created: 2000, cpu: 2048, io: 20480, ok: true, image: root},
		14: {created: 2100, cpu: 4096, io: 40960, ok: true},
		15: {ok: false, imageErr: errDenied},
		16: {created: 200, cpu: 8192, io: 81920, ok: true},
		17: {created: 100, cpu: 16384, io: 163840, ok: true, imageErr: errDenied},
		18: {created: 2000, ok: true, imageErr: errDenied},
	}
	children := map[uint32][]uint32{
		1:  {2, 7},
		2:  {3, 4},
		4:  {2},
		5:  {6, 7},
		7:  {8},
		9:  {10},
		11: {12},
		13: {14},
		15: {16},
	}
	for _, tt := range []struct {
		name            string
		candidates      []uint32
		self            uint32
		taken           uint64
		wantCPU, wantIO uint64
		wantWarns       int
		notInspected    []uint32
	}{
		{
			name:         "tree with cycle and stale older child",
			candidates:   []uint32{1},
			self:         99,
			wantCPU:      1 + 2 + 4 + 8,
			wantIO:       (10 + 1) + (20 + 1) + (40 + 1) + (80 + 1),
			notInspected: []uint32{8},
		},
		{
			name:       "older child still counted when also a root",
			candidates: []uint32{7, 1},
			self:       99,
			wantCPU:    1 + 2 + 4 + 8 + 64 + 128,
			wantIO:     (10 + 1) + (20 + 1) + (40 + 1) + (80 + 1) + (640 + 1) + (1280 + 1),
		},
		{
			name:         "self excluded as root and child",
			candidates:   []uint32{1, 5},
			self:         2,
			wantCPU:      1 + 16 + 32,
			wantIO:       (10 + 1) + (160 + 1) + (320 + 1),
			notInspected: []uint32{3, 4},
		},
		{
			name:         "self as root excluded",
			candidates:   []uint32{5},
			self:         5,
			wantCPU:      0,
			wantIO:       0,
			notInspected: []uint32{6},
		},
		{
			name:         "unreadable parent skips subtree",
			candidates:   []uint32{9},
			self:         99,
			wantCPU:      0,
			wantIO:       0,
			notInspected: []uint32{10},
		},
		{
			name:         "candidate with another image is not a root",
			candidates:   []uint32{11},
			self:         99,
			notInspected: []uint32{12},
		},
		{
			// 3 is a candidate but not a root, yet descends from 1. Candidates
			// are popped last first, so 1 reaches 3 before 3 is tried as a
			// root.
			name:       "rejected candidate counted as a descendant",
			candidates: []uint32{3, 1},
			self:       99,
			wantCPU:    1 + 2 + 4 + 8,
			wantIO:     (10 + 1) + (20 + 1) + (40 + 1) + (80 + 1),
		},
		{
			// Here 3 is rejected as a root before 1 reaches it.
			name:       "candidate rejected before it is reached as a descendant",
			candidates: []uint32{1, 3},
			self:       99,
			wantCPU:    1 + 2 + 4 + 8,
			wantIO:     (10 + 1) + (20 + 1) + (40 + 1) + (80 + 1),
		},
		{
			name:         "root created after the snapshot",
			candidates:   []uint32{13, 18},
			self:         99,
			notInspected: []uint32{14},
		},
		{
			name:         "unreadable candidate image skips subtree and warns once",
			candidates:   []uint32{15, 17},
			self:         99,
			wantWarns:    1,
			notInspected: []uint32{16},
		},
		{
			name:       "descendant created after the snapshot",
			candidates: []uint32{1},
			self:       99,
			taken:      250,
			wantCPU:    1 + 2 + 8,
			wantIO:     (10 + 1) + (20 + 1) + (80 + 1),
		},
		{
			name: "no roots",
			self: 99,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.taken == 0 {
				tt.taken = 1000
			}
			seen := map[uint32]bool{}
			inspect := func(pid uint32) procSample {
				if seen[pid] {
					t.Errorf("walkServiceTree() inspected PID %d more than once", pid)
				}
				seen[pid] = true
				return procs[pid]
			}
			warns := 0
			match := serviceRootMatcher("setup.exe", `C:\Windows`, serviceImages, onceWarn(func(string, ...any) { warns++ }))
			isRoot := func(pid uint32, s procSample) bool {
				if s != procs[pid] {
					t.Errorf("isRoot(%d, %+v) got another sample than inspect returned, %+v", pid, s, procs[pid])
				}
				return match(pid, s)
			}
			gotCPU, gotIO := walkServiceTree(tt.candidates, children, tt.self, tt.taken, inspect, isRoot)
			if gotCPU != tt.wantCPU || gotIO != tt.wantIO {
				t.Errorf("walkServiceTree(%v, self=%d) = %d, %d, want %d, %d",
					tt.candidates, tt.self, gotCPU, gotIO, tt.wantCPU, tt.wantIO)
			}
			if warns != tt.wantWarns {
				t.Errorf("walkServiceTree(%v) warnings = %d, want %d", tt.candidates, warns, tt.wantWarns)
			}
			if seen[tt.self] {
				t.Errorf("walkServiceTree() inspected self PID %d", tt.self)
			}
			for _, pid := range tt.notInspected {
				if seen[pid] {
					t.Errorf("walkServiceTree() inspected unreachable PID %d", pid)
				}
			}
		})
	}
}

func TestIsServiceImage(t *testing.T) {
	const windir = `C:\Windows`
	for _, tt := range []struct {
		image, windir string
		want          bool
	}{
		{`C:\Windows\System32\msiexec.exe`, windir, true},
		{`C:\Windows\SysWOW64\msiexec.exe`, windir, true},
		{`C:\Windows\SysArm32\msiexec.exe`, windir, true},
		{`c:\windows\system32\MSIEXEC.EXE`, windir, true},
		{`\\?\C:\Windows\System32\msiexec.exe`, windir, true},
		{`\\?\c:\windows\syswow64\MSIEXEC.EXE`, windir, true},
		{`C:\Windows\System32\msiexec.exe`, `C:\Windows\`, true},
		{`C:\Windows\servicing\TrustedInstaller.exe`, windir, true},
		{`C:\Windows\WinSxS\amd64_microsoft-windows-servicingstack_31bf3856ad364e35_10.0.26100.1_none_0\TiWorker.exe`, windir, true},
		{`D:\WINNT\System32\msiexec.exe`, `D:\WINNT`, true},
		// Subdirectories and other directories do not count.
		{`C:\Windows\System32\spool\drivers\color\msiexec.exe`, windir, false},
		{`C:\Windows\System32_extra\msiexec.exe`, windir, false},
		{`C:\Windows\Temp\msiexec.exe`, windir, false},
		{`C:\Windows\msiexec.exe`, windir, false},
		{`C:\Users\user\AppData\Local\Temp\msiexec.exe`, windir, false},
		{`C:\WindowsApps\System32\msiexec.exe`, windir, false},
		{`C:\Windows_System32\msiexec.exe`, windir, false},
		{`C:\WindowsSystem32\msiexec.exe`, windir, false},
		{`C:\Windowsservicing\TrustedInstaller.exe`, windir, false},
		{`C:\WindowsWinSxS\amd64_component\TiWorker.exe`, windir, false},
		{`C:\Windows\System32\..\Temp\msiexec.exe`, windir, false},
		{`C:\Windows\System32\TrustedInstaller.exe`, windir, false},
		{`C:\Windows\servicing\msiexec.exe`, windir, false},
		{`C:\Windows\servicing\sub\TrustedInstaller.exe`, windir, false},
		{`C:\Windows\servicing2\TrustedInstaller.exe`, windir, false},
		{`C:\Windows\WinSxS\TiWorker.exe`, windir, false},
		{`C:\Windows\WinSxS\.\TiWorker.exe`, windir, false},
		{`C:\Windows\WinSxS\a\b\TiWorker.exe`, windir, false},
		{`C:\Windows\WinSxS2\a\TiWorker.exe`, windir, false},
		{`D:\Windows\System32\msiexec.exe`, windir, false},
		{`C:\Windows\System32\other.exe`, windir, false},
		{`C:\Windows\System32\msiexec.exe.exe`, windir, false},
		{`System32\msiexec.exe`, windir, false},
		{`\\?\`, windir, false},
		{"", windir, false},
		{`C:\Windows\System32\msiexec.exe`, "", false},
	} {
		if got := isServiceImage(serviceImages, tt.image, tt.windir); got != tt.want {
			t.Errorf("isServiceImage(%q, %q) = %v, want %v", tt.image, tt.windir, got, tt.want)
		}
	}
}

func TestInactivityModeDefault(t *testing.T) {
	if InactivityMode != InactivityEnforce {
		t.Errorf("InactivityMode = %q by default, want %q", InactivityMode, InactivityEnforce)
	}
}
