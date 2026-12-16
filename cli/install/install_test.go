package install

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/google/googet/v3/cli"
	"github.com/google/googet/v3/client"
	"github.com/google/googet/v3/googetdb"
	"github.com/google/googet/v3/goolib"
	"github.com/google/googet/v3/install"
	"github.com/google/googet/v3/priority"
	"github.com/google/googet/v3/remove"
	"github.com/google/googet/v3/settings"
	"github.com/google/googet/v3/testutil"
	"github.com/google/logger"
	"github.com/google/subcommands"
)

// checkInstalled returns true if the test package identified by ps was
// installed, based on whether or not the package file was written.
func checkInstalled(t *testing.T, dir string, ps goolib.PkgSpec) bool {
	t.Helper()
	filename := filepath.Join(dir, ps.Name)
	b, err := os.ReadFile(filename)
	if err != nil {
		if os.IsNotExist(err) {
			return false
		}
		t.Fatalf("checkInstalled: error reading %q: %v", filename, err)
	}
	if got, want := string(b), ps.String(); got != want {
		t.Fatalf("checkInstalled: %q content got %v, want %v", filename, got, want)
	}
	return true
}

func TestInstall(t *testing.T) {
	logger.Init("GooGet", true, false, io.Discard)
	for _, tc := range []struct {
		desc            string             // description of test case
		args            []string           // args to install command
		state           client.GooGetState // initial DB package state
		packages        []goolib.PkgSpec   // which packages to provide in repo map
		shouldReinstall bool               // whether to reinstall
		wantInstalled   []string           // which packages were actually installed
		wantState       []string           // abbreviated final DB package state
	}{
		{
			desc: "single-install",
			args: []string{"A"},
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "C", Arch: "noarch", Version: "3"}},
			},
			packages:      []goolib.PkgSpec{{Name: "A", Arch: "noarch", Version: "1"}},
			wantInstalled: []string{"A.noarch.1"},
			wantState:     []string{"A.noarch.1", "C.noarch.3"},
		},
		{
			desc: "no-reinstall-when-already-installed",
			args: []string{"A", "B"},
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "A", Arch: "noarch", Version: "1"}},
			},
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1"},
				{Name: "B", Arch: "noarch", Version: "2"},
			},
			wantInstalled: []string{"B.noarch.2"},
			wantState:     []string{"A.noarch.1", "B.noarch.2"},
		},
		{
			desc: "force-reinstall-when-already-installed",
			args: []string{"A"},
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "A", Arch: "noarch", Version: "1"}},
			},
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1"},
			},
			shouldReinstall: true,
			wantInstalled:   []string{"A.noarch.1"},
			wantState:       []string{"A.noarch.1"},
		},
		{
			desc: "no-reinstall-when-not-installed",
			args: []string{"A"},
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "C", Arch: "noarch", Version: "3"}},
			},
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1"},
			},
			shouldReinstall: true,
			wantState:       []string{"C.noarch.3"},
		},
		{
			desc: "no-reinstall-deps-when-already-installed",
			args: []string{"A"},
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "B", Arch: "noarch", Version: "2"}},
				{PackageSpec: &goolib.PkgSpec{Name: "C", Arch: "noarch", Version: "3"}},
			},
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"B": "2"}},
				{Name: "B", Arch: "noarch", Version: "2"},
			},
			wantInstalled: []string{"A.noarch.1"},
			wantState:     []string{"A.noarch.1", "B.noarch.2", "C.noarch.3"},
		},
		{
			desc: "remove-replaced-package",
			args: []string{"B"},
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "A", Arch: "noarch", Version: "5"}},
			},
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "5"},
				{Name: "B", Arch: "noarch", Version: "2", Replaces: []string{"A.noarch.3"}},
			},
			wantInstalled: []string{"B.noarch.2"},
			wantState:     []string{"B.noarch.2"},
		},
		{
			desc: "remove-replaced-package-with-deps",
			args: []string{"B"},
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "A", Arch: "noarch", Version: "5"}},
				{PackageSpec: &goolib.PkgSpec{Name: "C", Arch: "noarch", Version: "3", PkgDependencies: map[string]string{"A": "5"}}},
			},
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "5"},
				{Name: "B", Arch: "noarch", Version: "2", Replaces: []string{"A.noarch.3"}},
				{Name: "C", Arch: "noarch", Version: "3", PkgDependencies: map[string]string{"A": "5"}},
			},
			wantInstalled: []string{"B.noarch.2"},
			wantState:     []string{"B.noarch.2"},
		},
		{
			desc: "install-dep-satisfied-by-provider",
			args: []string{"A"},
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1", PkgDependencies: map[string]string{"virt": "0.0.0"}},
				{Name: "B", Arch: "noarch", Version: "2", Provides: []string{"virt"}},
			},
			wantInstalled: []string{"A.noarch.1", "B.noarch.2"},
			wantState:     []string{"A.noarch.1", "B.noarch.2"},
		},
		{
			desc: "install-by-provided-name",
			args: []string{"virt"},
			packages: []goolib.PkgSpec{
				{Name: "B", Arch: "noarch", Version: "2", Provides: []string{"virt"}},
			},
			wantInstalled: []string{"B.noarch.2"},
			wantState:     []string{"B.noarch.2"},
		},
		{
			desc: "no-reinstall-by-provided-name-when-provider-installed",
			args: []string{"virt"},
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "B", Arch: "noarch", Version: "2", Provides: []string{"virt"}}},
			},
			packages: []goolib.PkgSpec{
				{Name: "B", Arch: "noarch", Version: "2", Provides: []string{"virt"}},
			},
			wantState: []string{"B.noarch.2"},
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			// Set up the installer.
			if err := settings.Initialize(t.TempDir(), false); err != nil {
				t.Fatalf("settings.Initialize: %v", err)
			}
			db, err := googetdb.NewDB(settings.DBFile())
			if err != nil {
				t.Fatalf("googetdb.NewDB: %v", err)
			}
			defer db.Close()
			downloader, err := client.NewDownloader("")
			if err != nil {
				t.Fatalf("NewDownloader: %v", err)
			}
			i := installer{
				db:              db,
				cache:           t.TempDir(),
				downloader:      downloader,
				shouldReinstall: tc.shouldReinstall,
			}
			// Set up the test server.
			gooDir, logDir := t.TempDir(), t.TempDir()
			srv := testutil.ServeGoo(t, gooDir)
			defer srv.Close()
			// Set up the test goo packages.
			var specs []goolib.RepoSpec
			stateMap := make(map[string]client.PackageState)
			for _, ps := range tc.state {
				stateMap[ps.PackageSpec.String()] = ps
			}
			for _, pkg := range tc.packages {
				rs := testutil.GenGoo(t, gooDir, logDir, pkg)
				specs = append(specs, rs)
				// If this package was also in the installed package state, then fill in
				// missing fields in the package state (for reinstalls).
				key := rs.PackageSpec.String()
				ps, ok := stateMap[key]
				if !ok {
					continue
				}
				ps.PackageSpec = rs.PackageSpec // fixes Files
				if ps.DownloadURL, err = url.JoinPath(srv.URL, "..", rs.Source); err != nil {
					t.Fatalf("url.JoinPath: %v", err)
				}
				ps.LocalPath = filepath.Join(i.cache, key+".goo")
				ps.Checksum = rs.Checksum
				stateMap[key] = ps
			}
			if err := db.WriteStateToDB(slices.Collect(maps.Values(stateMap))); err != nil {
				t.Fatalf("db.WriteStateToDB: %v", err)
			}
			// Initialize the installer's repo map.
			i.repoMap = client.RepoMap{srv.URL: client.Repo{Priority: priority.Default, Packages: specs}}
			// Install everything.
			archs := []string{"noarch"}
			for _, arg := range tc.args {
				if err := i.installFromRepo(context.Background(), arg, archs); err != nil {
					t.Fatalf("installFromRepo: %v", err)
				}
			}
			// Check that expected installs occurred.
			for _, pkg := range tc.packages {
				if got, want := checkInstalled(t, logDir, pkg), slices.Contains(tc.wantInstalled, pkg.String()); got != want {
					t.Fatalf("package %q installed got: %v, want: %v", pkg, got, want)
				}
			}
			// Check that database looks right.
			state, err := db.FetchPkgs("")
			if err != nil {
				t.Fatalf("db.FetchPkgs: %v", err)
			}
			var gotState []string
			for _, ps := range state {
				gotState = append(gotState, ps.PackageSpec.String())
			}
			if diff := cmp.Diff(tc.wantState, gotState, cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
				t.Fatalf("unexpected db state (-want +got):\n%v", diff)
			}
		})
	}
}

func captureStdout(f func()) string {
	oldStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	f()

	w.Close()
	os.Stdout = oldStdout
	var buf bytes.Buffer
	io.Copy(&buf, r)
	return buf.String()
}

func TestInstallDryRun(t *testing.T) {
	logger.Init("GooGet", true, false, io.Discard)
	ctx := context.Background()
	settings.Archs = []string{"noarch", "x86_64"}

	for _, tc := range []struct {
		desc     string
		args     []string
		state    client.GooGetState
		packages []goolib.PkgSpec
		wantStrs []string
		notStrs  []string
	}{
		{
			desc: "single package not installed",
			args: []string{"A"},
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1.0.0"},
			},
			wantStrs: []string{
				"The following packages will be installed:", // Changed
				"A.noarch.1.0.0",
				"Dry run: Would install A.noarch.1.0.0 and its dependencies if not already installed.",
			},
			notStrs: []string{"Installing ", "Note: selecting"},
		},
		{
			desc: "package already installed",
			args: []string{"A"},
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "A", Arch: "noarch", Version: "1.0.0"}},
			},
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1.0.0"},
			},
			wantStrs: []string{"A.noarch.1.0.0 or a newer version is already installed"},
			notStrs:  []string{"The following packages will be installed:"},
		},
		{
			desc: "package with dependencies",
			args: []string{"A"},
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1.0.0", PkgDependencies: map[string]string{"B": "2.0.0"}},
				{Name: "B", Arch: "noarch", Version: "2.0.0"},
			},
			wantStrs: []string{
				"The following packages will be installed:", // Changed
				"A.noarch.1.0.0",
				"B.noarch.2.0.0",
				"Dry run: Would install A.noarch.1.0.0 and its dependencies if not already installed.",
			},
		},
		{
			desc: "dependency satisfied by provider",
			args: []string{"A"},
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1.0.0", PkgDependencies: map[string]string{"virt": "0.0.0"}},
				{Name: "B", Arch: "noarch", Version: "2.0.0", Provides: []string{"virt"}},
			},
			wantStrs: []string{
				"The following packages will be installed:",
				"A.noarch.1.0.0",
				"B.noarch.2.0.0",
				"Dry run: Would install A.noarch.1.0.0 and its dependencies if not already installed.",
			},
		},
		{
			desc: "dependency satisfied by versioned provides",
			args: []string{"A"},
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1.0.0", PkgDependencies: map[string]string{"virt": "3.0.0"}},
				{Name: "B", Arch: "noarch", Version: "1.0.0", Provides: []string{"virt=5.0.0"}},
			},
			wantStrs: []string{
				"The following packages will be installed:",
				"A.noarch.1.0.0",
				"B.noarch.1.0.0",
				"Dry run: Would install A.noarch.1.0.0 and its dependencies if not already installed.",
			},
		},
		{
			desc: "provided name",
			args: []string{"virt"},
			packages: []goolib.PkgSpec{
				{Name: "B", Arch: "noarch", Version: "2.0.0", Provides: []string{"virt"}},
			},
			wantStrs: []string{
				"Note: selecting B.noarch.2.0.0, which provides virt",
				"The following packages will be installed:",
				"B.noarch.2.0.0",
				"Dry run: Would install B.noarch.2.0.0 and its dependencies if not already installed.",
			},
		},
		{
			desc: "provided name, provider already installed",
			args: []string{"virt"},
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "B", Arch: "noarch", Version: "2.0.0", Provides: []string{"virt"}}},
			},
			packages: []goolib.PkgSpec{
				{Name: "B", Arch: "noarch", Version: "2.0.0", Provides: []string{"virt"}},
			},
			wantStrs: []string{
				"Note: selecting B.noarch.2.0.0, which provides virt",
				"B.noarch.2.0.0 or a newer version is already installed",
			},
			notStrs: []string{"The following packages will be installed:"},
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			if err := settings.Initialize(t.TempDir(), false); err != nil {
				t.Fatalf("settings.Initialize: %v", err)
			}
			db, err := googetdb.NewDB(settings.DBFile())
			if err != nil {
				t.Fatalf("googetdb.NewDB: %v", err)
			}
			defer db.Close()
			if err := db.WriteStateToDB(tc.state); err != nil {
				t.Fatalf("Failed to write initial state to DB: %v", err)
			}
			// Read back the state to get the InstallDate values set by the DB.
			initialState, _ := db.FetchPkgs("")

			downloader, _ := client.NewDownloader("")
			i := &installer{
				db:         db,
				cache:      t.TempDir(),
				downloader: downloader,
				dryRun:     true,
			}

			gooDir, logDir := t.TempDir(), t.TempDir()
			srv := testutil.ServeGoo(t, gooDir)
			defer srv.Close()

			var specs []goolib.RepoSpec
			for _, pkg := range tc.packages {
				specs = append(specs, testutil.GenGoo(t, gooDir, logDir, pkg))
			}
			i.repoMap = client.RepoMap{srv.URL: client.Repo{Packages: specs}}

			cmd := installCmd{dryRun: true}
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			cmd.SetFlags(fs)
			fs.Parse(tc.args)

			output := captureStdout(func() {
				for _, arg := range tc.args {
					if err := i.installFromRepo(ctx, arg, []string{"noarch"}); err != nil {
						t.Errorf("installFromRepo(%q, dryRun: true) returned error: %v", arg, err)
					}
				}
			})

			for _, want := range tc.wantStrs {
				if !strings.Contains(output, want) {
					t.Errorf("Expected stdout to contain %q, got:\n%s", want, output)
				}
			}
			for _, not := range tc.notStrs {
				if strings.Contains(output, not) {
					t.Errorf("Expected stdout NOT to contain %q, got:\n%s", not, output)
				}
			}

			// Verify DB state hasn't changed
			finalState, err := db.FetchPkgs("")
			if err != nil {
				t.Errorf("db.FetchPkgs: %v", err)
			}
			ignoreInstallDate := cmpopts.IgnoreFields(client.PackageState{}, "InstallDate")
			if diff := cmp.Diff(finalState, initialState, cmpopts.EquateEmpty(), ignoreInstallDate); diff != "" {
				t.Errorf("DB state changed unexpectedly in dry_run (-got +want):\n%s", diff)
			}
		})
	}
}

// newTestInstaller sets up an isolated database, HTTP package server, cache,
// and install output directory for CLI install tests.
func newTestInstaller(t *testing.T, state client.GooGetState, packages []goolib.PkgSpec, dryRun, confirm bool) (*installer, string) {
	t.Helper()
	if err := settings.Initialize(t.TempDir(), false); err != nil {
		t.Fatalf("settings.Initialize: %v", err)
	}
	db, err := googetdb.NewDB(settings.DBFile())
	if err != nil {
		t.Fatalf("googetdb.NewDB: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if len(state) > 0 {
		if err := db.WriteStateToDB(state); err != nil {
			t.Fatalf("WriteStateToDB: %v", err)
		}
	}
	downloader, err := client.NewDownloader("")
	if err != nil {
		t.Fatalf("client.NewDownloader: %v", err)
	}
	gooDir, logDir, cacheDir := t.TempDir(), t.TempDir(), t.TempDir()
	srv := testutil.ServeGoo(t, gooDir)
	t.Cleanup(srv.Close)

	specs := make([]goolib.RepoSpec, 0, len(packages))
	for _, pkg := range packages {
		specs = append(specs, testutil.GenGoo(t, gooDir, logDir, pkg))
	}
	inst := &installer{
		db:         db,
		cache:      cacheDir,
		downloader: downloader,
		repoMap:    client.RepoMap{srv.URL: client.Repo{Priority: priority.Default, Packages: specs}},
		confirm:    confirm,
		dryRun:     dryRun,
	}
	return inst, logDir
}

// installedPackages returns sorted name.arch.version identifiers from db.
func installedPackages(t *testing.T, db *googetdb.GooDB) []string {
	t.Helper()
	state, err := db.FetchPkgs("")
	if err != nil {
		t.Fatalf("db.FetchPkgs: %v", err)
	}
	var got []string
	for _, ps := range state {
		got = append(got, ps.PackageSpec.String())
	}
	slices.Sort(got)
	return got
}

// TestInstallSatisfiedDepsAcrossModes verifies that already-satisfied
// dependencies and providers are omitted from enumerateDeps and installation
// across -dry_run, interactive confirmation prompts, and -noconfirm modes,
// even when absent from -sources or when newer versions exist in the repo.
func TestInstallSatisfiedDepsAcrossModes(t *testing.T) {
	logger.Init("GooGet", true, false, io.Discard)
	modes := []struct {
		name      string
		dryRun    bool
		confirm   bool
		stdin     string
		wantApply bool
		wantList  bool
		wantAsk   bool
	}{
		{name: "dry_run", dryRun: true, wantList: true},
		{name: "interactive_decline", confirm: true, stdin: "n\n", wantList: true, wantAsk: true},
		{name: "interactive_accept", confirm: true, stdin: "y\n", wantApply: true, wantList: true, wantAsk: true},
		{name: "noconfirm", wantApply: true},
	}
	cases := []struct {
		name           string
		state          client.GooGetState
		packages       []goolib.PkgSpec
		omittedOutput  []string
		wantNoOpState  []string
		wantApplyState []string
	}{
		{
			name: "direct_dep_absent_from_sources",
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "B", Arch: "noarch", Version: "1.0.0"}},
			},
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1.0.0", PkgDependencies: map[string]string{"B": "1.0.0"}},
			},
			omittedOutput:  []string{"B.noarch."},
			wantNoOpState:  []string{"B.noarch.1.0.0"},
			wantApplyState: []string{"A.noarch.1.0.0", "B.noarch.1.0.0"},
		},
		{
			name: "versioned_provider_absent_from_sources",
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "P", Arch: "noarch", Version: "1.0.0", Provides: []string{"virt=2.0.0"}}},
			},
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1.0.0", PkgDependencies: map[string]string{"virt": "1.5.0"}},
			},
			omittedOutput:  []string{"P.noarch.", "virt"},
			wantNoOpState:  []string{"P.noarch.1.0.0"},
			wantApplyState: []string{"A.noarch.1.0.0", "P.noarch.1.0.0"},
		},
		{
			name: "direct_dep_omits_newer_repo_version",
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "B", Arch: "noarch", Version: "1.0.0"}},
			},
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1.0.0", PkgDependencies: map[string]string{"B": "1.0.0"}},
				{Name: "B", Arch: "noarch", Version: "2.0.0"},
			},
			omittedOutput:  []string{"B.noarch.2.0.0", "B.noarch.1.0.0"},
			wantNoOpState:  []string{"B.noarch.1.0.0"},
			wantApplyState: []string{"A.noarch.1.0.0", "B.noarch.1.0.0"},
		},
		{
			name: "provider_omits_newer_repo_provider",
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "P", Arch: "noarch", Version: "1.0.0", Provides: []string{"virt=2.0.0"}}},
			},
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1.0.0", PkgDependencies: map[string]string{"virt": "1.5.0"}},
				{Name: "P2", Arch: "noarch", Version: "3.0.0", Provides: []string{"virt=3.0.0"}},
			},
			omittedOutput:  []string{"P2.noarch.", "P.noarch.", "virt"},
			wantNoOpState:  []string{"P.noarch.1.0.0"},
			wantApplyState: []string{"A.noarch.1.0.0", "P.noarch.1.0.0"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, m := range modes {
				t.Run(m.name, func(t *testing.T) {
					inst, logDir := newTestInstaller(t, tc.state, tc.packages, m.dryRun, m.confirm)
					var runErr error
					var out string
					run := func() {
						out = captureStdout(func() {
							runErr = inst.installFromRepo(t.Context(), "A", []string{"noarch"})
						})
					}
					if m.confirm {
						withStdin(t, m.stdin, run)
					} else {
						run()
					}
					if runErr != nil {
						t.Fatalf("installFromRepo(%q) unexpected error: %v", "A", runErr)
					}
					if m.wantList {
						const header = "The following packages will be installed:\n"
						_, listing, found := strings.Cut(out, header)
						var listed []string
						for _, line := range strings.Split(listing, "\n") {
							pkg, ok := strings.CutPrefix(line, "  ")
							if !ok {
								break
							}
							listed = append(listed, pkg)
						}
						if want := []string{"A.noarch.1.0.0"}; !found || !slices.Equal(listed, want) {
							t.Errorf("installFromRepo(%q) listed packages = %q (listing found: %t), want %q:\n%s", "A", listed, found, want, out)
						}
						for _, omit := range tc.omittedOutput {
							if strings.Contains(out, omit) {
								t.Errorf("installFromRepo(%q) stdout unexpectedly contained %q:\n%s", "A", omit, out)
							}
						}
					}
					const wantPrompt = "Do you wish to install A.noarch.1.0.0 and all dependencies?"
					if got := strings.Contains(out, wantPrompt); got != m.wantAsk {
						t.Errorf("installFromRepo(%q) stdout contained confirmation prompt = %t, want %t:\n%s", "A", got, m.wantAsk, out)
					}
					for _, pkg := range tc.packages {
						wantInstalled := m.wantApply && pkg.Name == "A"
						if got := checkInstalled(t, logDir, pkg); got != wantInstalled {
							t.Errorf("checkInstalled(%s) = %t, want %t", pkg, got, wantInstalled)
						}
					}
					wantState := tc.wantNoOpState
					if m.wantApply {
						wantState = tc.wantApplyState
					}
					if diff := cmp.Diff(wantState, installedPackages(t, inst.db)); diff != "" {
						t.Errorf("DB state after installFromRepo(%q) (-want +got):\n%s", "A", diff)
					}
				})
			}
		})
	}
}

// TestInstallPreflightFailsFastOnUnsatisfiedDeps verifies that installFromRepo
// rejects missing or below-minimum unsatisfied dependencies during preflight
// across -dry_run, interactive, and -noconfirm modes before downloading or
// installing any package.
func TestInstallPreflightFailsFastOnUnsatisfiedDeps(t *testing.T) {
	logger.Init("GooGet", true, false, io.Discard)
	modes := []struct {
		name    string
		dryRun  bool
		confirm bool
	}{
		{name: "dry_run", dryRun: true},
		{name: "interactive", confirm: true},
		{name: "noconfirm"},
	}
	cases := []struct {
		name      string
		state     client.GooGetState
		packages  []goolib.PkgSpec
		wantErr   string
		wantState []string
	}{
		{
			name: "missing_direct_dep",
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1.0.0", PkgDependencies: map[string]string{"B": "1.0.0"}},
			},
			wantErr: "cannot resolve dependency B version 1.0.0 or greater",
		},
		{
			name: "below_minimum_direct_dep_absent_from_sources",
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "B", Arch: "noarch", Version: "1.0.0"}},
			},
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1.0.0", PkgDependencies: map[string]string{"B": "2.0.0"}},
			},
			wantErr:   "cannot resolve dependency B version 2.0.0 or greater",
			wantState: []string{"B.noarch.1.0.0"},
		},
		{
			name: "below_minimum_provider_absent_from_sources",
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "P", Arch: "noarch", Version: "1.0.0", Provides: []string{"virt=1.0.0"}}},
			},
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1.0.0", PkgDependencies: map[string]string{"virt": "2.0.0"}},
			},
			wantErr:   "cannot resolve dependency virt version 2.0.0 or greater",
			wantState: []string{"P.noarch.1.0.0"},
		},
		{
			name: "missing_transitive_dep",
			packages: []goolib.PkgSpec{
				{Name: "A", Arch: "noarch", Version: "1.0.0", PkgDependencies: map[string]string{"B": "1.0.0"}},
				{Name: "B", Arch: "noarch", Version: "1.0.0", PkgDependencies: map[string]string{"C": "1.0.0"}},
			},
			wantErr: "cannot resolve dependency C version 1.0.0 or greater",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, m := range modes {
				t.Run(m.name, func(t *testing.T) {
					inst, logDir := newTestInstaller(t, tc.state, tc.packages, m.dryRun, m.confirm)
					var runErr error
					run := func() {
						captureStdout(func() {
							runErr = inst.installFromRepo(t.Context(), "A", []string{"noarch"})
						})
					}
					if m.confirm {
						withStdin(t, "y\n", run)
					} else {
						run()
					}
					if runErr == nil || !strings.Contains(runErr.Error(), tc.wantErr) {
						t.Fatalf("installFromRepo(%q) = %v, want error containing %q", "A", runErr, tc.wantErr)
					}
					entries, err := os.ReadDir(inst.cache)
					if err != nil {
						t.Fatalf("os.ReadDir(%q): %v", inst.cache, err)
					}
					if len(entries) != 0 {
						t.Errorf("os.ReadDir(%q) after failed installFromRepo(%q) returned %d entries, want 0", inst.cache, "A", len(entries))
					}
					for _, pkg := range tc.packages {
						if got := checkInstalled(t, logDir, pkg); got {
							t.Errorf("checkInstalled(%s) after failed installFromRepo(%q) = %t, want false", pkg, "A", got)
						}
					}
					if diff := cmp.Diff(tc.wantState, installedPackages(t, inst.db)); diff != "" {
						t.Errorf("DB state after failed installFromRepo(%q) (-want +got):\n%s", "A", diff)
					}
				})
			}
		})
	}
}

// newReinstallDB returns a database holding an installed package A and the
// bytes of its file after setup.
func newReinstallDB(t *testing.T) (*googetdb.GooDB, string, []byte) {
	t.Helper()
	dbFile := filepath.Join(t.TempDir(), "googet.db")
	db, err := googetdb.NewDB(dbFile)
	if err != nil {
		t.Fatalf("googetdb.NewDB: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	state := client.GooGetState{
		{PackageSpec: &goolib.PkgSpec{Name: "A", Arch: "noarch", Version: "1.0.0"}, InstallDate: 1700000000},
	}
	if err := db.WriteStateToDB(state); err != nil {
		t.Fatalf("WriteStateToDB: %v", err)
	}
	before, err := os.ReadFile(dbFile)
	if err != nil {
		t.Fatalf("reading %s: %v", dbFile, err)
	}
	return db, dbFile, before
}

// withStdin runs f with os.Stdin reading input.
func withStdin(t *testing.T, input string, f func()) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, input); err != nil {
		t.Fatalf("writing stdin: %v", err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = oldStdin }()
	f()
}

// TestInstallReinstallNoOpKeepsDB checks that an install -reinstall that
// doesn't reinstall, because it is declined or a dry run, leaves the database
// file unchanged.
func TestInstallReinstallNoOpKeepsDB(t *testing.T) {
	for _, tc := range []struct {
		desc    string
		confirm bool
		dryRun  bool
		stdin   string
		want    string
	}{
		{desc: "declined", confirm: true, stdin: "n\n", want: "Not reinstalling A"},
		{desc: "dry run", dryRun: true, want: "Dry run: Would reinstall A"},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			db, dbFile, before := newReinstallDB(t)
			i := &installer{
				db:              db,
				cache:           t.TempDir(),
				shouldReinstall: true,
				confirm:         tc.confirm,
				dryRun:          tc.dryRun,
			}
			var runErr error
			var output string
			withStdin(t, tc.stdin, func() {
				output = captureStdout(func() {
					runErr = i.installFromRepo(context.Background(), "A", []string{"noarch"})
				})
			})
			if runErr != nil {
				t.Fatalf("installFromRepo(A) = %v, want nil", runErr)
			}
			if !strings.Contains(output, tc.want) {
				t.Errorf("stdout = %q, want it to contain %q", output, tc.want)
			}

			// Comparing the file catches any write, including one that
			// rewrites a row with identical content.
			after, err := os.ReadFile(dbFile)
			if err != nil {
				t.Fatalf("reading %s: %v", dbFile, err)
			}
			if !bytes.Equal(before, after) {
				t.Error("the database file changed")
			}
		})
	}
}

// TestInstallConfirmedReinstallWritesDB checks that a confirmed install
// -reinstall that completes writes the database.
func TestInstallConfirmedReinstallWritesDB(t *testing.T) {
	if err := settings.Initialize(t.TempDir(), false); err != nil {
		t.Fatalf("settings.Initialize: %v", err)
	}
	dbFile := settings.DBFile()
	db, err := googetdb.NewDB(dbFile)
	if err != nil {
		t.Fatalf("googetdb.NewDB: %v", err)
	}
	defer db.Close()
	downloader, err := client.NewDownloader("")
	if err != nil {
		t.Fatalf("NewDownloader: %v", err)
	}
	i := &installer{
		db:              db,
		cache:           t.TempDir(),
		downloader:      downloader,
		shouldReinstall: true,
		confirm:         true,
	}
	gooDir, logDir := t.TempDir(), t.TempDir()
	srv := testutil.ServeGoo(t, gooDir)
	defer srv.Close()
	pkg := goolib.PkgSpec{Name: "A", Arch: "noarch", Version: "1"}
	rs := testutil.GenGoo(t, gooDir, logDir, pkg)
	ps := client.PackageState{PackageSpec: rs.PackageSpec, Checksum: rs.Checksum, InstallDate: 1700000000}
	if ps.DownloadURL, err = url.JoinPath(srv.URL, "..", rs.Source); err != nil {
		t.Fatalf("url.JoinPath: %v", err)
	}
	ps.LocalPath = filepath.Join(i.cache, rs.PackageSpec.String()+".goo")
	if err := db.WriteStateToDB(client.GooGetState{ps}); err != nil {
		t.Fatalf("db.WriteStateToDB: %v", err)
	}
	before, err := os.ReadFile(dbFile)
	if err != nil {
		t.Fatalf("reading %s: %v", dbFile, err)
	}
	i.repoMap = client.RepoMap{srv.URL: client.Repo{Priority: priority.Default, Packages: []goolib.RepoSpec{rs}}}

	var runErr error
	withStdin(t, "y\n", func() {
		captureStdout(func() {
			runErr = i.installFromRepo(context.Background(), "A", []string{"noarch"})
		})
	})
	if runErr != nil {
		t.Fatalf("installFromRepo(A) = %v, want nil", runErr)
	}
	if !checkInstalled(t, logDir, pkg) {
		t.Fatal("package A wasn't reinstalled")
	}
	// The rewritten row has the same content, but every write transaction
	// changes the database file.
	after, err := os.ReadFile(dbFile)
	if err != nil {
		t.Fatalf("reading %s: %v", dbFile, err)
	}
	if bytes.Equal(before, after) {
		t.Error("the database file is unchanged after a completed reinstall")
	}
}

func writeTestGoo(t *testing.T, dir string, ps goolib.PkgSpec, files map[string][]byte, modes map[string]int64) string {
	t.Helper()
	specJSON, err := json.Marshal(ps)
	if err != nil {
		t.Fatal(err)
	}
	gooPath := filepath.Join(dir, ps.String()+".goo")
	f, err := os.Create(gooPath)
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	for name, body := range files {
		mode := modes[name]
		if mode == 0 {
			mode = 0644
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.WriteHeader(&tar.Header{Name: ps.Name + ".pkgspec", Mode: 0644, Size: int64(len(specJSON))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(specJSON); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return gooPath
}

func TestInstallStopsOnInterrupt(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses Linux shell script and Unix signal forwarding")
	}
	const envKey = "GOOGET_CLI_INSTALL_INTERRUPT"
	if os.Getenv(envKey) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestInstallStopsOnInterrupt$")
		cmd.Env = append(os.Environ(), envKey+"=1", "GORACE=atexit_sleep_ms=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("subprocess failed: %v\n%s", err, out)
		}
		return
	}

	var logBuf bytes.Buffer
	logger.Init("GooGet", false, false, &logBuf)
	if err := settings.Initialize(t.TempDir(), false); err != nil {
		t.Fatalf("settings.Initialize: %v", err)
	}
	if err := os.MkdirAll(settings.CacheDir(), 0755); err != nil {
		t.Fatal(err)
	}
	gooDir, dstDir := t.TempDir(), t.TempDir()
	aGoo := writeTestGoo(t, gooDir,
		goolib.PkgSpec{Name: "A", Arch: "noarch", Version: "1.0.0", Install: goolib.ExecFile{Path: "install.sh"}},
		map[string][]byte{"install.sh": []byte("#!/bin/sh\nkill -TERM $PPID\nsleep 10\n")},
		map[string]int64{"install.sh": 0755},
	)
	bTarget := filepath.Join(dstDir, "bfile")
	bGoo := writeTestGoo(t, gooDir,
		goolib.PkgSpec{Name: "B", Arch: "noarch", Version: "1.0.0", Files: map[string]string{"bfile": bTarget}},
		map[string][]byte{"bfile": []byte("payload")},
		nil,
	)

	cmd := installCmd{}
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	cmd.SetFlags(fs)
	if err := fs.Parse([]string{aGoo, bGoo}); err != nil {
		t.Fatal(err)
	}
	if got := cmd.Execute(cli.WithPrivileged(t.Context()), fs); got != subcommands.ExitFailure {
		t.Errorf("Execute() = %v, want %v", got, subcommands.ExitFailure)
	}
	if strings.Contains(logBuf.String(), "B.noarch.1.0.0.goo") {
		t.Errorf("Execute() attempted second package after interrupt:\n%s", logBuf.String())
	}
	if _, err := os.Stat(filepath.Join(settings.CacheDir(), "B.noarch.1.0.0.goo")); !os.IsNotExist(err) {
		t.Errorf("second package cached after interrupt (stat err = %v)", err)
	}
	if _, err := os.Stat(bTarget); !os.IsNotExist(err) {
		t.Errorf("second package file %q created after interrupt (stat err = %v)", bTarget, err)
	}

	db, err := googetdb.NewDB(settings.DBFile())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if state, err := db.FetchPkgs(""); err != nil || len(state) != 0 {
		t.Errorf("FetchPkgs() = %v, %v, want empty state", state, err)
	}

	// Direct package-level calls must also fail fast without copying files,
	// downloading, or removing installed packages once goolib.Interrupted() is set.
	t.Run("FromDisk", func(t *testing.T) {
		diskCache := t.TempDir()
		if err := install.FromDisk(bGoo, diskCache, false, false, false, db); !errors.Is(err, goolib.ErrInterrupted) {
			t.Errorf("FromDisk() after interrupt = %v, want %v", err, goolib.ErrInterrupted)
		}
		if entries, err := os.ReadDir(diskCache); err != nil || len(entries) != 0 {
			t.Errorf("FromDisk() populated cache after interrupt: entries = %v, err = %v", entries, err)
		}
		if _, err := os.Stat(bTarget); !os.IsNotExist(err) {
			t.Errorf("FromDisk() copied %q after interrupt (stat err = %v)", bTarget, err)
		}
	})
	t.Run("FromRepo", func(t *testing.T) {
		rm := client.RepoMap{
			"http://127.0.0.1:0": client.Repo{
				Packages: []goolib.RepoSpec{{
					PackageSpec: &goolib.PkgSpec{Name: "C", Arch: "noarch", Version: "1.0.0"},
				}},
			},
		}
		if err := install.FromRepo(t.Context(), goolib.PackageInfo{Name: "C", Arch: "noarch", Ver: "1.0.0"}, "http://127.0.0.1:0", t.TempDir(), rm, []string{"noarch"}, false, false, nil, db); !errors.Is(err, goolib.ErrInterrupted) {
			t.Errorf("FromRepo() after interrupt = %v, want %v", err, goolib.ErrInterrupted)
		}
	})
	t.Run("Reinstall", func(t *testing.T) {
		reinstallState := client.PackageState{
			LocalPath:   filepath.Join(gooDir, "missing.goo"),
			DownloadURL: "http://127.0.0.1:0/B.goo",
			PackageSpec: &goolib.PkgSpec{Name: "B", Arch: "noarch", Version: "1.0.0"},
		}
		if err := install.Reinstall(t.Context(), reinstallState, true, false, nil, db); !errors.Is(err, goolib.ErrInterrupted) {
			t.Errorf("Reinstall() after interrupt = %v, want %v", err, goolib.ErrInterrupted)
		}
	})
	t.Run("RemoveAll", func(t *testing.T) {
		pFile := filepath.Join(dstDir, "pfile")
		if err := os.WriteFile(pFile, []byte("keep"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := db.AddPkg(client.PackageState{
			PackageSpec:    &goolib.PkgSpec{Name: "P", Arch: "noarch", Version: "1.0.0"},
			InstalledFiles: map[string]string{pFile: "sum"},
		}); err != nil {
			t.Fatal(err)
		}
		if err := remove.All(t.Context(), goolib.PackageInfo{Name: "P", Arch: "noarch"}, remove.DepMap{"P.noarch": nil}, remove.RunUninstaller, nil, db); !errors.Is(err, goolib.ErrInterrupted) {
			t.Errorf("remove.All() after interrupt = %v, want %v", err, goolib.ErrInterrupted)
		}
		if _, err := os.Stat(pFile); err != nil {
			t.Errorf("remove.All() removed %q after interrupt: %v", pFile, err)
		}
	})
}

func TestFromRepoStopsAfterWaitDelayInterrupt(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses Linux shell script and Unix signal forwarding")
	}
	const envKey = "GOOGET_FROMREPO_WAITDELAY_MODE"
	if mode := os.Getenv(envKey); mode != "" {
		logger.Init("GooGet", false, false, io.Discard)
		if err := settings.Initialize(t.TempDir(), false); err != nil {
			t.Fatalf("settings.Initialize: %v", err)
		}
		db, err := googetdb.NewDB(settings.DBFile())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		downloader, err := client.NewDownloader("")
		if err != nil {
			t.Fatal(err)
		}
		gooDir, cache := t.TempDir(), t.TempDir()
		srv := testutil.ServeGoo(t, gooDir)
		defer srv.Close()

		drainSig := []byte("#!/bin/sh\n(while kill -0 $$ 2>/dev/null; do sleep 0.01; done; kill -TERM $PPID; sleep 0.5) &\nexit 0\n")
		parentSpec := goolib.PkgSpec{Name: "Parent", Arch: "noarch", Version: "1.0.0"}
		var specs []goolib.RepoSpec

		switch mode {
		case "after-dep":
			depSpec := goolib.PkgSpec{Name: "Dep", Arch: "noarch", Version: "1.0.0", Install: goolib.ExecFile{Path: "install.sh"}}
			depGoo := writeTestGoo(t, gooDir, depSpec, map[string][]byte{"install.sh": drainSig}, map[string]int64{"install.sh": 0755})
			f, err := os.Open(depGoo)
			if err != nil {
				t.Fatal(err)
			}
			depSum := goolib.Checksum(f)
			f.Close()
			parentSpec.PkgDependencies = map[string]string{"Dep": "1.0.0"}
			specs = append(specs, goolib.RepoSpec{
				PackageSpec: &depSpec,
				Source:      filepath.Base(depGoo),
				Checksum:    depSum,
			})
			t.Cleanup(func() {
				if st, err := db.FetchPkg(goolib.PackageInfo{Name: "Dep", Arch: "noarch"}); err != nil || st.PackageSpec == nil {
					t.Errorf("Dep was not recorded before post-exit interrupt: state=%v, err=%v", st, err)
				}
			})
		case "during-replacements":
			rep1Spec := goolib.PkgSpec{Name: "Rep1", Arch: "noarch", Version: "1.0.0", Uninstall: goolib.ExecFile{Path: "uninstall.sh"}}
			rep1Goo := writeTestGoo(t, cache, rep1Spec, map[string][]byte{"uninstall.sh": drainSig}, map[string]int64{"uninstall.sh": 0755})
			rep2File := filepath.Join(t.TempDir(), "rep2file")
			if err := os.WriteFile(rep2File, []byte("keep"), 0644); err != nil {
				t.Fatal(err)
			}
			for _, st := range []client.PackageState{
				{LocalPath: rep1Goo, PackageSpec: &rep1Spec},
				{PackageSpec: &goolib.PkgSpec{Name: "Rep2", Arch: "noarch", Version: "1.0.0"}, InstalledFiles: map[string]string{rep2File: "sum"}},
			} {
				if err := db.AddPkg(st); err != nil {
					t.Fatal(err)
				}
			}
			parentSpec.Replaces = []string{"Rep1", "Rep2"}
			t.Cleanup(func() {
				if st, err := db.FetchPkg(goolib.PackageInfo{Name: "Rep1", Arch: "noarch"}); err != nil || st.PackageSpec != nil {
					t.Errorf("Rep1 was not removed before post-exit interrupt: state=%v, err=%v", st, err)
				}
				if _, err := os.Stat(rep2File); err != nil {
					t.Errorf("Rep2 file %q removed after interrupt: %v", rep2File, err)
				}
			})
		}

		parentGoo := writeTestGoo(t, gooDir, parentSpec, nil, nil)
		f, err := os.Open(parentGoo)
		if err != nil {
			t.Fatal(err)
		}
		parentSum := goolib.Checksum(f)
		f.Close()
		specs = append(specs, goolib.RepoSpec{
			PackageSpec: &parentSpec,
			Source:      filepath.Base(parentGoo),
			Checksum:    parentSum,
		})
		rm := client.RepoMap{srv.URL + "/repo": client.Repo{Packages: specs}}

		err = install.FromRepo(t.Context(), goolib.PackageInfo{Name: "Parent", Arch: "noarch", Ver: "1.0.0"}, srv.URL+"/repo", cache, rm, []string{"noarch"}, false, false, downloader, db)
		if !errors.Is(err, goolib.ErrInterrupted) {
			t.Errorf("FromRepo(Parent) = %v, want %v", err, goolib.ErrInterrupted)
		}
		if _, serr := os.Stat(filepath.Join(cache, filepath.Base(parentGoo))); !os.IsNotExist(serr) {
			t.Errorf("Parent package downloaded to cache after interrupt (stat err = %v)", serr)
		}
		return
	}

	for _, mode := range []string{"after-dep", "during-replacements"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestFromRepoStopsAfterWaitDelayInterrupt$")
			cmd.Env = append(os.Environ(), envKey+"="+mode, "GORACE=atexit_sleep_ms=0")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("subprocess (%s) failed: %v\n%s", mode, err, out)
			}
		})
	}
}

func TestReinstallWrapsTimeout(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses Linux shell script")
	}
	logger.Init("GooGet", false, false, io.Discard)
	if err := settings.Initialize(t.TempDir(), false); err != nil {
		t.Fatalf("settings.Initialize: %v", err)
	}
	orig := goolib.Timeout
	t.Cleanup(func() { goolib.Timeout = orig })
	goolib.Timeout = 100 * time.Millisecond

	db, err := googetdb.NewDB(settings.DBFile())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	ps := goolib.PkgSpec{Name: "H", Arch: "noarch", Version: "1.0.0", Install: goolib.ExecFile{Path: "install.sh"}}
	goo := writeTestGoo(t, t.TempDir(), ps,
		map[string][]byte{"install.sh": []byte("#!/bin/sh\nsleep 10\n")},
		map[string]int64{"install.sh": 0755},
	)
	err = install.Reinstall(t.Context(), client.PackageState{LocalPath: goo, PackageSpec: &ps}, false, false, nil, db)
	if !errors.Is(err, goolib.ErrTimeout) {
		t.Fatalf("Reinstall() error = %v, want it to wrap %v", err, goolib.ErrTimeout)
	}
}
