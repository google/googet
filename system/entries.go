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
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// EntryAction says what CheckEntries does with an entry that isn't trusted.
type EntryAction int

const (
	// EntryFail leaves the entry untouched and fails the run.
	EntryFail EntryAction = iota + 1
	// EntryQuarantine renames the entry, in the same directory, to a name
	// that googet doesn't read, and fails the run. A link is removed
	// instead.
	EntryQuarantine
	// EntryRemove deletes the entry: a file, a link but never its target, or
	// a directory tree, without following links in it.
	EntryRemove
	// EntryRemoveLink removes the entry if it is a link and keeps it
	// otherwise.
	EntryRemoveLink
)

// EntryPhase says when googet applies an EntryRule relative to taking the
// googet lock.
type EntryPhase int

const (
	// EntryPreLock rules run before googet loads googet.conf or takes the
	// lock.
	EntryPreLock EntryPhase = iota + 1
	// EntryPostLock rules run once googet holds the lock.
	EntryPostLock
)

// EntryRule applies Action to the direct children of Dir, a directory in the
// googet root or the root itself if empty, whose names match Pattern. Names
// are matched case-insensitively with filepath.Match; the first rule that
// matches an entry applies, and entries that no rule matches are ignored.
// Phase records when googet runs the rule relative to taking the lock.
type EntryRule struct {
	Phase   EntryPhase
	Dir     string
	Pattern string
	Action  EntryAction
}

// RootEntryNames holds the entry names under the googet root that
// EntryPolicy builds rules for. Every field is a single base name or
// single-directory pattern, never a path.
type RootEntryNames struct {
	Lock              string
	Log               string
	RotatedLogPattern string
	Conf              string
	DB                string
	State             string
	ReposDir          string
	CacheDir          string
}

// EntryPolicy returns the googet root entry-check policy for names, covering
// both the pre-lock and post-lock phases.
func EntryPolicy(names RootEntryNames) []EntryRule {
	rules := []EntryRule{
		{Phase: EntryPreLock, Pattern: names.Lock, Action: EntryRemove},
		{Phase: EntryPreLock, Pattern: names.Log, Action: EntryRemove},
		{Phase: EntryPreLock, Pattern: names.RotatedLogPattern, Action: EntryRemove},
		{Phase: EntryPreLock, Pattern: names.Conf, Action: EntryQuarantine},
	}
	// SQLite replays its journal files, and googetdb.CreateIfMissing imports
	// googet.state (or falls back to googet.state.bak) into a new database,
	// so an administrator decides what to do with them.
	for _, name := range []string{
		names.DB,
		names.DB + "-journal",
		names.DB + "-wal",
		names.DB + "-shm",
		names.State,
		names.State + ".bak",
	} {
		rules = append(rules, EntryRule{Phase: EntryPostLock, Pattern: name, Action: EntryFail})
	}
	return append(rules,
		EntryRule{Phase: EntryPostLock, Dir: names.ReposDir, Pattern: "*.repo", Action: EntryQuarantine},
		// googet only reads the *.repo files in repos.
		EntryRule{Phase: EntryPostLock, Dir: names.ReposDir, Pattern: "*", Action: EntryRemoveLink},
		// googet downloads cached files again.
		EntryRule{Phase: EntryPostLock, Dir: names.CacheDir, Pattern: "*", Action: EntryRemove},
	)
}

// EntryRulesForPhase returns the rules from policy whose Phase equals phase.
func EntryRulesForPhase(policy []EntryRule, phase EntryPhase) []EntryRule {
	var out []EntryRule
	for _, r := range policy {
		if r.Phase == phase {
			out = append(out, r)
		}
	}
	return out
}

// EntryReport describes what CheckEntries found and did.
type EntryReport struct {
	// Removed lists the entries that were deleted.
	Removed []string
	// Quarantined maps each entry that was renamed to its new path.
	Quarantined map[string]string
	// Failures describes each entry that makes the run fail, and how to fix
	// it.
	Failures []string
}

// Changed reports whether CheckEntries removed or renamed an entry.
func (r EntryReport) Changed() bool {
	return len(r.Removed) > 0 || len(r.Quarantined) > 0
}

// Failed reports whether the run must fail.
func (r EntryReport) Failed() bool {
	return len(r.Failures) > 0
}

// Summary describes the changes that Changed reports.
func (r EntryReport) Summary() string {
	var parts []string
	if len(r.Removed) > 0 {
		parts = append(parts, fmt.Sprintf("removed %q", r.Removed))
	}
	for _, from := range sortedKeys(r.Quarantined) {
		parts = append(parts, fmt.Sprintf("renamed %q to %q", from, r.Quarantined[from]))
	}
	return strings.Join(parts, "; ")
}

// Merge returns the combination of r and o.
func (r EntryReport) Merge(o EntryReport) EntryReport {
	m := EntryReport{
		Removed:  append(append([]string(nil), r.Removed...), o.Removed...),
		Failures: append(append([]string(nil), r.Failures...), o.Failures...),
	}
	for _, q := range []map[string]string{r.Quarantined, o.Quarantined} {
		for from, to := range q {
			if m.Quarantined == nil {
				m.Quarantined = make(map[string]string)
			}
			m.Quarantined[from] = to
		}
	}
	return m
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// validateRules checks that each rule has a valid phase, names the root or a
// direct child of it, and has a valid pattern and a known action.
func validateRules(rules []EntryRule) error {
	for _, r := range rules {
		if r.Phase != EntryPreLock && r.Phase != EntryPostLock {
			return fmt.Errorf("invalid phase %d for entry pattern %q", r.Phase, r.Pattern)
		}
		if r.Dir != "" && (r.Dir == "." || r.Dir == ".." || strings.ContainsAny(r.Dir, `\/:`)) {
			return fmt.Errorf("invalid googet root subdirectory %q", r.Dir)
		}
		if r.Pattern == "" || strings.ContainsAny(r.Pattern, `\/:`) {
			return fmt.Errorf("invalid entry pattern %q", r.Pattern)
		}
		if _, err := filepath.Match(r.Pattern, ""); err != nil {
			return fmt.Errorf("invalid entry pattern %q: %w", r.Pattern, err)
		}
		if r.Action < EntryFail || r.Action > EntryRemoveLink {
			return fmt.Errorf("invalid action %d for entry pattern %q", r.Action, r.Pattern)
		}
	}
	return nil
}

// ruleDirs returns the directories that rules name, in the order of their
// first rule.
func ruleDirs(rules []EntryRule) []string {
	var dirs []string
	for _, r := range rules {
		found := false
		for _, d := range dirs {
			if strings.EqualFold(d, r.Dir) {
				found = true
				break
			}
		}
		if !found {
			dirs = append(dirs, r.Dir)
		}
	}
	return dirs
}

// matchRule returns the first rule for dir whose pattern matches name.
func matchRule(rules []EntryRule, dir, name string) (EntryRule, bool) {
	for _, r := range rules {
		if !strings.EqualFold(r.Dir, dir) {
			continue
		}
		if ok, err := filepath.Match(strings.ToLower(r.Pattern), strings.ToLower(name)); err == nil && ok {
			return r, true
		}
	}
	return EntryRule{}, false
}

// Windows file attribute and reparse-tag bits used to distinguish name
// surrogates (symbolic links and mount points) from non-surrogate reparse
// points such as NTFS deduplication (IO_REPARSE_TAG_DEDUP) and
// WOF-compressed files (IO_REPARSE_TAG_WOF).
const (
	fileAttributeReparsePoint uint32 = 0x00000400
	reparseTagNameSurrogate   uint32 = 0x20000000
)

// isNameSurrogateReparse reports whether a file with Windows attributes attrs
// and reparse tag tag is a name surrogate, matching Windows'
// IsReparseTagNameSurrogate macro.
func isNameSurrogateReparse(attrs, tag uint32) bool {
	return attrs&fileAttributeReparsePoint != 0 && tag&reparseTagNameSurrogate != 0
}

// entryState is what CheckEntries reads from an entry.
type entryState struct {
	ACL    aclState
	IsDir  bool
	IsLink bool
	Links  uint32
}

// entryReasons lists why an entry with state s isn't trusted, or nothing if
// it is: it is a name-surrogate reparse point, it has more than one hard
// link, its owner isn't trusted, or its DACL lets someone else change it.
func entryReasons(s entryState) []string {
	var reasons []string
	if s.IsLink {
		reasons = append(reasons, "is a junction, symbolic link or other name-surrogate reparse point")
	}
	if s.Links > 1 {
		reasons = append(reasons, fmt.Sprintf("has %d hard links", s.Links))
	}
	if !isTrustedOwner(s.ACL.OwnerSID) {
		reasons = append(reasons, fmt.Sprintf("isn't owned by Administrators, SYSTEM or TrustedInstaller (its owner is %s)", sidName(s.ACL.OwnerSID)))
	}
	return append(reasons, aclReasons(s.ACL, s.IsDir)...)
}

// aclReasons lists who, other than trusted principals, the DACL of s lets
// change the entry, using entryWriters so entries and subdirectories share
// one rule.
func aclReasons(s aclState, isDir bool) []string {
	if s.NullDACL {
		return []string{"has no access list, so everyone can change it"}
	}
	sids := entryWriters(s, isDir)
	if len(sids) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("lets %s change it", strings.Join(sids, ", "))}
}

// entryOp is what CheckEntries does with an entry.
type entryOp int

const (
	opKeep entryOp = iota
	opQuarantine
	opRemove
)

// planEntry decides what to do with an entry that rule action applies to,
// and whether the run fails.
func planEntry(action EntryAction, isLink, untrusted bool) (op entryOp, fail bool) {
	if !untrusted {
		return opKeep, false
	}
	switch action {
	case EntryFail:
		return opKeep, true
	case EntryQuarantine:
		if isLink {
			return opRemove, true
		}
		return opQuarantine, true
	case EntryRemove:
		return opRemove, false
	case EntryRemoveLink:
		if isLink {
			return opRemove, false
		}
		return opKeep, false
	}
	return opKeep, true
}

// quarantinePath returns the path that an entry at path is renamed to. It
// doesn't end in the entry's extension, so googet ignores it.
func quarantinePath(path string, now time.Time) string {
	return fmt.Sprintf("%s.untrusted-%d", path, now.UnixNano())
}

// failureMessage describes an entry at path that isn't trusted for reasons,
// what was done with it and how to fix it. For a file, it recommends copying
// the contents to a new file rather than renaming it back or editing its
// permissions in place, because a writer that opened the file before the
// repair keeps its handle across renames and permission changes.
func failureMessage(path string, reasons []string, op entryOp, newPath string, state entryState) string {
	what := fmt.Sprintf("%s %s", path, strings.Join(reasons, ", "))
	hardLinked := state.Links > 1
	switch op {
	case opQuarantine:
		return fmt.Sprintf("%s, so googet renamed it to %s and didn't use it; check it and, if it is correct, copy its contents to a new file at %s with owner Administrators and only inherited permissions, then run googet again", what, newPath, path)
	case opRemove:
		return fmt.Sprintf("%s, so googet removed it and didn't use it; check the configuration, then run googet again", what)
	}
	if state.IsLink {
		return fmt.Sprintf("%s; check it, replace the link with a regular file with owner Administrators and only inherited permissions, or remove it, and run googet again", what)
	}
	if hardLinked {
		return fmt.Sprintf("%s; check it, copy it to a new file (leaving the extra hard links behind) with owner Administrators and only inherited permissions, or remove it, and run googet again", what)
	}
	return fmt.Sprintf("%s; check it, then copy it to a new file with owner Administrators and only inherited permissions, or remove it, and run googet again", what)
}
