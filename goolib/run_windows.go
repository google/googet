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
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/google/logger"
	"golang.org/x/sys/windows"
)

// relaySignals are the console events Run catches on Windows.
var relaySignals = []os.Signal{os.Interrupt}

// startContained starts c in a Job Object that kills its processes when its
// last handle is closed, so they also die if googet dies. c is created
// suspended and resumed only once it is in the job, so no descendant starts
// outside it. kill terminates every process in the job and exited reports
// whether c itself has exited. Each Ctrl-C or Ctrl-Break caught by sigs while
// c runs also calls kill. release clears the kill-on-close limit and closes
// the job, so descendants left running after c exits keep running, as before.
// If the job cannot be set up, for example because a parent job forbids it,
// kill only kills c, its descendants survive, and neither activity nor dialog
// is available. Otherwise activity reads the counters of the job and of the
// Windows Installer and servicing processes, and dialog looks for dialogs of
// the job's processes.
func startContained(c *exec.Cmd, sigs *signalRelay) (*contained, error) {
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	c.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	if err := c.Start(); err != nil {
		return nil, err
	}
	pid := uint32(c.Process.Pid)
	// The process is suspended, so it cannot have exited and pid is valid.
	proc, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	var job windows.Handle
	var jobErr error
	if err == nil {
		job, jobErr = newJobFunc(proc)
		err = resumeThreads(pid)
	}
	if err != nil {
		c.Process.Kill()
		c.Wait()
		for _, h := range []windows.Handle{proc, job} {
			if h != 0 {
				windows.CloseHandle(h)
			}
		}
		return nil, fmt.Errorf("starting %s: %w", c.Path, err)
	}
	exited := func() bool {
		ev, err := windows.WaitForSingleObject(proc, 0)
		return err == nil && ev == windows.WAIT_OBJECT_0
	}
	p := &contained{kill: c.Process.Kill, exited: exited}
	closeJob := func() {}
	if jobErr != nil {
		logger.Warningf("Running %s without a job object, so only it will be killed on timeout or Ctrl-C and inactivity is not watched: %v", c.Path, jobErr)
	} else {
		serviceWarnOnce := onceWarn(logger.Warningf)
		p.kill = func() error { return windows.TerminateJobObject(job, 1) }
		p.activity = addActivity(
			func() (uint64, uint64, error) { return jobActivity(job) },
			func() (uint64, uint64, error) { return serviceActivity(c.Path, serviceWarnOnce) },
		)
		p.dialog = func(unattended bool) (dialogInfo, bool) { return jobDialog(job, unattended) }
		p.dialogActivity = func(owner uint32) (dialogSample, error) {
			return jobDialogActivity(job, c.Path, serviceWarnOnce, owner)
		}
		p.work = func() (jobSnapshot, error) { return gatherJob(job, c.Path, serviceWarnOnce) }
		closeJob = func() {
			if err := setJobLimits(job, windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK); err != nil {
				logger.Warningf("Failed to clear the kill-on-close limit for %s; its remaining descendants will be killed: %v", c.Path, err)
			}
			windows.CloseHandle(job)
		}
	}
	// Each event kills again, in case an earlier kill failed or left a process
	// holding the output open. Capture p.kill before starting the relay so the
	// signal goroutine never reads mutable fields of p.
	kill := p.kill
	sigs.relay(func(_ os.Signal, acted bool) bool {
		// Descendants that outlive c keep running, unless an earlier event
		// already interrupted c or this event itself ended c as a console
		// process before the relay ran.
		var code uint32
		if !acted && exited() && (windows.GetExitCodeProcess(proc, &code) != nil || code != statusControlCExit) {
			return false
		}
		if err := kill(); err != nil {
			logger.Errorf("Failed to kill %s after Ctrl-C: %v", c.Path, err)
		}
		return true
	})
	// A console command receives Ctrl-C/Ctrl-Break directly and can exit with
	// STATUS_CONTROL_C_EXIT before Go delivers os.Interrupt to sigs; keep
	// catching briefly so the event reaches the relay rather than ending
	// googet or leaving the job's other processes running.
	sigs.beforeStop = func() {
		var code uint32
		if windows.GetExitCodeProcess(proc, &code) == nil && code == statusControlCExit {
			sigs.waitFirst(250 * time.Millisecond)
		}
	}
	p.release = func() {
		closeJob()
		windows.CloseHandle(proc)
	}
	return p, nil
}

// jobAccounting mirrors JOBOBJECT_BASIC_AND_IO_ACCOUNTING_INFORMATION.
type jobAccounting struct {
	TotalUserTime, TotalKernelTime                     int64
	ThisPeriodTotalUserTime, ThisPeriodTotalKernelTime int64
	TotalPageFaultCount, TotalProcesses                uint32
	ActiveProcesses, TotalTerminatedProcesses          uint32
	IoInfo                                             windows.IO_COUNTERS
}

// The Win32 structure is 96 bytes; these fail to compile otherwise.
var (
	_ [96 - unsafe.Sizeof(jobAccounting{})]byte
	_ [unsafe.Sizeof(jobAccounting{}) - 96]byte
)

var (
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")
	// procQueryInformationJobObject is called through LazyProc.Call (which
	// carries //go:uintptrescapes) rather than windows.QueryInformationJobObject
	// so pointer-derived uintptr buffers always stay live across the syscall.
	procQueryInformationJobObject = kernel32.NewProc("QueryInformationJobObject")
	// procGetProcessIoCounters is loaded by hand because x/sys/windows has no
	// wrapper for GetProcessIoCounters.
	procGetProcessIoCounters = kernel32.NewProc("GetProcessIoCounters")
)

// winCallErr converts a failed LazyProc.Call error into a non-nil error,
// falling back to a named failure when syscall returns ERROR_SUCCESS.
func winCallErr(proc string, err error) error {
	if err == nil || errors.Is(err, windows.ERROR_SUCCESS) {
		return fmt.Errorf("%s failed", proc)
	}
	return err
}

// queryJobAccounting reads JOBOBJECT_BASIC_AND_IO_ACCOUNTING_INFORMATION for job.
func queryJobAccounting(job windows.Handle) (jobAccounting, error) {
	var a jobAccounting
	r, _, err := procQueryInformationJobObject.Call(
		uintptr(job),
		windows.JobObjectBasicAndIoAccountingInformation,
		uintptr(unsafe.Pointer(&a)),
		unsafe.Sizeof(a),
		0,
	)
	if r == 0 {
		return jobAccounting{}, winCallErr("QueryInformationJobObject", err)
	}
	return a, nil
}

// jobActivity returns the CPU time of job and the sum of its I/O operation and
// transfer counts and number of processes ever started. Each only grows, so
// the sum changes whenever any of them does.
func jobActivity(job windows.Handle) (cpu, io uint64, err error) {
	a, err := queryJobAccounting(job)
	if err != nil {
		return 0, 0, err
	}
	return uint64(a.TotalUserTime + a.TotalKernelTime), uint64(a.TotalProcesses) + ioTotal(a.IoInfo), nil
}

// ioOpsAndBytes returns the separate I/O operation and transfer byte totals in c.
func ioOpsAndBytes(c windows.IO_COUNTERS) (ops, bytes uint64) {
	ops = c.ReadOperationCount + c.WriteOperationCount + c.OtherOperationCount
	bytes = c.ReadTransferCount + c.WriteTransferCount + c.OtherTransferCount
	return ops, bytes
}

// ioTotal returns the sum of the I/O operation and transfer counts in c.
func ioTotal(c windows.IO_COUNTERS) uint64 {
	ops, bytes := ioOpsAndBytes(c)
	return ops + bytes
}

// jobPIDListHeader mirrors the fixed header of JOBOBJECT_BASIC_PROCESS_ID_LIST.
type jobPIDListHeader struct {
	Assigned uint32
	Listed   uint32
}

// The fixed header is 8 bytes on both 32-bit and 64-bit Windows; these fail to
// compile otherwise.
var (
	_ [8 - unsafe.Sizeof(jobPIDListHeader{})]byte
	_ [unsafe.Sizeof(jobPIDListHeader{}) - 8]byte
)

// maxJobPIDs caps the dynamic buffer grown by jobPIDs so a pathological job
// cannot cause unbounded allocation.
const maxJobPIDs = 4096

// jobPIDs lists the process IDs assigned to job and reports whether the list
// is complete. It grows its buffer up to maxJobPIDs when ERROR_MORE_DATA is
// returned.
func jobPIDs(job windows.Handle) (pids []uint32, complete bool, err error) {
	return jobPIDsWith(64, func(buf []uintptr) (uintptr, error) {
		r, _, qerr := procQueryInformationJobObject.Call(
			uintptr(job),
			windows.JobObjectBasicProcessIdList,
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(len(buf))*unsafe.Sizeof(uintptr(0)),
			0,
		)
		return r, qerr
	})
}

// jobPIDsWith implements jobPIDs's buffer-growth and truncation loop over
// query so tests can exercise ERROR_MORE_DATA growth, retry limits, and the
// maxJobPIDs cap deterministically.
func jobPIDsWith(initialCap int, query func(buf []uintptr) (uintptr, error)) (pids []uint32, complete bool, err error) {
	const headerWords = int(unsafe.Sizeof(jobPIDListHeader{}) / unsafe.Sizeof(uintptr(0)))
	capacity := initialCap
	for attempt := 0; ; attempt++ {
		buf := make([]uintptr, headerWords+capacity)
		r, qerr := query(buf)
		if r == 0 && !errors.Is(qerr, windows.ERROR_MORE_DATA) {
			return nil, false, winCallErr("QueryInformationJobObject", qerr)
		}
		hdr := (*jobPIDListHeader)(unsafe.Pointer(&buf[0]))
		slots := buf[headerWords:]
		listed := min(int(hdr.Listed), len(slots))
		complete = r != 0 && hdr.Listed >= hdr.Assigned && int(hdr.Listed) <= len(slots)
		if complete || attempt == 2 || int(hdr.Assigned) > maxJobPIDs {
			out := make([]uint32, listed)
			for i := range listed {
				out[i] = uint32(slots[i])
			}
			return out, complete, nil
		}
		capacity = min(max(int(hdr.Assigned)+16, capacity*2), maxJobPIDs)
	}
}

// windowsDir returns the Windows directory of the system, which unlike
// GetWindowsDirectory and %SystemRoot% is the same for every user and session.
// Tests replace it.
var windowsDir = windows.GetSystemWindowsDirectory

// procSnapshot holds the process parent/child graph, image names and service
// root candidates read from one Toolhelp snapshot, along with the system time
// right after the snapshot so processes created later can be skipped.
type procSnapshot struct {
	parent     map[uint32]uint32
	children   map[uint32][]uint32
	names      map[uint32]string
	candidates []uint32
	taken      uint64
}

// snapshotProcesses captures one Toolhelp process snapshot and the timestamp
// right after it.
func snapshotProcesses() (procSnapshot, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return procSnapshot{}, err
	}
	defer windows.CloseHandle(snap)
	// Every process in the snapshot was created before this.
	var now windows.Filetime
	windows.GetSystemTimeAsFileTime(&now)
	s := procSnapshot{
		parent:   map[uint32]uint32{},
		children: map[uint32][]uint32{},
		names:    map[uint32]string{},
		taken:    filetimeTicks(now),
	}
	e := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		name := windows.UTF16ToString(e.ExeFile[:])
		s.parent[e.ProcessID] = e.ParentProcessID
		s.children[e.ParentProcessID] = append(s.children[e.ParentProcessID], e.ProcessID)
		s.names[e.ProcessID] = name
		if _, ok := serviceImages[strings.ToLower(name)]; ok {
			s.candidates = append(s.candidates, e.ProcessID)
		}
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return procSnapshot{}, err
	}
	return s, nil
}

// serviceActivityFromSnapshot evaluates Windows Installer and servicing
// activity from an already-captured process snapshot, sharing warnOnce across
// callers.
func serviceActivityFromSnapshot(name string, snap procSnapshot, warnOnce func(format string, v ...any)) (cpu, io uint64) {
	if len(snap.candidates) == 0 {
		return 0, 0
	}
	windir, werr := windowsDir()
	if werr != nil {
		warnOnce("Cannot read the Windows directory, so no Windows Installer or servicing work counts as activity of %s: %v", name, werr)
		return 0, 0
	}
	isRoot := serviceRootMatcher(name, windir, serviceImages, warnOnce)
	return walkServiceTree(snap.candidates, snap.children, windows.GetCurrentProcessId(), snap.taken, processActivity, isRoot)
}

// serviceActivity reads the CPU time of the Windows Installer and servicing
// processes that isServiceImage accepts and of the processes they start,
// transitively, and the sum of their I/O counts and their number, while Run
// runs the command name. It skips googet itself, stale parent links, processes
// created after the snapshot, exited processes, and processes it cannot open.
// A process named like one of those service processes counts as one only if
// its image path, read from the same handle as its times, is in the right
// directory; if that path cannot be read, it does not, and the first such
// failure is logged through warnOnce. Processes come and go, so the sums can
// also shrink.
func serviceActivity(name string, warnOnce func(format string, v ...any)) (cpu, io uint64, err error) {
	snap, err := snapshotProcesses()
	if err != nil {
		return 0, 0, err
	}
	cpu, io = serviceActivityFromSnapshot(name, snap, warnOnce)
	return cpu, io, nil
}

// gatherJob reads, for the command name, the PIDs listed in job and whether
// that list is complete, one Toolhelp snapshot, the job's accounting, a sample
// of every listed member when the list is complete, and the Windows Installer
// and servicing activity from the same snapshot, logging the first failure to
// read a service process through serviceWarnOnce.
func gatherJob(job windows.Handle, name string, serviceWarnOnce func(format string, v ...any)) (jobSnapshot, error) {
	pids, complete, err := jobPIDs(job)
	if err != nil {
		return jobSnapshot{}, fmt.Errorf("listing job processes: %w", err)
	}
	snap, err := snapshotProcesses()
	if err != nil {
		return jobSnapshot{}, fmt.Errorf("capturing process snapshot: %w", err)
	}
	a, err := queryJobAccounting(job)
	if err != nil {
		return jobSnapshot{}, fmt.Errorf("querying job accounting: %w", err)
	}
	j := jobSnapshot{
		members:        make(map[uint32]bool, len(pids)),
		complete:       complete,
		parent:         snap.parent,
		children:       snap.children,
		names:          snap.names,
		taken:          snap.taken,
		samples:        make(map[uint32]procSample, len(pids)),
		totalProcesses: uint64(a.TotalProcesses),
	}
	for _, pid := range pids {
		j.members[pid] = true
		// Consumers reject an incomplete list before reading any sample.
		if complete {
			j.samples[pid] = processActivity(pid)
		}
	}
	j.serviceCPU, j.serviceIO = serviceActivityFromSnapshot(name, snap, serviceWarnOnce)
	return j, nil
}

// jobDialogActivity samples the I/O of the dialog owner's in-job subtree plus
// the strict counters (TotalProcesses and Windows Installer/servicing activity)
// from one gatherJob snapshot. It fails closed whenever the job PID list is
// incomplete or the owner or a needed job member cannot be read.
func jobDialogActivity(job windows.Handle, name string, serviceWarnOnce func(format string, v ...any), owner uint32) (dialogSample, error) {
	snap, err := gatherJob(job, name, serviceWarnOnce)
	if err != nil {
		return dialogSample{}, err
	}
	ops, bytes, err := subtreeIO(owner, snap.members, snap.complete, snap.parent, snap.children, snap.taken, func(pid uint32) procSample { return snap.samples[pid] })
	if err != nil {
		return dialogSample{}, err
	}
	return dialogSample{
		subtreeOps:   ops,
		subtreeBytes: bytes,
		strict:       snap.totalProcesses + snap.serviceIO,
	}, nil
}

// processActivity returns the creation time, CPU time, I/O counts and image
// path of process pid, all read from one handle, and whether it is still
// running and its times could be read. When ok is false, exited distinguishes
// a process known to have exited from one whose handle, times or exit code
// could not be read (recorded in readErr). When ok is true, ioErr records a
// GetProcessIoCounters failure without clearing ok so walkServiceTree still
// bridges descendants.
func processActivity(pid uint32) procSample {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		// A process that no longer exists fails with ERROR_INVALID_PARAMETER.
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return procSample{exited: true}
		}
		// Populate imageErr for serviceRootMatcher and readErr for subtreeIO.
		return procSample{imageErr: err, readErr: err}
	}
	defer windows.CloseHandle(h)
	var ctime, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &ctime, &exited, &kernel, &user); err != nil {
		return procSample{readErr: err}
	}
	// OpenProcess and GetProcessTimes still succeed on an exited process while
	// any handle to it remains open, and exited is undefined while running.
	// GetExitCodeProcess needs only PROCESS_QUERY_LIMITED_INFORMATION, unlike
	// WaitForSingleObject which requires SYNCHRONIZE (denied on some service
	// processes); an exit code of STATUS_PENDING (259) only errs toward active.
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return procSample{readErr: err}
	}
	if code != uint32(windows.STATUS_PENDING) {
		return procSample{exited: true}
	}
	var s procSample
	s.image, s.imageErr = processImage(h)
	s.cpu = filetimeTicks(kernel) + filetimeTicks(user)
	var c windows.IO_COUNTERS
	// ok depends only on GetProcessTimes and GetExitCodeProcess so a running
	// process whose I/O counters or image cannot be read still bridges its
	// descendants and counts CPU and PID for walkServiceTree.
	if r, _, ioErr := procGetProcessIoCounters.Call(uintptr(h), uintptr(unsafe.Pointer(&c))); r != 0 {
		s.ioOps, s.ioBytes = ioOpsAndBytes(c)
	} else {
		s.ioErr = winCallErr("GetProcessIoCounters", ioErr)
	}
	s.created, s.ok = filetimeTicks(ctime), true
	return s
}

// processImage returns the Win32 path of the image of the process h refers to.
func processImage(h windows.Handle) (string, error) {
	// Paths can be longer than MAX_PATH, up to 32767 characters.
	for n := uint32(windows.MAX_PATH); ; n *= 4 {
		buf := make([]uint16, n)
		size := n
		err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size)
		if err == nil {
			return windows.UTF16ToString(buf[:size]), nil
		}
		if !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) || n >= 32768 {
			return "", err
		}
	}
}

// filetimeTicks returns the 100ns ticks stored in a Filetime.
// Filetime.Nanoseconds does not fit durations, since it subtracts the 1601
// epoch.
func filetimeTicks(f windows.Filetime) uint64 {
	return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime)
}

var (
	user32                        = windows.NewLazySystemDLL("user32.dll")
	procGetWindow                 = user32.NewProc("GetWindow")
	procGetWindowLongW            = user32.NewProc("GetWindowLongW")
	procGetWindowTextW            = user32.NewProc("GetWindowTextW")
	procInternalGetWindowText     = user32.NewProc("InternalGetWindowText")
	procGetProcessWindowStation   = user32.NewProc("GetProcessWindowStation")
	procGetUserObjectInformationW = user32.NewProc("GetUserObjectInformationW")
)

// hasInternalGetWindowText reports whether user32.dll exports
// InternalGetWindowText, checked once outside enum callbacks so Call never
// panics across C frames.
var hasInternalGetWindowText = sync.OnceValue(func() bool {
	return procInternalGetWindowText.Find() == nil
})

const (
	gwOwner            = 4                // GW_OWNER.
	uoiFlags           = 1                // UOI_FLAGS.
	wsfVisible         = 1                // WSF_VISIBLE.
	gwlExStyle         = ^uintptr(20 - 1) // GWL_EXSTYLE (-20), sign-extended.
	maxDialogTextParts = 16               // Maximum Static child controls read per dialog.
	maxDialogTextRaw   = 1024             // Raw UTF-16 code units collected before stopping.
)

// dialogEnumState holds the mutable state shared with the two package-level
// window enumeration callbacks while enumMu is held.
type dialogEnumState struct {
	pids       map[uint32]bool
	hwnd       windows.HWND
	owner      uint32
	title      string
	found      bool
	unattended bool
	textParts  []string
	textLen    int
}

// reset clears all scalar fields and releases retained slices and strings.
func (s *dialogEnumState) reset() {
	clear(s.pids)
	clear(s.textParts)
	*s = dialogEnumState{pids: s.pids, textParts: s.textParts[:0]}
}

// Callbacks made by windows.NewCallback are never freed and only a limited
// number can be made, so two package-level callbacks serve all calls and get
// their state from enumState. EnumWindows and EnumChildWindows call them
// synchronously and sequentially, and findJobDialog holds enumMu throughout.
var (
	enumMu            sync.Mutex
	enumState         = dialogEnumState{pids: map[uint32]bool{}}
	enumCallback      = windows.NewCallback(enumWindow)
	enumChildCallback = windows.NewCallback(enumDialogChild)
)

// jobDialog returns the title, best-effort Static child text, and owning PID
// of a dialog of a process in job, and whether there is one, given whether
// nobody can answer it. If the processes cannot be listed, it reports no
// dialog.
func jobDialog(job windows.Handle, unattended bool) (dialogInfo, bool) {
	// A truncated PID list still detects dialogs of the listed processes.
	pids, _, err := jobPIDs(job)
	if err != nil {
		return dialogInfo{}, false
	}
	readText := hasInternalGetWindowText()
	found, owner, title, rawParts := findJobDialog(pids, unattended, readText)
	if !found {
		return dialogInfo{}, false
	}
	return dialogInfo{
		title: title,
		text:  normalizeDialogText(rawParts),
		owner: owner,
	}, true
}

// findJobDialog runs EnumWindows and, if a dialog is found and readText is
// true, EnumChildWindows under enumMu without nesting callbacks.
func findJobDialog(pids []uint32, unattended, readText bool) (found bool, owner uint32, title string, rawParts []string) {
	enumMu.Lock()
	defer func() {
		enumState.reset()
		enumMu.Unlock()
	}()
	for _, pid := range pids {
		enumState.pids[pid] = true
	}
	enumState.unattended = unattended
	// EnumWindows returns an error when enumWindow stops it early, on
	// finding a dialog, so its error says nothing.
	windows.EnumWindows(enumCallback, nil)
	if !enumState.found {
		return false, 0, "", nil
	}
	if readText {
		windows.EnumChildWindows(enumState.hwnd, enumChildCallback, nil)
		if len(enumState.textParts) > 0 {
			rawParts = append([]string(nil), enumState.textParts...)
		}
	}
	return true, enumState.owner, enumState.title, rawParts
}

// enumWindow is the EnumWindows callback. It stops at the first dialog of a
// process in enumState.pids and records its handle, owner PID, and title.
func enumWindow(h windows.HWND, _ uintptr) uintptr {
	var pid uint32
	if _, err := windows.GetWindowThreadProcessId(h, &pid); err != nil || !enumState.pids[pid] {
		return 1
	}
	var class [16]uint16
	n, _ := windows.GetClassName(h, &class[0], int32(len(class)))
	if n < 0 || int(n) > len(class) {
		n = 0
	}
	owner, _, _ := procGetWindow.Call(uintptr(h), gwOwner)
	exStyle, _, _ := procGetWindowLongW.Call(uintptr(h), gwlExStyle)
	if !isDialogWindow(windows.UTF16ToString(class[:n]), windows.IsWindowVisible(h), owner != 0, enumState.unattended, uint32(exStyle)) {
		return 1
	}
	var title [128]uint16
	m, _, _ := procGetWindowTextW.Call(uintptr(h), uintptr(unsafe.Pointer(&title[0])), uintptr(len(title)))
	if m > uintptr(len(title)) {
		m = uintptr(len(title))
	}
	enumState.hwnd, enumState.owner, enumState.title, enumState.found = h, pid, windows.UTF16ToString(title[:m]), true
	return 0
}

// enumDialogChild is the EnumChildWindows callback. It collects text from
// Static child controls owned by enumState.owner using InternalGetWindowText
// (which reads cross-process control text without sending window messages) up
// to maxDialogTextParts and maxDialogTextRaw.
func enumDialogChild(h windows.HWND, _ uintptr) uintptr {
	if len(enumState.textParts) >= maxDialogTextParts || enumState.textLen >= maxDialogTextRaw {
		return 0
	}
	var pid uint32
	if _, err := windows.GetWindowThreadProcessId(h, &pid); err != nil || pid != enumState.owner {
		return 1
	}
	var class [16]uint16
	n, _ := windows.GetClassName(h, &class[0], int32(len(class)))
	if n <= 0 || int(n) > len(class) || !strings.EqualFold(windows.UTF16ToString(class[:n]), staticClass) {
		return 1
	}
	var buf [512]uint16
	m, _, _ := procInternalGetWindowText.Call(uintptr(h), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if m == 0 {
		return 1
	}
	if m > uintptr(len(buf)) {
		m = uintptr(len(buf))
	}
	enumState.textParts = append(enumState.textParts, windows.UTF16ToString(buf[:m]))
	enumState.textLen += int(m)
	return 1
}

// unattended reports whether nobody can answer a dialog because googet runs
// in session 0, where services run, or on a window station without a display.
func unattended() (bool, error) {
	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err != nil || session == 0 {
		return err == nil, err
	}
	ws, _, err := procGetProcessWindowStation.Call()
	if ws == 0 {
		return false, err
	}
	var f struct {
		inherit, reserved int32
		flags             uint32
	}
	if r, _, err := procGetUserObjectInformationW.Call(ws, uoiFlags, uintptr(unsafe.Pointer(&f)), unsafe.Sizeof(f), 0); r == 0 {
		return false, err
	}
	return f.flags&wsfVisible == 0, nil
}

// newJobFunc is newJob, replaced in tests to exercise the fallback without a
// job.
var newJobFunc = newJob

// newJob creates a kill-on-close Job Object and assigns proc to it. Breakaway
// is allowed because bootstrappers that start children with
// CREATE_BREAKAWAY_FROM_JOB would otherwise fail with ACCESS_DENIED; such
// children explicitly leave the job and are not killed with it.
func newJob(proc windows.Handle) (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("creating job object: %w", err)
	}
	if err := setJobLimits(job, windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE|windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK); err != nil {
		windows.CloseHandle(job)
		return 0, fmt.Errorf("setting job object limits: %w", err)
	}
	if err := windows.AssignProcessToJobObject(job, proc); err != nil {
		windows.CloseHandle(job)
		return 0, fmt.Errorf("assigning process to job object: %w", err)
	}
	return job, nil
}

// setJobLimits sets the basic limit flags of job.
func setJobLimits(job windows.Handle, flags uint32) error {
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{LimitFlags: flags},
	}
	_, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	return err
}

// resumeThreads resumes the threads of process pid, which was created
// suspended. Threads that cannot be resumed, such as ones injected by security
// software, are skipped; it fails unless some suspended thread was resumed.
func resumeThreads(pid uint32) error {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snap)
	te := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	resumed := false
	lastErr := fmt.Errorf("no suspended thread found in process %d", pid)
	for err := windows.Thread32First(snap, &te); err == nil; err = windows.Thread32Next(snap, &te) {
		if te.OwnerProcessID != pid {
			continue
		}
		th, oerr := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, te.ThreadID)
		if oerr != nil {
			lastErr = oerr
			continue
		}
		// ResumeThread returns the previous suspend count.
		n, rerr := windows.ResumeThread(th)
		windows.CloseHandle(th)
		if rerr != nil {
			lastErr = rerr
			continue
		}
		if n > 0 {
			resumed = true
		}
	}
	if resumed {
		return nil
	}
	return lastErr
}

// statusControlCExit is the exit code of a console process ended by Ctrl-C. It
// is a variable because the constant overflows int on 386.
var statusControlCExit = uint32(windows.STATUS_CONTROL_C_EXIT)

// Reraise ends the current process as Ctrl-C would have, by exiting with
// STATUS_CONTROL_C_EXIT (0xC000013A), typically with the signal returned by
// Interrupted once the caller has cleaned up after Run returned
// ErrInterrupted. If s is nil, Reraise does nothing.
func Reraise(s os.Signal) {
	if s == nil {
		return
	}
	// ExitProcess takes the code as a uint32, so the int conversion round-trips.
	os.Exit(int(int32(statusControlCExit)))
}
