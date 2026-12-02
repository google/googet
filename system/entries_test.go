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

package system

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

var defaultRootEntryNames = RootEntryNames{
	Lock:              "googet.lock",
	Log:               "googet.log",
	RotatedLogPattern: "googet.log.old*",
	Conf:              "googet.conf",
	DB:                "googet.db",
	State:             "googet.state",
	ReposDir:          "repos",
	CacheDir:          "cache",
}

func defaultEntryPolicy() []EntryRule {
	return EntryPolicy(defaultRootEntryNames)
}

func TestEntryPolicy(t *testing.T) {
	policy := defaultEntryPolicy()
	want := []EntryRule{
		{Phase: EntryPreLock, Pattern: "googet.lock", Action: EntryRemove},
		{Phase: EntryPreLock, Pattern: "googet.log", Action: EntryRemove},
		{Phase: EntryPreLock, Pattern: "googet.log.old*", Action: EntryRemove},
		{Phase: EntryPreLock, Pattern: "googet.conf", Action: EntryQuarantine},
		{Phase: EntryPostLock, Pattern: "googet.db", Action: EntryFail},
		{Phase: EntryPostLock, Pattern: "googet.db-journal", Action: EntryFail},
		{Phase: EntryPostLock, Pattern: "googet.db-wal", Action: EntryFail},
		{Phase: EntryPostLock, Pattern: "googet.db-shm", Action: EntryFail},
		{Phase: EntryPostLock, Pattern: "googet.state", Action: EntryFail},
		{Phase: EntryPostLock, Pattern: "googet.state.bak", Action: EntryFail},
		{Phase: EntryPostLock, Dir: "repos", Pattern: "*.repo", Action: EntryQuarantine},
		{Phase: EntryPostLock, Dir: "repos", Pattern: "*", Action: EntryRemoveLink},
		{Phase: EntryPostLock, Dir: "cache", Pattern: "*", Action: EntryRemove},
	}
	if diff := cmp.Diff(want, policy); diff != "" {
		t.Errorf("EntryPolicy mismatch (-want +got):\n%s", diff)
	}
	if err := validateRules(policy); err != nil {
		t.Errorf("validateRules(EntryPolicy) = %v, want nil", err)
	}
	pre := EntryRulesForPhase(policy, EntryPreLock)
	post := EntryRulesForPhase(policy, EntryPostLock)
	if diff := cmp.Diff(want[:4], pre); diff != "" {
		t.Errorf("EntryRulesForPhase(EntryPreLock) mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(want[4:], post); diff != "" {
		t.Errorf("EntryRulesForPhase(EntryPostLock) mismatch (-want +got):\n%s", diff)
	}
	if len(pre)+len(post) != len(policy) {
		t.Errorf("pre (%d) + post (%d) != total policy (%d)", len(pre), len(post), len(policy))
	}
}

func TestValidateRules(t *testing.T) {
	if err := validateRules(defaultEntryPolicy()); err != nil {
		t.Errorf("validateRules(defaultEntryPolicy()) = %v, want nil", err)
	}
	for _, r := range []EntryRule{
		{Phase: 0, Pattern: "x", Action: EntryRemove},
		{Phase: -1, Pattern: "x", Action: EntryRemove},
		{Phase: EntryPostLock + 1, Pattern: "x", Action: EntryRemove},
		{Phase: EntryPreLock, Dir: ".", Pattern: "x", Action: EntryRemove},
		{Phase: EntryPreLock, Dir: "..", Pattern: "x", Action: EntryRemove},
		{Phase: EntryPreLock, Dir: `a\b`, Pattern: "x", Action: EntryRemove},
		{Phase: EntryPreLock, Dir: "a/b", Pattern: "x", Action: EntryRemove},
		{Phase: EntryPreLock, Dir: "C:", Pattern: "x", Action: EntryRemove},
		{Phase: EntryPreLock, Pattern: "", Action: EntryRemove},
		{Phase: EntryPreLock, Pattern: `..\x`, Action: EntryRemove},
		{Phase: EntryPreLock, Pattern: "a/b", Action: EntryRemove},
		{Phase: EntryPreLock, Pattern: "a:b", Action: EntryRemove},
		{Phase: EntryPreLock, Pattern: "[", Action: EntryRemove},
		{Phase: EntryPreLock, Pattern: "[a-", Action: EntryRemove},
		{Phase: EntryPreLock, Pattern: "x"},
		{Phase: EntryPreLock, Pattern: "x", Action: -1},
		{Phase: EntryPreLock, Pattern: "x", Action: EntryRemoveLink + 1},
	} {
		if err := validateRules([]EntryRule{r}); err == nil {
			t.Errorf("validateRules(%+v) = nil, want an error", r)
		}
	}
}

func TestRuleDirs(t *testing.T) {
	want := []string{"", "repos", "cache"}
	if diff := cmp.Diff(want, ruleDirs(defaultEntryPolicy())); diff != "" {
		t.Errorf("ruleDirs mismatch (-want +got):\n%s", diff)
	}
	mixed := []EntryRule{
		{Phase: EntryPostLock, Dir: "repos", Pattern: "*.repo", Action: EntryQuarantine},
		{Phase: EntryPostLock, Dir: "REPOS", Pattern: "*", Action: EntryRemoveLink},
		{Phase: EntryPostLock, Dir: "Cache", Pattern: "*", Action: EntryRemove},
	}
	if diff := cmp.Diff([]string{"repos", "Cache"}, ruleDirs(mixed)); diff != "" {
		t.Errorf("ruleDirs case-insensitive dedup mismatch (-want +got):\n%s", diff)
	}
}

func TestMatchRule(t *testing.T) {
	policy := defaultEntryPolicy()
	pre := EntryRulesForPhase(policy, EntryPreLock)
	post := EntryRulesForPhase(policy, EntryPostLock)
	for _, tc := range []struct {
		dir, name string
		wantPhase EntryPhase
		want      EntryAction
	}{
		{"", "googet.lock", EntryPreLock, EntryRemove},
		{"", "GooGet.Log", EntryPreLock, EntryRemove},
		{"", "googet.log.old", EntryPreLock, EntryRemove},
		{"", "googet.log.old.2", EntryPreLock, EntryRemove},
		{"", "googet.conf", EntryPreLock, EntryQuarantine},
		{"", "GOOGET.DB", EntryPostLock, EntryFail},
		{"", "googet.db-journal", EntryPostLock, EntryFail},
		{"", "googet.db-wal", EntryPostLock, EntryFail},
		{"", "googet.db-shm", EntryPostLock, EntryFail},
		{"", "googet.state", EntryPostLock, EntryFail},
		{"", "googet.state.bak", EntryPostLock, EntryFail},
		{"", "googet.exe", 0, 0},
		{"", "googet.conf.untrusted-1", 0, 0},
		{"", "x.repo", 0, 0},
		{"REPOS", "x.repo", EntryPostLock, EntryQuarantine},
		{"repos", "x.REPO", EntryPostLock, EntryQuarantine},
		{"repos", "x.repo.untrusted-1", EntryPostLock, EntryRemoveLink},
		{"repos", "notes.txt", EntryPostLock, EntryRemoveLink},
		{"cache", "pkg.x86_64.1.0.goo", EntryPostLock, EntryRemove},
		{"other", "googet.conf", 0, 0},
	} {
		r, ok := matchRule(policy, tc.dir, tc.name)
		if got := map[bool]EntryAction{true: r.Action, false: 0}[ok]; got != tc.want {
			t.Errorf("matchRule(policy, %q, %q) = %v, %v; want action %v", tc.dir, tc.name, r, ok, tc.want)
		}
		if gotPhase := map[bool]EntryPhase{true: r.Phase, false: 0}[ok]; gotPhase != tc.wantPhase {
			t.Errorf("matchRule(policy, %q, %q) phase = %v, want %v", tc.dir, tc.name, gotPhase, tc.wantPhase)
		}
		// Check each phase slice independently so moving a rule across phases fails.
		for _, phaseCheck := range []struct {
			phase EntryPhase
			rules []EntryRule
		}{
			{EntryPreLock, pre},
			{EntryPostLock, post},
		} {
			pr, pok := matchRule(phaseCheck.rules, tc.dir, tc.name)
			wantAction := EntryAction(0)
			if tc.wantPhase == phaseCheck.phase {
				wantAction = tc.want
			}
			if got := map[bool]EntryAction{true: pr.Action, false: 0}[pok]; got != wantAction {
				t.Errorf("matchRule(phase %v, %q, %q) = %v, %v; want action %v", phaseCheck.phase, tc.dir, tc.name, pr, pok, wantAction)
			}
		}
	}
}

func TestIsNameSurrogateReparse(t *testing.T) {
	const (
		tagSymlink    uint32 = 0xA000000C
		tagMountPoint uint32 = 0xA0000003
		tagDedup      uint32 = 0x80000013
		tagWOF        uint32 = 0x80000017
	)
	for _, tc := range []struct {
		desc  string
		attrs uint32
		tag   uint32
		want  bool
	}{
		{"regular file", 0, 0, false},
		{"symlink", fileAttributeReparsePoint, tagSymlink, true},
		{"mount point", fileAttributeReparsePoint, tagMountPoint, true},
		{"dedup file", fileAttributeReparsePoint, tagDedup, false},
		{"WOF-compressed file", fileAttributeReparsePoint, tagWOF, false},
		{"surrogate bit without reparse attribute", 0, tagSymlink, false},
	} {
		if got := isNameSurrogateReparse(tc.attrs, tc.tag); got != tc.want {
			t.Errorf("isNameSurrogateReparse(%s: attrs=%#x, tag=%#x) = %v, want %v", tc.desc, tc.attrs, tc.tag, got, tc.want)
		}
	}
}

func TestEntryReasonsTrustCases(t *testing.T) {
	checked := 0
	for _, c := range readTrustCases(t) {
		if c.scope != "entry" {
			continue
		}
		checked++
		s, err := parseSDDL(c.sddl)
		if err != nil {
			t.Errorf("%v: %v", c, err)
			continue
		}
		es := entryState{
			ACL:    s,
			IsDir:  c.kind == "dir",
			IsLink: c.kind == "link",
			Links:  1,
		}
		if c.kind == "hardlink" {
			es.Links = 2
		}
		reasons := entryReasons(es)
		var got string
		var linkBad, ownerBad, daclBad bool
		for _, r := range reasons {
			switch {
			case strings.Contains(r, "reparse point") || strings.Contains(r, "hard links"):
				linkBad = true
			case strings.HasPrefix(r, "isn't owned by"):
				ownerBad = true
			case strings.HasPrefix(r, "has no access list") || strings.HasPrefix(r, "lets "):
				daclBad = true
			default:
				t.Errorf("%v: unexpected reason %q", c, r)
			}
		}
		switch {
		case linkBad:
			got = "refuse"
		case ownerBad && daclBad:
			got = "repair-owner+repair-dacl"
		case ownerBad:
			got = "repair-owner"
		case daclBad:
			got = "repair-dacl"
		default:
			got = "trusted"
		}
		if got != c.verdict {
			t.Errorf("%v: entryReasons verdict = %s (reasons %q), want %s", c, got, reasons, c.verdict)
		}
	}
	if checked == 0 {
		t.Fatalf("%s has no entry rows", trustCasesFile)
	}
}

func TestEntryReasons(t *testing.T) {
	inherited := func(mask uint32, sid string) aceInfo {
		return allow(aceFlagInherited, mask, sid)
	}
	canonicalFile := []aceInfo{inherited(accessFileAllAccess, sidAdministrators), inherited(accessFileAllAccess, sidSystem), inherited(readMask, sidUsers)}
	file := func(owner string, aces ...aceInfo) entryState {
		return entryState{ACL: aclState{OwnerSID: owner, ACEs: append(append([]aceInfo(nil), canonicalFile...), aces...)}, Links: 1}
	}
	dir := func(owner string, aces ...aceInfo) entryState {
		s := file(owner, aces...)
		s.IsDir = true
		return s
	}
	for _, tc := range []struct {
		desc string
		s    entryState
		want []string
	}{
		{desc: "inherited from the root, owned by Administrators", s: file(sidAdministrators)},
		{desc: "owned by SYSTEM", s: file(sidSystem)},
		{desc: "owned by TrustedInstaller", s: file(sidTrustedInstaller)},
		{desc: "full control for TrustedInstaller", s: file(sidAdministrators, allow(0, accessFileAllAccess, sidTrustedInstaller))},
		{desc: "read-only extra ACE", s: file(sidAdministrators, allow(0, readMask, sidEveryone))},
		{desc: "inherit-only generic read and execute on a directory", s: dir(sidAdministrators, allow(oici|aceFlagInheritOnly, genericRead|accessGenericExecute, sidUsers))},
		{desc: "deny ACE", s: file(sidAdministrators, aceInfo{Type: aceTypeAccessDenied, Mask: accessFileAllAccess, SID: sidUsers})},
		{desc: "inherit-only write ACE on a file", s: file(sidAdministrators, allow(oici|aceFlagInheritOnly, maskModify, sidUsers))},
		{desc: "CREATOR OWNER on a directory", s: dir(sidAdministrators, allow(oici|aceFlagInheritOnly, accessGenericAll, sidCreatorOwner))},
		{desc: "OWNER RIGHTS with a trusted owner", s: file(sidAdministrators, allow(0, accessFileAllAccess, sidOwnerRights))},
		{
			desc: "local administrator owner",
			s:    file(sidTestAdmin),
			want: []string{"isn't owned by Administrators, SYSTEM or TrustedInstaller (its owner is " + sidTestAdmin + ")"},
		},
		{
			desc: "full control for a local administrator",
			s:    file(sidAdministrators, allow(0, accessFileAllAccess, sidTestAdmin)),
			want: []string{"lets " + sidTestAdmin + " change it"},
		},
		{
			desc: "generic read and execute without inherit-only",
			s:    file(sidAdministrators, allow(0, genericRead|accessGenericExecute, sidUsers)),
			want: []string{"lets " + sidUsers + " change it"},
		},
		{
			desc: "untrusted owner",
			s:    file(sidTestUser),
			want: []string{"isn't owned by Administrators, SYSTEM or TrustedInstaller (its owner is " + sidTestUser + ")"},
		},
		{
			desc: "no owner",
			s:    file(""),
			want: []string{"isn't owned by Administrators, SYSTEM or TrustedInstaller (its owner is an unknown SID)"},
		},
		{
			desc: "explicit Users write ACE",
			s:    file(sidAdministrators, allow(0, maskModify, sidUsers)),
			want: []string{"lets " + sidUsers + " change it"},
		},
		{
			desc: "inherited Users write ACE",
			s:    file(sidAdministrators, inherited(maskModify, sidUsers)),
			want: []string{"lets " + sidUsers + " change it"},
		},
		{
			desc: "generic write",
			s:    file(sidAdministrators, allow(0, genericWrite, sidAuthenticatedUsers)),
			want: []string{"lets " + sidAuthenticatedUsers + " change it"},
		},
		{
			desc: "generic all for two SIDs",
			s:    file(sidAdministrators, allow(0, accessGenericAll, sidEveryone), allow(0, accessDelete, sidTestUser)),
			want: []string{"lets " + sidEveryone + ", " + sidTestUser + " change it"},
		},
		{
			desc: "inherit-only write ACE on a directory",
			s:    dir(sidAdministrators, allow(oici|aceFlagInheritOnly, maskModify, sidUsers)),
			want: []string{"lets " + sidUsers + " change it"},
		},
		{
			desc: "object ACE",
			s:    file(sidAdministrators, aceInfo{Type: aceTypeObject, Mask: maskModify}),
			want: []string{"lets an unknown SID change it"},
		},
		{
			desc: "OWNER RIGHTS with an untrusted owner",
			s:    file(sidTestUser, allow(0, accessWriteDAC, sidOwnerRights)),
			want: []string{
				"isn't owned by Administrators, SYSTEM or TrustedInstaller (its owner is " + sidTestUser + ")",
				"lets " + sidOwnerRights + " change it",
			},
		},
		{
			desc: "NULL DACL",
			s:    entryState{ACL: aclState{OwnerSID: sidAdministrators, NullDACL: true}, Links: 1},
			want: []string{"has no access list, so everyone can change it"},
		},
		{
			desc: "reparse point",
			s:    entryState{ACL: aclState{OwnerSID: sidAdministrators, ACEs: canonicalFile}, IsLink: true, Links: 1},
			want: []string{"is a junction, symbolic link or other name-surrogate reparse point"},
		},
		{
			desc: "two hard links",
			s:    entryState{ACL: aclState{OwnerSID: sidAdministrators, ACEs: canonicalFile}, Links: 2},
			want: []string{"has 2 hard links"},
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, entryReasons(tc.s)); diff != "" {
				t.Errorf("entryReasons mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestACLReasonsRejectsEveryNonReadBit(t *testing.T) {
	// Explicit literals for readMask (0x001200a9) and readMask | GENERIC_READ
	// (0x80000000) | GENERIC_EXECUTE (0x20000000), independent of production
	// constants.
	for _, tc := range []struct {
		desc    string
		isDir   bool
		flags   uint8
		allowed uint32
	}{
		{desc: "file ACE", flags: 0, allowed: 0x001200a9},
		{desc: "inherit-only directory ACE", isDir: true, flags: oici | aceFlagInheritOnly, allowed: 0xa01200a9},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			for bit := uint(0); bit < 32; bit++ {
				mask := uint32(1) << bit
				s := aclState{OwnerSID: sidAdministrators, ACEs: []aceInfo{allow(tc.flags, mask, sidUsers)}}
				got := aclReasons(s, tc.isDir)
				wantUntrusted := mask&^tc.allowed != 0
				if (len(got) > 0) != wantUntrusted {
					t.Errorf("bit %d (%#x): aclReasons = %q, want untrusted=%v", bit, mask, got, wantUntrusted)
				}
			}
		})
	}
}

func TestACLReasonsEdgeCases(t *testing.T) {
	const (
		sidCreatorOwnerServer = "S-1-3-2"
		sidCreatorGroupServer = "S-1-3-3"
	)
	for _, tc := range []struct {
		desc  string
		s     aclState
		isDir bool
		want  []string
	}{
		{
			desc: "empty DACL is trusted",
			s:    aclState{OwnerSID: sidAdministrators},
		},
		{
			desc:  "CREATOR GROUP inherit-only on a directory is ignored",
			s:     aclState{OwnerSID: sidAdministrators, ACEs: []aceInfo{allow(oici|aceFlagInheritOnly, accessGenericAll, sidCreatorGroup)}},
			isDir: true,
		},
		{
			desc: "CREATOR OWNER without inherit-only on a file is flagged",
			s:    aclState{OwnerSID: sidAdministrators, ACEs: []aceInfo{allow(0, accessGenericAll, sidCreatorOwner)}},
			want: []string{"lets " + sidCreatorOwner + " change it"},
		},
		{
			desc:  "CREATOR OWNER without inherit-only on a directory is flagged",
			s:     aclState{OwnerSID: sidAdministrators, ACEs: []aceInfo{allow(oici, accessGenericAll, sidCreatorOwner)}},
			isDir: true,
			want:  []string{"lets " + sidCreatorOwner + " change it"},
		},
		{
			desc:  "CREATOR GROUP without inherit-only on a directory is flagged",
			s:     aclState{OwnerSID: sidAdministrators, ACEs: []aceInfo{allow(oici, maskModify, sidCreatorGroup)}},
			isDir: true,
			want:  []string{"lets " + sidCreatorGroup + " change it"},
		},
		{
			desc:  "other creator authority SIDs are flagged even when inherit-only on a directory",
			s:     aclState{OwnerSID: sidAdministrators, ACEs: []aceInfo{allow(oici|aceFlagInheritOnly, maskModify, sidCreatorOwnerServer), allow(0, accessDelete, sidCreatorGroupServer)}},
			isDir: true,
			want:  []string{"lets " + sidCreatorOwnerServer + ", " + sidCreatorGroupServer + " change it"},
		},
		{
			desc: "OWNER RIGHTS read-only with an untrusted owner is ignored by aclReasons",
			s:    aclState{OwnerSID: sidTestUser, ACEs: []aceInfo{allow(0, readMask, sidOwnerRights)}},
		},
		{
			desc:  "OWNER RIGHTS write on a directory with a trusted owner is ignored",
			s:     aclState{OwnerSID: sidAdministrators, ACEs: []aceInfo{allow(oici, accessFileAllAccess, sidOwnerRights)}},
			isDir: true,
		},
		{
			desc: "all deny ACE types are ignored",
			s: aclState{OwnerSID: sidAdministrators, ACEs: []aceInfo{
				{Type: aceTypeAccessDenied, Mask: accessFileAllAccess, SID: sidUsers},
				{Type: aceTypeAccessDeniedCallback, Mask: accessFileAllAccess, SID: sidUsers},
				{Type: aceTypeAccessDeniedObject, Mask: accessFileAllAccess},
				{Type: aceTypeAccessDeniedCallbackObject, Mask: accessFileAllAccess},
			}},
		},
		{
			desc: "callback allow ACE for an untrusted SID is flagged",
			s:    aclState{OwnerSID: sidAdministrators, ACEs: []aceInfo{{Type: aceTypeAccessAllowedCallback, Mask: maskModify, SID: sidUsers}}},
			want: []string{"lets " + sidUsers + " change it"},
		},
		{
			desc: "callback allow ACE for a trusted SID is ignored",
			s:    aclState{OwnerSID: sidAdministrators, ACEs: []aceInfo{{Type: aceTypeAccessAllowedCallback, Mask: accessFileAllAccess, SID: sidTrustedInstaller}}},
		},
		{
			desc: "callback object allow ACE with write mask is flagged as unknown SID",
			s:    aclState{OwnerSID: sidAdministrators, ACEs: []aceInfo{{Type: aceTypeAccessAllowedCallbackObject, Mask: accessFileWriteData}}},
			want: []string{"lets an unknown SID change it"},
		},
		{
			desc: "object and callback object allow ACEs with read-only mask are ignored",
			s:    aclState{OwnerSID: sidAdministrators, ACEs: []aceInfo{{Type: aceTypeAccessAllowedObject, Mask: readMask}, {Type: aceTypeAccessAllowedCallbackObject, Mask: readMask}}},
		},
		{
			desc: "duplicate untrusted SID is reported once",
			s:    aclState{OwnerSID: sidAdministrators, ACEs: []aceInfo{allow(0, accessFileWriteData, sidUsers), allow(aceFlagInherited, accessDelete, sidUsers)}},
			want: []string{"lets " + sidUsers + " change it"},
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, aclReasons(tc.s, tc.isDir)); diff != "" {
				t.Errorf("aclReasons mismatch (-want +got):\n%s", diff)
			}
		})
	}

	// Verify entryReasons reports every failing property together in order.
	combined := entryState{
		ACL:    aclState{OwnerSID: sidTestUser, NullDACL: true},
		IsLink: true,
		Links:  3,
	}
	wantCombined := []string{
		"is a junction, symbolic link or other name-surrogate reparse point",
		"has 3 hard links",
		"isn't owned by Administrators, SYSTEM or TrustedInstaller (its owner is " + sidTestUser + ")",
		"has no access list, so everyone can change it",
	}
	if diff := cmp.Diff(wantCombined, entryReasons(combined)); diff != "" {
		t.Errorf("combined entryReasons mismatch (-want +got):\n%s", diff)
	}
}

func TestPlanEntry(t *testing.T) {
	for _, tc := range []struct {
		action    EntryAction
		isLink    bool
		untrusted bool
		wantOp    entryOp
		wantFail  bool
	}{
		{EntryFail, false, false, opKeep, false},
		{EntryQuarantine, true, false, opKeep, false},
		{EntryRemove, false, false, opKeep, false},
		{EntryRemoveLink, true, false, opKeep, false},
		{EntryFail, false, true, opKeep, true},
		{EntryFail, true, true, opKeep, true},
		{EntryQuarantine, false, true, opQuarantine, true},
		{EntryQuarantine, true, true, opRemove, true},
		{EntryRemove, false, true, opRemove, false},
		{EntryRemove, true, true, opRemove, false},
		{EntryRemoveLink, false, true, opKeep, false},
		{EntryRemoveLink, true, true, opRemove, false},
		{0, false, true, opKeep, true},
	} {
		op, fail := planEntry(tc.action, tc.isLink, tc.untrusted)
		if op != tc.wantOp || fail != tc.wantFail {
			t.Errorf("planEntry(%v, link %v, untrusted %v) = %v, %v; want %v, %v", tc.action, tc.isLink, tc.untrusted, op, fail, tc.wantOp, tc.wantFail)
		}
	}
}

func TestQuarantinePathIsIgnored(t *testing.T) {
	policy := defaultEntryPolicy()
	ts := time.Unix(0, 1234)
	for _, path := range []string{filepath.Join("root", "repos", "x.repo"), filepath.Join("root", "googet.conf")} {
		got := quarantinePath(path, ts)
		if want := path + ".untrusted-1234"; got != want {
			t.Errorf("quarantinePath(%q) = %q, want %q", path, got, want)
		}
		if filepath.Dir(got) != filepath.Dir(path) {
			t.Errorf("quarantinePath(%q) = %q, want it in the same directory", path, got)
		}
		dir := filepath.Base(filepath.Dir(path))
		if dir == "root" {
			dir = ""
		}
		if r, ok := matchRule(policy, dir, filepath.Base(got)); ok && r.Action != EntryRemoveLink {
			t.Errorf("quarantinePath(%q) = %q matches %+v, want no rule that acts on files", path, got, r)
		}
		if ok, _ := filepath.Match("*.repo", filepath.Base(got)); ok {
			t.Errorf("quarantinePath(%q) = %q, want a name that doesn't match *.repo", path, got)
		}
	}
}

func TestFailureMessage(t *testing.T) {
	permReasons := []string{"lets S-1-5-32-545 change it"}
	hardLinkReasons := []string{"has 2 hard links", "lets S-1-5-32-545 change it"}
	linkReasons := []string{"is a junction, symbolic link or other name-surrogate reparse point"}
	for _, tc := range []struct {
		desc    string
		reasons []string
		op      entryOp
		newPath string
		state   entryState
		want    []string
		forbid  []string
	}{
		{
			desc:    "keep permissions",
			reasons: permReasons,
			op:      opKeep,
			want:    []string{`C:\g\googet.db lets S-1-5-32-545 change it;`, "copy it to a new file", "owner Administrators", "run googet again"},
		},
		{
			desc:    "keep hard links",
			reasons: hardLinkReasons,
			op:      opKeep,
			state:   entryState{Links: 2},
			want:    []string{`C:\g\googet.db has 2 hard links, lets S-1-5-32-545 change it;`, "copy it to a new file", "extra hard links", "run googet again"},
		},
		{
			desc:    "keep link",
			reasons: linkReasons,
			op:      opKeep,
			state:   entryState{IsLink: true},
			want:    []string{`C:\g\googet.db is a junction`, "replace the link with a regular file", "run googet again"},
		},
		{
			desc:    "quarantine permissions",
			reasons: permReasons,
			op:      opQuarantine,
			newPath: `C:\g\googet.conf.untrusted-1`,
			want:    []string{"renamed it to " + `C:\g\googet.conf.untrusted-1`, "copy its contents to a new file", "run googet again"},
			forbid:  []string{"rename it back"},
		},
		{
			desc:    "quarantine hard links",
			reasons: hardLinkReasons,
			op:      opQuarantine,
			newPath: `C:\g\googet.conf.untrusted-1`,
			state:   entryState{Links: 2},
			want:    []string{"renamed it to " + `C:\g\googet.conf.untrusted-1`, "copy its contents to a new file", "run googet again"},
			forbid:  []string{"rename it back"},
		},
		{
			desc:    "remove",
			reasons: hardLinkReasons,
			op:      opRemove,
			state:   entryState{Links: 2},
			want:    []string{"removed it", "run googet again"},
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			got := failureMessage(`C:\g\googet.db`, tc.reasons, tc.op, tc.newPath, tc.state)
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("failureMessage = %q, want it to contain %q", got, w)
				}
			}
			for _, f := range tc.forbid {
				if strings.Contains(got, f) {
					t.Errorf("failureMessage = %q, must not contain %q", got, f)
				}
			}
		})
	}
}

func TestEntryReport(t *testing.T) {
	a := EntryReport{Removed: []string{"l"}, Failures: []string{"f1"}}
	b := EntryReport{Quarantined: map[string]string{"r2": "r2.u", "r1": "r1.u"}, Failures: []string{"f2"}}
	if a.Changed() != true || (EntryReport{Failures: []string{"f"}}).Changed() || (EntryReport{}).Failed() {
		t.Errorf("Changed or Failed is wrong")
	}
	m := a.Merge(b)
	want := EntryReport{Removed: []string{"l"}, Quarantined: map[string]string{"r1": "r1.u", "r2": "r2.u"}, Failures: []string{"f1", "f2"}}
	if diff := cmp.Diff(want, m); diff != "" {
		t.Errorf("Merge mismatch (-want +got):\n%s", diff)
	}
	if got, want := m.Summary(), `removed ["l"]; renamed "r1" to "r1.u"; renamed "r2" to "r2.u"`; got != want {
		t.Errorf("Summary() = %q, want %q", got, want)
	}
	if m := (EntryReport{}).Merge(EntryReport{}); m.Changed() || m.Failed() || m.Quarantined != nil {
		t.Errorf("merging empty reports = %+v, want an empty report", m)
	}
}
