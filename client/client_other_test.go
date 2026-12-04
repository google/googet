//go:build !windows && !linux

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

package client

import "testing"

// assertNoOpenHandle has no portable way to list open files here, so it only
// logs that the check was skipped.
func assertNoOpenHandle(t *testing.T, name string) {
	t.Helper()
	t.Logf("no open-handle check for %q on this platform", name)
}
