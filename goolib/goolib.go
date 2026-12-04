/*
Copyright 2016 Google Inc. All Rights Reserved.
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

// Package goolib contains common functions useful when working with GooGet.
package goolib

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/googet/v2/progress"
	"github.com/google/logger"
)

// ErrTimeout is wrapped by the error Run returns when it kills a command that
// ran longer than Timeout.
var ErrTimeout = errors.New("command timed out")

// ErrInterrupted is wrapped by the error Run returns when a signal
// interrupted the command, and by the error every later Run call returns
// without starting its command, including after a signal that arrived while an
// earlier Run was draining output after its command exited.
var ErrInterrupted = errors.New("command interrupted")

// interrupt is process-wide and never cleared by design: once set, no more
// commands run. Tests must trigger it only in subprocesses.
var (
	interruptMu sync.Mutex
	interrupt   os.Signal
)

// Interrupted returns the first signal caught during a Run call, whether it
// interrupted the command or arrived while Run drained output after the
// command exited, or nil if there was none. A caller that stops after an
// interruption can pass it to Reraise once it has cleaned up, so that it still
// dies from the signal.
func Interrupted() os.Signal {
	interruptMu.Lock()
	defer interruptMu.Unlock()
	return interrupt
}

// setInterrupted records s as the signal returned by Interrupted, unless one
// is already recorded.
func setInterrupted(s os.Signal) {
	interruptMu.Lock()
	defer interruptMu.Unlock()
	if interrupt == nil {
		interrupt = s
	}
}

// DefaultTimeout is the default value of Timeout.
const DefaultTimeout = 4 * time.Hour

// Timeout is how long Run lets a command run before killing it and all of its
// descendants. Zero or negative disables the limit. It applies to every
// command Run executes: installers, uninstallers, verify commands and goopack
// build steps. googet sets it from the installtimeout key in googet.conf.
var Timeout = DefaultTimeout

// ErrInactive is wrapped by the error Run returns when it kills a command that
// went longer than InactivityTimeout without activity.
var ErrInactive = errors.New("command inactive")

// InactivityTimeout is how long Run lets a command go without activity before
// acting according to InactivityMode. Activity is any output, and any CPU time,
// I/O or new processes in the command's Job Object or among the Windows
// Installer and servicing processes, which do the work of msiexec and wusa
// outside the job, and their descendants. Only msiexec.exe directly in
// System32 or SysWOW64 (or SysArm32), TrustedInstaller.exe directly in
// servicing and TiWorker.exe one directory below WinSxS, all in the Windows
// directory, count as such service processes. A descendant counts only while its
// chain of parents up to such a service process is alive. Those processes are
// counted whoever they work for, so an unrelated install can hide inactivity,
// which only errs toward not killing. Zero or negative disables the limit, and
// positive values below one minute are raised to one minute. It only applies
// on Windows: elsewhere there is no cheap way to tell that a quiet
// command tree is still busy. googet sets it from the inactivitytimeout key in
// googet.conf.
var InactivityTimeout = 5 * time.Minute

const (
	// InactivityEnforce makes InactivityMode kill an inactive command.
	InactivityEnforce = "enforce"
	// InactivityMonitor makes InactivityMode log warnings without killing.
	InactivityMonitor = "monitor"
	// InactivityOff disables the inactivity watchdog.
	InactivityOff = "off"
)

// InactivityMode is what Run does when a command exceeds InactivityTimeout or
// meets the stuck-dialog condition of ErrDialog.
// InactivityEnforce kills it and all of its descendants, but never while it
// shows a dialog a user can answer, including on a locked console or a
// disconnected RDP session. InactivityOff disables the limit, and
// InactivityMonitor or any other value logs a warning for each stretch of
// inactivity or stuck dialog, and another one if activity resumes. Work by
// descendants that break away from the job, and by other services, WMI or
// scheduled tasks the command hands work to, is not seen as activity.
// InactivityEnforce can then kill the command while that work carries on,
// which is why InactivityMonitor is the default. googet sets it from the
// inactivitymode key in googet.conf, and goopack sets it to InactivityOff.
var InactivityMode = InactivityMonitor

// ErrDialog is wrapped by the error Run returns when it kills a command that
// showed a dialog nobody could answer (as in session 0 or on a window station
// without a display) for InactivityTimeout while writing no output, starting
// no processes, and neither doing I/O nor seeing I/O or a count change among
// the Windows Installer, servicing and descendant processes counted by
// InactivityTimeout. Dialogs shown by those out-of-job service or descendant
// processes themselves are not seen.
var ErrDialog = errors.New("command blocked on a dialog")

// dialogGrace, if positive, overrides InactivityTimeout in tests as the dialog
// grace window before acting on an unanswerable dialog or logging a
// user-answerable one. While a dialog a user can answer is shown, from the
// first tick that sees it, the command is not killed for inactivity, only
// warned about, and the dialog is logged once it has been shown for this long.
// It only applies on Windows, while InactivityTimeout is in effect.
var dialogGrace time.Duration

// isUnattended reports, computed once, whether nobody can answer a dialog
// shown by a command. Only newWatch reads it, so tests can replace it.
var isUnattended = sync.OnceValue(func() bool {
	v, err := unattended()
	if err != nil {
		logger.Warningf("Cannot tell whether dialogs of installers can be answered, so assuming they can: %v", err)
	}
	return v
})

// waitDelay bounds how long Run waits for the command's output to be closed
// after it exits or is killed, since orphaned descendants may hold the pipes
// open indefinitely.
var waitDelay = time.Minute

var interpreter = map[string]string{
	".ps1": "powershell.exe",
	".cmd": "cmd",
	".bat": "cmd",
	".exe": "cmd",
}

// scriptInterpreter reads a scripts extension and returns the interpreter to use.
func scriptInterpreter(s string) (string, error) {
	ext := filepath.Ext(s)
	itp, ok := interpreter[ext]
	if ok {
		return itp, nil
	}
	return "", fmt.Errorf("unknown extension %q", ext)
}

// Exec execs a script or binary on either Windows or Linux using the provided args.
// The process is successful if the exit code matches any of those provided or '0'.
// stdout and stderr are sent to the writer.
func Exec(s string, args []string, ec []int, w io.Writer) error {
	var c *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cs := filepath.Clean(s)
		ipr, err := scriptInterpreter(cs)
		if err != nil {
			return err
		}
		switch ipr {
		case "powershell.exe":
			// We are using `-Command` here instead of `-File` as this catches syntax errors in the script.
			args = append([]string{"-ExecutionPolicy", "Bypass", "-NonInteractive", "-NoProfile", "-Command", cs}, args...)
			c = exec.Command(ipr, args...)
		case "cmd":
			c = exec.Command(cs, args...)
		default:
			return fmt.Errorf("unknown interpreter: %q", ipr)
		}
	case "linux":
		c = exec.Command(s, args...)
	default:
		return fmt.Errorf("OS %q is not Windows or Linux", runtime.GOOS)
	}
	return Run(c, ec, w)
}

// Run runs a command.
// The process is successful if the exit code matches any of those provided or '0'.
// stdout and stderr are sent to the writer and to this process's stdout and
// stderr. While a progress spinner is active they are still shown as they are
// produced, a line at a time after clearing the spinner line; nothing is
// withheld or discarded.
//
// The command and its descendants are contained (a Job Object on Windows, a
// process group elsewhere) and are all killed if the command runs longer than
// Timeout, in which case the error wraps ErrTimeout, or if in enforce mode it
// goes longer than InactivityTimeout without activity, in which case the error
// wraps ErrInactive, or is blocked on an unanswerable dialog (see ErrDialog),
// in which case the error wraps ErrDialog.
//
// On Unix the command's process group does not receive terminal signals, so
// SIGINT, SIGTERM, SIGHUP and SIGQUIT that this process receives while the
// command runs are forwarded to the group, unless they were ignored; a second
// one kills the group.
//
// On Windows the first Ctrl-C or Ctrl-Break (os.Interrupt) that this process
// receives while the command runs terminates the job at once, and each later
// one tries again. A console command received the event too but gets no grace
// period, and a GUI installer gets no console events at all. Console close,
// logoff and shutdown events are not caught: Windows ends the process a few
// seconds after them, too soon to finish a cleanup reliably. Outside Run,
// Ctrl-C still ends this process at once.
//
// Once an interrupted command has exited, Run returns an error wrapping
// ErrInterrupted rather than letting the signal end this process, so that the
// caller can clean up, and every later call returns such an error at once
// without starting its command. A signal that arrives once the command itself
// has exited, while Run still waits for output held open by a descendant, is
// not passed on: the descendants keep running and Run returns the command's
// own result, but later calls still fail. Callers must pass Interrupted to
// Reraise after cleanup to still exit from the signal.
func Run(c *exec.Cmd, ec []int, w io.Writer) error {
	if err := interruptedError(c); err != nil {
		return err
	}
	c.Stdout = io.MultiWriter(progress.Stdout(), w)
	c.Stderr = io.MultiWriter(progress.Stderr(), w)
	c.WaitDelay = waitDelay
	err := runContained(c, Timeout)
	// ErrWaitDelay means the command succeeded but a descendant kept its output
	// open, which is not a failure of the command.
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		e, ok := err.(*exec.ExitError)
		if !ok {
			return err
		}
		s, ok := e.Sys().(syscall.WaitStatus)
		if !ok {
			return err
		}
		if !slices.Contains(ec, s.ExitStatus()) {
			return fmt.Errorf("command exited with error code %v", s.ExitStatus())
		}
	}
	return nil
}

// contained controls a command started by startContained.
type contained struct {
	// kill kills the command and all of its descendants.
	kill func() error
	// exited reports whether the command itself has exited.
	exited func() bool
	// release is called once the command has been waited for; it may be nil.
	release func()
	// activity returns two counters that change whenever the command or its
	// descendants use CPU time or do other work, such as I/O or starting
	// processes, or an error if they cannot be read. They may also count other
	// processes doing its work. It is nil where such counters are unavailable.
	activity func() (cpu, io uint64, err error)
	// dialog returns the title of a dialog of the command or its descendants,
	// and whether there is one, given whether nobody can answer it, which
	// decides whether hidden dialogs count. It is nil where windows cannot be
	// listed.
	dialog func(unattended bool) (title string, ok bool)
}

// addActivity returns an activity func that sums the counters of a and b and
// fails if either does. It, walkServiceTree and isServiceImage only serve
// Windows, but have no build tag so that they are tested on every OS.
func addActivity(a, b func() (cpu, io uint64, err error)) func() (cpu, io uint64, err error) {
	return func() (uint64, uint64, error) {
		cpuA, ioA, errA := a()
		cpuB, ioB, errB := b()
		return cpuA + cpuB, ioA + ioB, errors.Join(errA, errB)
	}
}

// procSample is what walkServiceTree learns about a process: its creation
// time, CPU time and I/O count, whether it is still running and its times
// could be read, and its image path, or the error that kept it from being
// read.
type procSample struct {
	created, cpu, io uint64
	ok               bool
	image            string
	imageErr         error
}

// walkServiceTree sums the CPU time and I/O count (plus one per counted
// process) of the candidates that isRoot accepts and their descendants,
// excluding self. Processes created after taken, the time of the snapshot
// children comes from, such as ones that reused a PID since, are skipped. A
// child edge from children is followed only when inspect succeeds on both
// parent and child and the child was created no earlier than the parent, so
// stale Toolhelp parent IDs left behind after PID reuse do not pull in older
// processes. A candidate that isRoot rejects still counts if it descends from
// a root. inspect is called at most once per process, so that isRoot and the
// counts see the same process.
func walkServiceTree(candidates []uint32, children map[uint32][]uint32, self uint32, taken uint64, inspect func(pid uint32) procSample, isRoot func(pid uint32, s procSample) bool) (cpu, io uint64) {
	cache := map[uint32]procSample{}
	read := func(pid uint32) procSample {
		if s, ok := cache[pid]; ok {
			return s
		}
		s := inspect(pid)
		cache[pid] = s
		return s
	}
	counted := map[uint32]bool{}
	type edge struct {
		pid       uint32
		minCreate uint64
		root      bool
	}
	var todo []edge
	for _, r := range candidates {
		todo = append(todo, edge{pid: r, root: true})
	}
	for len(todo) > 0 {
		e := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if e.pid == self || counted[e.pid] {
			continue
		}
		s := read(e.pid)
		// Check created > taken before isRoot so post-snapshot PIDs never
		// warn, and check !s.ok after isRoot so OpenProcess errors on a
		// candidate root (which set imageErr with ok=false) still warn once.
		if s.ok && s.created > taken {
			continue
		}
		if e.root && !isRoot(e.pid, s) {
			continue
		}
		if !s.ok || s.created < e.minCreate {
			continue
		}
		counted[e.pid] = true
		// A process starting or exiting changes the count, which is a
		// change too.
		cpu += s.cpu
		io += s.io + 1
		for _, child := range children[e.pid] {
			todo = append(todo, edge{pid: child, minCreate: s.created})
		}
	}
	return cpu, io
}

// serviceImages maps the lower-case image names of the Windows Installer
// service, which runs custom actions as msiexec.exe too, and of servicing to
// the directories that hold them, relative to the Windows directory, with "/"
// as separator and "*" standing for any one directory. Tests replace it. The
// README lists these images; keep it in sync.
var serviceImages = map[string][]string{
	"msiexec.exe":          {"System32", "SysWOW64", "SysArm32"},
	"trustedinstaller.exe": {"servicing"},
	"tiworker.exe":         {"WinSxS/*"},
}

// isServiceImage reports whether the Windows path image names a file directly
// in one of the directories that images lists for its name, under the Windows
// directory windir. Names and directories compare case-insensitively, a
// directory only matches whole path components, and "*" matches exactly one.
func isServiceImage(images map[string][]string, image, windir string) bool {
	image, windir = normWinPath(image), normWinPath(windir)
	if image == "" || windir == "" {
		return false
	}
	dir, base := path.Split(image)
	dir = strings.TrimSuffix(dir, "/")
	if len(dir) <= len(windir) || dir[len(windir)] != '/' || !strings.EqualFold(dir[:len(windir)], windir) {
		return false
	}
	rel := strings.Split(dir[len(windir)+1:], "/")
	for _, want := range images[strings.ToLower(base)] {
		if pathMatches(rel, strings.Split(want, "/")) {
			return true
		}
	}
	return false
}

// pathMatches reports whether the path components got match want, where "*"
// matches any one component and others compare case-insensitively.
func pathMatches(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i, w := range want {
		if w != "*" && !strings.EqualFold(got[i], w) {
			return false
		}
	}
	return true
}

// normWinPath returns the Windows path p with "/" as separator, without a
// \\?\ prefix, and cleaned, so that Windows paths compare the same way on
// every OS. It returns "" for "".
func normWinPath(p string) string {
	p = strings.TrimPrefix(strings.ReplaceAll(p, `\`, "/"), "//?/")
	if p == "" {
		return ""
	}
	return path.Clean(p)
}

// onceWarn returns a wrapper around warn that calls it at most once.
func onceWarn(warn func(format string, v ...any)) func(format string, v ...any) {
	var once sync.Once
	return func(format string, v ...any) {
		once.Do(func() { warn(format, v...) })
	}
}

// serviceRootMatcher returns an isRoot predicate for walkServiceTree that
// accepts candidates whose image path under windir matches images. If reading
// a candidate's image path failed, it rejects the candidate and logs the first
// failure with warnOnce.
func serviceRootMatcher(name, windir string, images map[string][]string, warnOnce func(format string, v ...any)) func(pid uint32, s procSample) bool {
	return func(pid uint32, s procSample) bool {
		if s.imageErr != nil {
			warnOnce("Cannot read the image path of process %d, so it does not count as a Windows Installer or servicing process for %s: %v", pid, name, s.imageErr)
			return false
		}
		return isServiceImage(images, s.image, windir)
	}
}

// runContained starts c with its descendants contained and waits for it,
// killing them all if c runs longer than a positive timeout or, in enforce
// mode, goes longer than InactivityTimeout without activity or is blocked on a
// dialog nobody can answer (see ErrDialog). If a signal reached the command,
// the error wraps ErrInterrupted.
func runContained(c *exec.Cmd, timeout time.Duration) (err error) {
	// Output counts as activity. MultiWriter flattens c's writers into these.
	var out byteCounter
	c.Stdout = io.MultiWriter(&out, c.Stdout)
	c.Stderr = io.MultiWriter(&out, c.Stderr)
	// Signals are caught from before the start so that none is missed.
	sigs := catchSignals(relaySignals...)
	var p *contained
	defer func() {
		// Stop the relay before release closes handles it may still use.
		first, acted := sigs.stop()
		setInterrupted(first)
		if p != nil && p.release != nil {
			p.release()
		}
		if acted {
			err = interruptedError(c)
		}
	}()
	p, err = startContained(c, sigs)
	if err != nil {
		return err
	}
	// Copy *p rather than mutating p.kill, which startContained's signal relay
	// may read concurrently.
	supervised := *p
	supervised.kill = func() error { return killTree(p.kill, c.Process.Kill, p.exited) }
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	return supervise(c.Path, done, &supervised, timeout, newWatch(p.activity, &out, InactivityTimeout, InactivityMode))
}

// supervise returns the result of waiting for the command, received from done.
// It kills the command through p if it runs longer than a positive timeout or
// if w is not nil and, in enforce mode, finds it inactive or blocked on a
// dialog nobody can answer (see ErrDialog).
func supervise(name string, done <-chan error, p *contained, timeout time.Duration, w *watch) error {
	var deadline, ticks <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		deadline = t.C
	}
	var s *watchState
	// Without a watch, ticks stays nil and never fires.
	if w != nil {
		// The baseline is taken before the first tick can arrive. If it cannot
		// be read, the first tick either reports the error or sees a change,
		// and counts as active either way.
		cpu, io, _ := w.sample()
		s = &watchState{w: w, name: name, lastCPU: cpu, lastIO: io}
		ticks = w.ticks
		if ticks == nil {
			t := time.NewTicker(w.interval)
			defer t.Stop()
			ticks = t.C
		}
	}
	// A command that already exited may still be draining output held open by
	// a descendant; that is neither a timeout nor inactivity.
	stop := func(err error) error {
		if p.exited() {
			return <-done
		}
		if kerr := p.kill(); kerr != nil {
			logger.Errorf("Failed to kill %s: %v", name, kerr)
		}
		<-done
		return err
	}
	for {
		select {
		case err := <-done:
			return err
		case <-deadline:
			return stop(fmt.Errorf("%w: %s was killed after %v", ErrTimeout, name, timeout))
		case <-ticks:
			o := observation{unattended: w.unattended()}
			o.cpu, o.io, o.err = w.sample()
			if p.dialog != nil {
				o.title, o.dialog = p.dialog(o.unattended)
			}
			o.exited = p.exited()
			for _, d := range s.step(o) {
				switch d.action {
				case actKill:
					return stop(d.error())
				case actInfo:
					w.info(d.format, d.args...)
				case actWarn, actResume:
					w.warn(d.format, d.args...)
				}
			}
		}
	}
}

// observation is what supervise sees on one tick of a watch: the activity
// samples or the error reading them, the title of a dialog if the command
// shows one, whether nobody can answer it, and whether the command itself has
// exited.
type observation struct {
	cpu, io            uint64
	err                error
	title              string
	dialog, unattended bool
	exited             bool
}

// action is what a decision asks supervise to do.
type action int

const (
	// actWarn logs a warning.
	actWarn action = iota
	// actInfo logs an informational message.
	actInfo
	// actResume logs a warning that activity resumed, or that a dialog went
	// away, after a stretch that was warned about.
	actResume
	// actKill kills the command, which then fails with the decision's error.
	actKill
)

// decision is one thing supervise does after a tick. format and args describe
// the message, or the kill after err, a sentinel error.
type decision struct {
	action action
	err    error
	format string
	args   []any
}

// error returns the error a command killed by d fails with.
func (d decision) error() error {
	return fmt.Errorf("%w: %s", d.err, fmt.Sprintf(d.format, d.args...))
}

// watchState is what supervise remembers between ticks of the watch w of the
// command name: the last samples, the number of ticks since they changed,
// whether that stretch of inactivity was warned about, whether a failure to
// read the activity was, and the current dialog stretch.
type watchState struct {
	w                  *watch
	name               string
	lastCPU, lastIO    uint64
	idle               int
	warned, unreadable bool
	dialogStretch
}

// dialogStretch tracks a dialog across ticks: the number of ticks in a row
// that saw it without I/O, whether it was acted on, whether a user could
// answer it on the last tick, and the title of the dialog monitor mode warned
// about, if it did.
type dialogStretch struct {
	dialogSeen                   int
	dialogHandled, wasAnswerable bool
	dialogWarned                 bool
	warnedTitle                  string
}

// step updates s with the observation of one tick and returns what supervise
// must do about it, in order; a kill comes last. It neither logs nor kills, so
// that tests can drive it tick by tick.
func (s *watchState) step(o observation) []decision {
	var ds []decision
	if o.err != nil && !s.unreadable {
		ds = append(ds, decision{action: actWarn, format: "Cannot read the activity of %s, so it always counts as active: %v", args: []any{s.name, o.err}})
		s.unreadable = true
	}
	// A failed sample counts as activity so that a busy command is never
	// killed.
	ioChanged := o.err != nil || o.io != s.lastIO
	active := ioChanged || o.cpu != s.lastCPU
	s.lastCPU, s.lastIO = o.cpu, o.io
	answerable := o.dialog && !o.unattended
	// Dismissing a dialog may use negligible CPU and no I/O, so start a fresh
	// inactivity window once a user-answerable dialog closes. On an active tick
	// the activity does that, and logs the end of a warned stretch.
	if s.wasAnswerable && !answerable && !active {
		s.idle, s.warned = 0, false
	}
	s.wasAnswerable = answerable
	// A dialog's message loop uses CPU time, so a command showing one counts
	// as stuck as long as it does no I/O.
	if o.dialog && !ioChanged {
		s.dialogSeen++
	} else {
		// Logging the end of a warned stretch tells which dialogs enforce
		// would have killed although they went away on their own. A failed
		// sample is not known to be I/O.
		shown := time.Duration(s.dialogSeen) * s.w.interval
		switch {
		case !s.dialogWarned:
		case !o.dialog:
			ds = append(ds, decision{action: actResume, format: "%s no longer shows %q after %v with nobody to answer it", args: []any{s.name, s.warnedTitle, shown}})
		case o.err == nil:
			ds = append(ds, decision{action: actResume, format: "%s did I/O again after showing %q for %v with nobody to answer it", args: []any{s.name, s.warnedTitle, shown}})
		}
		s.dialogStretch = dialogStretch{wasAnswerable: s.wasAnswerable}
	}
	if !s.dialogHandled && time.Duration(s.dialogSeen)*s.w.interval >= s.w.grace && !o.exited {
		s.dialogHandled = true
		switch {
		case answerable:
			ds = append(ds, decision{action: actInfo, format: "%s shows %q, which a user can answer", args: []any{s.name, o.title}})
		case !s.w.monitor:
			return append(ds, decision{action: actKill, err: ErrDialog, format: "%s was killed after showing a dialog for %v: %q", args: []any{s.name, s.w.grace, o.title}})
		default:
			ds = append(ds, decision{action: actWarn, format: "%s has shown %q for %v with nobody to answer it; it would have been killed with inactivitymode %s", args: []any{s.name, o.title, s.w.grace, InactivityEnforce}})
			s.dialogWarned, s.warnedTitle = true, o.title
		}
	}
	if active {
		// Telling a slow command from a hung one needs both ends of a stretch
		// that was warned about. A failed sample is not known to be activity.
		if s.warned && o.err == nil {
			ds = append(ds, decision{action: actResume, format: "%s is active again after %v without activity", args: []any{s.name, time.Duration(s.idle) * s.w.interval}})
		}
		s.idle, s.warned = 0, false
		return ds
	}
	s.idle++
	if time.Duration(s.idle)*s.w.interval < s.w.limit || o.exited {
		return ds
	}
	// A user may take their time to answer a dialog.
	if !s.w.monitor && !answerable {
		return append(ds, decision{action: actKill, err: ErrInactive, format: "%s was killed after %v without activity", args: []any{s.name, s.w.limit}})
	}
	if !s.warned {
		if answerable {
			ds = append(ds, decision{action: actWarn, format: "%s has had no activity for %v but shows %q, which a user can answer", args: []any{s.name, s.w.limit, o.title}})
		} else {
			ds = append(ds, decision{action: actWarn, format: "%s has had no activity for %v; it would have been killed with inactivitymode %s", args: []any{s.name, s.w.limit, InactivityEnforce}})
		}
		s.warned = true
	}
	return ds
}

// byteCounter is an io.Writer that counts the bytes written to it.
type byteCounter struct{ n atomic.Uint64 }

func (b *byteCounter) Write(p []byte) (int, error) {
	b.n.Add(uint64(len(p)))
	return len(p), nil
}

// watch is the inactivity watchdog of a command. sample returns two counters
// that change with the command's CPU time and with its other activity, or an
// error if they could not be read. It is called on each tick of ticks, one per
// interval, and the command is inactive once neither has changed for limit.
// monitor makes inactivity call warn instead of killing the command. grace is
// how long the command may meet the stuck-dialog condition of ErrDialog before
// it is acted on. info logs
// dialogs that a user can answer. unattended reports whether nobody can answer
// a dialog; supervise calls it once per tick.
type watch struct {
	sample                 func() (cpu, io uint64, err error)
	limit, interval, grace time.Duration
	ticks                  <-chan time.Time
	monitor                bool
	warn, info             func(format string, v ...any)
	unattended             func() bool
}

// minInactivity and minInterval bound the inactivity limit and the sampling
// interval from below. Windows charges CPU time in clock ticks of about 15.6ms,
// so a busy command can show no change over very short periods. Tests lower
// them.
var minInactivity, minInterval = time.Minute, time.Second

// raiseLimitWarning makes newWatch warn only once about raising a short limit.
var raiseLimitWarning sync.Once

// newWatch returns a watch that counts both the output written to out and
// activity as activity, or nil if activity is nil, limit is not positive or
// mode is InactivityOff. Output alone is not enough because installers can be
// busy for a long time without writing anything.
func newWatch(activity func() (cpu, io uint64, err error), out *byteCounter, limit time.Duration, mode string) *watch {
	if activity == nil || limit <= 0 || mode == InactivityOff {
		return nil
	}
	if limit < minInactivity {
		raiseLimitWarning.Do(func() {
			logger.Warningf("Raising the inactivity limit of %v to the minimum of %v", limit, minInactivity)
		})
		limit = minInactivity
	}
	grace := dialogGrace
	if grace <= 0 {
		grace = limit
	}
	return &watch{
		// Service processes exiting can shrink n while out grows, though exact
		// cancellation on the same tick is negligible.
		sample: func() (uint64, uint64, error) {
			cpu, n, err := activity()
			return cpu, n + out.n.Load(), err
		},
		limit: limit,
		grace: grace,
		// Sampling about six times per limit keeps the overshoot small.
		interval: max(min(10*time.Second, limit/6), minInterval),
		// Only an explicit enforce kills; anything else, such as a typo, monitors.
		monitor:    mode != InactivityEnforce,
		warn:       logger.Warningf,
		info:       logger.Infof,
		unattended: isUnattended,
	}
}

// killTree kills a command and all of its descendants with kill, then kills
// the command itself with killCmd too, in case kill missed it (for example if
// terminating the job failed), so that waiting for it stays bounded. killCmd
// can fail while a command that kill did reach is still exiting, so its error
// is only returned alongside one from kill, and never if the command already
// exited.
func killTree(kill, killCmd func() error, exited func() bool) error {
	err := kill()
	if kerr := killCmd(); err != nil && kerr != nil && !errors.Is(kerr, os.ErrProcessDone) && !exited() {
		err = errors.Join(err, kerr)
	}
	return err
}

// interruptedError returns an error wrapping ErrInterrupted if Interrupted is
// non-nil, and nil otherwise.
func interruptedError(c *exec.Cmd) error {
	if s := Interrupted(); s != nil {
		return fmt.Errorf("%w: %s (%v)", ErrInterrupted, c.Path, s)
	}
	return nil
}

// signalRelay catches signals while one contained command runs.
type signalRelay struct {
	sigs       chan os.Signal
	firstCh    chan struct{}
	beforeStop func()
	// done is closed once the goroutine started by relay has handled every
	// caught signal; first is the first of them, and acted reports whether
	// handle acted on any. Both are read only by stop after done.
	done  chan struct{}
	first os.Signal
	acted bool
}

// catchSignals starts catching sigs. Ignored ones, as under nohup, are left
// alone so the command still inherits that.
func catchSignals(sigs ...os.Signal) *signalRelay {
	r := &signalRelay{
		sigs:    make(chan os.Signal, 1),
		firstCh: make(chan struct{}),
	}
	for _, s := range sigs {
		if !signal.Ignored(s) {
			signal.Notify(r.sigs, s)
		}
	}
	return r
}

// relay calls handle for each caught signal, in a new goroutine, until stop is
// called. acted reports whether handle already acted on an earlier signal, and
// handle reports whether it acted on s.
func (r *signalRelay) relay(handle func(s os.Signal, acted bool) bool) {
	r.done = make(chan struct{})
	go func() {
		defer close(r.done)
		for s := range r.sigs {
			if r.first == nil {
				r.first = s
				close(r.firstCh)
			}
			if handle(s, r.acted) {
				r.acted = true
			}
		}
	}()
}

// waitFirst waits up to d for the relay to receive a signal.
func (r *signalRelay) waitFirst(d time.Duration) {
	if r.done == nil {
		return
	}
	select {
	case <-r.firstCh:
	case <-time.After(d):
	}
}

// stop stops catching signals and returns the first one caught, or nil, and
// whether handle acted on any. If relay was called, it first waits until
// every caught signal was handled.
func (r *signalRelay) stop() (os.Signal, bool) {
	if r.beforeStop != nil {
		r.beforeStop()
	}
	// No more signals are sent to sigs once Stop returns.
	signal.Stop(r.sigs)
	close(r.sigs)
	if r.done == nil {
		// Without relay, at most one signal is buffered.
		return <-r.sigs, false
	}
	<-r.done
	return r.first, r.acted
}

// PackageInfo describes the name arch and version of a package.
type PackageInfo struct {
	Name, Arch, Ver string
}

func (pi PackageInfo) String() string {
	if pi.Arch != "" && pi.Ver != "" {
		return fmt.Sprintf("%s.%s.%s", pi.Name, pi.Arch, pi.Ver)
	}
	if pi.Arch != "" {
		return fmt.Sprintf("%s.%s", pi.Name, pi.Arch)
	}
	return pi.Name
}

// PkgName returns the proper goo package name.
func (pi PackageInfo) PkgName() string {
	return fmt.Sprintf("%s.%s.%s.goo", pi.Name, pi.Arch, pi.Ver)
}

// PkgNameSplit returns the PackageInfo from a package name.
// If the package name does not contain arch or version an empty string
// will be returned.
func PkgNameSplit(pn string) PackageInfo {
	pi := strings.SplitN(strings.TrimSpace(pn), ".", 3)
	if len(pi) == 2 {
		return PackageInfo{pi[0], pi[1], ""}
	}
	if len(pi) == 3 {
		return PackageInfo{pi[0], pi[1], pi[2]}
	}
	return PackageInfo{pi[0], "", ""}
}

// Checksum retuns the SHA256 checksum of the provided reader.
func Checksum(r io.Reader) string {
	hash := sha256.New()
	io.Copy(hash, r)
	return hex.EncodeToString(hash.Sum(nil))
}

// ExtractPkgSpec pulls and unmarshals the package spec file from a
// reader containing a gzip or zstd compressed package.
func ExtractPkgSpec(r io.Reader) (*PkgSpec, error) {
	zr, err := NewPackageReader(r)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return ReadPackageSpec(zr)
}

// SplitGCSUrl parses and splits a GCS URL returning if the URL belongs to a GCS object,
// and if so the bucket and object.
// Code modified from https://github.com/GoogleCloudPlatform/compute-image-tools/blob/master/daisy/storage.go
func SplitGCSUrl(p string) (bool, string, string) {
	bucket := `([a-z0-9][-_.a-z0-9]*)`
	object := `(/(?U)(.+)/*)?`
	bucketRegex := regexp.MustCompile(fmt.Sprintf(`^gs://%s/?$`, bucket))
	gsRegex := regexp.MustCompile(fmt.Sprintf(`^gs://%s%s$`, bucket, object))
	gsHTTPRegex1 := regexp.MustCompile(fmt.Sprintf(`^http[s]?://%s\.(?i:storage\.googleapis\.com)%s$`, bucket, object))
	gsHTTPRegex2 := regexp.MustCompile(fmt.Sprintf(`^http[s]?://(?i:storage\.cloud\.google\.com)/%s%s$`, bucket, object))
	gsHTTPRegex3 := regexp.MustCompile(fmt.Sprintf(`^http[s]?://(?i:(?:commondata)?storage\.googleapis\.com)/%s%s$`, bucket, object))

	for _, rgx := range []*regexp.Regexp{gsRegex, gsHTTPRegex1, gsHTTPRegex2, gsHTTPRegex3} {
		matches := rgx.FindStringSubmatch(p)
		if matches != nil {
			return true, matches[1], matches[3]
		}
	}

	matches := bucketRegex.FindStringSubmatch(p)
	if matches != nil {
		return true, matches[1], ""
	}

	return false, "", ""
}
