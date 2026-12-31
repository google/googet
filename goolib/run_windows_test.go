//go:build windows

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
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// parentPID returns the parent PID of pid from a Toolhelp process snapshot.
func parentPID(t *testing.T, pid int) int {
	t.Helper()
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		t.Fatalf("CreateToolhelp32Snapshot() error = %v", err)
	}
	defer windows.CloseHandle(snap)
	e := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		if e.ProcessID == uint32(pid) {
			return int(e.ParentProcessID)
		}
	}
	t.Fatalf("process %d not found in Toolhelp snapshot (last error: %v)", pid, err)
	return 0
}

// processAlive reports whether pid exists and has not exited.
func processAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	ev, err := windows.WaitForSingleObject(h, 0)
	return err == nil && ev == uint32(windows.WAIT_TIMEOUT)
}

func TestRunKillsTreeWhenGoogetDies(t *testing.T) {
	// The helper plays googet: it calls Run on an installer that starts a
	// grandchild and hangs. Killing the helper closes its handle to the job.
	h, pid := startGooget(t, "run", nil, nil)
	// A handle opened while the grandchild is known to be alive cannot refer
	// to another process later.
	gc, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		t.Fatalf("OpenProcess(%d) error = %v", pid, err)
	}
	defer windows.CloseHandle(gc)
	if err := h.Process.Kill(); err != nil {
		t.Fatalf("killing helper: %v", err)
	}
	h.Wait()
	if ev, err := windows.WaitForSingleObject(gc, 5000); err != nil || ev != windows.WAIT_OBJECT_0 {
		windows.TerminateProcess(gc, 1)
		t.Errorf("grandchild %d still running 5s after the helper was killed (wait = %v, %v)", pid, ev, err)
	}
}

func TestRunCtrlBreak(t *testing.T) {
	// The helper plays googet (see actAsGooget) in a new process group, the
	// only one the event is sent to; the grandchild inherits that group and
	// survives the event, as a GUI child does, so only Run terminating the job
	// stops it. "stubborn" makes the installer survive the event too; "console"
	// and "console-detached" (without stdout inherited by the grandchild) let
	// the event end the installer with STATUS_CONTROL_C_EXIT before the relay
	// runs, as a console installer does. Ctrl-C is disabled in a new
	// process group, so the test sends Ctrl-Break, which Go also reports as
	// os.Interrupt.
	for _, tt := range []struct {
		name, mode string
	}{
		{"stubborn", "run-stubborn"},
		{"console", "run-stubborn-child"},
		{"console-detached", "run-stubborn-detached"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var stderr syncBuffer
			h, pid := startGooget(t, tt.mode, &stderr, &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP})
			gc, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
			if err != nil {
				t.Fatalf("OpenProcess(%d) error = %v", pid, err)
			}
			defer windows.CloseHandle(gc)
			if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(h.Process.Pid)); err != nil {
				windows.TerminateProcess(gc, 1)
				t.Skipf("cannot send CTRL_BREAK_EVENT, likely because the test has no console: %v", err)
			}
			done := make(chan error, 1)
			go func() { done <- h.Wait() }()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				h.Process.Kill()
				<-done
				t.Fatalf("helper still running 10s after CTRL_BREAK_EVENT\nstderr:\n%s", stderr.String())
			}
			if !strings.Contains(stderr.String(), runReturned) {
				t.Errorf("helper stderr = %q, want %q", stderr.String(), runReturned)
			}
			if got, want := uint32(h.ProcessState.ExitCode()), uint32(windows.STATUS_CONTROL_C_EXIT); got != want {
				t.Errorf("helper exit code = %#x, want %#x", got, want)
			}
			if ev, err := windows.WaitForSingleObject(gc, 5000); err != nil || ev != windows.WAIT_OBJECT_0 {
				windows.TerminateProcess(gc, 1)
				t.Errorf("grandchild %d still running 5s after CTRL_BREAK_EVENT (wait = %v, %v)", pid, ev, err)
			}
		})
	}
}

func TestRunWithoutJob(t *testing.T) {
	// Not parallel, since it replaces newJobFunc for the whole package.
	orig := newJobFunc
	t.Cleanup(func() { newJobFunc = orig })
	newJobFunc = func(windows.Handle) (windows.Handle, error) {
		return 0, errors.New("job objects unavailable")
	}
	// The surviving grandchild holds the output pipe open.
	setWaitDelay(t, 200*time.Millisecond)
	pid, _, err := runHelper(t, "hang", 3*time.Second, nil)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("Run() error = %v, want %v", err, ErrTimeout)
	}
	// Without a job only the command is killed; runHelper kills the grandchild
	// at the end of the test.
	if !processAlive(pid) {
		t.Errorf("grandchild %d was killed, want only the command killed without a job", pid)
	}
	// Nor are there activity counters or dialogs to watch.
	c := helperCmd("true")
	sigs := catchSignals()
	p, err := startContained(c, sigs)
	if err != nil {
		sigs.stop()
		t.Fatalf("startContained() error = %v", err)
	}
	c.Wait()
	sigs.stop()
	p.release()
	if p.activity != nil || p.dialog != nil || p.dialogActivity != nil {
		t.Errorf("startContained() activity, dialog, dialogActivity set = %v, %v, %v without a job, want none",
			p.activity != nil, p.dialog != nil, p.dialogActivity != nil)
	}
}

// ignoreServices makes the rest of a test count no service processes, so
// that unrelated installs on the machine cannot affect it.
func ignoreServices(t *testing.T) {
	t.Helper()
	orig := serviceImages
	t.Cleanup(func() { serviceImages = orig })
	serviceImages = nil
}

func TestRunInactivity(t *testing.T) {
	const limit = spinFor / 3
	ignoreServices(t)
	origMinInactivity, origMinInterval := minInactivity, minInterval
	t.Cleanup(func() { minInactivity, minInterval = origMinInactivity, origMinInterval })
	minInactivity, minInterval = 0, 100*time.Millisecond
	for _, tt := range []struct {
		name    string
		mode    string
		wantErr error
	}{
		// The helper sleeps without output, CPU time or I/O.
		{"inactive", "sleep", ErrInactive},
		// The helper writes nothing for three times the limit but uses CPU.
		{"busy", "spin", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			origTimeout, origLimit, origMode := Timeout, InactivityTimeout, InactivityMode
			t.Cleanup(func() { Timeout, InactivityTimeout, InactivityMode = origTimeout, origLimit, origMode })
			// The timeout is long enough for the spin helper to finish.
			Timeout, InactivityTimeout, InactivityMode = spinFor+4*time.Second, limit, InactivityEnforce
			if err := Run(helperCmd(tt.mode), nil, io.Discard); !errors.Is(err, tt.wantErr) {
				t.Errorf("Run(%s helper) error = %v, want %v", tt.mode, err, tt.wantErr)
			}
		})
	}
}

func TestRunCtrlBreakAfterExit(t *testing.T) {
	// The helper plays googet (see actAsGooget) in a new process group with
	// an installer that exits at once, leaving a grandchild that survives the
	// event but holds the output open. An event that arrives once the
	// installer has exited must neither kill the grandchild nor undo the
	// installer's success, but must still stop googet.
	var stderr syncBuffer
	h, pid := startGooget(t, "run-exit-stubborn", &stderr, &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP})
	gc, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		t.Fatalf("OpenProcess(%d) error = %v", pid, err)
	}
	defer windows.CloseHandle(gc)
	defer windows.TerminateProcess(gc, 1)
	// startContained holds a handle to the installer until the 5s waitDelay
	// ends, so its PID stays valid and waitGone observes its exit.
	installerPID := parentPID(t, pid)
	if !waitGone(installerPID, 5*time.Second) {
		t.Fatalf("installer %d is still running", installerPID)
	}
	if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(h.Process.Pid)); err != nil {
		t.Skipf("cannot send CTRL_BREAK_EVENT, likely because the test has no console: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- h.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		h.Process.Kill()
		<-done
		t.Fatalf("helper still running 10s after CTRL_BREAK_EVENT\nstderr:\n%s", stderr.String())
	}
	if !strings.Contains(stderr.String(), runReturned) {
		t.Errorf("helper stderr = %q, want %q", stderr.String(), runReturned)
	}
	if got, want := uint32(h.ProcessState.ExitCode()), uint32(windows.STATUS_CONTROL_C_EXIT); got != want {
		t.Errorf("helper exit code = %#x, want %#x", got, want)
	}
	if ev, err := windows.WaitForSingleObject(gc, 0); err != nil || ev != uint32(windows.WAIT_TIMEOUT) {
		t.Errorf("grandchild %d was killed by an event that came after the installer exited (wait = %v, %v)", pid, ev, err)
	}
}

// dialogTitle is the title of the windows the dialog helpers create.
const dialogTitle = "googet test dialog"

// dialogText is the distinct body text shown by the MessageBox helpers so
// tests verify Static child text extraction independently of dialogTitle.
const dialogText = "googet test dialog body text"

// childEnv names the binary the "spawn-spin" helper runs a "spin" helper from.
const childEnv = "GOOLIB_TEST_CHILD"

// dialogIOFileEnv names the temp file path that dialog I/O helpers write to.
const dialogIOFileEnv = "GOOLIB_TEST_IO_FILE"

// writeLoop periodically writes more than dialogIOFloorBytes to path so the
// process's I/O counters exceed the per-tick dialog I/O floor.
func writeLoop(path string) {
	payload := bytes.Repeat([]byte("x"), 8192)
	for {
		_ = os.WriteFile(path, payload, 0644)
		time.Sleep(100 * time.Millisecond)
	}
}

// startIOWorker starts an io-worker helper, waits for its readiness byte on
// StderrPipe so the first write is guaranteed to have completed before the
// caller proceeds, and closes the pipe.
func startIOWorker() *exec.Cmd {
	worker := helperCmd("io-worker")
	ready, err := worker.StderrPipe()
	if err != nil {
		fmt.Fprintf(os.Stderr, "StderrPipe: %v\n", err)
		os.Exit(2)
	}
	if err := worker.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "starting io-worker: %v\n", err)
		os.Exit(2)
	}
	if _, err := io.ReadFull(ready, make([]byte, 1)); err != nil {
		fmt.Fprintf(os.Stderr, "waiting for io-worker: %v\n", err)
		os.Exit(2)
	}
	ready.Close()
	return worker
}

// platformHelper runs the Windows-only helperEnv modes, which exit; it returns
// for any other mode.
func platformHelper(mode string) {
	titlePtr, _ := windows.UTF16PtrFromString(dialogTitle)
	textPtr, _ := windows.UTF16PtrFromString(dialogText)
	switch mode {
	case "breakaway":
		// Start a grandchild that leaves the job, as some bootstrappers do,
		// without inheriting stdout, print its PID and hang.
		gc := helperCmd("sleep")
		gc.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_BREAKAWAY_FROM_JOB}
		if err := gc.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "starting a process outside the job: %v\n", err)
			os.Exit(2)
		}
		fmt.Println(gc.Process.Pid)
		time.Sleep(10 * time.Minute)
		os.Exit(0)
	case "spawn-spin":
		c := helperCmd("spin")
		c.Path, c.Args[0] = os.Getenv(childEnv), os.Getenv(childEnv)
		if err := c.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Println(c.Process.Pid)
		c.Wait()
		os.Exit(0)
	case "dialog":
		// Burn CPU time while the message box is open so CPU activity cannot
		// mask the stuck dialog.
		go func() {
			for {
				runtime.Gosched()
			}
		}()
		windows.MessageBox(0, textPtr, titlePtr, windows.MB_OK)
		os.Exit(0)
	case "io-worker":
		path := os.Getenv(dialogIOFileEnv)
		payload := bytes.Repeat([]byte("x"), 8192)
		_ = os.WriteFile(path, payload, 0644)
		// Signal readiness to a parent reading StderrPipe without touching
		// Run's captured stderr.
		_, _ = os.Stderr.Write([]byte{'\n'})
		writeLoop(path)
	case "poll-dialog":
		// Parent writes a temp file every 100ms while its child shows a dialog
		// without doing I/O, matching a waiting wrapper script.
		child := helperCmd("dialog")
		if err := child.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "starting dialog child: %v\n", err)
			os.Exit(2)
		}
		go child.Wait()
		writeLoop(os.Getenv(dialogIOFileEnv))
	case "dialog-io":
		// Dialog owner itself writes >4 KiB every 100ms while showing a dialog.
		go writeLoop(os.Getenv(dialogIOFileEnv))
		windows.MessageBox(0, textPtr, titlePtr, windows.MB_OK)
		os.Exit(0)
	case "dialog-child-io":
		// Dialog owner shows a dialog while its own child does periodic I/O.
		child := startIOWorker()
		go child.Wait()
		windows.MessageBox(0, textPtr, titlePtr, windows.MB_OK)
		os.Exit(0)
	case "spawn-io-and-exit":
		// Intermediate process that starts an io-worker and exits immediately
		// so the worker becomes an orphan in the job.
		_ = startIOWorker()
		os.Exit(0)
	case "run-waiting":
		actAsWaitingGooget()
	case "poll-wait", "parent-io", "child-io":
		pollWait(mode)
	case "dialog-orphan-io":
		// Wait for the intermediate process to exit before showing the dialog
		// so the io-worker is a live orphan created after the dialog owner.
		mid := helperCmd("spawn-io-and-exit")
		if err := mid.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "spawn-io-and-exit failed: %v\n", err)
			os.Exit(2)
		}
		windows.MessageBox(0, textPtr, titlePtr, windows.MB_OK)
		os.Exit(0)
	case "hidden-helper-window", "hidden-modal-dialog":
		// Create a standard dialog window without WS_VISIBLE and keep it,
		// which needs no message loop. Without WS_EX_DLGMODALFRAME it is like
		// the hidden helper windows of .NET and GDI+, and not a dialog even
		// when nobody can answer one. With it, it is like the MessageBox
		// windows of session 0 on Windows 11, a dialog when nobody can answer.
		runtime.LockOSThread()
		var exStyle uintptr
		if mode == "hidden-modal-dialog" {
			exStyle = wsExDlgModalFrame
		}
		class, _ := windows.UTF16PtrFromString(dialogClass)
		hwnd, _, err := windows.NewLazySystemDLL("user32.dll").NewProc("CreateWindowExW").Call(
			exStyle, uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(titlePtr)), 0, 0, 0, 0, 0, 0, 0, 0, 0)
		if hwnd == 0 {
			fmt.Fprintf(os.Stderr, "CreateWindowExW failed: %v\n", err)
			os.Exit(1)
		}
		time.Sleep(10 * time.Minute)
		os.Exit(0)
	}
}

func TestRunBreakawayChild(t *testing.T) {
	// Outside any job the flag has no effect, but a job around the test that
	// forbids breakaway, as on some CI runners, would make the helper fail
	// for reasons unrelated to Run.
	c := helperCmd("true")
	c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_BREAKAWAY_FROM_JOB}
	if err := c.Run(); err != nil {
		t.Skipf("cannot start a process with CREATE_BREAKAWAY_FROM_JOB from the test: %v", err)
	}
	setWaitDelay(t, 200*time.Millisecond)
	// Without JOB_OBJECT_LIMIT_BREAKAWAY_OK the helper cannot start its
	// grandchild and exits with code 2 before printing a PID.
	pid, _, err := runHelper(t, "breakaway", 3*time.Second, nil)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("Run() error = %v, want %v", err, ErrTimeout)
	}
	// The grandchild left the job, so killing the job on timeout spares it;
	// runHelper kills it at the end of the test.
	if !processAlive(pid) {
		t.Errorf("grandchild %d, started outside the job, was killed on timeout", pid)
	}
}

func TestRunDialog(t *testing.T) {
	ignoreServices(t)
	origTimeout, origLimit, origMode, origGrace := Timeout, InactivityTimeout, InactivityMode, dialogGrace
	origMinInactivity, origIsUnattended := minInactivity, isUnattended
	t.Cleanup(func() {
		Timeout, InactivityTimeout, InactivityMode, dialogGrace = origTimeout, origLimit, origMode, origGrace
		minInactivity, isUnattended = origMinInactivity, origIsUnattended
	})
	// Dialogs are sampled every 1s (6s/6) and acted on at 2s, before the
	// helper can become inactive at 6s. Whether this runs in session 0 varies,
	// so nobody answering is forced.
	Timeout, InactivityTimeout, InactivityMode, dialogGrace = 30*time.Second, 6*time.Second, InactivityEnforce, 2*time.Second
	minInactivity, isUnattended = 0, func() bool { return true }
	for _, tt := range []struct {
		mode     string
		wantErr  error
		wantText bool
	}{
		{"dialog", ErrDialog, true},
		// A hidden helper window is not a dialog, so six idle ticks after
		// CreateWindowExW reach InactivityTimeout instead.
		{"hidden-helper-window", ErrInactive, false},
		// A hidden one with WS_EX_DLGMODALFRAME is, since nobody can answer;
		// it has no Static children, so the error carries the title only.
		{"hidden-modal-dialog", ErrDialog, false},
	} {
		t.Run(tt.mode, func(t *testing.T) {
			err := Run(helperCmd(tt.mode), nil, io.Discard)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("Run(%s helper) error = %v, want %v", tt.mode, err, tt.wantErr)
			}
			if tt.wantErr == ErrDialog && (err == nil || !strings.Contains(err.Error(), dialogTitle)) {
				t.Errorf("Run(%s helper) error = %v, want the title %q", tt.mode, err, dialogTitle)
			}
			if tt.wantText && (err == nil || !strings.Contains(err.Error(), dialogText)) {
				t.Errorf("Run(%s helper) error = %v, want the body text %q", tt.mode, err, dialogText)
			}
		})
	}
}

// dialogIOFile returns a temp file path in t.TempDir and waits briefly for
// terminated job processes to release it before t.TempDir removes the dir.
func dialogIOFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "io.dat")
	t.Cleanup(func() {
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			err := os.Remove(path)
			if err == nil || errors.Is(err, os.ErrNotExist) {
				return
			}
		}
	})
	return path
}

func TestRunDialogOwnerIO(t *testing.T) {
	ignoreServices(t)
	origTimeout, origLimit, origMode, origGrace := Timeout, InactivityTimeout, InactivityMode, dialogGrace
	origMinInactivity, origIsUnattended := minInactivity, isUnattended
	t.Cleanup(func() {
		Timeout, InactivityTimeout, InactivityMode, dialogGrace = origTimeout, origLimit, origMode, origGrace
		minInactivity, isUnattended = origMinInactivity, origIsUnattended
	})
	// Dialogs are sampled every 1s (6s/6) and acted on at 2s.
	InactivityTimeout, InactivityMode, dialogGrace = 6*time.Second, InactivityEnforce, 2*time.Second
	minInactivity, isUnattended = 0, func() bool { return true }

	for _, tt := range []struct {
		name     string
		mode     string
		timeout  time.Duration
		wantErr  error
		wantDesc bool
	}{
		// A parent polling a file every 100ms must not hide its child's dialog.
		{name: "poll_dialog", mode: "poll-dialog", timeout: 20 * time.Second, wantErr: ErrDialog, wantDesc: true},
		// A dialog owner itself doing >4 KiB I/O every 100ms is busy.
		{name: "dialog_io", mode: "dialog-io", timeout: 7 * time.Second, wantErr: ErrTimeout},
		// A child of the dialog owner doing >4 KiB I/O every 100ms is busy.
		{name: "dialog_child_io", mode: "dialog-child-io", timeout: 7 * time.Second, wantErr: ErrTimeout},
		// An orphaned worker started by the owner doing >4 KiB I/O is busy.
		{name: "dialog_orphan_io", mode: "dialog-orphan-io", timeout: 7 * time.Second, wantErr: ErrTimeout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			origSubTimeout := Timeout
			t.Cleanup(func() { Timeout = origSubTimeout })
			Timeout = tt.timeout
			c := helperCmd(tt.mode)
			c.Env = append(c.Env, dialogIOFileEnv+"="+dialogIOFile(t))
			err := Run(c, nil, io.Discard)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("Run(%s helper) error = %v, want %v", tt.mode, err, tt.wantErr)
			}
			if tt.wantDesc {
				if err == nil || !strings.Contains(err.Error(), dialogTitle) || !strings.Contains(err.Error(), dialogText) {
					t.Errorf("Run(%s helper) error = %v, want title %q and text %q", tt.mode, err, dialogTitle, dialogText)
				}
			}
		})
	}
}

func TestJobDialogRepeated(t *testing.T) {
	c := helperCmd("dialog")
	if err := c.Start(); err != nil {
		t.Fatalf("starting dialog helper: %v", err)
	}
	t.Cleanup(func() {
		c.Process.Kill()
		c.Wait()
	})
	pid := uint32(c.Process.Pid)
	proc, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		t.Fatalf("OpenProcess(%d) error = %v", pid, err)
	}
	t.Cleanup(func() { windows.CloseHandle(proc) })
	job, err := newJob(proc)
	if err != nil {
		t.Fatalf("newJob(%d) error = %v", pid, err)
	}
	t.Cleanup(func() {
		windows.TerminateJobObject(job, 1)
		windows.CloseHandle(job)
	})
	var first, last dialogInfo
	var found, lastOK bool
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		info, ok := jobDialog(job, true)
		last, lastOK = info, ok
		if ok && info.title == dialogTitle && info.text == dialogText {
			first, found = info, true
			break
		}
	}
	if !found {
		t.Fatalf("jobDialog() did not find dialog %q (%q) within 10s (last = %+v, ok = %v)", dialogTitle, dialogText, last, lastOK)
	}
	if first.owner != pid {
		t.Fatalf("jobDialog() owner = %d, want %d", first.owner, pid)
	}
	// Exceed the ~2000-entry windows.NewCallback limit to verify callbacks are
	// allocated once at package init rather than per call.
	const calls = 2150
	for i := range calls {
		got, ok := jobDialog(job, true)
		if !ok || got != first {
			t.Fatalf("jobDialog() call %d = (%+v, %v), want (%+v, true)", i+1, got, ok, first)
		}
	}
	sample, err := jobDialogActivity(job, "dialog", onceWarn(func(string, ...any) {}), first.owner)
	if err != nil {
		t.Fatalf("jobDialogActivity() error = %v, want nil", err)
	}
	if sample.strict < 1 {
		t.Errorf("jobDialogActivity() strict = %d, want >= 1 (TotalProcesses)", sample.strict)
	}
}

func TestJobPIDsWith(t *testing.T) {
	const headerWords = int(unsafe.Sizeof(jobPIDListHeader{}) / unsafe.Sizeof(uintptr(0)))
	fill := func(buf []uintptr, assigned uint32, pids []uint32) (r uintptr, err error) {
		slots := buf[headerWords:]
		hdr := (*jobPIDListHeader)(unsafe.Pointer(&buf[0]))
		hdr.Assigned = assigned
		listed := min(len(pids), len(slots))
		hdr.Listed = uint32(listed)
		for i := range listed {
			slots[i] = uintptr(pids[i])
		}
		if int(assigned) > len(slots) {
			return 0, windows.ERROR_MORE_DATA
		}
		return 1, nil
	}

	t.Run("grows_on_error_more_data_to_complete", func(t *testing.T) {
		want := []uint32{11, 22, 33, 44, 55}
		calls := 0
		pids, complete, err := jobPIDsWith(2, func(buf []uintptr) (uintptr, error) {
			calls++
			return fill(buf, uint32(len(want)), want)
		})
		if err != nil || !complete {
			t.Fatalf("jobPIDsWith() = (%v, complete=%v, err=%v), want complete=true, err=nil", pids, complete, err)
		}
		if calls != 2 {
			t.Errorf("jobPIDsWith() calls = %d, want 2", calls)
		}
		if !slices.Equal(pids, want) {
			t.Errorf("jobPIDsWith() pids = %v, want %v", pids, want)
		}
	})

	t.Run("truncates_when_assigned_exceeds_max_job_pids", func(t *testing.T) {
		calls := 0
		pids, complete, err := jobPIDsWith(2, func(buf []uintptr) (uintptr, error) {
			calls++
			return fill(buf, maxJobPIDs+10, []uint32{101, 202, 303})
		})
		if err != nil || complete {
			t.Fatalf("jobPIDsWith() = (%v, complete=%v, err=%v), want complete=false, err=nil", pids, complete, err)
		}
		if calls != 1 {
			t.Errorf("jobPIDsWith() calls = %d, want 1", calls)
		}
		if !slices.Equal(pids, []uint32{101, 202}) {
			t.Errorf("jobPIDsWith() pids = %v, want [101 202]", pids)
		}
	})

	t.Run("truncates_after_retry_limit", func(t *testing.T) {
		calls := 0
		pids, complete, err := jobPIDsWith(2, func(buf []uintptr) (uintptr, error) {
			calls++
			slots := len(buf) - headerWords
			return fill(buf, uint32(slots+5), []uint32{7, 8})
		})
		if err != nil || complete {
			t.Fatalf("jobPIDsWith() = (%v, complete=%v, err=%v), want complete=false, err=nil", pids, complete, err)
		}
		if calls != 3 {
			t.Errorf("jobPIDsWith() calls = %d, want 3 (attempts 0..2)", calls)
		}
		if !slices.Equal(pids, []uint32{7, 8}) {
			t.Errorf("jobPIDsWith() pids = %v, want [7 8]", pids)
		}
	})

	t.Run("error_returned_and_error_success_normalized", func(t *testing.T) {
		if _, _, err := jobPIDsWith(2, func([]uintptr) (uintptr, error) {
			return 0, windows.ERROR_ACCESS_DENIED
		}); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			t.Errorf("jobPIDsWith(ERROR_ACCESS_DENIED) err = %v, want ERROR_ACCESS_DENIED", err)
		}
		if _, _, err := jobPIDsWith(2, func([]uintptr) (uintptr, error) {
			return 0, windows.ERROR_SUCCESS
		}); err == nil || errors.Is(err, windows.ERROR_SUCCESS) {
			t.Errorf("jobPIDsWith(ERROR_SUCCESS) err = %v, want non-nil normalized error", err)
		}
	})
}

// helperCopyCmd is like helperCmd but runs a copy of the test binary exe at
// path, so that its processes can be told apart from the test's.
func helperCopyCmd(t *testing.T, exe, path, mode string) *exec.Cmd {
	t.Helper()
	b, err := os.ReadFile(exe)
	if err != nil {
		t.Fatalf("os.ReadFile(%q) error = %v", exe, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("os.MkdirAll(%q) error = %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, b, 0755); err != nil {
		t.Fatalf("os.WriteFile(%q) error = %v", path, err)
	}
	c := helperCmd(mode)
	c.Path, c.Args[0] = path, path
	return c
}

func TestRunServiceActivity(t *testing.T) {
	const limit = spinFor / 6
	origTimeout, origLimit, origMode, origWindir := Timeout, InactivityTimeout, InactivityMode, windowsDir
	origMinInactivity, origMinInterval := minInactivity, minInterval
	t.Cleanup(func() {
		Timeout, InactivityTimeout, InactivityMode, windowsDir = origTimeout, origLimit, origMode, origWindir
		minInactivity, minInterval = origMinInactivity, origMinInterval
	})
	InactivityTimeout, InactivityMode = limit, InactivityEnforce
	minInactivity, minInterval = 0, 100*time.Millisecond
	// Copies of the test binary in a fake Windows directory play the service
	// processes. Real ones on the machine are outside it, so they do not count.
	// Placing windir inside t.TempDir keeps ..\msiexec.exe inside the test dir.
	windir := filepath.Join(t.TempDir(), "Windows")
	windowsDir = func() (string, error) { return windir, nil }
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() error = %v", err)
	}
	for _, tt := range []struct {
		name, image, mode string
		// wantChildPID is set for a helper that prints the PID of its child.
		wantChildPID bool
		// wantErr is ErrTimeout if the helper counts as activity, so that
		// only the hard timeout ends the command, and ErrInactive if not.
		wantErr error
	}{
		// The spinner runs outside the job, like the Windows Installer
		// service, and uses CPU for longer than the timeout. Matching ignores
		// case.
		{"service process", `System32\MSIEXEC.EXE`, "spin", false, ErrTimeout},
		{"WOW64 service process", `SysWOW64\msiexec.exe`, "spin", false, ErrTimeout},
		{"servicing worker", `WinSxS\amd64_component\TiWorker.exe`, "spin", false, ErrTimeout},
		// The spinner, named like the test binary, is started by a service
		// process, as a custom action is.
		{"descendant", `servicing\TrustedInstaller.exe`, "spawn-spin", true, ErrTimeout},
		// A spinner with a service name but elsewhere is not a service
		// process.
		{"service name in another directory", `Temp\msiexec.exe`, "spin", false, ErrInactive},
		{"service name in a subdirectory", `System32\spool\drivers\color\msiexec.exe`, "spin", false, ErrInactive},
		{"service name too deep", `WinSxS\a\b\TiWorker.exe`, "spin", false, ErrInactive},
		{"service name outside the Windows directory", `..\msiexec.exe`, "spin", false, ErrInactive},
	} {
		t.Run(tt.name, func(t *testing.T) {
			origSubTimeout := Timeout
			t.Cleanup(func() { Timeout = origSubTimeout })
			c := helperCopyCmd(t, exe, filepath.Join(windir, tt.image), tt.mode)
			c.Env = append(c.Env, childEnv+"="+exe)
			var out io.Reader
			if tt.wantChildPID {
				var err error
				out, err = c.StdoutPipe()
				if err != nil {
					t.Fatalf("StdoutPipe() error = %v", err)
				}
			}
			if err := c.Start(); err != nil {
				t.Fatalf("Start(%s helper) error = %v", tt.mode, err)
			}
			t.Cleanup(func() {
				c.Process.Kill()
				c.Wait()
			})
			if out != nil {
				line, rerr := bufio.NewReader(out).ReadString('\n')
				pid, perr := strconv.Atoi(strings.TrimSpace(line))
				if rerr != nil || perr != nil {
					t.Fatalf("spawn-spin printed %q (read error: %v, parse error: %v), want child PID", line, rerr, perr)
				}
				childProc, ferr := os.FindProcess(pid)
				if ferr != nil {
					t.Fatalf("os.FindProcess(%d) error = %v", pid, ferr)
				}
				t.Cleanup(func() {
					childProc.Kill()
					childProc.Wait()
				})
			}
			// The hard timeout ends a command that is never found inactive,
			// and inactivity ends one long before it otherwise.
			Timeout = 3 * limit
			if tt.wantErr == ErrInactive {
				Timeout = 12 * limit
			}
			if err := Run(helperCmd("sleep"), nil, io.Discard); !errors.Is(err, tt.wantErr) {
				t.Errorf("Run(sleep helper) with a busy %s error = %v, want %v", tt.name, err, tt.wantErr)
			}
		})
	}
}

func TestFiletimeTicksAndIOTotal(t *testing.T) {
	ft := windows.Filetime{HighDateTime: 0x12345678, LowDateTime: 0x9abcdef0}
	if got, want := filetimeTicks(ft), uint64(0x123456789abcdef0); got != want {
		t.Errorf("filetimeTicks(%+v) = %#x, want %#x", ft, got, want)
	}
	ioc := windows.IO_COUNTERS{
		ReadOperationCount:  1,
		WriteOperationCount: 2,
		OtherOperationCount: 4,
		ReadTransferCount:   8,
		WriteTransferCount:  16,
		OtherTransferCount:  32,
	}
	if gotOps, gotBytes := ioOpsAndBytes(ioc); gotOps != 7 || gotBytes != 56 {
		t.Errorf("ioOpsAndBytes(%+v) = (%d, %d), want (7, 56)", ioc, gotOps, gotBytes)
	}
	if got, want := ioTotal(ioc), uint64(63); got != want {
		t.Errorf("ioTotal(%+v) = %d, want %d", ioc, got, want)
	}
}

func TestProcessActivity(t *testing.T) {
	pid := windows.GetCurrentProcessId()
	s1 := processActivity(pid)
	if !s1.ok || s1.created == 0 {
		t.Fatalf("processActivity(%d) = %+v, want ok and a non-zero creation time", pid, s1)
	}
	if s1.exited || s1.readErr != nil || s1.ioErr != nil {
		t.Errorf("processActivity(%d) exited=%v readErr=%v ioErr=%v, want false, nil, nil", pid, s1.exited, s1.readErr, s1.ioErr)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() error = %v", err)
	}
	if s1.imageErr != nil || !strings.EqualFold(normWinPath(s1.image), normWinPath(exe)) {
		t.Errorf("processActivity(%d) image = %q, %v, want %q", pid, s1.image, s1.imageErr, exe)
	}
	if err := os.WriteFile(filepath.Join(t.TempDir(), "io"), []byte("activity"), 0644); err != nil {
		t.Fatalf("os.WriteFile() error = %v", err)
	}
	s2 := processActivity(pid)
	if !s2.ok {
		t.Fatalf("processActivity(%d) after write ok = false, want true", pid)
	}
	if s2.exited || s2.readErr != nil || s2.ioErr != nil {
		t.Errorf("processActivity(%d) after write exited=%v readErr=%v ioErr=%v, want false, nil, nil", pid, s2.exited, s2.readErr, s2.ioErr)
	}
	if s2.ioOps <= s1.ioOps || s2.ioBytes <= s1.ioBytes {
		t.Errorf("processActivity(%d) ioOps/ioBytes before/after write = (%d,%d) -> (%d,%d), want both growing",
			pid, s1.ioOps, s1.ioBytes, s2.ioOps, s2.ioBytes)
	}
}

func TestWindowsDirServiceImages(t *testing.T) {
	windir, err := windowsDir()
	if err != nil {
		t.Fatalf("windowsDir() error = %v", err)
	}
	msiexec := filepath.Join(windir, "System32", "msiexec.exe")
	if _, err := os.Stat(msiexec); err != nil {
		t.Fatalf("os.Stat(%q) error = %v", msiexec, err)
	}
	if !isServiceImage(serviceImages, msiexec, windir) {
		t.Errorf("isServiceImage(%q, %q) = false, want true", msiexec, windir)
	}
	wow64 := filepath.Join(windir, "SysWOW64", "msiexec.exe")
	if _, err := os.Stat(wow64); err == nil && !isServiceImage(serviceImages, wow64, windir) {
		t.Errorf("isServiceImage(%q, %q) = false, want true", wow64, windir)
	}
	tempCopy := filepath.Join(os.TempDir(), "msiexec.exe")
	if isServiceImage(serviceImages, tempCopy, windir) {
		t.Errorf("isServiceImage(%q, %q) = true, want false", tempCopy, windir)
	}
}

func TestServiceActivityWindowsDirError(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() error = %v", err)
	}
	c := helperCopyCmd(t, exe, filepath.Join(t.TempDir(), "msiexec.exe"), "sleep")
	if err := c.Start(); err != nil {
		t.Fatalf("Start(sleep helper) error = %v", err)
	}
	t.Cleanup(func() {
		c.Process.Kill()
		c.Wait()
	})
	orig := windowsDir
	t.Cleanup(func() { windowsDir = orig })
	windowsDir = func() (string, error) { return "", errors.New("windows directory unavailable") }
	warns := 0
	warnOnce := onceWarn(func(string, ...any) { warns++ })
	for i := 0; i < 2; i++ {
		cpu, ioCount, err := serviceActivity("setup.exe", warnOnce)
		if cpu != 0 || ioCount != 0 || err != nil {
			t.Errorf("call %d: serviceActivity() = %d, %d, %v, want 0, 0, nil", i+1, cpu, ioCount, err)
		}
	}
	if warns != 1 {
		t.Errorf("serviceActivity() warnings = %d, want 1", warns)
	}
}

func TestUnattended(t *testing.T) {
	got, err := unattended()
	if err != nil {
		t.Fatalf("unattended() error = %v, want nil", err)
	}
	// Outside session 0 the result depends on the window station, which the
	// test does not control.
	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err != nil {
		t.Fatalf("ProcessIdToSessionId() error = %v", err)
	}
	if session == 0 && !got {
		t.Errorf("unattended() = false in session 0, want true")
	}
}

func TestProcessActivityExited(t *testing.T) {
	c := helperCmd("true")
	if err := c.Start(); err != nil {
		t.Fatalf("starting true helper: %v", err)
	}
	pid := uint32(c.Process.Pid)
	// Keep a handle open across Wait so the kernel process object outlives the
	// process and exercises the STATUS_PENDING check, not just OpenProcess
	// failing once the last handle closes.
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		c.Wait()
		t.Fatalf("OpenProcess(%d) error = %v", pid, err)
	}
	defer windows.CloseHandle(h)
	if err := c.Wait(); err != nil {
		t.Fatalf("waiting for true helper: %v", err)
	}
	if s := processActivity(pid); s.ok || !s.exited || s.imageErr != nil || s.readErr != nil || s.ioErr != nil {
		t.Errorf("processActivity(%d) = %+v with open handle to exited process, want ok=false, exited=true, and nil errors", pid, s)
	}
	// PID 0 (System Idle Process) deterministically fails OpenProcess with
	// ERROR_INVALID_PARAMETER without risking kernel PID reuse after closing
	// the last handle to pid.
	if s := processActivity(0); s.ok || !s.exited || s.imageErr != nil || s.readErr != nil || s.ioErr != nil {
		t.Errorf("processActivity(0) = %+v for non-openable PID 0, want ok=false, exited=true, and nil errors", s)
	}
}

// waitCtrlEnv names the file that the waiting-parent installers poll; they
// exit once it holds "stop".
const waitCtrlEnv = "GOOLIB_TEST_WAIT_CTRL"

// waitInstallerEnv and waitModeEnv name the installer that the "run-waiting"
// helper runs and the inactivity mode it runs it with.
const (
	waitInstallerEnv = "GOOLIB_TEST_WAIT_INSTALLER"
	waitModeEnv      = "GOOLIB_TEST_WAIT_MODE"
)

// waitLimit is the inactivity limit of the "run-waiting" helper, which samples
// it every 2s, so that the parent CPU floor of 20ms per interval is above the
// clock tick of about 15.6ms in which Windows charges CPU time.
const waitLimit = 12 * time.Second

// waitTimeout is the installtimeout of the "run-waiting" helper, which tests
// stop long before.
const waitTimeout = 3 * time.Minute

// waitResult prefixes the line on which the "run-waiting" helper reports
// what Run returned.
const waitResult = "run-waiting: Run() = "

// waitingWarning is part of the warning about a command whose only activity
// comes from parent processes waiting for their children.
const waitingWarning = "except parent processes waiting for their children ("

// actAsWaitingGooget plays googet running the installer named by
// waitInstallerEnv with the inactivity mode named by waitModeEnv, ignoring
// service processes, so that its warnings reach its stderr. It reports what
// Run returned on stderr and exits.
func actAsWaitingGooget() {
	serviceImages = nil
	// An idle Go helper may be charged a clock tick of CPU time now and then.
	minInactivity, minLeafCPU = 0, 50*time.Millisecond
	Timeout, InactivityTimeout, InactivityMode = waitTimeout, waitLimit, os.Getenv(waitModeEnv)
	err := Run(helperCmd(os.Getenv(waitInstallerEnv)), nil, io.Discard)
	fmt.Fprintf(os.Stderr, "%s%v\n", waitResult, err)
	os.Exit(0)
}

// pollWait plays an installer script that starts a child and waits for it by
// reading the few bytes of the file named by waitCtrlEnv twice a second,
// which moves the job's I/O counters on every tick but stays within the
// parent floors. The child sleeps, except for "child-io", where it writes
// more than the leaf floors. For "parent-io", the parent also writes more
// than the parent floors. Once the file holds "stop", it kills the child and
// exits.
func pollWait(mode string) {
	var child *exec.Cmd
	if mode == "child-io" {
		child = startIOWorker()
	} else {
		child = helperCmd("sleep")
		if err := child.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "starting sleep child: %v\n", err)
			os.Exit(2)
		}
	}
	ctrl := os.Getenv(waitCtrlEnv)
	payload := bytes.Repeat([]byte("x"), 64<<10)
	for {
		// A read that fails while the test rewrites the file is retried.
		if b, err := os.ReadFile(ctrl); err == nil && string(b) == "stop" {
			child.Process.Kill()
			child.Wait()
			os.Exit(0)
		}
		if mode == "parent-io" {
			_ = os.WriteFile(ctrl+".out", payload, 0644)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func TestRunWaitingParents(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() error = %v", err)
	}
	for _, tt := range []struct {
		name, installer, mode string
		wantWarning           bool
	}{
		// The parent only polls while its child sleeps, so the job's counters
		// keep moving but only a waiting parent moves them.
		{"poll-wait monitor", "poll-wait", InactivityMonitor, true},
		{"poll-wait enforce", "poll-wait", InactivityEnforce, true},
		{"parent-io", "parent-io", InactivityEnforce, false},
		{"child-io", "child-io", InactivityEnforce, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Each helper plays googet in its own process, with its own
			// settings, so the cases can run at the same time.
			t.Parallel()
			dir := t.TempDir()
			ctrl := filepath.Join(dir, "ctrl")
			if err := os.WriteFile(ctrl, []byte("run"), 0644); err != nil {
				t.Fatalf("os.WriteFile(%q) error = %v", ctrl, err)
			}
			var stderr syncBuffer
			h := helperCmd("run-waiting")
			h.Env = append(h.Env, waitInstallerEnv+"="+tt.installer, waitModeEnv+"="+tt.mode, waitCtrlEnv+"="+ctrl, dialogIOFileEnv+"="+filepath.Join(dir, "io.dat"))
			h.Stderr = &stderr
			if err := h.Start(); err != nil {
				t.Fatalf("starting run-waiting helper: %v", err)
			}
			done := make(chan error, 1)
			go func() { done <- h.Wait() }()
			t.Cleanup(func() {
				h.Process.Kill()
				<-done
				// Let the killed installers release the files in dir.
				time.Sleep(500 * time.Millisecond)
			})
			// Wait for the warning, which needs the limit after the child
			// started and may be delayed if an idle helper is charged a clock
			// tick, or for three times the limit if none is expected.
			wait := 3 * waitLimit
			if tt.wantWarning {
				wait = 6 * waitLimit
			}
			for deadline := time.Now().Add(wait); time.Now().Before(deadline) && !(tt.wantWarning && strings.Contains(stderr.String(), waitingWarning)); {
				select {
				case err := <-done:
					done <- err
					t.Fatalf("run-waiting helper exited early (%v)\nstderr:\n%s", err, stderr.String())
				case <-time.After(100 * time.Millisecond):
				}
			}
			if err := os.WriteFile(ctrl, []byte("stop"), 0644); err != nil {
				t.Fatalf("os.WriteFile(%q) error = %v", ctrl, err)
			}
			select {
			case err := <-done:
				done <- err
				if err != nil {
					t.Fatalf("run-waiting helper error = %v\nstderr:\n%s", err, stderr.String())
				}
			case <-time.After(30 * time.Second):
				t.Fatalf("run-waiting helper still running 30s after being stopped\nstderr:\n%s", stderr.String())
			}
			out := stderr.String()
			if !strings.Contains(out, waitResult+"<nil>") {
				t.Errorf("run-waiting helper stderr = %q, want %q", out, waitResult+"<nil>")
			}
			want := 0
			if tt.wantWarning {
				want = 1
			}
			if got := strings.Count(out, waitingWarning); got != want {
				t.Errorf("run-waiting helper logged %d warnings about waiting parents, want %d\nstderr:\n%s", got, want, out)
			}
			// The real gather names the waiting parent by its image name.
			if tt.wantWarning && !strings.Contains(strings.ToLower(out), strings.ToLower(waitingWarning+filepath.Base(exe)+" ")) {
				t.Errorf("run-waiting helper stderr = %q, want the waiting parent named %q", out, filepath.Base(exe))
			}
			for _, unwanted := range []string{"Cannot tell parent processes", "it would have been killed"} {
				if strings.Contains(out, unwanted) {
					t.Errorf("run-waiting helper stderr = %q, want nothing containing %q", out, unwanted)
				}
			}
		})
	}
}

// procGetProcessHandleCount reads the number of open handles of a process.
var procGetProcessHandleCount = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessHandleCount")

// handleCount returns the number of handles this process has open.
func handleCount(t *testing.T) uint32 {
	t.Helper()
	var n uint32
	if r, _, err := procGetProcessHandleCount.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&n))); r == 0 {
		t.Fatalf("GetProcessHandleCount() error = %v", err)
	}
	return n
}

func TestGatherJob(t *testing.T) {
	// The installer starts a grandchild in its job, prints its PID and hangs.
	c := helperCmd("hang")
	out, err := c.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe() error = %v", err)
	}
	sigs := catchSignals()
	p, err := startContained(c, sigs)
	if err != nil {
		sigs.stop()
		t.Fatalf("startContained() error = %v", err)
	}
	t.Cleanup(func() {
		p.kill()
		c.Wait()
		sigs.stop()
		p.release()
	})
	line, rerr := bufio.NewReader(out).ReadString('\n')
	gc, perr := strconv.Atoi(strings.TrimSpace(line))
	if rerr != nil || perr != nil {
		t.Fatalf("hang helper printed %q (read error: %v), want a grandchild PID", line, rerr)
	}
	if p.work == nil {
		t.Fatal("startContained() work = nil with a job, want a gatherer")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() error = %v", err)
	}
	installer, grandchild := uint32(c.Process.Pid), uint32(gc)
	snap, err := p.work()
	if err != nil {
		t.Fatalf("work() error = %v", err)
	}
	if !snap.complete || !snap.members[installer] || !snap.members[grandchild] {
		t.Errorf("work() complete = %v, members = %v, want a complete list with %d and %d", snap.complete, snap.members, installer, grandchild)
	}
	if got := snap.parent[grandchild]; got != installer || !slices.Contains(snap.children[installer], grandchild) {
		t.Errorf("work() parent of %d = %d, children of %d = %v, want each linked to the other", grandchild, got, installer, snap.children[installer])
	}
	for _, pid := range []uint32{installer, grandchild} {
		if got := snap.names[pid]; !strings.EqualFold(got, filepath.Base(exe)) {
			t.Errorf("work() name of %d = %q, want %q", pid, got, filepath.Base(exe))
		}
	}
	for pid := range snap.members {
		if s := snap.samples[pid]; !s.ok || s.created == 0 || s.created > snap.taken || s.ioErr != nil {
			t.Errorf("work() sample of %d = %+v, taken = %d, want a readable process created no later than taken", pid, s, snap.taken)
		}
	}
	if snap.totalProcesses < 2 {
		t.Errorf("work() totalProcesses = %d, want at least 2", snap.totalProcesses)
	}
	g := jobGraph{parent: snap.parent, children: snap.children, names: snap.names, samples: snap.samples, taken: snap.taken}
	if !g.hasLiveChild(installer, notWaitedChild) || g.hasLiveChild(grandchild, notWaitedChild) {
		t.Errorf("hasLiveChild(installer %d, grandchild %d) = %v, %v, want true, false", installer, grandchild, g.hasLiveChild(installer, notWaitedChild), g.hasLiveChild(grandchild, notWaitedChild))
	}
	// Counters never go down, and no handle outlives a gather.
	const calls = 300
	before := handleCount(t)
	prev := snap
	for i := range calls {
		cur, err := p.work()
		if err != nil {
			t.Fatalf("work() call %d error = %v", i+1, err)
		}
		if cur.totalProcesses < prev.totalProcesses {
			t.Fatalf("work() call %d totalProcesses = %d, was %d", i+1, cur.totalProcesses, prev.totalProcesses)
		}
		for _, pid := range []uint32{installer, grandchild} {
			s, ps := cur.samples[pid], prev.samples[pid]
			if s.created != ps.created || s.cpu < ps.cpu || s.ioOps < ps.ioOps || s.ioBytes < ps.ioBytes {
				t.Fatalf("work() call %d sample of %d = %+v, was %+v, want the same process with counters that never go down", i+1, pid, s, ps)
			}
		}
		prev = cur
	}
	// The Go runtime may open a few handles of its own, such as for new
	// threads, but a leak in every gather would add hundreds.
	if after := handleCount(t); after > before+calls/6 {
		t.Errorf("handle count after %d gathers = %d, was %d, want no growth with the number of gathers", calls, after, before)
	}
}

func TestStartContainedWorkWithoutJob(t *testing.T) {
	// Not parallel, since it replaces newJobFunc for the whole package.
	orig := newJobFunc
	t.Cleanup(func() { newJobFunc = orig })
	newJobFunc = func(windows.Handle) (windows.Handle, error) {
		return 0, errors.New("job objects unavailable")
	}
	c := helperCmd("true")
	sigs := catchSignals()
	p, err := startContained(c, sigs)
	if err != nil {
		sigs.stop()
		t.Fatalf("startContained() error = %v", err)
	}
	c.Wait()
	sigs.stop()
	p.release()
	if p.work != nil {
		t.Error("startContained() work set without a job, want nil")
	}
}
