# GooGet

[![Go](https://github.com/google/googet/actions/workflows/go.yml/badge.svg)](https://github.com/google/googet/actions/workflows/go.yml)

GooGet (Googet's Obviously Only a Goofy Experimental Title) is a modular
package repository solution primarily designed for Windows.

GooGet is shipped with the official Google Cloud Platform Windows images and is
used to maintain the guest environment.

## Build

To build and package googet run

```
go run goopack/goopack.go googet.goospec
```

This will result in googet.exe and googet.x86_64.VERSION.goo which can be installed on a
machine with the `googet install` command (assuming googet is already
installed).

To install on a fresh machine copy both googet.exe and the googet package
over and run:

```
googet -root 'c:/ProgramData/GooGet' install googet.x86_64.VERSION.goo
```

To build the arm64 package, regenerate the licence notices for that
architecture first and pass `-var:arch=arm64` to goopack:

```
TARGET_GOARCH=arm64 ./update_third_party_licenses.sh
go run goopack/goopack.go -var:arch=arm64 googet.goospec
```

This replaces the committed amd64 notices in THIRD_PARTY_LICENSES; restore
them with `git checkout -- THIRD_PARTY_LICENSES && git clean -fd --
THIRD_PARTY_LICENSES` before building the x86_64 package, running `go test`
or committing.

## Release builds

The Release workflow (`.github/workflows/release.yml`) runs when a `v*` tag is
pushed, or when started by hand on the default branch, in which case it creates
the tag at the commit it ran on. The tag must be `v` followed by the version in
`googet.goospec` without the `@release` suffix (`v3.5.0` for `3.5.0@0`), and a
version with a pre-release suffix, such as `3.5.0-rc1`, is published as a
pre-release. For major version 2 and above, the module path in `go.mod` must end
with `/vN` matching the release major version, so tag a new major version only
after the module path has moved to it; otherwise the workflow stops before
building anything. The first `releaseNotes` entry in `googet.goospec` must start
with the version (`3.5.0 - ...`); it and the indented entries after it become
the release notes. After the tests pass on Linux and Windows and each package
has been installed on a fresh Windows x64 and ARM64 machine, it publishes:

*   `googet-VERSION-windows-x64.zip` and `googet-VERSION-windows-arm64.zip`:
    the portable googet.exe with its licence notices.
*   `googet.x86_64.VERSION@RELEASE.goo` and `googet.arm64.VERSION@RELEASE.goo`:
    the googet packages (googet calls the x64 architecture `x86_64`).
*   `SHA256SUMS`: SHA-256 checksums of the files above.

Each of these files also has a signed build provenance attestation, which shows
that it was built by the Release workflow of this repository and from which
commit. To check a downloaded file, use the GitHub CLI:

```
gh attestation verify googet-VERSION-windows-x64.zip -R google/googet
```

The release is created as a draft, its files are uploaded, and then it is
published. The workflow refuses to publish if the tag points to a different
commit, and it never replaces the files of a published release; to fix a
release, publish a new version.

## Conf file

GooGet has the ability to use a conf file to change a few of the default settings.
Place a file named googet.conf in the googet root, which by default is
`C:\ProgramData\GooGet` and configurable by the `-root` flag.


```
proxyserver: http://address_to_proxy:port
archs: [noarch, x86_64]
cachelife: 10m
stalltimeout: 5m
installtimeout: 4h
inactivitytimeout: 5m
inactivitymode: monitor
```

`stalltimeout` (a Go duration such as `5m` or `30s`, default `2m`; zero or
negative values keep the default) is how long googet waits for a server to
respond, or for more data during a download, before it treats the transfer as
stalled. Raise it if your proxy scans large files before responding.

`installtimeout` limits how long googet lets an installer, uninstaller or verify
command run before it and the processes it started are killed (default `4h`;
`0` or a negative value disables it, and an invalid value keeps the default);
goopack build steps always use the default.

On Windows the command runs in a job object, so killing googet also kills the
command and the processes it started. MSI and wusa work done by the Windows
Installer service or servicing runs outside the job and is not killed.
Processes started with `CREATE_BREAKAWAY_FROM_JOB` leave the job too, so
neither the timeout nor killing googet stops them. The first Ctrl-C or
Ctrl-Break while the command runs kills the job at once, and each later one
tries again: GUI installers get no console events, and console
ones get no grace period. googet then runs no further commands, finishes its
cleanup and exits with code `0xC000013A`, as Ctrl-C would have. Closing the
console, logging off or shutting down is not handled, since Windows ends googet
a few seconds later, too soon for a reliable cleanup. Ctrl-C while no command
runs still ends googet at once. If the job cannot be created, for example
because a parent job forbids it, only the command itself is killed and the
processes it started keep running.

On Unix the command runs in its own process group. SIGINT, SIGTERM, SIGHUP and
SIGQUIT sent to googet (for example by Ctrl-C) are forwarded to the group, and a
second one kills it. googet then runs no further commands, finishes its
cleanup and exits from the signal (for SIGQUIT the Go runtime instead dumps its
goroutines and exits with status 2). A SIGKILL to googet leaves the group
running. Since the group is not in the terminal's foreground, Ctrl-Z stops only
googet, and a command that reads from the terminal is stopped until the timeout
kills it. Descendants that call setsid or setpgid leave the group and escape.

On either system, a signal that arrives after the command itself has exited,
while googet still waits for output held open by a process it started, is not
passed on: those processes keep running and the command's result stands, but
googet runs no further commands.

On Windows only, `inactivitytimeout` limits how long such a command may go
without output or CPU time, I/O or new processes in its job (default `5m`,
minimum `1m`, `0` disables it); goopack build steps disable it. Since msiexec
and wusa hand their work to the Windows Installer service and servicing, their
processes count too: `msiexec.exe` directly in `System32` or `SysWOW64` (or
`SysArm32`), `TrustedInstaller.exe` directly in `servicing` and `TiWorker.exe`
one directory below `WinSxS`, all in the Windows directory. So do the
processes they start, such as custom actions and nested setups, whatever
install they work for, so an unrelated install can keep a stuck command alive.
A process with one of those names elsewhere is not treated as one of them. A
process started by one of them counts only while its chain of parents up to
that service process is still running. Work by descendants that break away from
the job or by other services, WMI or scheduled tasks does not count; a command
waiting for such work looks inactive, so `enforce` kills it while that work
carries on. `inactivitymode` is `monitor` (the default) to log a warning when
the command goes inactive and when it becomes active again, `enforce` to kill
the command, or `off`; the `inactivitymode` value is not case-sensitive.

Any standard Windows dialog (window class `#32770`, which some progress windows
also use) or owned window with a modal frame counts as a dialog. `enforce` does
not kill a command while it shows a dialog a user can answer, including on a
locked console or a disconnected RDP session; it logs the dialog and warns
about the inactivity instead. A command that shows a dialog nobody can answer,
as when googet runs as a service, is handled the same way as inactivity, even
if it uses CPU time, once for `inactivitytimeout` it writes no output, starts
no processes, sees no I/O or count change among those service processes, and
the dialog owner's own in-job process subtree does no meaningful I/O (I/O by a
waiting wrapper or sibling process in the job does not keep resetting the
dialog timer, nor does occasional tiny housekeeping I/O of at most a couple of
operations and 4 KiB per polling interval, every 10s by default). Dialog
warnings and errors include text from the dialog's `Static` child controls on a
best-effort basis. A dialog of the Windows Installer or servicing processes
themselves, or processes they started, is outside the job and not detected;
since their CPU time counts, it may only end at `installtimeout`. `monitor`
also logs when a dialog it warned about goes away or its owner subtree does I/O
again.

A parent process waiting for a child, such as a script blocked in
`Start-Process -Wait`, keeps the job's counters moving even while that child is
stuck. So `monitor` and `enforce` both log a warning, but never kill, when for
`inactivitytimeout` no process starts or exits, the command writes no output,
the Windows Installer and servicing processes are idle, and the only activity
in the job comes from processes with a live child in the job that each stay
within 100ms of CPU time, 200 I/O operations and 64 KiB per 10s. Any other
process counts as working on any CPU time or on more than a couple of I/O
operations or 4 KiB per 10s, and a `conhost.exe` child does not make its
parent a waiting parent. Ticks that show a dialog, or on which the processes
cannot all be read, do not count toward this, and a warning is followed by
another one when work resumes.

While the inactivity watch runs, googet also logs, every 15 minutes, how long
each command has run against `installtimeout` and whether it shows a dialog,
has had no activity, has had only waiting parent processes active, or is
active. The same line gives the number of processes running in its job and
the ones that did the most I/O since the last such line, with CPU time
breaking ties and the one that used the most CPU time always included. A
command that something outside googet kills, such as a supervisor with a
shorter limit than `installtimeout`, therefore still leaves a trace in the
log. When googet runs its first command, it logs the `installtimeout`,
`inactivitytimeout` and `inactivitymode` in effect and, where it detects
dialogs, whether a user can answer them.

## Repo file

GooGet has the ability to use a repo file to change some repo specific settings.
The file is named your-repo-name.repo by default. It can be used to set the
source URL and indicate that the client should pass authorization headers in 
requests to the source URL.

```
URL: https://foo.com/googet/bar
  useoauth: true
```

## Google Cloud Storage as a back-end

Googet supports using Google Cloud Storage as its server.

```
set GOOREPO=%TEMP%\googet-repo
set REPONAME=my_repo
mkdir %GOOREPO%\%REPONAME%
mkdir %GOOREPO%\packages
go run goopack/goopack.go googet.goospec
copy *.goo %GOOREPO%\packages
go run server\gooserve.go -root %GOOREPO% -save_index %GOOREPO%\%REPONAME%\index
gcloud storage buckets create --project my-project gs://my-googet-server
gcloud storage rsync --recursive %GOOREPO% gs://my-googet-server
googet addrepo gcs gs://my-googet-server

rem This command should print 'gcs: gs://my-googet-server'
googet listrepos

rem This command should list the googet package and any other packages in your repo
googet available -sources gs://my-googet-server/

```

Note that you must regenerate the index and re-upload it to your bucket each time
you add or change packges.
