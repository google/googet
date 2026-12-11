package update

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/googet/v3/cli"
	"github.com/google/googet/v3/client"
	"github.com/google/googet/v3/googetdb"
	"github.com/google/googet/v3/goolib"
	"github.com/google/googet/v3/priority"
	"github.com/google/googet/v3/settings"
	"github.com/google/googet/v3/testutil"
	"github.com/google/logger"
	"github.com/google/subcommands"
)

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

func TestUpdates(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state client.GooGetState
		rm    client.RepoMap
		want  []goolib.PackageInfo
	}{
		{
			name: "upgrade to later version",
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "foo", Version: "1.0", Arch: "x86_32"}},
				{PackageSpec: &goolib.PkgSpec{Name: "bar", Version: "2.0", Arch: "x86_32"}},
			},
			rm: client.RepoMap{
				"stable": client.Repo{
					Priority: priority.Default,
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo", Version: "2.0", Arch: "x86_32"}},
						{PackageSpec: &goolib.PkgSpec{Name: "bar", Version: "2.0", Arch: "x86_32"}},
					},
				},
			},
			want: []goolib.PackageInfo{{Name: "foo", Arch: "x86_32", Ver: "2.0"}},
		},
		{
			name: "rollback to earlier version",
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "foo", Version: "2.0", Arch: "x86_32"}},
				{PackageSpec: &goolib.PkgSpec{Name: "bar", Version: "2.0", Arch: "x86_32"}},
			},
			rm: client.RepoMap{
				"stable": client.Repo{
					Priority: priority.Default,
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo", Version: "2.0", Arch: "x86_32"}},
						{PackageSpec: &goolib.PkgSpec{Name: "bar", Version: "2.0", Arch: "x86_32"}},
					},
				},
				"rollback": client.Repo{
					Priority: 1500,
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo", Version: "1.0", Arch: "x86_32"}},
					},
				},
			},
			want: []goolib.PackageInfo{{Name: "foo", Arch: "x86_32", Ver: "1.0"}},
		},
		{
			name: "no change if rollback version already installed",
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "foo", Version: "1.0", Arch: "x86_32"}},
			},
			rm: client.RepoMap{
				"stable": client.Repo{
					Priority: priority.Default,
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo", Version: "2.0", Arch: "x86_32"}},
						{PackageSpec: &goolib.PkgSpec{Name: "bar", Version: "2.0", Arch: "x86_32"}},
					},
				},
				"rollback": client.Repo{
					Priority: 1500,
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo", Version: "1.0", Arch: "x86_32"}},
					},
				},
			},
			want: nil,
		},
		{
			name: "no updates available",
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "foo", Version: "1.0", Arch: "x86_32"}},
			},
			rm: client.RepoMap{
				"stable": client.Repo{
					Priority: priority.Default,
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo", Version: "1.0", Arch: "x86_32"}},
					},
				},
			},
			want: nil,
		},
		{
			name: "update to renamed package using provides",
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "foo", Version: "1.0", Arch: "x86_32"}},
			},
			rm: client.RepoMap{
				"stable": client.Repo{
					Priority: priority.Default,
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{
							Name:     "bar",
							Version:  "1.1",
							Arch:     "x86_32",
							Provides: []string{"foo"},
						}},
					},
				},
			},
			want: []goolib.PackageInfo{{Name: "bar", Arch: "x86_32", Ver: "1.1"}},
		},
		{
			name: "no updates when renamed package is already installed at same version",
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "foo", Version: "1.0", Arch: "x86_32"}},
				{PackageSpec: &goolib.PkgSpec{Name: "bar", Version: "1.1", Arch: "x86_32"}},
			},
			rm: client.RepoMap{
				"stable": client.Repo{
					Priority: priority.Default,
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{
							Name:     "bar",
							Version:  "1.1",
							Arch:     "x86_32",
							Provides: []string{"foo"},
						}},
					},
				},
			},
			want: nil,
		},
		{
			name: "no updates when renamed package is already installed at higher version",
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "foo", Version: "1.0", Arch: "x86_32"}},
				{PackageSpec: &goolib.PkgSpec{Name: "bar", Version: "1.2", Arch: "x86_32"}},
			},
			rm: client.RepoMap{
				"stable": client.Repo{
					Priority: priority.Default,
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{
							Name:     "bar",
							Version:  "1.1",
							Arch:     "x86_32",
							Provides: []string{"foo"},
						}},
					},
				},
			},
			want: nil,
		},
		{
			name: "update is queued only once when renamed package is already installed at lower version",
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "foo", Version: "1.0", Arch: "x86_32"}},
				{PackageSpec: &goolib.PkgSpec{Name: "bar", Version: "1.0", Arch: "x86_32"}},
			},
			rm: client.RepoMap{
				"stable": client.Repo{
					Priority: priority.Default,
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{
							Name:     "bar",
							Version:  "1.1",
							Arch:     "x86_32",
							Provides: []string{"foo"},
						}},
					},
				},
			},
			want: []goolib.PackageInfo{{Name: "bar", Arch: "x86_32", Ver: "1.1"}},
		},
		{
			name: "no updates when renamed package is at a lower version",
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "foo", Version: "1.0", Arch: "x86_32"}},
			},
			rm: client.RepoMap{
				"stable": client.Repo{
					Priority: priority.Default,
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{
							Name:     "bar",
							Version:  "0.9",
							Arch:     "x86_32",
							Provides: []string{"foo"},
						}},
					},
				},
			},
			want: nil,
		},
		{
			name: "update to renamed package at lower version when priority is high enough",
			state: client.GooGetState{
				{PackageSpec: &goolib.PkgSpec{Name: "foo", Version: "1.0", Arch: "x86_32"}},
			},
			rm: client.RepoMap{
				"stable": client.Repo{
					Priority: priority.Canary,
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{
							Name:     "bar",
							Version:  "0.9",
							Arch:     "x86_32",
							Provides: []string{"foo"},
						}},
					},
				},
			},
			want: []goolib.PackageInfo{{Name: "bar", Arch: "x86_32", Ver: "0.9"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := settings.Initialize(t.TempDir(), false); err != nil {
				t.Fatalf("settings.Initialize: %v", err)
			}
			settings.Archs = []string{"x86_32", "noarch"}

			var pi []goolib.PackageInfo
			captureStdout(func() {
				pi = updates(tc.state, tc.rm)
			})

			if diff := cmp.Diff(pi, tc.want); diff != "" {
				t.Errorf("updates(%v, %v) got unexpected diff (-got +want):\n%v", tc.state, tc.rm, diff)
			}
		})
	}
}

// TestExecuteDependencyCycle checks that when one package's update depends
// on itself through a cycle, update reports the failure and still updates
// the other packages.
func TestExecuteDependencyCycle(t *testing.T) {
	logger.Init("GooGet", false, false, io.Discard)
	settings.Initialize(t.TempDir(), false)
	settings.Archs = []string{"noarch"}
	if err := os.MkdirAll(settings.CacheDir(), 0755); err != nil {
		t.Fatal(err)
	}
	gooDir, dst := t.TempDir(), t.TempDir()
	srv := testutil.ServeGoo(t, gooDir)
	t.Cleanup(srv.Close)
	var index []goolib.RepoSpec
	for _, ps := range []goolib.PkgSpec{
		{Name: "X", Arch: "noarch", Version: "2", PkgDependencies: map[string]string{"Y": "1"}},
		{Name: "Y", Arch: "noarch", Version: "2", PkgDependencies: map[string]string{"X": "2"}},
		{Name: "Z", Arch: "noarch", Version: "2"},
	} {
		index = append(index, testutil.GenGoo(t, gooDir, dst, ps))
	}
	b, err := json.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gooDir, "index"), b, 0644); err != nil {
		t.Fatal(err)
	}

	db, err := googetdb.NewDB(settings.DBFile())
	if err != nil {
		t.Fatalf("googetdb.NewDB: %v", err)
	}
	err = db.WriteStateToDB(client.GooGetState{
		{PackageSpec: &goolib.PkgSpec{Name: "X", Arch: "noarch", Version: "1"}},
		{PackageSpec: &goolib.PkgSpec{Name: "Z", Arch: "noarch", Version: "1"}},
	})
	db.Close()
	if err != nil {
		t.Fatalf("WriteStateToDB: %v", err)
	}

	cmd := updateCmd{}
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	cmd.SetFlags(fs)
	if err := fs.Parse([]string{"-sources", srv.URL}); err != nil {
		t.Fatal(err)
	}
	done := make(chan subcommands.ExitStatus, 1)
	go func() { done <- cmd.Execute(cli.WithPrivileged(t.Context()), fs) }()
	select {
	case got := <-done:
		if got != subcommands.ExitFailure {
			t.Errorf("Execute() = %v, want %v", got, subcommands.ExitFailure)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Execute() didn't return")
	}

	db, err = googetdb.NewDB(settings.DBFile())
	if err != nil {
		t.Fatalf("googetdb.NewDB: %v", err)
	}
	defer db.Close()
	state, err := db.FetchPkgs("")
	if err != nil {
		t.Fatalf("FetchPkgs: %v", err)
	}
	var got []string
	for _, ps := range state {
		got = append(got, ps.PackageSpec.String())
	}
	slices.Sort(got)
	if diff := cmp.Diff([]string{"X.noarch.1", "Z.noarch.2"}, got); diff != "" {
		t.Errorf("installed packages (-want +got):\n%s", diff)
	}
}
