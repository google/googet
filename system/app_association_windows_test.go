//go:build windows
// +build windows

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
	"testing"

	"github.com/google/googet/v2/goolib"
)

func TestNormalizedNames(t *testing.T) {
	tests := []struct {
		name     string
		ps       *goolib.PkgSpec
		wantPub  string
		wantProg string
	}{
		{
			name:     "plain",
			ps:       &goolib.PkgSpec{Authors: "Google LLC", Name: "Google Chrome"},
			wantPub:  "Google LLC",
			wantProg: "Google Chrome",
		},
		{
			// URIProtocol only matches a scheme preceded by exactly one
			// letter, and ignores case.
			name:     "uri_protocol_after_one_letter",
			ps:       &goolib.PkgSpec{Authors: "xhttp://Google LLC", Name: "aFTP://Chrome"},
			wantPub:  "Google LLC",
			wantProg: "Chrome",
		},
		{
			// Only the last pattern takes effect: the bracketed text that
			// NonNestedBracket would strip is kept.
			name:     "earlier_patterns_have_no_effect",
			ps:       &goolib.PkgSpec{Authors: "Google LLC (US)", Name: "Chrome [x64]"},
			wantPub:  "Google LLC (US)",
			wantProg: "Chrome [x64]",
		},
		{
			name:     "empty",
			ps:       &goolib.PkgSpec{},
			wantPub:  "",
			wantProg: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotPub, gotProg := normalizedNames(tc.ps)
			if gotPub != tc.wantPub || gotProg != tc.wantProg {
				t.Errorf("normalizedNames(%+v) = (%q, %q), want (%q, %q)", tc.ps, gotPub, gotProg, tc.wantPub, tc.wantProg)
			}
		})
	}
}

func TestAppAssociationPortablePackage(t *testing.T) {
	ps := &goolib.PkgSpec{
		Name:    "Google Chrome",
		Authors: "Google LLC",
		Files:   map[string]string{"chrome.exe": "<ProgramFiles>/chrome.exe"},
	}
	if name, reg := AppAssociation(ps, ""); name != "" || reg != "" {
		t.Errorf("AppAssociation(package with Files) = (%q, %q), want empty", name, reg)
	}
}

// TestAppAssociationRepeatable is a smoke test: no installed program matches
// ps, so it checks only that AppAssociation runs the name normalization and
// registry scan and returns the same empty result twice.
func TestAppAssociationRepeatable(t *testing.T) {
	ps := &goolib.PkgSpec{
		Name:    "googet-app-association-test",
		Authors: "GooGet Test Authors Inc.",
	}
	name1, reg1 := AppAssociation(ps, "")
	name2, reg2 := AppAssociation(ps, "")
	if name1 != name2 || reg1 != reg2 {
		t.Errorf("AppAssociation(%q) = (%q, %q), then (%q, %q); want the same result", ps.Name, name1, reg1, name2, reg2)
	}
}
