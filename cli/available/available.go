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

package available

// The available subcommand searches the repo for packages using the filter provided. The default
// filter is an empty string and will return all packages.

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/google/googet/v3/cli"
	"github.com/google/googet/v3/client"
	"github.com/google/googet/v3/goolib"
	"github.com/google/googet/v3/repo"
	"github.com/google/googet/v3/settings"
	"github.com/google/logger"
	"github.com/google/subcommands"
)

func init() { subcommands.Register(&availableCmd{}, "package query") }

type availableCmd struct {
	info    bool
	sources string
}

func (*availableCmd) Name() string     { return "available" }
func (*availableCmd) Synopsis() string { return "list available packages" }
func (*availableCmd) Usage() string {
	return fmt.Sprintf(`%s available [-sources repo1,repo2...] [-info] [<filter>]:
	List available packages whose name.arch.version contains a filter string,
	if no filter string is provided all available packages will be listed.
	available also runs without administrator privileges. An unelevated
	run never updates the repo index cache, so a stale index is fetched
	again on every unelevated run until an elevated run refreshes the cache.
`, filepath.Base(os.Args[0]))
}

func (cmd *availableCmd) SetFlags(f *flag.FlagSet) {
	f.BoolVar(&cmd.info, "info", false, "display package info")
	f.StringVar(&cmd.sources, "sources", "", "comma separated list of sources, setting this overrides local .repo files")
}

// AllowUnelevated reports that available may always run without the admin
// check and the lock: it only reads repo files and the repo index cache, and
// the Downloader from cli.NewDownloader doesn't write the cache unelevated.
func (*availableCmd) AllowUnelevated() bool { return true }

var _ cli.AllowUnelevated = (*availableCmd)(nil)

func (cmd *availableCmd) Execute(ctx context.Context, f *flag.FlagSet, _ ...interface{}) subcommands.ExitStatus {
	if cli.RefuseUnlessAllowed(ctx, cmd) {
		logger.Error("Listing available packages requires administrator privileges.")
		return subcommands.ExitFailure
	}
	exitCode := subcommands.ExitFailure

	var filter string
	switch f.NArg() {
	case 0:
		filter = ""
	case 1:
		filter = f.Arg(0)
	default:
		fmt.Fprintln(os.Stderr, "Excessive arguments")
		f.Usage()
		return subcommands.ExitUsageError
	}

	repos, err := repo.BuildSources(cmd.sources)
	if err != nil {
		logger.Errorf("Failed to initialize repos: %v", err)
		return subcommands.ExitFailure
	}
	if repos == nil {
		logger.Error("No repos defined, create a .repo file or pass using the -sources flag.")
		return subcommands.ExitFailure
	}

	downloader, err := cli.NewDownloader(ctx, settings.ProxyServer)
	if err != nil {
		logger.Errorf("Failed to initialize downloader: %v", err)
		return subcommands.ExitFailure
	}

	m := make(map[string][]string)
	rm := downloader.AvailableVersions(ctx, repos, settings.CacheDir(), settings.CacheLife)
	for u, r := range rm {
		for _, p := range r.Packages {
			m[u] = append(m[u], p.PackageSpec.Name+"."+p.PackageSpec.Arch+"."+p.PackageSpec.Version)
		}
	}

	for u, pl := range m {
		logger.Infof("Searching %q for packages matching filter %q.", u, filter)
		matches := matching(pl, filter)
		if len(matches) == 0 {
			continue
		}
		exitCode = subcommands.ExitSuccess
		if !cmd.info {
			fmt.Println(u)
		}
		for _, p := range matches {
			pi := goolib.PkgNameSplit(p)
			if cmd.info {
				findAndPrintPackageInfo(pi, rm)
				continue
			}
			fmt.Println(" ", pi.Name+"."+pi.Arch+" "+pi.Ver)
		}
	}

	if exitCode != subcommands.ExitSuccess {
		fmt.Fprintf(os.Stderr, "No package matching filter %q available in any repo.\n", filter)
	}
	return exitCode
}

// matching returns the entries that contain filter anywhere, not only as a
// prefix, as a new sorted slice. It doesn't modify entries.
func matching(entries []string, filter string) []string {
	var out []string
	for _, e := range entries {
		if strings.Contains(e, filter) {
			out = append(out, e)
		}
	}
	sort.Strings(out)
	return out
}

// findAndPrintPackageInfo finds the repo and PkgSpec matching the given package
// info and then prints out their details.
func findAndPrintPackageInfo(pi goolib.PackageInfo, rm client.RepoMap) {
	for u, r := range rm {
		for _, p := range r.Packages {
			if p.PackageSpec.Name == pi.Name && p.PackageSpec.Arch == pi.Arch && p.PackageSpec.Version == pi.Ver {
				fmt.Println()
				p.PackageSpec.PrettyPrint(os.Stdout, u)
				return
			}
		}
	}
}
