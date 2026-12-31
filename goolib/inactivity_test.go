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
	"sync"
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
	// dialogOwner, probedDialogOwner, dialogOps, dialogBytes, dialogStrict,
	// dialogUnreadable and dialogOwnerGone drive the dialogActivity hook when
	// superviseFakeWithDialogIO is used.
	dialogOwner       atomic.Uint32
	probedDialogOwner atomic.Uint32
	dialogOps         atomic.Uint64
	dialogBytes       atomic.Uint64
	dialogStrict      atomic.Uint64
	dialogUnreadable  atomic.Bool
	dialogOwnerGone   atomic.Bool
	// sent counts the ticks sent, interval apart; only the test goroutine
	// uses them.
	sent     int
	interval time.Duration
	// mu guards dialogTitle, dialogText, warnMsgs and infoMsgs.
	mu          sync.Mutex
	dialogTitle string
	dialogText  string
	warnMsgs    []string
	infoMsgs    []string
}

// setDialogInfo sets the dialog title, body text and owning PID reported by f.
func (f *fakeCmd) setDialogInfo(title, text string, owner uint32) {
	f.mu.Lock()
	f.dialogTitle = title
	f.dialogText = text
	f.mu.Unlock()
	f.dialogOwner.Store(owner)
}

// warnMessages returns a copy of every warning message logged for f.
func (f *fakeCmd) warnMessages() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.warnMsgs...)
}

// infoMessages returns a copy of every info message logged for f.
func (f *fakeCmd) infoMessages() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.infoMsgs...)
}

// superviseFake starts supervising a fake command with the given inactivity
// mode and timeout, without a dialogActivity hook.
func superviseFake(t *testing.T, mode string, timeout time.Duration) *fakeCmd {
	t.Helper()
	return startSuperviseFake(t, mode, timeout, false)
}

// superviseFakeWithDialogIO starts supervising a fake command with the given
// inactivity mode, timeout and an active dialogActivity hook.
func superviseFakeWithDialogIO(t *testing.T, mode string, timeout time.Duration) *fakeCmd {
	t.Helper()
	return startSuperviseFake(t, mode, timeout, true)
}

func startSuperviseFake(t *testing.T, mode string, timeout time.Duration, withDialogIO bool) *fakeCmd {
	t.Helper()
	f := &fakeCmd{
		ticks:       make(chan time.Time),
		done:        make(chan error, 1),
		result:      make(chan error, 1),
		dialogTitle: "Setup",
	}
	f.dialogOwner.Store(100)
	f.dialogOps.Store(10)
	f.dialogBytes.Store(1000)
	f.dialogStrict.Store(5)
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
		dialog: func(unattended bool) (dialogInfo, bool) {
			f.probedUnattended.Store(unattended)
			f.mu.Lock()
			title, text := f.dialogTitle, f.dialogText
			f.mu.Unlock()
			return dialogInfo{title: title, text: text, owner: f.dialogOwner.Load()}, f.dialog.Load()
		},
	}
	if withDialogIO {
		p.dialogActivity = func(owner uint32) (dialogSample, error) {
			f.probedDialogOwner.Store(owner)
			if f.dialogOwnerGone.Load() {
				return dialogSample{}, fmt.Errorf("owner %d: %w", owner, errDialogOwnerGone)
			}
			if f.dialogUnreadable.Load() {
				return dialogSample{}, errors.New("dialog unreadable")
			}
			return dialogSample{
				subtreeOps:   f.dialogOps.Load(),
				subtreeBytes: f.dialogBytes.Load(),
				strict:       f.dialogStrict.Load(),
			}, nil
		}
	}
	w := newWatch(p.activity, p.dialogActivity, &f.out, time.Minute, mode)
	if w == nil {
		t.Fatalf("newWatch(mode %q) = nil, want a watch", mode)
	}
	w.ticks = f.ticks
	// The command starts at the zero time, and tick n comes n intervals
	// later.
	w.now = func() time.Time { return time.Time{} }
	f.interval = w.interval
	w.warn = func(format string, v ...any) {
		msg := fmt.Sprintf(format, v...)
		f.mu.Lock()
		f.warnMsgs = append(f.warnMsgs, msg)
		f.mu.Unlock()
		if !strings.Contains(format, "active again") {
			f.warnings.Add(1)
			return
		}
		f.resumes.Add(1)
		if d, ok := v[len(v)-1].(time.Duration); ok {
			f.resumedAfter.Store(int64(d))
		}
	}
	w.info = func(format string, v ...any) {
		msg := fmt.Sprintf(format, v...)
		f.mu.Lock()
		f.infoMsgs = append(f.infoMsgs, msg)
		f.mu.Unlock()
		f.infos.Add(1)
	}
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
		case f.ticks <- f.nextTick():
		case err := <-f.result:
			t.Fatalf("supervise() = %v after %d ticks, want it still running", err, i)
		case <-time.After(10 * time.Second):
			t.Fatalf("supervise() blocked after %d ticks, want it handling ticks", i)
		}
	}
}

// nextTick returns the time of the next tick, one interval after the one
// before.
func (f *fakeCmd) nextTick() time.Time {
	f.sent++
	return time.Time{}.Add(time.Duration(f.sent) * f.interval)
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

// tickWithUntilReturn runs work(1..n) before sending each of up to n ticks,
// stopping early once supervise returns, and returns what supervise returned.
func (f *fakeCmd) tickWithUntilReturn(t *testing.T, n int, work func(tick int)) error {
	t.Helper()
	for i := 1; i <= n; i++ {
		if work != nil {
			work(i)
		}
		select {
		case f.ticks <- f.nextTick():
		case err := <-f.result:
			return err
		case <-time.After(10 * time.Second):
			t.Fatalf("supervise() blocked after %d ticks, want it handling ticks", i-1)
		}
	}
	return f.wait(t)
}

// tickUntilReturn sends up to n ticks, stopping early once supervise returns,
// and returns what supervise returned.
func (f *fakeCmd) tickUntilReturn(t *testing.T, n int) error {
	t.Helper()
	return f.tickWithUntilReturn(t, n, nil)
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
			w := newWatch(tt.activity, nil, &byteCounter{}, tt.limit, tt.mode)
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
		w := newWatch(func() (uint64, uint64, error) { return 0, 0, nil }, nil, &byteCounter{}, tt.limit, InactivityEnforce)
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
	w := newWatch(p.activity, nil, &byteCounter{}, 30*time.Millisecond, InactivityEnforce)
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
		case actHeartbeat:
			got = append(got, "heartbeat: "+fmt.Sprintf(d.format, d.args...))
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
			obs:    observation{cpu: 43, io: 42, dlg: dialogObs{shown: true, title: "Setup"}, unattended: true},
			after:  watchState{lastCPU: 43, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 5}},
		},
		{
			name:   "enforce at the dialog grace",
			before: watchState{lastCPU: 42, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 5}},
			obs:    observation{cpu: 43, io: 42, dlg: dialogObs{shown: true, title: "Setup"}, unattended: true},
			want:   []string{`kill: command blocked on a dialog: fake was killed after showing a dialog for 1m0s: "Setup"`},
			after:  watchState{lastCPU: 43, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 6, dialogHandled: true}},
		},
		{
			name:    "monitor at the dialog grace",
			monitor: true,
			before:  watchState{lastCPU: 42, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 5}},
			obs:     observation{cpu: 43, io: 42, dlg: dialogObs{shown: true, title: "Setup"}, unattended: true},
			want:    []string{`warn: fake has shown "Setup" for 1m0s with nobody to answer it; it would have been killed with inactivitymode enforce`},
			after:   watchState{lastCPU: 43, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 6, dialogHandled: true, dialogWarned: true, warnedTitle: "Setup"}},
		},
		{
			name:    "monitor at the dialog grace after exit",
			monitor: true,
			before:  watchState{lastCPU: 42, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 5}},
			obs:     observation{cpu: 43, io: 42, dlg: dialogObs{shown: true, title: "Setup"}, unattended: true, exited: true},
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
			obs:     observation{cpu: 42, io: 43, dlg: dialogObs{shown: true, title: "Setup"}, unattended: true},
			want:    []string{`resume: fake did I/O again after showing "Setup" for 1m20s with nobody to answer it`},
			after:   watchState{lastCPU: 42, lastIO: 43},
		},
		{
			// A failed sample ends the stretch but is not reported as I/O.
			name:    "warned dialog with an unreadable sample",
			monitor: true,
			before:  watchState{lastCPU: 42, lastIO: 42, unreadable: true, dialogStretch: dialogStretch{dialogSeen: 8, dialogHandled: true, dialogWarned: true, warnedTitle: "Setup"}},
			obs:     observation{err: unreadable, dlg: dialogObs{shown: true, title: "Setup"}, unattended: true},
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
			obs:    observation{cpu: 42, io: 43, dlg: dialogObs{shown: true, title: "Setup"}, unattended: true},
			after:  watchState{lastCPU: 42, lastIO: 43},
		},
		{
			// The error names the dialog.
			name:   "enforce at the dialog grace and the limit",
			before: watchState{lastCPU: 42, lastIO: 42, idle: 5, dialogStretch: dialogStretch{dialogSeen: 5}},
			obs:    observation{cpu: 42, io: 42, dlg: dialogObs{shown: true, title: "Setup"}, unattended: true},
			want:   []string{`kill: command blocked on a dialog: fake was killed after showing a dialog for 1m0s: "Setup"`},
			after:  watchState{lastCPU: 42, lastIO: 42, idle: 5, dialogStretch: dialogStretch{dialogSeen: 6, dialogHandled: true}},
		},
		{
			name:    "monitor at the dialog grace and the limit",
			monitor: true,
			before:  watchState{lastCPU: 42, lastIO: 42, idle: 5, dialogStretch: dialogStretch{dialogSeen: 5}},
			obs:     observation{cpu: 42, io: 42, dlg: dialogObs{shown: true, title: "Setup"}, unattended: true},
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
			obs:    observation{cpu: 42, io: 42, dlg: dialogObs{shown: true, title: "Setup"}, unattended: true},
			want:   []string{"kill: command inactive: fake was killed after 1m0s without activity"},
			after:  watchState{lastCPU: 42, lastIO: 42, idle: 6, dialogStretch: dialogStretch{dialogSeen: 1}},
		},
		{
			name:   "answerable dialog at the grace",
			before: watchState{lastCPU: 42, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 5, wasAnswerable: true}},
			obs:    observation{cpu: 43, io: 42, dlg: dialogObs{shown: true, title: "Setup"}},
			want:   []string{`info: fake shows "Setup", which a user can answer`},
			after:  watchState{lastCPU: 43, lastIO: 42, dialogStretch: dialogStretch{dialogSeen: 6, dialogHandled: true, wasAnswerable: true}},
		},
		{
			// From the first tick that sees it, an answerable dialog prevents the
			// kill.
			name:   "answerable dialog at the limit",
			before: watchState{lastCPU: 42, lastIO: 42, idle: 5},
			obs:    observation{cpu: 42, io: 42, dlg: dialogObs{shown: true, title: "Setup"}},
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

func TestDialogSampleChanged(t *testing.T) {
	base := dialogSample{subtreeOps: 100, subtreeBytes: 10000, strict: 5}
	for _, tt := range []struct {
		name string
		cur  dialogSample
		want bool
	}{
		{
			name: "unchanged",
			cur:  base,
			want: false,
		},
		{
			name: "exact_floor_boundary",
			cur:  dialogSample{subtreeOps: 102, subtreeBytes: 14096, strict: 5},
			want: false,
		},
		{
			name: "exceeds_ops_floor",
			cur:  dialogSample{subtreeOps: 103, subtreeBytes: 10000, strict: 5},
			want: true,
		},
		{
			name: "exceeds_bytes_floor",
			cur:  dialogSample{subtreeOps: 100, subtreeBytes: 14097, strict: 5},
			want: true,
		},
		{
			name: "subtree_ops_decrease_resets",
			cur:  dialogSample{subtreeOps: 99, subtreeBytes: 10000, strict: 5},
			want: true,
		},
		{
			name: "subtree_bytes_decrease_resets",
			cur:  dialogSample{subtreeOps: 100, subtreeBytes: 9999, strict: 5},
			want: true,
		},
		{
			name: "strict_increase_always_resets",
			cur:  dialogSample{subtreeOps: 100, subtreeBytes: 10000, strict: 6},
			want: true,
		},
		{
			name: "strict_decrease_always_resets",
			cur:  dialogSample{subtreeOps: 100, subtreeBytes: 10000, strict: 4},
			want: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := dialogSampleChanged(tt.cur, base); got != tt.want {
				t.Errorf("dialogSampleChanged(%+v, %+v) = %v, want %v", tt.cur, base, got, tt.want)
			}
		})
	}
}

func TestWatchStateStepDialogOwnerIO(t *testing.T) {
	dlgErr := errors.New("access denied")
	jobErr := errors.New("job unreadable")
	baseSample := dialogSample{subtreeOps: 10, subtreeBytes: 1000, strict: 5}
	newState := func(monitor bool) watchState {
		w := &watch{limit: time.Minute, interval: 10 * time.Second, grace: time.Minute, monitor: monitor}
		return watchState{w: w, name: "fake", lastCPU: 42, lastIO: 42}
	}
	baseObs := func(io uint64, owner uint32, sample dialogSample) observation {
		return observation{
			cpu:        io,
			io:         io,
			unattended: true,
			dlg: dialogObs{
				shown:   true,
				title:   "Setup - WinSCP",
				text:    "WinSCP is already installed.",
				owner:   owner,
				sampled: true,
				sample:  sample,
			},
		}
	}

	t.Run("job_io_rising_owner_constant_enforce", func(t *testing.T) {
		s := newState(false)
		// Tick 1 has no prior baseline and job-wide I/O changes, so it resets
		// dialogStretch while recording dialogBase outside dialogStretch.
		if got := render(s.step(baseObs(100, 100, baseSample))); len(got) != 0 {
			t.Fatalf("tick 1 decisions = %q, want none", got)
		}
		if s.dialogSeen != 0 {
			t.Fatalf("tick 1 dialogSeen = %d, want 0", s.dialogSeen)
		}
		wantBase := dialogBase{owner: 100, sample: baseSample, valid: true}
		if s.dialogBase != wantBase {
			t.Fatalf("tick 1 dialogBase = %+v, want %+v (must survive stretch reset)", s.dialogBase, wantBase)
		}
		// Ticks 2..6 advance dialogSeen from 1 to 5 without firing yet.
		for tick := 2; tick <= 6; tick++ {
			if got := render(s.step(baseObs(uint64(tick*100), 100, baseSample))); len(got) != 0 {
				t.Fatalf("tick %d decisions = %q, want none", tick, got)
			}
			if s.dialogSeen != tick-1 {
				t.Fatalf("tick %d dialogSeen = %d, want %d", tick, s.dialogSeen, tick-1)
			}
		}
		// Tick 7 (grace/interval + 1) kills with ErrDialog naming title and text.
		ds := s.step(baseObs(700, 100, baseSample))
		want := []string{`kill: command blocked on a dialog: fake was killed after showing a dialog for 1m0s: "Setup - WinSCP" ("WinSCP is already installed.")`}
		if got := render(ds); !slices.Equal(got, want) {
			t.Errorf("tick 7 decisions = %q, want %q", got, want)
		}
		if len(ds) != 1 || !errors.Is(ds[0].error(), ErrDialog) {
			t.Errorf("tick 7 decision error = %+v, want %v", ds, ErrDialog)
		}
	})

	t.Run("monitor_warns_once_and_resumes_with_title_only", func(t *testing.T) {
		s := newState(true)
		for tick := 1; tick <= 6; tick++ {
			if got := render(s.step(baseObs(uint64(tick*100), 100, baseSample))); len(got) != 0 {
				t.Fatalf("tick %d decisions = %q, want none", tick, got)
			}
		}
		wantWarn := []string{`warn: fake has shown "Setup - WinSCP" ("WinSCP is already installed.") for 1m0s with nobody to answer it; it would have been killed with inactivitymode enforce`}
		if got := render(s.step(baseObs(700, 100, baseSample))); !slices.Equal(got, wantWarn) {
			t.Errorf("tick 7 decisions = %q, want %q", got, wantWarn)
		}
		// Tick 8 continues past the grace without repeating the warning.
		if got := render(s.step(baseObs(800, 100, baseSample))); len(got) != 0 {
			t.Errorf("tick 8 decisions = %q, want none", got)
		}
		// Tick 9: owner subtree resumes I/O above floor; resume logs title only.
		resumed := baseSample
		resumed.subtreeOps += dialogIOFloorOps + 1
		wantResume := []string{`resume: fake did I/O again after showing "Setup - WinSCP" for 1m10s with nobody to answer it`}
		if got := render(s.step(baseObs(900, 100, resumed))); !slices.Equal(got, wantResume) {
			t.Errorf("tick 9 decisions = %q, want %q", got, wantResume)
		}
		if s.dialogSeen != 0 || !s.dialogBase.valid || s.dialogBase.sample != resumed {
			t.Errorf("tick 9 state = dialogSeen:%d dialogBase:%+v, want dialogSeen:0 and updated baseline", s.dialogSeen, s.dialogBase)
		}
	})

	t.Run("monitor_fallback_resets_do_not_emit_false_io_resume", func(t *testing.T) {
		// Owner switch while a wrapper polls resets the warned stretch without
		// falsely logging "did I/O again".
		s := newState(true)
		s.dialogBase = dialogBase{owner: 100, sample: baseSample, valid: true}
		s.dialogStretch = dialogStretch{dialogSeen: 8, dialogHandled: true, dialogWarned: true, warnedTitle: "Setup - WinSCP"}
		if got := render(s.step(baseObs(100, 200, baseSample))); len(got) != 0 {
			t.Errorf("owner switch after warned stretch = %q, want no false resume", got)
		}
		if s.dialogSeen != 0 || s.dialogWarned || s.dialogBase.owner != 200 {
			t.Errorf("after owner switch state = seen:%d warned:%v owner:%d, want 0, false, 200",
				s.dialogSeen, s.dialogWarned, s.dialogBase.owner)
		}

		// Recovery after a transient idle dlg.err tick (which cleared
		// dialogBase while keeping dialogWarned) resets without falsely
		// logging "did I/O again" when a wrapper polls on the next tick.
		s2 := newState(true)
		s2.dialogBase = dialogBase{owner: 100, sample: baseSample, valid: true}
		s2.dialogStretch = dialogStretch{dialogSeen: 8, dialogHandled: true, dialogWarned: true, warnedTitle: "Setup - WinSCP"}
		s2.dialogUnreadable = true
		errObsIdle := observation{
			cpu: 42, io: 42, unattended: true,
			dlg: dialogObs{shown: true, title: "Setup - WinSCP", owner: 100, sampled: true, err: dlgErr},
		}
		if got := render(s2.step(errObsIdle)); len(got) != 0 {
			t.Fatalf("idle dlg.err decisions = %q, want none", got)
		}
		if s2.dialogBase.valid || !s2.dialogWarned {
			t.Fatalf("after idle dlg.err: baseValid=%v dialogWarned=%v, want false and true", s2.dialogBase.valid, s2.dialogWarned)
		}
		if got := render(s2.step(baseObs(100, 100, baseSample))); len(got) != 0 {
			t.Errorf("recovery after idle dlg.err = %q, want no false resume", got)
		}
		if s2.dialogSeen != 0 || s2.dialogWarned || !s2.dialogBase.valid {
			t.Errorf("after recovery state = seen:%d warned:%v baseValid:%v, want 0, false, true",
				s2.dialogSeen, s2.dialogWarned, s2.dialogBase.valid)
		}
	})

	t.Run("owner_io_rising_every_tick_never_warns_or_kills", func(t *testing.T) {
		s := newState(false)
		sample := baseSample
		for tick := 1; tick <= 15; tick++ {
			sample.subtreeOps += dialogIOFloorOps + 1
			if got := render(s.step(baseObs(uint64(tick*100), 100, sample))); len(got) != 0 {
				t.Fatalf("tick %d decisions = %q, want none", tick, got)
			}
			if s.dialogSeen != 0 {
				t.Fatalf("tick %d dialogSeen = %d, want 0", tick, s.dialogSeen)
			}
		}
	})

	t.Run("first_sighting_with_job_unchanged_counts_and_beats_inactive", func(t *testing.T) {
		s := newState(false)
		s.idle = 5
		s.dialogStretch = dialogStretch{dialogSeen: 5}
		// No prior dialogBase, job-wide CPU and I/O unchanged at grace == limit.
		obs := observation{
			cpu: 42, io: 42, unattended: true,
			dlg: dialogObs{shown: true, title: "Setup", owner: 100, sampled: true, sample: baseSample},
		}
		ds := s.step(obs)
		want := []string{`kill: command blocked on a dialog: fake was killed after showing a dialog for 1m0s: "Setup"`}
		if got := render(ds); !slices.Equal(got, want) {
			t.Errorf("step() = %q, want %q", got, want)
		}
		if len(ds) != 1 || !errors.Is(ds[0].error(), ErrDialog) {
			t.Errorf("step() error = %+v, want %v", ds, ErrDialog)
		}
	})

	t.Run("owner_change_and_flipping_every_tick", func(t *testing.T) {
		s := newState(false)
		// Build a 3-tick stretch under owner 100, then switch to owner 200.
		for tick := 1; tick <= 4; tick++ {
			s.step(baseObs(uint64(tick*100), 100, baseSample))
		}
		if s.dialogSeen != 3 {
			t.Fatalf("before owner change dialogSeen = %d, want 3", s.dialogSeen)
		}
		// Owner changes while job-wide I/O rises: falls back to job-wide, resets stretch.
		if got := render(s.step(baseObs(500, 200, baseSample))); len(got) != 0 {
			t.Fatalf("owner change decisions = %q, want none", got)
		}
		if s.dialogSeen != 0 || s.dialogBase.owner != 200 {
			t.Errorf("after owner change dialogSeen=%d owner=%d, want 0 and 200", s.dialogSeen, s.dialogBase.owner)
		}
		// Flipping every tick between owners 100 and 200 while job I/O rises never kills.
		for tick := 6; tick <= 25; tick++ {
			owner := uint32(100)
			if tick%2 == 1 {
				owner = 200
			}
			if got := render(s.step(baseObs(uint64(tick*100), owner, baseSample))); len(got) != 0 {
				t.Fatalf("flip tick %d decisions = %q, want none", tick, got)
			}
			if s.dialogSeen != 0 {
				t.Fatalf("flip tick %d dialogSeen = %d, want 0", tick, s.dialogSeen)
			}
		}
		// Owner change while job-wide I/O is unchanged does not reset (narrow gate).
		s.step(baseObs(2500, 100, baseSample))
		if s.dialogSeen != 1 || s.dialogBase.owner != 100 {
			t.Errorf("owner change with unchanged job I/O: dialogSeen=%d owner=%d, want 1 and 100", s.dialogSeen, s.dialogBase.owner)
		}
	})

	t.Run("absent_one_tick_invalidates_baseline", func(t *testing.T) {
		s := newState(false)
		for tick := 1; tick <= 4; tick++ {
			s.step(baseObs(uint64(tick*100), 100, baseSample))
		}
		if s.dialogSeen != 3 || !s.dialogBase.valid {
			t.Fatalf("before absence dialogSeen=%d valid=%v, want 3 and true", s.dialogSeen, s.dialogBase.valid)
		}
		// One tick with no dialog invalidates dialogBase and resets dialogSeen.
		s.step(observation{cpu: 500, io: 500, unattended: true})
		if s.dialogBase.valid || s.dialogSeen != 0 {
			t.Fatalf("during absence dialogBase=%+v dialogSeen=%d, want invalid and 0", s.dialogBase, s.dialogSeen)
		}
		// Reappearance with the same owner and sample is a first sighting.
		s.step(baseObs(600, 100, baseSample))
		if s.dialogSeen != 0 || !s.dialogBase.valid {
			t.Errorf("reappearance dialogSeen=%d valid=%v, want 0 and true", s.dialogSeen, s.dialogBase.valid)
		}
		// Next tick resumes counting from 1.
		s.step(baseObs(700, 100, baseSample))
		if s.dialogSeen != 1 {
			t.Errorf("tick after reappearance dialogSeen=%d, want 1", s.dialogSeen)
		}
	})

	t.Run("dialog_err_with_job_unchanged_kills_with_dialog", func(t *testing.T) {
		// Job-wide unchanged with dialogErr -> stretch keeps growing and
		// ErrDialog wins at grace instead of ErrInactive.
		s := newState(false)
		errObsIdle := observation{
			cpu: 42, io: 42, unattended: true,
			dlg: dialogObs{shown: true, title: "Setup", text: "Blocked", owner: 100, sampled: true, err: dlgErr},
		}
		wantErrWarn := `warn: Cannot read the I/O of the process showing "Setup" ("Blocked") in fake, so I/O anywhere in the job decides whether the dialog is stuck: access denied`
		if got := render(s.step(errObsIdle)); !slices.Equal(got, []string{wantErrWarn}) {
			t.Fatalf("first dialogErr decisions = %q, want [%q]", got, wantErrWarn)
		}
		if s.dialogSeen != 1 || s.dialogBase.valid || !s.dialogUnreadable {
			t.Fatalf("after first dialogErr state = seen:%d valid:%v unreadable:%v, want 1, false, true",
				s.dialogSeen, s.dialogBase.valid, s.dialogUnreadable)
		}
		for tick := 2; tick <= 5; tick++ {
			if got := render(s.step(errObsIdle)); len(got) != 0 {
				t.Fatalf("tick %d decisions = %q, want none (warn only once)", tick, got)
			}
		}
		ds := s.step(errObsIdle)
		wantKill := []string{`kill: command blocked on a dialog: fake was killed after showing a dialog for 1m0s: "Setup" ("Blocked")`}
		if got := render(ds); !slices.Equal(got, wantKill) {
			t.Errorf("tick 6 decisions = %q, want %q", got, wantKill)
		}
		if len(ds) != 1 || !errors.Is(ds[0].error(), ErrDialog) {
			t.Errorf("tick 6 error = %+v, want %v", ds, ErrDialog)
		}
	})

	t.Run("dialog_err_with_job_changed_resets_and_warns_once_across_stretches", func(t *testing.T) {
		// Job-wide changed with dialogErr -> stretch resets even if
		// o.dlg.sample happens to match s.dialogBase.sample, no false
		// "did I/O again" resume line, and warning still fires once even
		// across two stretches.
		sm := newState(true)
		sm.dialogBase = dialogBase{owner: 100, sample: baseSample, valid: true}
		sm.dialogStretch = dialogStretch{dialogSeen: 8, dialogHandled: true, dialogWarned: true, warnedTitle: "Setup"}
		wantErrWarn := `warn: Cannot read the I/O of the process showing "Setup" ("Blocked") in fake, so I/O anywhere in the job decides whether the dialog is stuck: access denied`
		errObsBusy := observation{
			cpu: 100, io: 100, unattended: true,
			dlg: dialogObs{shown: true, title: "Setup", text: "Blocked", owner: 100, sampled: true, sample: baseSample, err: dlgErr},
		}
		if got := render(sm.step(errObsBusy)); !slices.Equal(got, []string{wantErrWarn}) {
			t.Fatalf("busy dialogErr after warned stretch = %q, want only error warning [%q]", got, wantErrWarn)
		}
		if sm.dialogSeen != 0 || sm.dialogBase.valid || !sm.dialogUnreadable {
			t.Fatalf("after busy dialogErr state = seen:%d valid:%v unreadable:%v, want 0, false, true",
				sm.dialogSeen, sm.dialogBase.valid, sm.dialogUnreadable)
		}
		// End stretch completely, then trigger dialogErr again in a new stretch.
		sm.step(observation{cpu: 200, io: 200, unattended: true})
		errObsBusy.cpu, errObsBusy.io = 300, 300
		if got := render(sm.step(errObsBusy)); len(got) != 0 {
			t.Errorf("second stretch dialogErr decisions = %q, want none (once per run)", got)
		}
	})

	t.Run("subtree_decrease_with_job_unchanged_does_not_reset", func(t *testing.T) {
		// Under the narrow gate, a descendant exiting drops subtree counts, but if
		// job-wide I/O did not change, the dialog stretch still advances.
		s := newState(false)
		s.dialogBase = dialogBase{owner: 100, sample: baseSample, valid: true}
		s.dialogStretch = dialogStretch{dialogSeen: 5}
		dropped := dialogSample{subtreeOps: 5, subtreeBytes: 500, strict: 5}
		obs := observation{
			cpu: 42, io: 42, unattended: true,
			dlg: dialogObs{shown: true, title: "Setup", owner: 100, sampled: true, sample: dropped},
		}
		ds := s.step(obs)
		want := []string{`kill: command blocked on a dialog: fake was killed after showing a dialog for 1m0s: "Setup"`}
		if got := render(ds); !slices.Equal(got, want) {
			t.Errorf("step() = %q, want %q", got, want)
		}
	})

	t.Run("job_err_while_dialog_shown_counts_as_activity", func(t *testing.T) {
		s := newState(false)
		s.dialogBase = dialogBase{owner: 100, sample: baseSample, valid: true}
		s.dialogStretch = dialogStretch{dialogSeen: 5}
		obs := observation{
			err: jobErr, unattended: true,
			dlg: dialogObs{shown: true, title: "Setup", owner: 100, sampled: true, sample: baseSample},
		}
		want := []string{"warn: Cannot read the activity of fake, so it always counts as active: job unreadable"}
		if got := render(s.step(obs)); !slices.Equal(got, want) {
			t.Errorf("first jobErr decisions = %q, want %q", got, want)
		}
		if s.dialogSeen != 0 || !s.unreadable {
			t.Errorf("after jobErr dialogSeen=%d unreadable=%v, want 0 and true", s.dialogSeen, s.unreadable)
		}
		// Repeated jobErr produces no additional warnings and no kill.
		if got := render(s.step(obs)); len(got) != 0 {
			t.Errorf("second jobErr decisions = %q, want none", got)
		}
	})

	t.Run("strict_change_resets_even_with_default_floor", func(t *testing.T) {
		s := newState(false)
		sample := baseSample
		s.step(baseObs(100, 100, sample))
		for tick := 2; tick <= 5; tick++ {
			s.step(baseObs(uint64(tick*100), 100, sample))
		}
		if s.dialogSeen != 4 {
			t.Fatalf("before strict change dialogSeen = %d, want 4", s.dialogSeen)
		}
		sample.strict++
		if got := render(s.step(baseObs(600, 100, sample))); len(got) != 0 {
			t.Fatalf("strict change decisions = %q, want none", got)
		}
		if s.dialogSeen != 0 {
			t.Errorf("after strict change dialogSeen = %d, want 0", s.dialogSeen)
		}
	})

	t.Run("periodic_housekeeping_io_floor", func(t *testing.T) {
		// Field-shaped trace: job-wide I/O rises every tick while the dialog owner
		// incurs 1 op / 216 bytes every 6 ticks (or 2 ops / 432 bytes on a tick).
		for _, tc := range []struct {
			name       string
			addOps     uint64
			addBytes   uint64
			everyTicks int
			wantKill   bool
		}{
			{name: "1op_216B_every_6_ticks_kills", addOps: 1, addBytes: 216, everyTicks: 6, wantKill: true},
			{name: "2ops_432B_every_tick_kills", addOps: 2, addBytes: 432, everyTicks: 1, wantKill: true},
			{name: "3ops_every_4_ticks_resets", addOps: 3, addBytes: 648, everyTicks: 4, wantKill: false},
			{name: "4097B_every_4_ticks_resets", addOps: 1, addBytes: 4097, everyTicks: 4, wantKill: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := newState(false)
				sample := baseSample
				killed := false
				for tick := 1; tick <= 18; tick++ {
					if tick > 1 && tick%tc.everyTicks == 0 {
						sample.subtreeOps += tc.addOps
						sample.subtreeBytes += tc.addBytes
					}
					for _, d := range s.step(baseObs(uint64(tick*100), 100, sample)) {
						if d.action == actKill && errors.Is(d.error(), ErrDialog) {
							killed = true
						}
					}
					if killed {
						break
					}
				}
				if killed != tc.wantKill {
					t.Errorf("housekeeping trace killed = %v, want %v", killed, tc.wantKill)
				}
			})
		}
	})

	t.Run("answerable_dialog_with_job_io_logs_info_and_never_kills", func(t *testing.T) {
		s := newState(false)
		obsAt := func(io uint64) observation {
			o := baseObs(io, 100, baseSample)
			o.unattended = false
			return o
		}
		for tick := 1; tick <= 6; tick++ {
			if got := render(s.step(obsAt(uint64(tick * 100)))); len(got) != 0 {
				t.Fatalf("tick %d decisions = %q, want none", tick, got)
			}
		}
		wantInfo := []string{`info: fake shows "Setup - WinSCP" ("WinSCP is already installed."), which a user can answer`}
		if got := render(s.step(obsAt(700))); !slices.Equal(got, wantInfo) {
			t.Errorf("tick 7 decisions = %q, want %q", got, wantInfo)
		}
		// Further ticks do not kill or repeat the info line.
		if got := render(s.step(obsAt(800))); len(got) != 0 {
			t.Errorf("tick 8 decisions = %q, want none", got)
		}
		// Dismissing the dialog clears dialogBase and resets idle when inactive.
		s.idle, s.warned = 7, true
		if got := render(s.step(observation{cpu: 800, io: 800})); len(got) != 0 {
			t.Errorf("dismissal decisions = %q, want none", got)
		}
		if s.idle != 1 || s.warned || s.dialogBase.valid || s.wasAnswerable {
			t.Errorf("after dismissal state = idle:%d warned:%v baseValid:%v wasAnswerable:%v, want 1, false, false, false",
				s.idle, s.warned, s.dialogBase.valid, s.wasAnswerable)
		}
	})

	t.Run("exited_command_with_descendant_dialog_takes_no_action", func(t *testing.T) {
		s := newState(false)
		for tick := 1; tick <= 10; tick++ {
			obs := baseObs(uint64(tick*100), 100, baseSample)
			obs.exited = true
			if got := render(s.step(obs)); len(got) != 0 {
				t.Fatalf("exited tick %d decisions = %q, want none", tick, got)
			}
		}
		if s.dialogHandled {
			t.Error("exited command set dialogHandled = true, want false")
		}
	})

	t.Run("skewed_snapshot_burst_on_idle_job_tick_caught_on_next_tick", func(t *testing.T) {
		// If owner-subtree work lands between w.sample() (io unchanged) and
		// w.dialogSample() on tick k, preserving dialogBase across the
		// !ioChanged tick ensures tick k+1 detects the burst once o.io catches
		// up, instead of silently dropping it.
		s := newState(true)
		s.lastIO = 100
		s.dialogBase = dialogBase{owner: 100, sample: baseSample, valid: true}
		s.dialogStretch = dialogStretch{dialogSeen: 4}
		burst := dialogSample{
			subtreeOps:   baseSample.subtreeOps + dialogIOFloorOps + 10,
			subtreeBytes: baseSample.subtreeBytes + dialogIOFloorBytes + 8192,
			strict:       baseSample.strict,
		}
		// Tick k: job-wide io has not moved yet, while dialogSample already
		// reflects the burst. Baseline must stay at baseSample.
		if got := render(s.step(baseObs(100, 100, burst))); len(got) != 0 {
			t.Fatalf("tick k decisions = %q, want none", got)
		}
		if s.dialogSeen != 5 || s.dialogBase.sample != baseSample {
			t.Fatalf("after tick k: dialogSeen=%d base=%+v, want 5 and %+v", s.dialogSeen, s.dialogBase.sample, baseSample)
		}
		// Tick k+1: job-wide io catches up; dialogSample is still burst. The
		// delta against the preserved baseSample must reset the dialog stretch.
		if got := render(s.step(baseObs(500, 100, burst))); len(got) != 0 {
			t.Fatalf("tick k+1 decisions = %q, want none", got)
		}
		if s.dialogSeen != 0 || s.dialogBase.sample != burst {
			t.Errorf("after tick k+1: dialogSeen=%d base=%+v, want 0 and %+v", s.dialogSeen, s.dialogBase.sample, burst)
		}
	})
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
		1:  {created: 100, cpu: 1, ioOps: 1, ioBytes: 9, ok: true, image: root},
		2:  {created: 200, cpu: 2, ioOps: 2, ioBytes: 18, ok: true},
		3:  {created: 300, cpu: 4, ioOps: 4, ioBytes: 36, ok: true},
		4:  {created: 200, cpu: 8, ioOps: 8, ioBytes: 72, ok: true},
		5:  {created: 100, cpu: 16, ioOps: 16, ioBytes: 144, ok: true, image: root},
		6:  {created: 150, cpu: 32, ioOps: 32, ioBytes: 288, ok: true},
		7:  {created: 50, cpu: 64, ioOps: 64, ioBytes: 576, ok: true, image: root},
		8:  {created: 600, cpu: 128, ioOps: 128, ioBytes: 1152, ok: true},
		9:  {ok: false, image: root},
		10: {created: 500, cpu: 256, ioOps: 256, ioBytes: 2304, ok: true},
		11: {created: 100, cpu: 512, ioOps: 512, ioBytes: 4608, ok: true, image: `C:\Temp\msiexec.exe`},
		12: {created: 200, cpu: 1024, ioOps: 1024, ioBytes: 9216, ok: true},
		13: {created: 2000, cpu: 2048, ioOps: 2048, ioBytes: 18432, ok: true, image: root},
		14: {created: 2100, cpu: 4096, ioOps: 4096, ioBytes: 36864, ok: true},
		15: {ok: false, imageErr: errDenied},
		16: {created: 200, cpu: 8192, ioOps: 8192, ioBytes: 73728, ok: true},
		17: {created: 100, cpu: 16384, ioOps: 16384, ioBytes: 147456, ok: true, imageErr: errDenied},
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

func TestSubtreeIO(t *testing.T) {
	errDenied := errors.New("access denied")
	errTimes := errors.New("get process times failed")
	errIO := errors.New("get process io counters failed")

	// Subtree walk success cases.
	t.Run("success", func(t *testing.T) {
		for _, tt := range []struct {
			name      string
			owner     uint32
			members   map[uint32]bool
			parent    map[uint32]uint32
			children  map[uint32][]uint32
			procs     map[uint32]procSample
			taken     uint64
			wantOps   uint64
			wantBytes uint64
		}{
			{
				name:    "nested_members_non_member_and_diamond",
				owner:   10,
				members: map[uint32]bool{10: true, 20: true, 21: true, 30: true},
				parent:  map[uint32]uint32{20: 10, 21: 10, 30: 20, 40: 10, 41: 10},
				children: map[uint32][]uint32{
					// Duplicate edge to 20 and diamond 10 -> {20, 21} -> 30;
					// 40 is a live non-member and 41 is an unreadable non-member.
					10: {20, 20, 21, 40, 41},
					20: {30},
					21: {30},
				},
				procs: map[uint32]procSample{
					10: {created: 100, ioOps: 1, ioBytes: 10, ok: true},
					20: {created: 200, ioOps: 2, ioBytes: 20, ok: true},
					21: {created: 210, ioOps: 4, ioBytes: 40, ok: true},
					30: {created: 300, ioOps: 8, ioBytes: 80, ok: true},
					40: {created: 250, ioOps: 100, ioBytes: 1000, ok: true},
					41: {ok: false, readErr: errDenied},
				},
				taken:     1000,
				wantOps:   1 + 2 + 4 + 8,
				wantBytes: 10 + 20 + 40 + 80,
			},
			{
				name:    "stale_parent_older_child_and_its_subtree_skipped",
				owner:   10,
				members: map[uint32]bool{10: true, 20: true, 30: true},
				parent:  map[uint32]uint32{20: 10, 30: 20},
				children: map[uint32][]uint32{
					10: {20},
					20: {30},
				},
				procs: map[uint32]procSample{
					10: {created: 200, ioOps: 3, ioBytes: 30, ok: true},
					// 20 is older than owner 10 (stale parent link); 30 is
					// younger than 10 but has live job parent 20.
					20: {created: 100, ioOps: 10, ioBytes: 100, ok: true},
					30: {created: 300, ioOps: 20, ioBytes: 200, ok: true},
				},
				taken:     1000,
				wantOps:   3,
				wantBytes: 30,
			},
			{
				name:    "descendant_created_after_snapshot_skipped",
				owner:   10,
				members: map[uint32]bool{10: true, 20: true, 30: true},
				parent:  map[uint32]uint32{20: 10, 30: 20},
				children: map[uint32][]uint32{
					10: {20},
					20: {30},
				},
				procs: map[uint32]procSample{
					10: {created: 100, ioOps: 5, ioBytes: 50, ok: true},
					20: {created: 1500, ioOps: 10, ioBytes: 100, ok: true},
					30: {created: 1600, ioOps: 20, ioBytes: 200, ok: true},
				},
				taken:     1000,
				wantOps:   5,
				wantBytes: 50,
			},
			{
				name:    "gone_descendant_and_unrelated_member_io_err_ignored",
				owner:   10,
				members: map[uint32]bool{1: true, 10: true, 20: true, 21: true},
				parent:  map[uint32]uint32{10: 1, 20: 10, 21: 10},
				children: map[uint32][]uint32{
					1:  {10},
					10: {20, 21},
				},
				procs: map[uint32]procSample{
					// Ancestor 1 has ioErr, which does not fail subtreeIO
					// because ancestor 1 is outside the owner's subtree.
					1:  {created: 50, ok: true, ioErr: errIO},
					10: {created: 100, ioOps: 5, ioBytes: 50, ok: true},
					20: {ok: false, exited: true},
					21: {created: 200, ioOps: 7, ioBytes: 70, ok: true},
				},
				taken:     1000,
				wantOps:   5 + 7,
				wantBytes: 50 + 70,
			},
			{
				name:    "cycle_with_equal_creation_times_counted_once",
				owner:   10,
				members: map[uint32]bool{10: true, 20: true, 30: true},
				parent:  map[uint32]uint32{20: 10, 30: 20, 10: 30},
				children: map[uint32][]uint32{
					10: {20},
					20: {30},
					30: {20, 10},
				},
				procs: map[uint32]procSample{
					10: {created: 200, ioOps: 1, ioBytes: 10, ok: true},
					20: {created: 200, ioOps: 2, ioBytes: 20, ok: true},
					30: {created: 200, ioOps: 4, ioBytes: 40, ok: true},
				},
				taken:     1000,
				wantOps:   1 + 2 + 4,
				wantBytes: 10 + 20 + 40,
			},
			{
				name:    "orphan_created_after_owner_counted_but_sibling_and_older_orphan_skipped",
				owner:   10,
				members: map[uint32]bool{1: true, 2: true, 10: true, 40: true, 41: true, 50: true, 60: true},
				parent: map[uint32]uint32{
					// 1 is the waiting wrapper (created 50, parent outside job).
					// 2 is a sibling started by 1 after owner 10 (live parent 1, not an orphan).
					// 40 is an orphan whose intermediate parent 99 exited (created 250 >= 200).
					// 41 is a child of orphan 40.
					// 50 is an orphan created at the same tick as owner 10 (200 >= 200).
					// 60 is an older orphan created before owner (150 < 200, skipped).
					1:  999,
					2:  1,
					10: 1,
					40: 99,
					41: 40,
					50: 98,
					60: 97,
				},
				children: map[uint32][]uint32{
					1:  {2, 10},
					40: {41},
				},
				procs: map[uint32]procSample{
					1:  {created: 50, ioOps: 1000, ioBytes: 10000, ok: true},
					2:  {created: 250, ioOps: 2000, ioBytes: 20000, ok: true},
					10: {created: 200, ioOps: 1, ioBytes: 10, ok: true},
					40: {created: 250, ioOps: 2, ioBytes: 20, ok: true},
					41: {created: 260, ioOps: 4, ioBytes: 40, ok: true},
					50: {created: 200, ioOps: 8, ioBytes: 80, ok: true},
					60: {created: 150, ioOps: 4000, ioBytes: 40000, ok: true},
				},
				taken:     1000,
				wantOps:   1 + 2 + 4 + 8,
				wantBytes: 10 + 20 + 40 + 80,
			},
			{
				name:    "orphan_whose_parent_pid_was_reused_by_younger_member",
				owner:   10,
				members: map[uint32]bool{10: true, 20: true, 30: true},
				parent:  map[uint32]uint32{20: 10, 30: 20},
				children: map[uint32][]uint32{
					10: {20},
					20: {30},
				},
				procs: map[uint32]procSample{
					10: {created: 200, ioOps: 1, ioBytes: 10, ok: true},
					// 20 reused PID 20 at 300 after 30's original parent died.
					20: {created: 300, ioOps: 2, ioBytes: 20, ok: true},
					30: {created: 250, ioOps: 4, ioBytes: 40, ok: true},
				},
				taken:     1000,
				wantOps:   1 + 2 + 4,
				wantBytes: 10 + 20 + 40,
			},
			{
				name:    "wrapper_and_ancestors_created_on_same_tick_as_owner_excluded",
				owner:   10,
				members: map[uint32]bool{1: true, 2: true, 3: true, 10: true, 40: true},
				parent: map[uint32]uint32{
					// 1 (wrapper, parent outside job) -> 2 (stub) -> 10 (owner),
					// all created within the same clock tick (created == 200).
					// 3 is a sibling spawned by 1 on the same tick.
					// 40 is a true orphan whose dead parent 99 is not in the job.
					1:  999,
					2:  1,
					3:  1,
					10: 2,
					40: 99,
				},
				children: map[uint32][]uint32{
					1: {2, 3},
					2: {10},
				},
				procs: map[uint32]procSample{
					1:  {created: 200, ioOps: 1000, ioBytes: 10000, ok: true},
					2:  {created: 200, ioOps: 2000, ioBytes: 20000, ok: true},
					3:  {created: 200, ioOps: 4000, ioBytes: 40000, ok: true},
					10: {created: 200, ioOps: 1, ioBytes: 10, ok: true},
					40: {created: 200, ioOps: 2, ioBytes: 20, ok: true},
				},
				taken:     1000,
				wantOps:   1 + 2,
				wantBytes: 10 + 20,
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				seen := map[uint32]bool{}
				inspect := func(pid uint32) procSample {
					if !tt.members[pid] {
						t.Errorf("subtreeIO() inspected non-member PID %d", pid)
					}
					if seen[pid] {
						t.Errorf("subtreeIO() inspected PID %d more than once", pid)
					}
					seen[pid] = true
					return tt.procs[pid]
				}
				gotOps, gotBytes, err := subtreeIO(tt.owner, tt.members, true, tt.parent, tt.children, tt.taken, inspect)
				if err != nil {
					t.Fatalf("subtreeIO() unexpected error: %v", err)
				}
				if gotOps != tt.wantOps || gotBytes != tt.wantBytes {
					t.Errorf("subtreeIO() = (%d ops, %d bytes), want (%d ops, %d bytes)",
						gotOps, gotBytes, tt.wantOps, tt.wantBytes)
				}
			})
		}
	})

	// Subtree walk fail-closed error cases.
	t.Run("errors", func(t *testing.T) {
		for _, tt := range []struct {
			name     string
			owner    uint32
			members  map[uint32]bool
			complete bool
			parent   map[uint32]uint32
			children map[uint32][]uint32
			procs    map[uint32]procSample
			taken    uint64
			wantErr  error
		}{
			{
				name:     "incomplete_member_list",
				owner:    10,
				members:  map[uint32]bool{10: true},
				complete: false,
				procs:    map[uint32]procSample{10: {created: 100, ok: true}},
				taken:    1000,
			},
			{
				name:     "owner_zero",
				owner:    0,
				members:  map[uint32]bool{10: true},
				complete: true,
				taken:    1000,
			},
			{
				name:     "owner_not_in_members",
				owner:    10,
				members:  map[uint32]bool{20: true},
				complete: true,
				procs: map[uint32]procSample{
					10: {created: 100, ioOps: 1, ioBytes: 10, ok: true},
					20: {created: 50, ioOps: 5, ioBytes: 50, ok: true},
				},
				taken:   1000,
				wantErr: errDialogOwnerGone,
			},
			{
				name:     "owner_exited",
				owner:    10,
				members:  map[uint32]bool{10: true},
				complete: true,
				procs:    map[uint32]procSample{10: {ok: false, exited: true}},
				taken:    1000,
				wantErr:  errDialogOwnerGone,
			},
			{
				name:     "owner_access_denied",
				owner:    10,
				members:  map[uint32]bool{10: true},
				complete: true,
				procs:    map[uint32]procSample{10: {ok: false, imageErr: errDenied, readErr: errDenied}},
				taken:    1000,
				wantErr:  errDenied,
			},
			{
				name:     "owner_unreadable_without_err",
				owner:    10,
				members:  map[uint32]bool{10: true},
				complete: true,
				procs:    map[uint32]procSample{10: {ok: false}},
				taken:    1000,
			},
			{
				name:     "owner_io_counter_error",
				owner:    10,
				members:  map[uint32]bool{10: true},
				complete: true,
				procs:    map[uint32]procSample{10: {created: 100, ok: true, ioErr: errIO}},
				taken:    1000,
				wantErr:  errIO,
			},
			{
				name:     "owner_created_after_snapshot",
				owner:    10,
				members:  map[uint32]bool{10: true},
				complete: true,
				procs:    map[uint32]procSample{10: {created: 1500, ok: true}},
				taken:    1000,
				wantErr:  errDialogOwnerGone,
			},
			{
				name:     "descendant_open_access_denied",
				owner:    10,
				members:  map[uint32]bool{10: true, 20: true},
				complete: true,
				parent:   map[uint32]uint32{20: 10},
				children: map[uint32][]uint32{10: {20}},
				procs: map[uint32]procSample{
					10: {created: 100, ioOps: 1, ioBytes: 10, ok: true},
					20: {ok: false, imageErr: errDenied, readErr: errDenied},
				},
				taken:   1000,
				wantErr: errDenied,
			},
			{
				name:     "descendant_get_process_times_failed",
				owner:    10,
				members:  map[uint32]bool{10: true, 20: true},
				complete: true,
				parent:   map[uint32]uint32{20: 10},
				children: map[uint32][]uint32{10: {20}},
				procs: map[uint32]procSample{
					10: {created: 100, ioOps: 1, ioBytes: 10, ok: true},
					20: {ok: false, readErr: errTimes},
				},
				taken:   1000,
				wantErr: errTimes,
			},
			{
				name:     "descendant_io_counters_failed",
				owner:    10,
				members:  map[uint32]bool{10: true, 20: true},
				complete: true,
				parent:   map[uint32]uint32{20: 10},
				children: map[uint32][]uint32{10: {20}},
				procs: map[uint32]procSample{
					10: {created: 100, ioOps: 1, ioBytes: 10, ok: true},
					20: {created: 200, ok: true, ioErr: errIO},
				},
				taken:   1000,
				wantErr: errIO,
			},
			{
				name:     "unlinked_job_member_open_access_denied",
				owner:    10,
				members:  map[uint32]bool{10: true, 40: true},
				complete: true,
				parent:   map[uint32]uint32{40: 99},
				procs: map[uint32]procSample{
					10: {created: 100, ioOps: 1, ioBytes: 10, ok: true},
					40: {ok: false, imageErr: errDenied, readErr: errDenied},
				},
				taken:   1000,
				wantErr: errDenied,
			},
			{
				name:     "orphan_io_counters_failed",
				owner:    10,
				members:  map[uint32]bool{10: true, 40: true},
				complete: true,
				parent:   map[uint32]uint32{40: 99},
				procs: map[uint32]procSample{
					10: {created: 100, ioOps: 1, ioBytes: 10, ok: true},
					40: {created: 200, ok: true, ioErr: errIO},
				},
				taken:   1000,
				wantErr: errIO,
			},
			{
				name:     "unreadable_parent_of_candidate_orphan",
				owner:    10,
				members:  map[uint32]bool{10: true, 40: true, 50: true},
				complete: true,
				parent:   map[uint32]uint32{40: 50},
				procs: map[uint32]procSample{
					10: {created: 100, ioOps: 1, ioBytes: 10, ok: true},
					40: {created: 200, ioOps: 2, ioBytes: 20, ok: true},
					50: {ok: false, readErr: errDenied},
				},
				taken:   1000,
				wantErr: errDenied,
			},
			{
				name:     "descendant_unreadable_without_err",
				owner:    10,
				members:  map[uint32]bool{10: true, 20: true},
				complete: true,
				parent:   map[uint32]uint32{20: 10},
				children: map[uint32][]uint32{10: {20}},
				procs: map[uint32]procSample{
					10: {created: 100, ioOps: 1, ioBytes: 10, ok: true},
					20: {ok: false},
				},
				taken: 1000,
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				ops, bytes, err := subtreeIO(tt.owner, tt.members, tt.complete, tt.parent, tt.children, tt.taken, func(pid uint32) procSample {
					return tt.procs[pid]
				})
				if err == nil {
					t.Fatalf("subtreeIO() = (%d, %d, nil), want error", ops, bytes)
				}
				if tt.wantErr != nil {
					if !errors.Is(err, tt.wantErr) {
						t.Errorf("subtreeIO() error = %v, want it to wrap %v", err, tt.wantErr)
					}
				} else if errors.Is(err, errDialogOwnerGone) {
					t.Errorf("subtreeIO() error = %v, must not wrap errDialogOwnerGone", err)
				}
			})
		}
	})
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
