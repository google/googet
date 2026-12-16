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

package available

import (
	"slices"
	"testing"
)

func TestMatching(t *testing.T) {
	repo := []string{
		"amd.x86_64.2.0",
		"googet.x86_64.3.5.1",
		"googlechrome.x86_64.1.0",
		"python.noarch.1.2.3",
		"zlib.x86_64.1.2.13",
	}
	for _, tc := range []struct {
		desc    string
		entries []string
		filter  string
		want    []string
	}{
		{
			// The #281 repro: entries sort before and after the filter, and the
			// only match has the filter in the middle of its name.
			desc:    "substring in the middle of a name",
			entries: repo,
			filter:  "chrome",
			want:    []string{"googlechrome.x86_64.1.0"},
		},
		{
			desc:    "prefix of package names",
			entries: repo,
			filter:  "goo",
			want:    []string{"googet.x86_64.3.5.1", "googlechrome.x86_64.1.0"},
		},
		{
			desc:    "filter sorts after every entry",
			entries: []string{"amd.x86_64.2.0", "googet.x86_64.3.5.1", "python.noarch.1.2.3"},
			filter:  "x86_64",
			want:    []string{"amd.x86_64.2.0", "googet.x86_64.3.5.1"},
		},
		{
			desc:    "arch part across separators",
			entries: repo,
			filter:  ".noarch.",
			want:    []string{"python.noarch.1.2.3"},
		},
		{
			desc:    "version part",
			entries: repo,
			filter:  "1.2",
			want:    []string{"python.noarch.1.2.3", "zlib.x86_64.1.2.13"},
		},
		{
			desc:    "no entry contains the filter",
			entries: repo,
			filter:  "firefox",
			want:    nil,
		},
		{
			desc:    "empty package list",
			entries: nil,
			filter:  "chrome",
			want:    nil,
		},
		{
			desc:    "empty filter lists everything",
			entries: repo,
			filter:  "",
			want:    repo,
		},
		{
			desc:    "unsorted input",
			entries: []string{"zlib.x86_64.1.2.13", "googlechrome.x86_64.1.0", "amd.x86_64.2.0"},
			filter:  "x86_64",
			want:    []string{"amd.x86_64.2.0", "googlechrome.x86_64.1.0", "zlib.x86_64.1.2.13"},
		},
		{
			desc:    "match is case sensitive",
			entries: repo,
			filter:  "Chrome",
			want:    nil,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			orig := slices.Clone(tc.entries)
			got := matching(tc.entries, tc.filter)
			if !slices.Equal(got, tc.want) {
				t.Errorf("matching(%q, %q) = %q, want %q", tc.entries, tc.filter, got, tc.want)
			}
			if !slices.Equal(tc.entries, orig) {
				t.Errorf("matching(%q, %q) modified its input, was %q", tc.entries, tc.filter, orig)
			}
		})
	}
}
