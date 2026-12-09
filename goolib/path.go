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
	"path/filepath"
)

// JoinWithin joins name to dir like filepath.Join, and returns an error if the
// cleaned result is outside dir. It compares path components rather than
// string prefixes, so a sibling such as dir+"-evil" counts as outside. As with
// filepath.Join, an absolute name is resolved under dir rather than rejected,
// and the result is relative if dir is relative. On Windows, a name with a
// colon or a reserved device name such as NUL in any element is also
// rejected, because it doesn't name a file under dir. The check is lexical and
// does not follow symlinks.
func JoinWithin(dir, name string) (string, error) {
	if dir == "" {
		return "", errors.New("empty directory")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(absDir, filepath.Join(absDir, name))
	// filepath.IsLocal rejects a rel that starts with "..", plus the colons and
	// reserved names that Windows doesn't treat as file names.
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("path traversal: %q is not a path inside %q", name, dir)
	}
	// Join the checked relative path rather than name, so the result is the
	// path that was checked even for a drive-relative dir such as "C:".
	return filepath.Join(dir, rel), nil
}
