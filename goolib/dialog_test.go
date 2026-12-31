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
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// dialogTicks is how many ticks that see a dialog use up the default dialog
// grace, the fake's one-minute inactivity limit at its 10s interval.
const dialogTicks = inactiveTicks

// cpuTick sends n ticks with CPU time used before each, so that a fake
// command is never inactive yet does no I/O. Activity added before a send may
// already be seen on the previous tick, so at most one tick in a row sees no
// change.
func (f *fakeCmd) cpuTick(t *testing.T, n int) {
	t.Helper()
	for range n {
		f.cpu.Add(1)
		f.tick(t, 1)
	}
}

func TestSuperviseEnforceKillsOnDialog(t *testing.T) {
	// The dialog's message loop uses CPU time, which does not count.
	f := superviseFake(t, InactivityEnforce, 0)
	f.dialog.Store(true)
	f.cpuTick(t, dialogTicks)
	if err := f.wait(t); !errors.Is(err, ErrDialog) {
		t.Errorf("supervise() = %v, want %v", err, ErrDialog)
	}
	if !f.killed.Load() {
		t.Error("supervise() killed = false for a dialog nobody can answer, want true")
	}
}

func TestSuperviseDialogIdleReportsDialog(t *testing.T) {
	// A session-0 dialog that uses neither CPU nor I/O reaches the default
	// grace and the inactivity limit on the same tick; ErrDialog wins so the
	// error still names the dialog title.
	f := superviseFake(t, InactivityEnforce, 0)
	f.dialog.Store(true)
	f.tick(t, dialogTicks)
	if err := f.wait(t); !errors.Is(err, ErrDialog) {
		t.Errorf("supervise() = %v, want %v", err, ErrDialog)
	}
}

func TestSuperviseDialogCustomGrace(t *testing.T) {
	orig := dialogGrace
	t.Cleanup(func() { dialogGrace = orig })
	dialogGrace = 20 * time.Second
	f := superviseFake(t, InactivityEnforce, 0)
	f.dialog.Store(true)
	f.cpuTick(t, 2)
	if err := f.wait(t); !errors.Is(err, ErrDialog) {
		t.Errorf("supervise() with 20s dialogGrace = %v, want %v", err, ErrDialog)
	}
}

func TestSuperviseDialogWithIO(t *testing.T) {
	for _, tt := range []struct {
		name         string
		withDialogIO bool
		work         func(f *fakeCmd)
		wantWarnings int32
	}{
		{name: "io_without_owner_sample", work: func(f *fakeCmd) { f.io.Add(1) }},
		{name: "owner_subtree_io", withDialogIO: true, work: func(f *fakeCmd) {
			f.dialogOps.Add(dialogIOFloorOps + 1)
			f.io.Add(10)
		}},
		{name: "owner_subtree_bytes", withDialogIO: true, work: func(f *fakeCmd) {
			f.dialogBytes.Add(dialogIOFloorBytes + 1)
			f.io.Add(5000)
		}},
		{name: "output", withDialogIO: true, work: func(f *fakeCmd) { f.out.Write([]byte("x")) }},
		{name: "strict_counter", withDialogIO: true, work: func(f *fakeCmd) {
			f.dialogStrict.Add(1)
			f.io.Add(1)
		}},
		{name: "unreadable_activity", withDialogIO: true, work: func(f *fakeCmd) { f.unreadable.Store(true) }, wantWarnings: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := startSuperviseFake(t, InactivityEnforce, 0, tt.withDialogIO)
			f.setDialogInfo("Setup - WinSCP", "Already installed.", 100)
			f.dialog.Store(true)
			// As with cpuTick, at most one tick in a row sees no change.
			for range 3 * dialogTicks {
				tt.work(f)
				f.tick(t, 1)
			}
			if err := f.finish(t); err != nil {
				t.Errorf("supervise() = %v, want nil", err)
			}
			if f.killed.Load() {
				t.Error("supervise() killed = true for a dialog while doing I/O, want false")
			}
			if got := f.warnings.Load(); got != tt.wantWarnings {
				t.Errorf("supervise() warnings = %d, want %d", got, tt.wantWarnings)
			}
		})
	}
}

func TestSuperviseDialogGraceResets(t *testing.T) {
	f := superviseFake(t, InactivityEnforce, 0)
	for range 3 {
		// A change of f.dialog may already be seen on the tick before, so
		// each stretch is seen on at most dialogTicks-1 ticks, and of the two
		// ticks without a dialog the first surely sees none.
		f.dialog.Store(true)
		f.cpuTick(t, dialogTicks-2)
		f.dialog.Store(false)
		f.cpuTick(t, 2)
	}
	if err := f.finish(t); err != nil {
		t.Errorf("supervise() = %v, want nil", err)
	}
	if f.killed.Load() {
		t.Error("supervise() killed = true for dialogs shorter than the grace period, want false")
	}
}

func TestSuperviseMonitorWarnsOncePerDialog(t *testing.T) {
	f := superviseFake(t, InactivityMonitor, 0)
	f.dialog.Store(true)
	// Ticks well past the grace period show that the warning does not repeat.
	f.cpuTick(t, 3*dialogTicks)
	if got := f.warnings.Load(); got != 1 {
		t.Errorf("supervise() warnings = %d after one dialog, want 1", got)
	}
	f.dialog.Store(false)
	f.cpuTick(t, 2)
	// The end of the warned dialog is logged too.
	if got := f.warnings.Load(); got != 2 {
		t.Errorf("supervise() warnings = %d after one dialog went away, want 2", got)
	}
	f.dialog.Store(true)
	// The tick after the grace period makes sure the warning has been handled.
	f.cpuTick(t, dialogTicks+1)
	if got := f.warnings.Load(); got != 3 {
		t.Errorf("supervise() warnings = %d after two dialogs, want 3", got)
	}
	if err := f.finish(t); err != nil {
		t.Errorf("supervise() = %v, want nil", err)
	}
	if f.killed.Load() {
		t.Error("supervise() killed = true in monitor mode, want false")
	}
}

func TestSuperviseDialogAfterExit(t *testing.T) {
	// The command exited, leaving its dialog to a descendant.
	f := superviseFake(t, InactivityEnforce, 0)
	f.exited.Store(true)
	f.dialog.Store(true)
	f.cpuTick(t, 3*dialogTicks)
	if err := f.finish(t); err != nil {
		t.Errorf("supervise() = %v, want nil", err)
	}
	if f.killed.Load() {
		t.Error("supervise() killed = true for a command that exited, want false")
	}
	if got := f.warnings.Load() + f.infos.Load(); got != 0 {
		t.Errorf("supervise() logged %d times for a command that exited, want 0", got)
	}
}

func TestSuperviseAnswerableDialog(t *testing.T) {
	f := superviseFake(t, InactivityEnforce, 0)
	f.answerable.Store(true)
	f.dialog.Store(true)
	// The command goes well past the inactivity limit.
	f.tick(t, 2*inactiveTicks)
	if err := f.finish(t); err != nil {
		t.Errorf("supervise() = %v, want nil", err)
	}
	if f.killed.Load() {
		t.Error("supervise() killed = true for a dialog a user can answer, want false")
	}
	if got := f.warnings.Load(); got != 1 {
		t.Errorf("supervise() warnings = %d, want 1 (inactivity)", got)
	}
	if got := f.infos.Load(); got != 1 {
		t.Errorf("supervise() infos = %d, want 1 (dialog)", got)
	}
}

func TestSuperviseAnswerableDialogDismissedResetsIdle(t *testing.T) {
	f := superviseFake(t, InactivityEnforce, 0)
	f.answerable.Store(true)
	f.dialog.Store(true)
	f.tick(t, 2*inactiveTicks+1)
	if got := f.warnings.Load(); got != 1 {
		t.Fatalf("supervise() warnings = %d while dialog is up, want 1", got)
	}
	// Once the user closes the dialog without CPU or I/O, the command gets a
	// fresh inactivity limit rather than being killed on the next idle tick.
	// Because f.dialog may already be read on the previous tick, inactiveTicks-2
	// ticks are guaranteed to stay below the limit, and at most two more reach it.
	f.dialog.Store(false)
	f.tick(t, inactiveTicks-2)
	err := f.tickUntilReturn(t, 2)
	if !errors.Is(err, ErrInactive) {
		t.Errorf("supervise() after dialog dismissal = %v, want %v", err, ErrInactive)
	}
	if !f.killed.Load() {
		t.Error("supervise() killed = false after post-dialog inactivity, want true")
	}
	if got := f.resumes.Load(); got != 0 {
		t.Errorf("supervise() resumed warnings = %d without activity, want 0", got)
	}
}

func TestSuperviseAttendedWithoutDialogKillsWhenInactive(t *testing.T) {
	f := superviseFake(t, InactivityEnforce, 0)
	f.answerable.Store(true)
	f.tick(t, inactiveTicks)
	if err := f.wait(t); !errors.Is(err, ErrInactive) {
		t.Errorf("supervise() = %v, want %v", err, ErrInactive)
	}
	if !f.killed.Load() {
		t.Error("supervise() killed = false for an attended command with no dialog, want true")
	}
}

func TestIsDialogWindow(t *testing.T) {
	for _, tt := range []struct {
		name                       string
		class                      string
		visible, owned, unattended bool
		exStyle                    uint32
		want                       bool
	}{
		{name: "standard visible dialog", class: "#32770", visible: true, want: true},
		{name: "owned visible modal frame", class: "WixDialog", visible: true, owned: true, exStyle: wsExDlgModalFrame, want: true},
		{name: "owned visible composite exStyle with modal frame", class: "WixDialog", visible: true, owned: true, exStyle: wsExDlgModalFrame | 0x100, want: true},
		{name: "owned visible other exStyle without modal frame", class: "Progress", visible: true, owned: true, exStyle: 0x100},
		{name: "owned without modal frame", class: "Progress", visible: true, owned: true},
		{name: "unowned modal frame", class: "Main", visible: true, exStyle: wsExDlgModalFrame},
		{name: "visible helper window", class: ".NET-BroadcastEventWindow", visible: true},
		{name: "hidden session-0 MessageBox unattended", class: "#32770", unattended: true, exStyle: wsExDlgModalFrame, want: true},
		{name: "hidden owned modal dialog unattended", class: "WixDialog", owned: true, unattended: true, exStyle: wsExDlgModalFrame, want: true},
		{name: "hidden modal frame attended", class: "#32770", exStyle: wsExDlgModalFrame},
		{name: "hidden unowned non-dialog with modal frame unattended", class: "Main", unattended: true, exStyle: wsExDlgModalFrame},
		{name: "hidden #32770 without modal frame unattended", class: "#32770", unattended: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := isDialogWindow(tt.class, tt.visible, tt.owned, tt.unattended, tt.exStyle); got != tt.want {
				t.Errorf("isDialogWindow(%q, visible=%v, owned=%v, unattended=%v, %#x) = %v, want %v",
					tt.class, tt.visible, tt.owned, tt.unattended, tt.exStyle, got, tt.want)
			}
		})
	}
}

func TestSuperviseUnanswerableDialogIsNotActivity(t *testing.T) {
	f := superviseFake(t, InactivityMonitor, 0)
	f.dialog.Store(true)
	// The tick after the inactivity warning makes sure it has been handled.
	f.tick(t, inactiveTicks+1)
	if got := f.warnings.Load(); got != 2 {
		t.Errorf("supervise() warnings = %d, want 2 (dialog and inactivity)", got)
	}
	if err := f.finish(t); err != nil {
		t.Errorf("supervise() = %v, want nil", err)
	}
}

func TestSuperviseLateDialogKillsWhenInactive(t *testing.T) {
	// A dialog nobody can answer that appears late in a stretch of inactivity
	// does not put off the kill until its own grace has passed.
	f := superviseFake(t, InactivityEnforce, 0)
	f.tick(t, inactiveTicks-2)
	// The dialog may already be seen on the last of those ticks, so it is
	// seen on at most three ticks before the limit.
	f.dialog.Store(true)
	if err := f.tickUntilReturn(t, 2); !errors.Is(err, ErrInactive) {
		t.Errorf("supervise() = %v, want %v", err, ErrInactive)
	}
	if !f.killed.Load() {
		t.Error("supervise() killed = false after inactivity, want true")
	}
}

func TestSuperviseProbesDialogsForUnattended(t *testing.T) {
	f := superviseFake(t, InactivityMonitor, 0)
	for _, answerable := range []bool{false, true} {
		f.answerable.Store(answerable)
		// The second send completes only once the first tick was handled.
		f.tick(t, 2)
		if got := f.probedUnattended.Load(); got != !answerable {
			t.Errorf("dialog probe unattended = %v with answerable %v, want %v", got, answerable, !answerable)
		}
	}
	if err := f.finish(t); err != nil {
		t.Errorf("supervise() = %v, want nil", err)
	}
}

func TestSuperviseDialogOwnerSubtree(t *testing.T) {
	t.Run("job_only_io_kills_in_enforce_with_title_and_text", func(t *testing.T) {
		f := superviseFakeWithDialogIO(t, InactivityEnforce, 0)
		f.setDialogInfo("Setup - WinSCP", "Already installed.", 100)
		f.dialog.Store(true)
		err := f.tickWithUntilReturn(t, dialogTicks+2, func(int) { f.io.Add(10) })
		if !errors.Is(err, ErrDialog) {
			t.Errorf("supervise() = %v, want %v", err, ErrDialog)
		}
		if err == nil || !strings.Contains(err.Error(), `"Setup - WinSCP" ("Already installed.")`) {
			t.Errorf("supervise() error = %v, want dialog title and text", err)
		}
		if !f.killed.Load() {
			t.Error("supervise() killed = false for job-only I/O, want true")
		}
		if got := f.probedDialogOwner.Load(); got != 100 {
			t.Errorf("dialogActivity owner = %d, want 100", got)
		}
	})

	t.Run("monitor_warns_once_with_text_and_resumes_with_title_only", func(t *testing.T) {
		f := superviseFakeWithDialogIO(t, InactivityMonitor, 0)
		f.setDialogInfo("Setup - WinSCP", "WinSCP is already installed.", 100)
		f.dialog.Store(true)
		// Job-wide I/O rises every tick while owner subtree stays flat.
		for range 2 * dialogTicks {
			f.io.Add(25)
			f.tick(t, 1)
		}
		if f.killed.Load() {
			t.Error("supervise() killed = true in monitor mode, want false")
		}
		if got := f.probedDialogOwner.Load(); got != 100 {
			t.Errorf("dialogActivity owner = %d, want 100", got)
		}
		if got := f.warnings.Load(); got != 1 {
			t.Fatalf("supervise() warnings = %d, want 1", got)
		}
		msgs := f.warnMessages()
		wantDesc := `"Setup - WinSCP" ("WinSCP is already installed.")`
		if len(msgs) != 1 || !strings.Contains(msgs[0], wantDesc) {
			t.Errorf("monitor warning = %q, want substring %q", msgs, wantDesc)
		}
		// Increment dialogOps before io so any tick whose w.sample() sees the
		// io jump is guaranteed to see the dialogOps jump in w.dialogSample().
		f.dialogOps.Add(dialogIOFloorOps + 1)
		f.io.Add(5000)
		f.tick(t, 2)
		msgs = f.warnMessages()
		if len(msgs) != 2 {
			t.Fatalf("supervise() warnings after resume = %q (len %d), want 2", msgs, len(msgs))
		}
		if !strings.Contains(msgs[1], `did I/O again after showing "Setup - WinSCP"`) || strings.Contains(msgs[1], "already installed") {
			t.Errorf("resume warning = %q, want title-only resume message", msgs[1])
		}
		if err := f.finish(t); err != nil {
			t.Errorf("supervise() = %v, want nil", err)
		}
	})

	t.Run("owner_gone_between_dialog_and_sample_clears_dialog", func(t *testing.T) {
		// In enforce mode, if the owner exits between p.dialog() and
		// w.dialogSample() while job I/O is flat, supervise clears o.dlg
		// instead of burning dialogUnreadable or killing with ErrDialog.
		f := superviseFakeWithDialogIO(t, InactivityEnforce, 0)
		f.setDialogInfo("Setup", "Closing.", 100)
		f.dialog.Store(true)
		f.dialogOwnerGone.Store(true)
		f.cpuTick(t, dialogTicks+2)
		if f.killed.Load() {
			t.Error("supervise() killed = true when dialog owner exited before sampling, want false")
		}
		if got := f.warnings.Load(); got != 0 {
			t.Errorf("supervise() warnings = %d, want 0 (must not burn dialogUnreadable)", got)
		}
		// A later real dialogUnreadable error still logs its warning.
		f.dialogOwnerGone.Store(false)
		f.dialogUnreadable.Store(true)
		f.io.Add(25)
		f.cpuTick(t, 2)
		if err := f.finish(t); err != nil {
			t.Errorf("supervise() = %v, want nil", err)
		}
		if got := f.warnings.Load(); got != 1 {
			t.Errorf("supervise() warnings after real unreadable error = %d, want 1", got)
		}

		// In monitor mode, errDialogOwnerGone after a warned stretch logs
		// "no longer shows" rather than dropping the resume line.
		fm := superviseFakeWithDialogIO(t, InactivityMonitor, 0)
		fm.setDialogInfo("Setup", "Closing.", 100)
		fm.dialog.Store(true)
		fm.cpuTick(t, dialogTicks+1)
		if got := fm.warnings.Load(); got != 1 {
			t.Fatalf("monitor warnings before exit = %d, want 1", got)
		}
		fm.dialogOwnerGone.Store(true)
		fm.io.Add(25)
		fm.cpuTick(t, 2)
		if err := fm.finish(t); err != nil {
			t.Errorf("monitor supervise() = %v, want nil", err)
		}
		msgs := fm.warnMessages()
		if len(msgs) != 2 || !strings.Contains(msgs[1], `no longer shows "Setup"`) {
			t.Errorf("monitor warnings after owner gone = %q, want 2 with 'no longer shows'", msgs)
		}
	})
}

func TestNormalizeDialogText(t *testing.T) {
	invalidUTF16 := string(utf16.Decode([]uint16{'O', 'K', 0xD800, '\t', 0xDC00, '!', 0x0007}))
	ascii299 := strings.Repeat("a", 299)
	ascii300 := strings.Repeat("a", 300)
	ascii301 := strings.Repeat("a", 301)
	multi299 := strings.Repeat("é", 299)
	multi300 := strings.Repeat("é", 300)
	multi301 := strings.Repeat("é", 301)
	spaceAt297 := strings.Repeat("a", 296) + " " + strings.Repeat("b", 10)

	for _, tt := range []struct {
		name  string
		parts []string
		want  string
	}{
		{name: "nil_parts", parts: nil, want: ""},
		{name: "empty_parts", parts: []string{"", ""}, want: ""},
		{name: "whitespace_and_control_only", parts: []string{" \t\r\n\x00\x1f ", "\x7f"}, want: ""},
		{name: "collapse_control_and_spaces", parts: []string{"  Line 1\r\n\tLine 2\x00  Line   3 \x1b "}, want: "Line 1 Line 2 Line 3"},
		{name: "join_multiple_parts_skipping_blank", parts: []string{"First", "   ", "\r\n", "Second\tpart"}, want: "First Second part"},
		{name: "ascii_299_runes", parts: []string{ascii299}, want: ascii299},
		{name: "ascii_300_runes", parts: []string{ascii300}, want: ascii300},
		{name: "ascii_301_runes_truncated", parts: []string{ascii301}, want: strings.Repeat("a", 297) + "..."},
		{name: "multibyte_299_runes", parts: []string{multi299}, want: multi299},
		{name: "multibyte_300_runes", parts: []string{multi300}, want: multi300},
		{name: "multibyte_301_runes_truncated", parts: []string{multi301}, want: strings.Repeat("é", 297) + "..."},
		{name: "truncation_trims_trailing_space_before_ellipsis", parts: []string{spaceAt297}, want: strings.Repeat("a", 296) + "..."},
		{name: "invalid_utf16_surrogates", parts: []string{invalidUTF16}, want: "OK\uFFFD \uFFFD!"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := normalizeDialogText(tt.parts)
			if got != tt.want {
				t.Errorf("normalizeDialogText(%q) = %q (runes=%d), want %q (runes=%d)",
					tt.parts, got, utf8.RuneCountInString(got), tt.want, utf8.RuneCountInString(tt.want))
			}
			if !utf8.ValidString(got) {
				t.Errorf("normalizeDialogText(%q) produced invalid UTF-8: %x", tt.parts, got)
			}
			if n := utf8.RuneCountInString(got); n > maxDialogTextRunes {
				t.Errorf("normalizeDialogText(%q) rune count = %d, want <= %d", tt.parts, n, maxDialogTextRunes)
			}
		})
	}
}

func TestDescribeDialog(t *testing.T) {
	for _, tt := range []struct {
		name  string
		title string
		text  string
		want  string
	}{
		{name: "title_only_plain", title: "Setup", text: "", want: `"Setup"`},
		{name: "title_only_with_quotes_and_newline", title: "Setup \"v1\"\n", text: "", want: `"Setup \"v1\"\n"`},
		{name: "title_only_empty", title: "", text: "", want: `""`},
		{name: "title_and_text", title: "Setup - WinSCP", text: "WinSCP is already installed.", want: `"Setup - WinSCP" ("WinSCP is already installed.")`},
		{name: "title_and_text_with_quotes", title: `Setup "App"`, text: `Uninstall "Old" first.`, want: `"Setup \"App\"" ("Uninstall \"Old\" first.")`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := describeDialog(tt.title, tt.text); got != tt.want {
				t.Errorf("describeDialog(%q, %q) = %s, want %s", tt.title, tt.text, got, tt.want)
			}
		})
	}
}
