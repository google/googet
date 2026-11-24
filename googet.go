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

// The googet binary is the client for the GoGet packaging system, it performs the listing,
// getting, installing and removing functions on client machines.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/google/googet/v2/cli"
	"github.com/google/googet/v2/googetdb"
	"github.com/google/googet/v2/progress"
	"github.com/google/googet/v2/settings"
	"github.com/google/googet/v2/system"
	"github.com/google/logger"
	"github.com/google/subcommands"

	_ "github.com/google/googet/v2/cli/addrepo"
	_ "github.com/google/googet/v2/cli/available"
	_ "github.com/google/googet/v2/cli/check"
	_ "github.com/google/googet/v2/cli/clean"
	_ "github.com/google/googet/v2/cli/download"
	_ "github.com/google/googet/v2/cli/install"
	_ "github.com/google/googet/v2/cli/installed"
	_ "github.com/google/googet/v2/cli/latest"
	_ "github.com/google/googet/v2/cli/listrepos"
	_ "github.com/google/googet/v2/cli/remove"
	_ "github.com/google/googet/v2/cli/rmrepo"
	_ "github.com/google/googet/v2/cli/update"
	_ "github.com/google/googet/v2/cli/verify"
)

const (
	// envVar is the environment variable which stores the googet root directory.
	envVar = "GooGetRoot"
	// logSize is the max allowed size of the log file.
	logSize = 10 * 1024 * 1024
)

var (
	// version is the googet version, set via linkopts.
	version string
	// Optional function to handle flag parsing. If unset, we use flag.Parse.
	flagParse func()
	// isAdmin returns an error if the process lacks administrator rights. It
	// is a variable so that tests can replace it.
	isAdmin = system.IsAdmin
	// obtainLock takes the googet lock file. It is a variable so that tests
	// can replace it.
	obtainLock = system.ObtainLock
	// setDefaultOwner makes Administrators the owner of everything googet
	// creates from then on. It is a variable so that tests can replace it.
	setDefaultOwner = system.SetDefaultOwnerAdministrators
	// The other steps of run() are variables so that tests can record the
	// order in which run() calls them.
	prepareRoot    = system.PrepareRoot
	checkEntries   = system.CheckEntries
	loadConf       = settings.LoadConf
	rotateLogFile  = rotateLog
	createDB       = googetdb.CreateIfMissing
	mkdirAll       = os.MkdirAll
	executeCommand = func(ctx context.Context) int { return int(subcommands.DefaultCommander.Execute(ctx)) }
)

func rotateLog(logPath string, ls int64) error {
	fi, err := os.Stat(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if fi.Size() < ls {
		return nil
	}
	oldLog := logPath + ".old"
	if err := os.Rename(logPath, oldLog); err != nil {
		return fmt.Errorf("error moving log file: %v", err)
	}
	return nil
}

func main() {
	os.Exit(run(context.Background()))
}

func run(ctx context.Context) int {
	rootDir := flag.String("root", os.Getenv(envVar), "googet root directory; on Windows, it must be on a volume that supports file permissions, and no part of its path may be a junction or symbolic link")
	noConfirm := flag.Bool("noconfirm", false, "skip confirmation")
	verbose := flag.Bool("verbose", false, "print info level logs to stdout")
	systemLog := flag.Bool("system_log", true, "log to Linux Syslog or Windows Event Log")
	progressFlag := flag.Bool("progress", true, "show a download progress bar and install spinner when stderr is a terminal (never with -verbose); overrides progress in googet.conf")
	showVer := flag.Bool("version", false, "display GooGet version and exit")

	if flagParse != nil {
		flagParse()
	} else {
		flag.Parse()
	}

	if *showVer {
		fmt.Println("GooGet version:", version)
		return 0
	}

	cmdr := subcommands.DefaultCommander
	cmdr.Register(cmdr.FlagsCommand(), "")
	cmdr.Register(cmdr.CommandsCommand(), "")
	cmdr.Register(cmdr.HelpCommand(), "")
	cmdr.ImportantFlag("verbose")
	cmdr.ImportantFlag("noconfirm")
	cmdr.ImportantFlag("progress")

	// These commands may execute without a lock and before any initialization.
	cmdName := flag.Arg(0) // empty string if no args
	switch cmdName {
	case "", "help", "commands", "flags":
		return int(cmdr.Execute(ctx))
	}

	// Decide how to run before anything is touched. Usage-only runs only
	// print the usage or the error, so they need no root, admin check, lock
	// or log. They never go through cmdr.Execute, so they can't run a
	// command.
	class, cmd, argsErr := cli.Classify(cmdr, flag.Args())
	if class == cli.UsageOnly {
		return int(cli.ReportUsage(cmdr, cmd, flag.Args(), argsErr))
	}

	if *rootDir == "" {
		logger.Errorf("The environment variable %q is not defined and no '-root' flag passed", envVar)
		return 1
	}
	settings.SetRoot(*rootDir, !*noConfirm)

	initProgress := func() {
		progressSet := false
		flag.Visit(func(f *flag.Flag) {
			if f.Name == "progress" {
				progressSet = true
			}
		})
		progress.Init(wantProgress(settings.Progress, progressSet, *progressFlag, *verbose))
	}

	// Unelevated runs must not create anything under the root, so they run
	// only if the root and the database already exist. Otherwise they take
	// the privileged path below, which creates them after the admin check.
	// A LockFree command runs unelevated even in an elevated process. Any
	// other command runs unelevated only if the admin check fails, so an
	// elevated run keeps the lock, the log and the cache refresh.
	rootExists := isDir(*rootDir)
	dbFile := settings.DBFile()
	dbExists := rootExists && googetdb.Exists(dbFile)
	canUnelevated := class == cli.UnelevatedRun && dbExists
	_, lockFree := cmd.(cli.LockFree)
	runUnelevated := func() int {
		// An unelevated run reads googet.conf first, as before, and never
		// prepares or checks the root, takes the lock or writes anything. The
		// privileged path reads googet.conf only after it has checked the
		// files in the root.
		if err := loadConf(); err != nil {
			logger.Errorf("Unable to initialize settings: %v", err)
			return 1
		}
		// No lock, no googet.log and no system log, which on Windows would
		// register an event source under HKLM. Errors go to stderr; with
		// -verbose, info logs go to stdout. The context isn't marked
		// privileged, so the command refuses anything its AllowUnelevated
		// doesn't allow.
		logger.Init("GooGet", *verbose, false, io.Discard)
		defer logger.Close()
		initProgress()
		return executeCommand(ctx)
	}
	if canUnelevated && lockFree {
		return runUnelevated()
	}
	adminErr := isAdmin()
	if canUnelevated && adminErr != nil {
		return runUnelevated()
	}
	if err := adminErr; err != nil {
		if !rootExists {
			err = fmt.Errorf("%v; googet root %q doesn't exist, run googet elevated first", err, *rootDir)
		} else if !dbExists {
			err = fmt.Errorf("%v; googet database %q doesn't exist, run googet elevated first", err, dbFile)
		} else if class == cli.Privileged && dryRunAllowsUnelevated(cmdr, flag.Args()) {
			// The command never reaches its Execute, which would print the
			// same hint.
			err = fmt.Errorf("%v; use -dry_run to preview %s without administrator rights", err, cmdName)
		}
		logger.Errorf("Failed admin check: %v", err)
		return 1
	}
	var ownerWarning string
	var rootReport system.RootReport
	var lockReport, entryReport system.EntryReport
	reportsLogged := false
	logReports := func() {
		if reportsLogged {
			return
		}
		reportsLogged = true
		if rootReport.Changed() {
			logger.Warningf("Reset the permissions of the googet root %q: %s", *rootDir, rootReport.Summary())
		}
		if ownerWarning != "" {
			logger.Warning(ownerWarning)
		}
		for _, w := range rootReport.Warnings {
			logger.Warning(w)
		}
		checked := lockReport.Merge(entryReport)
		if checked.Changed() {
			logger.Warningf("Removed or renamed entries in the googet root %q that failed permission, link or ownership checks: %s", *rootDir, checked.Summary())
		}
		for _, f := range checked.Failures {
			logger.Error(f)
		}
	}
	// Flush partial repair and entry reports on any early-return error path
	// before logger.Init runs.
	defer logReports()

	// The root and entry checks only trust Administrators, SYSTEM and
	// TrustedInstaller as owners, so everything googet creates, including the
	// root, its files and the files of installers it runs, must be owned by
	// Administrators even where new objects default to the user's ownership.
	var err error
	ownerWarning, err = setDefaultOwner()
	if err != nil {
		logger.Errorf("Unable to set the default owner: %v", err)
		return 1
	}
	// The root is created only after the admin check, so an unelevated run
	// never creates it. system.IsAdmin always returns nil on Linux and macOS,
	// so there this holds only for the commands that skip the admin check
	// above. The root is created, or on Windows checked and repaired, before
	// loadConf so that googet.conf isn't read from an unchecked or
	// restricted-ACL root, and before the lock so that it gets its own mode
	// or ACL rather than the ones obtainLock gives the lock file's directory.
	rootReport, err = prepareRoot(*rootDir, rootSubdirs())
	if err != nil {
		logger.Errorf("Unable to prepare the googet root: %v", err)
		return 1
	}

	// The lock file, the logs and googet.conf are checked before the lock is
	// taken, because obtainLock reads the lock file, and lockfilemaxage from
	// googet.conf. If googet.conf isn't trusted, it has been renamed, so the
	// defaults apply, and the run fails once the failure is logged.
	lockReport, err = checkEntries(*rootDir, lockEntryRules(), rootReport)
	if err != nil {
		logger.Errorf("Unable to check the files in the googet root: %v", err)
		return 1
	}
	if !lockReport.Failed() {
		if err := loadConf(); err != nil {
			logger.Errorf("Unable to initialize settings: %v", err)
			return 1
		}
	}
	cleanup, err := obtainLock(settings.LockFile(), settings.LockFileMaxAge)
	if err != nil {
		logger.Errorf("Failed to obtain lock: %v", err)
		return 1
	}
	if cleanup != nil {
		defer cleanup()
	}
	ctx = cli.WithPrivileged(ctx)
	entryReport, err = checkEntries(*rootDir, entryRules(), rootReport)
	if err != nil {
		logger.Errorf("Unable to check the files in the googet root: %v", err)
		return 1
	}

	logFile := settings.LogFile()
	if err := rotateLogFile(logFile, logSize); err != nil {
		logger.Errorf("Failed to rotate log file %q: %v", logFile, err)
		return 1
	}
	lf, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0660)
	if err != nil {
		logger.Errorf("failed to open log file %q: %v", logFile, err)
		return 1
	}
	defer lf.Close()
	logger.Init("GooGet", *verbose, *systemLog, lf)
	defer logger.Close()
	// Log reports explicitly while lf and logger are still open; the earlier
	// defer would run after LIFO defer logger.Close() and miss googet.log.
	logReports()
	if lockReport.Failed() || entryReport.Failed() {
		return 1
	}

	initProgress()

	if err := createDB(dbFile); err != nil {
		logger.Errorf("Unable to create initial db file; if db is not created, run again as admin: %v", err)
		return 1
	}
	if err := mkdirAll(settings.CacheDir(), 0774); err != nil {
		logger.Errorf("Unable to create cache directory: %v", err)
		return 1
	}
	if err := mkdirAll(settings.RepoDir(), 0774); err != nil {
		logger.Errorf("Unable to create repo directory: %v", err)
		return 1
	}
	return executeCommand(ctx)
}

// rootSubdirs returns the names of the directories in the root that
// system.PrepareRoot checks.
func rootSubdirs() []string {
	return []string{"repos", "cache"}
}

// dryRunAllowsUnelevated reports whether the privileged command line args,
// the subcommand name and its arguments, would run unelevated with -dry_run
// added before its arguments. A command line that already runs unelevated
// (including --dry_run or -dry_run=true), is usage-only, or isn't allowed as
// a dry run (such as install -reinstall) gets false.
func dryRunAllowsUnelevated(cmdr *subcommands.Commander, args []string) bool {
	if len(args) == 0 {
		return false
	}
	if orig, _, _ := cli.Classify(cmdr, args); orig != cli.Privileged {
		return false
	}
	withDryRun := append([]string{args[0], "-dry_run"}, args[1:]...)
	class, _, _ := cli.Classify(cmdr, withDryRun)
	return class == cli.UnelevatedRun
}

// lockEntryRules are the rules for the files in the googet root that run()
// checks before it takes the lock.
func lockEntryRules() []system.EntryRule {
	log := filepath.Base(settings.LogFile())
	return []system.EntryRule{
		{Pattern: filepath.Base(settings.LockFile()), Action: system.EntryRemove},
		{Pattern: log, Action: system.EntryRemove},
		// rotateLog renames the log to googet.log.old.
		{Pattern: log + ".old*", Action: system.EntryRemove},
		{Pattern: filepath.Base(settings.ConfFile()), Action: system.EntryQuarantine},
	}
}

// entryRules are the rules for the other files in the googet root, which
// run() checks once it holds the lock.
func entryRules() []system.EntryRule {
	db := filepath.Base(settings.DBFile())
	state := filepath.Base(settings.StateFile())
	repos := filepath.Base(settings.RepoDir())
	var rules []system.EntryRule
	// SQLite replays its journal files, and googetdb.CreateIfMissing imports
	// googet.state (or falls back to googet.state.bak) into a new database,
	// so an administrator decides what to do with them.
	for _, name := range []string{db, db + "-journal", db + "-wal", db + "-shm", state, state + ".bak"} {
		rules = append(rules, system.EntryRule{Pattern: name, Action: system.EntryFail})
	}
	return append(rules,
		system.EntryRule{Dir: repos, Pattern: "*.repo", Action: system.EntryQuarantine},
		// googet only reads the *.repo files in repos.
		system.EntryRule{Dir: repos, Pattern: "*", Action: system.EntryRemoveLink},
		// googet downloads cached files again.
		system.EntryRule{Dir: filepath.Base(settings.CacheDir()), Pattern: "*", Action: system.EntryRemove},
	)
}

// isDir reports whether path exists and is a directory. Any error, including
// a permission error, counts as not existing.
func isDir(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

// wantProgress reports whether progress output should be rendered, given the
// progress setting from googet.conf, whether -progress was set explicitly and
// its value, and -verbose. Progress is still subject to the terminal checks in
// progress.Init. An explicit -progress, true or false, overrides the config;
// -verbose always disables progress because it interleaves INFO logs on
// stdout, which would corrupt a redrawn line.
func wantProgress(conf, flagSet, flagVal, verbose bool) bool {
	if verbose {
		return false
	}
	if flagSet {
		return flagVal
	}
	return conf
}
