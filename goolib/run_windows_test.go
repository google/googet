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
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	if p.activity != nil || p.dialog != nil {
		t.Errorf("startContained() activity, dialog set = %v, %v without a job, want neither", p.activity != nil, p.dialog != nil)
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

// dialogTitle is the title of the windows the "dialog", "hidden-helper-window"
// and "hidden-modal-dialog" helpers create.
const dialogTitle = "googet test dialog"

// childEnv names the binary the "spawn-spin" helper runs a "spin" helper from.
const childEnv = "GOOLIB_TEST_CHILD"

// platformHelper runs the Windows-only helperEnv modes, which exit; it returns
// for any other mode.
func platformHelper(mode string) {
	s, _ := windows.UTF16PtrFromString(dialogTitle)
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
		windows.MessageBox(0, s, s, windows.MB_OK)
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
			exStyle, uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(s)), 0, 0, 0, 0, 0, 0, 0, 0, 0)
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
		mode    string
		wantErr error
	}{
		{"dialog", ErrDialog},
		// A hidden helper window is not a dialog, so six idle ticks after
		// CreateWindowExW reach InactivityTimeout instead.
		{"hidden-helper-window", ErrInactive},
		// A hidden one with WS_EX_DLGMODALFRAME is, since nobody can answer.
		{"hidden-modal-dialog", ErrDialog},
	} {
		t.Run(tt.mode, func(t *testing.T) {
			err := Run(helperCmd(tt.mode), nil, io.Discard)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("Run(%s helper) error = %v, want %v", tt.mode, err, tt.wantErr)
			}
			if tt.wantErr == ErrDialog && (err == nil || !strings.Contains(err.Error(), dialogTitle)) {
				t.Errorf("Run(%s helper) error = %v, want the title %q", tt.mode, err, dialogTitle)
			}
		})
	}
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
	if !s2.ok || s2.io == 0 || s2.io <= s1.io {
		t.Errorf("processActivity(%d) io before/after write = %d -> %d (ok=%v), want positive and growing", pid, s1.io, s2.io, s2.ok)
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
	sample := newServiceActivityWithWarn("setup.exe", func(string, ...any) { warns++ })
	for i := 0; i < 2; i++ {
		cpu, ioCount, err := sample()
		if cpu != 0 || ioCount != 0 || err != nil {
			t.Errorf("call %d: newServiceActivityWithWarn() = %d, %d, %v, want 0, 0, nil", i+1, cpu, ioCount, err)
		}
	}
	if warns != 1 {
		t.Errorf("newServiceActivityWithWarn() warnings = %d, want 1", warns)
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
	if s := processActivity(pid); s.ok || s.imageErr != nil {
		t.Errorf("processActivity(%d) = %+v with open handle to exited process, want ok=false and imageErr=nil", pid, s)
	}
	// PID 0 (System Idle Process) deterministically fails OpenProcess without
	// risking kernel PID reuse after closing the last handle to pid.
	if s := processActivity(0); s.ok {
		t.Errorf("processActivity(0) ok = true for non-openable PID 0, want false")
	}
}
