/*
Copyright 2016 Google Inc. All Rights Reserved.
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

package remove

// The remove subcommand handles the uninstallation of a package.

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/google/googet/v2/cli"
	"github.com/google/googet/v2/client"
	"github.com/google/googet/v2/googetdb"
	"github.com/google/googet/v2/goolib"
	"github.com/google/googet/v2/remove"
	"github.com/google/googet/v2/settings"
	"github.com/google/logger"
	"github.com/google/subcommands"
)

func init() { subcommands.Register(&removeCmd{}, "package management") }

type removeCmd struct {
	dbOnly          bool
	dryRun          bool
	skipUninstaller bool
}

func (cmd *removeCmd) Name() string     { return "remove" }
func (cmd *removeCmd) Synopsis() string { return "uninstall a package" }
func (cmd *removeCmd) Usage() string {
	return fmt.Sprintf("%s remove [-dry_run] [-db_only | -skip_uninstaller] <name>...\n", os.Args[0])
}

func (cmd *removeCmd) SetFlags(f *flag.FlagSet) {
	f.BoolVar(&cmd.dbOnly, "db_only", false, "only make changes to DB, don't perform uninstall system actions")
	f.BoolVar(&cmd.dryRun, "dry_run", false, "show what would be removed but do not remove")
	f.BoolVar(&cmd.skipUninstaller, "skip_uninstaller", false, "remove installed files and the DB entry without running the package's uninstall command, so the package is not downloaded again; software the uninstall command would remove stays installed but untracked")
}

// mode returns the removal mode the flags select.
func (cmd *removeCmd) mode() (remove.Mode, error) {
	switch {
	case cmd.dbOnly && cmd.skipUninstaller:
		return 0, errors.New("-db_only and -skip_uninstaller can't be used together")
	case cmd.dbOnly:
		return remove.DBOnly, nil
	case cmd.skipUninstaller:
		return remove.SkipUninstaller, nil
	}
	return remove.RunUninstaller, nil
}

// unavailableHint returns advice for removing arg when err shows that an
// uninstall command needs a package that can't be downloaded, or "" if it
// doesn't. The package may be arg itself or one that depends on it. Only
// permanent failures, such as a package missing from the repo, match
// remove.ErrPackageUnavailable; a cancelled run or a network error doesn't.
func unavailableHint(arg string, err error) string {
	if !errors.Is(err, remove.ErrPackageUnavailable) {
		return ""
	}
	return fmt.Sprintf("To remove %s without running uninstall commands, run 'googet remove -skip_uninstaller %s'. Software that those commands would remove stays installed but is no longer tracked by googet. This also skips the uninstall commands of the packages that depend on it, which are removed with it.", arg, arg)
}

// AllowUnelevated reports whether this run may skip the admin check and the
// lock. Only a dry run may, because it only reads the database.
func (cmd *removeCmd) AllowUnelevated() bool { return cmd.dryRun }

var _ cli.AllowUnelevated = (*removeCmd)(nil)

func (cmd *removeCmd) Execute(ctx context.Context, flags *flag.FlagSet, _ ...interface{}) subcommands.ExitStatus {
	if cli.RefuseUnlessAllowed(ctx, cmd) {
		logger.Error("Removing packages requires administrator privileges; use -dry_run to preview the removal.")
		return subcommands.ExitFailure
	}
	mode, err := cmd.mode()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		flags.Usage()
		return subcommands.ExitUsageError
	}
	if flags.NArg() == 0 {
		fmt.Printf("%s\nUsage: %s\n", cmd.Synopsis(), cmd.Usage())
		return subcommands.ExitFailure
	}

	db, err := cli.OpenDB(ctx)
	if err != nil {
		logger.Error(err)
		return subcommands.ExitFailure
	}
	defer db.Close()
	downloader, err := cli.NewDownloader(ctx, settings.ProxyServer)
	if err != nil {
		logger.Error(err)
		return subcommands.ExitFailure
	}
	status := subcommands.ExitSuccess
	for _, arg := range flags.Args() {
		if goolib.Interrupted() != nil {
			return subcommands.ExitFailure
		}
		if err := cmd.removeOne(ctx, arg, mode, downloader, db); err != nil {
			logger.Errorf("error removing %v: %v", arg, err)
			if hint := unavailableHint(arg, err); hint != "" {
				fmt.Fprintln(os.Stderr, hint)
			}
			status = subcommands.ExitFailure
			continue
		}
		if !cmd.dryRun {
			logger.Infof("Removal of %q and dependent packages completed", arg)
			fmt.Printf("Removal of %s completed\n", arg)
		}
	}
	return status
}

func (cmd *removeCmd) removeOne(ctx context.Context, pkgName string, mode remove.Mode, downloader *client.Downloader, db *googetdb.GooDB) error {
	pi := goolib.PkgNameSplit(pkgName)
	ps, err := db.FetchPkg(pi)
	if err != nil {
		return err
	}
	if ps.PackageSpec == nil {
		logger.Errorf("Package %q not installed, cannot remove.", pkgName)
		return nil
	}
	pi = goolib.PackageInfo{Name: ps.PackageSpec.Name, Arch: ps.PackageSpec.Arch}
	deps, dl, err := remove.EnumerateDeps(pi, db)
	if err != nil {
		return err
	}

	if cmd.dryRun {
		fmt.Println("Dry run: The following packages would be removed:")
		for _, d := range dl {
			fmt.Println("  " + d)
		}
		fmt.Printf("Dry run: Would remove %s and all dependencies.\n", pi.Name)
		return nil
	}

	if settings.Confirm {
		var b bytes.Buffer
		fmt.Fprintln(&b, "The following packages will be removed:")
		for _, d := range dl {
			fmt.Fprintln(&b, "  "+d)
		}
		fmt.Fprintf(&b, "Do you wish to remove %s and all dependencies?", pi.Name)
		if !cli.Confirmation(b.String()) {
			fmt.Println("canceling removal...")
			return nil
		}
	}
	fmt.Printf("Removing %s and all dependencies...\n", pi.Name)
	return remove.All(ctx, pi, deps, mode, downloader, db)
}
