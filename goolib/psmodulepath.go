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

import "strings"

const modulePathVar = "PSModulePath"

// sanitizePowerShellEnv returns a copy of base with PSModulePath set to the
// normalized machine registry value, or nil when machine defines no path.
func sanitizePowerShellEnv(base []string, machine string) []string {
	normalized := normalizePSModulePath(machine)
	if normalized == "" {
		return nil
	}
	return replaceEnvEntry(base, modulePathVar, normalized)
}

// normalizePSModulePath cleans a semicolon-delimited module path by trimming
// whitespace, omitting empty segments, and removing case-insensitive
// duplicates while preserving order.
func normalizePSModulePath(raw string) string {
	var parts []string
	seen := make(map[string]bool)
	for _, seg := range strings.Split(raw, ";") {
		trimmed := strings.TrimSpace(seg)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		if seen[lower] {
			continue
		}
		seen[lower] = true
		parts = append(parts, trimmed)
	}
	return strings.Join(parts, ";")
}

// replaceEnvEntry returns a copy of base with key set to value, matching key
// case-insensitively. Duplicate case variants of key are dropped; if key is
// absent, the entry is appended.
func replaceEnvEntry(base []string, key, value string) []string {
	out := make([]string, 0, len(base)+1)
	entry := key + "=" + value
	replaced := false
	for _, item := range base {
		k, _, ok := strings.Cut(item, "=")
		if ok && strings.EqualFold(k, key) {
			if !replaced {
				out = append(out, entry)
				replaced = true
			}
			continue
		}
		out = append(out, item)
	}
	if !replaced {
		out = append(out, entry)
	}
	return out
}
