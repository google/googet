/*
Copyright 2026 Google LLC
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
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestNormalizePSModulePath(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "preserves_order",
			raw:  `C:\Program Files\WindowsPowerShell\Modules;C:\Windows\System32\WindowsPowerShell\v1.0\Modules;C:\ProgramData\Custom\Modules`,
			want: `C:\Program Files\WindowsPowerShell\Modules;C:\Windows\System32\WindowsPowerShell\v1.0\Modules;C:\ProgramData\Custom\Modules`,
		},
		{
			name: "empty",
			want: "",
		},
		{
			name: "deduplicates_case_insensitively",
			raw:  `C:\Program Files\WindowsPowerShell\Modules;C:\ProgramData\Custom\Modules;c:\program files\windowspowershell\modules`,
			want: `C:\Program Files\WindowsPowerShell\Modules;C:\ProgramData\Custom\Modules`,
		},
		{
			name: "skips_empty_and_whitespace_segments",
			raw:  ` ; C:\ModA ;;  ;C:\ModB;`,
			want: `C:\ModA;C:\ModB`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizePSModulePath(tc.raw); got != tc.want {
				t.Errorf("normalizePSModulePath(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestReplaceEnvEntry(t *testing.T) {
	tests := []struct {
		name  string
		base  []string
		key   string
		value string
		want  []string
	}{
		{
			name:  "replaces_exact_case",
			base:  []string{`PATH=C:\Windows`, `PSModulePath=C:\Old`, `TEMP=C:\Temp`},
			key:   "PSModulePath",
			value: `C:\New`,
			want:  []string{`PATH=C:\Windows`, `PSModulePath=C:\New`, `TEMP=C:\Temp`},
		},
		{
			name:  "replaces_case_insensitive",
			base:  []string{`=C:=C:\Users\alice`, `PSMODULEPATH=C:\Old`},
			key:   "PSModulePath",
			value: `C:\New`,
			want:  []string{`=C:=C:\Users\alice`, `PSModulePath=C:\New`},
		},
		{
			name:  "drops_duplicate_case_variants",
			base:  []string{`psmodulepath=C:\Old1`, `HTTP_PROXY=http://proxy`, `PSMODULEPATH=C:\Old2`},
			key:   "PSModulePath",
			value: `C:\New`,
			want:  []string{`PSModulePath=C:\New`, `HTTP_PROXY=http://proxy`},
		},
		{
			name:  "appends_when_missing",
			base:  []string{`TEMP=C:\Temp`},
			key:   "PSModulePath",
			value: `C:\New`,
			want:  []string{`TEMP=C:\Temp`, `PSModulePath=C:\New`},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := replaceEnvEntry(tc.base, tc.key, tc.value)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("replaceEnvEntry(%q, %q, %q) diff (-want +got):\n%s", tc.base, tc.key, tc.value, diff)
			}
		})
	}
}

func TestSanitizePowerShellEnv(t *testing.T) {
	tests := []struct {
		name    string
		base    []string
		machine string
		want    []string
	}{
		{
			name: "replaces_leaked_pwsh7_path",
			base: []string{
				`HTTP_PROXY=http://proxy.example:8080`,
				`PSModulePath=C:\Program Files\PowerShell\7\Modules;C:\Windows\System32\WindowsPowerShell\v1.0\Modules`,
			},
			machine: `C:\Windows\System32\WindowsPowerShell\v1.0\Modules;C:\ProgramData\Custom\Modules`,
			want: []string{
				`HTTP_PROXY=http://proxy.example:8080`,
				`PSModulePath=C:\Windows\System32\WindowsPowerShell\v1.0\Modules;C:\ProgramData\Custom\Modules`,
			},
		},
		{
			name: "returns_nil_when_machine_empty",
			base: []string{`PSModulePath=C:\Program Files\PowerShell\7\Modules`},
			want: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizePowerShellEnv(tc.base, tc.machine)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("sanitizePowerShellEnv(%q, %q) diff (-want +got):\n%s", tc.base, tc.machine, diff)
			}
		})
	}
}
