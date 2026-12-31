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
	"errors"
	"fmt"
	"strings"
)

const uninstallDisplayNamePrefix = "GooGet - "

var (
	errUninstallValueNotExist       = errors.New("value does not exist")
	errUninstallValueUnexpectedType = errors.New("unexpected registry value type")
)

// uninstallEntryAction is what addUninstallEntry or RemoveUninstallEntry
// should do with a Windows uninstall registry key.
type uninstallEntryAction int

const (
	// uninstallActionProceed writes the entry on add or deletes it on remove.
	uninstallActionProceed uninstallEntryAction = iota
	// uninstallActionKeep leaves an entry owned by another package intact.
	uninstallActionKeep
)

// uninstallEntryOwner extracts the exact package name from a GooGet uninstall
// DisplayName ("GooGet - <name>"). Matching is case-sensitive on both the
// prefix and the returned package name.
func uninstallEntryOwner(displayName string) (string, bool) {
	name, ok := strings.CutPrefix(displayName, uninstallDisplayNamePrefix)
	if !ok || strings.TrimSpace(name) == "" {
		return "", false
	}
	return name, true
}

// uninstallKeyAction decides whether addUninstallEntry or RemoveUninstallEntry
// for pkg should modify an existing uninstall registry key or leave it intact.
// When DisplayName names a different GooGet package (case-sensitively), it
// returns uninstallActionKeep with owner and an empty reason so case-colliding
// packages do not overwrite or delete each other's entry. Missing, non-string,
// foreign-format, or unreadable DisplayName values keep the existing behavior
// with a verb-neutral diagnostic reason.
func uninstallKeyAction(pkg, displayName string, readErr error) (action uninstallEntryAction, owner, reason string) {
	if readErr != nil {
		switch {
		case errors.Is(readErr, errUninstallValueNotExist):
			return uninstallActionProceed, "", "no DisplayName"
		case errors.Is(readErr, errUninstallValueUnexpectedType):
			return uninstallActionProceed, "", "non-string DisplayName"
		default:
			return uninstallActionProceed, "", fmt.Sprintf("could not read DisplayName (%v)", readErr)
		}
	}
	owner, ok := uninstallEntryOwner(displayName)
	if !ok {
		return uninstallActionProceed, "", fmt.Sprintf("unrecognized DisplayName %q", displayName)
	}
	if owner != pkg {
		return uninstallActionKeep, owner, ""
	}
	return uninstallActionProceed, owner, ""
}
