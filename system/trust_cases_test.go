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
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
)

// trustCasesFile is the decision table shared with the install.ps1 tests.
const trustCasesFile = "../testdata/root_trust_cases.txt"

// trustCase is one row of trustCasesFile.
type trustCase struct {
	line    int
	scope   string
	kind    string
	verdict string
	sddl    string
}

func (c trustCase) String() string {
	return fmt.Sprintf("line %d: %s %s %s", c.line, c.scope, c.kind, c.sddl)
}

func readTrustCases(t *testing.T) []trustCase {
	t.Helper()
	f, err := os.Open(trustCasesFile)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var cases []trustCase
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 4 {
			t.Fatalf("%s line %d: got %d fields, want 4", trustCasesFile, n, len(fields))
		}
		c := trustCase{line: n, scope: fields[0], kind: fields[1], verdict: fields[2], sddl: fields[3]}
		switch {
		case c.scope != "root" && c.scope != "entry":
			t.Fatalf("%s line %d: unknown scope %q", trustCasesFile, n, c.scope)
		case !strings.Contains(" dir file link hardlink ", " "+c.kind+" "):
			t.Fatalf("%s line %d: unknown kind %q", trustCasesFile, n, c.kind)
		case !strings.Contains(" trusted repair-owner repair-dacl refuse ", " "+c.verdict+" "):
			t.Fatalf("%s line %d: unknown verdict %q", trustCasesFile, n, c.verdict)
		}
		cases = append(cases, c)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatalf("%s has no cases", trustCasesFile)
	}
	return cases
}

// sddlSIDAliases maps the SID aliases that trustCasesFile uses.
var sddlSIDAliases = map[string]string{
	"BA": sidAdministrators,
	"SY": sidSystem,
	"BU": sidUsers,
	"WD": "S-1-1-0",
	"AU": "S-1-5-11",
	"CO": sidCreatorOwner,
	"CG": sidCreatorGroup,
	"OW": sidOwnerRights,
}

// sddlRightAliases maps the access right aliases that trustCasesFile uses.
var sddlRightAliases = map[string]uint32{
	"FA": accessFileAllAccess,
	"FR": 0x120089,
	"FW": 0x120116,
	"FX": 0x1200a0,
	"GA": accessGenericAll,
	"GR": accessGenericRead,
	"GW": 0x40000000,
	"GX": accessGenericExecute,
}

func parseSDDLSID(s string) (string, error) {
	if sid, ok := sddlSIDAliases[s]; ok {
		return sid, nil
	}
	if validSID(s) {
		return s, nil
	}
	return "", fmt.Errorf("unknown SID %q", s)
}

// parseSDDL converts the subset of SDDL that trustCasesFile uses into the
// aclState that stateOf returns for the same descriptor on Windows. A Windows
// test checks that both agree on every row.
func parseSDDL(sddl string) (aclState, error) {
	var s aclState
	rest, ok := strings.CutPrefix(sddl, "O:")
	if !ok {
		return s, fmt.Errorf("%q has no owner", sddl)
	}
	owner, rest, ok := strings.Cut(rest, "G:")
	if !ok {
		return s, fmt.Errorf("%q has no group", sddl)
	}
	var err error
	if s.OwnerSID, err = parseSDDLSID(owner); err != nil {
		return s, err
	}
	_, dacl, ok := strings.Cut(rest, "D:")
	if !ok {
		return s, fmt.Errorf("%q has no access list", sddl)
	}
	if dacl == "NO_ACCESS_CONTROL" {
		s.NullDACL = true
		return s, nil
	}
	control, aces, _ := strings.Cut(dacl, "(")
	for len(control) > 0 {
		switch {
		case strings.HasPrefix(control, "P"):
			s.Protected = true
			control = control[1:]
		case strings.HasPrefix(control, "AI"), strings.HasPrefix(control, "AR"):
			control = control[2:]
		default:
			return s, fmt.Errorf("unknown access list flags %q in %q", control, sddl)
		}
	}
	if aces == "" {
		return s, nil
	}
	for _, ace := range strings.Split(strings.TrimSuffix(aces, ")"), ")(") {
		a, err := parseSDDLACE(ace)
		if err != nil {
			return s, fmt.Errorf("%q: %w", sddl, err)
		}
		s.ACEs = append(s.ACEs, a)
	}
	return s, nil
}

func parseSDDLACE(ace string) (aceInfo, error) {
	var a aceInfo
	f := strings.Split(ace, ";")
	if len(f) != 6 || f[3] != "" || f[4] != "" {
		return a, fmt.Errorf("unsupported ACE %q", ace)
	}
	switch f[0] {
	case "A":
		a.Type = aceTypeAccessAllowed
	case "D":
		a.Type = aceTypeAccessDenied
	default:
		return a, fmt.Errorf("unsupported ACE type in %q", ace)
	}
	for flags := f[1]; flags != ""; flags = flags[2:] {
		if len(flags) < 2 {
			return a, fmt.Errorf("bad ACE flags in %q", ace)
		}
		switch flags[:2] {
		case "OI":
			a.Flags |= aceFlagObjectInherit
		case "CI":
			a.Flags |= aceFlagContainerInherit
		case "NP":
			a.Flags |= aceFlagNoPropagateInherit
		case "IO":
			a.Flags |= aceFlagInheritOnly
		case "ID":
			a.Flags |= aceFlagInherited
		default:
			return a, fmt.Errorf("unknown ACE flag %q in %q", flags[:2], ace)
		}
	}
	if strings.HasPrefix(f[2], "0x") {
		m, err := strconv.ParseUint(f[2][2:], 16, 32)
		if err != nil {
			return a, fmt.Errorf("bad mask in %q: %w", ace, err)
		}
		a.Mask = uint32(m)
	} else {
		for rights := f[2]; rights != ""; rights = rights[2:] {
			if len(rights) < 2 {
				return a, fmt.Errorf("bad rights in %q", ace)
			}
			m, ok := sddlRightAliases[rights[:2]]
			if !ok {
				return a, fmt.Errorf("unknown right in %q", ace)
			}
			a.Mask |= m
		}
	}
	var err error
	a.SID, err = parseSDDLSID(f[5])
	return a, err
}

// rootVerdict is the verdict of the root checks for a root of kind with
// descriptor s. A root that isn't a plain directory is refused by
// secureRoot before its descriptor is read.
func rootVerdict(kind string, s aclState) string {
	if kind != "dir" {
		return "refuse"
	}
	p := classifyRoot(s)
	switch {
	case p.ResetOwner && p.ReplaceDACL:
		return "repair-owner+repair-dacl"
	case p.ResetOwner:
		return "repair-owner"
	case p.ReplaceDACL:
		return "repair-dacl"
	}
	return "trusted"
}

// entryVerdict is the verdict of the entry checks for an entry of kind with
// descriptor s. Links and hard-linked files are never trusted.
func entryVerdict(kind string, s aclState) string {
	if kind == "link" || kind == "hardlink" {
		return "refuse"
	}
	ownerBad := !isTrustedOwner(s.OwnerSID)
	daclBad := len(entryWriters(s, kind == "dir")) > 0
	if kind == "dir" && subdirNeedsReset(s) != (ownerBad || daclBad) {
		return "subdirNeedsReset disagrees"
	}
	switch {
	case ownerBad && daclBad:
		return "repair-owner+repair-dacl"
	case ownerBad:
		return "repair-owner"
	case daclBad:
		return "repair-dacl"
	}
	return "trusted"
}

func TestTrustCases(t *testing.T) {
	for _, c := range readTrustCases(t) {
		s, err := parseSDDL(c.sddl)
		if err != nil {
			t.Errorf("%v: %v", c, err)
			continue
		}
		var got string
		if c.scope == "root" {
			got = rootVerdict(c.kind, s)
		} else {
			got = entryVerdict(c.kind, s)
		}
		if got != c.verdict {
			t.Errorf("%v: verdict = %s, want %s", c, got, c.verdict)
		}
	}
}

// TestTrustCasesCoverRule checks that the table keeps covering each part of
// the rule, so that removing rows can't leave a rule untested.
func TestTrustCasesCoverRule(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range readTrustCases(t) {
		seen[c.scope+" "+c.kind+" "+c.verdict] = true
	}
	for _, want := range []string{
		"root dir trusted", "root dir repair-owner", "root dir repair-dacl", "root link refuse", "root file refuse",
		"entry dir trusted", "entry file trusted", "entry file repair-owner", "entry dir repair-owner",
		"entry file repair-dacl", "entry dir repair-dacl", "entry link refuse", "entry hardlink refuse",
	} {
		if !seen[want] {
			t.Errorf("%s has no %q row", trustCasesFile, want)
		}
	}
}

func TestReadOnlyACE(t *testing.T) {
	for bit := uint(0); bit < 32; bit++ {
		mask := uint32(1) << bit
		for _, flags := range []uint8{0, oici, oici | aceFlagInheritOnly} {
			want := mask&^readMask == 0 ||
				(flags&aceFlagInheritOnly != 0 && (mask == accessGenericRead || mask == accessGenericExecute))
			if got := readOnlyACE(allow(flags, mask, sidUsers)); got != want {
				t.Errorf("readOnlyACE(flags %#x, mask %#x) = %v, want %v", flags, mask, got, want)
			}
		}
	}
}
