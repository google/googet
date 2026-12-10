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

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// canonicalRootACEs are the access control entries install.ps1 sets on the
// GooGet root.
var canonicalRootACEs = []string{
	"(A;OICI;FA;;;BA)",
	"(A;OICI;FA;;;SY)",
	"(A;OICI;0x1200a9;;;BU)",
}

// Language modes that the install.ps1 tests run PowerShell in.
const (
	constrainedLanguage = "ConstrainedLanguage"
	fullLanguage        = "FullLanguage"
)

// languageModeMarker starts the line on which a runner prints the language
// mode of its session after the code under test returns.
const languageModeMarker = "LANGUAGE MODE AFTER: "

// psHost is a PowerShell executable.
type psHost struct {
	// name is WindowsPowerShell or PowerShell7.
	name string
	// exe is the path of the executable, or empty if it was not found.
	exe string
}

// powerShell7Name is the name of the PowerShell 7 host.
const powerShell7Name = "PowerShell7"

// powerShellHosts returns Windows PowerShell and PowerShell 7 on Windows, and
// PowerShell 7 elsewhere.
var powerShellHosts = sync.OnceValue(func() []psHost {
	candidates := []psHost{{name: powerShell7Name, exe: "pwsh"}}
	if runtime.GOOS == "windows" {
		candidates = []psHost{{name: "WindowsPowerShell", exe: "powershell.exe"}, {name: powerShell7Name, exe: "pwsh.exe"}}
	}
	var hosts []psHost
	for _, h := range candidates {
		exe, err := exec.LookPath(h.exe)
		if err != nil {
			exe = ""
		}
		hosts = append(hosts, psHost{name: h.name, exe: exe})
	}
	return hosts
})

// powerShell7 returns the PowerShell 7 host of powerShellHosts.
func powerShell7(t *testing.T) psHost {
	t.Helper()
	i := slices.IndexFunc(powerShellHosts(), func(h psHost) bool { return h.name == powerShell7Name })
	if i < 0 {
		t.Fatalf("powerShellHosts has no %s", powerShell7Name)
	}
	return powerShellHosts()[i]
}

// requireHost skips the test if h was not found, except on GitHub Actions,
// where both hosts are installed and a skip would hide a failure.
func requireHost(t *testing.T, h psHost) {
	t.Helper()
	if h.exe != "" {
		return
	}
	if os.Getenv("GITHUB_ACTIONS") != "" {
		t.Fatalf("%s not found on GitHub Actions", h.name)
	}
	t.Skipf("%s not found", h.name)
}

// psQuote formats s as a PowerShell single-quoted string literal.
func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func installScriptPath(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs("install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(powerShellHosts(), enforcesConstrainedLanguage) {
		return p
	}
	// Under an application control policy, the language mode a script runs
	// in depends on where it is. Run a copy from the test's temporary
	// directory, where the canaries of requireConstrainedLanguage and
	// requireFullLanguage run, so that they show the mode install.ps1 runs
	// in.
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "install.ps1")
	if err := os.WriteFile(dst, b, 0644); err != nil {
		t.Fatal(err)
	}
	return dst
}

// hostCommandModes caches hostCommandMode for each PowerShell executable.
var hostCommandModes sync.Map

// hostCommandMode returns the language mode that a -Command session of h
// starts in, or an empty string if it can't be determined. Tests replace it.
var hostCommandMode = func(h psHost) string {
	if h.exe == "" {
		return ""
	}
	if mode, ok := hostCommandModes.Load(h.exe); ok {
		return mode.(string)
	}
	out, _ := exec.Command(h.exe, "-ExecutionPolicy", "Bypass", "-NonInteractive", "-NoProfile", "-Command",
		"Write-Output ('"+languageModeMarker+"' + $ExecutionContext.SessionState.LanguageMode)").CombinedOutput()
	_, mode := splitLanguageMode(string(out))
	stored, _ := hostCommandModes.LoadOrStore(h.exe, mode)
	return stored.(string)
}

// enforcesConstrainedLanguage reports whether -Command sessions of h start in
// ConstrainedLanguage, as they do on a machine whose application control
// policy enforces it. There, the language mode can't be changed from inside
// the session, and FullLanguage can't be reached with -Command.
func enforcesConstrainedLanguage(h psHost) bool {
	return hostCommandMode(h) == constrainedLanguage
}

// skipUnderEnforcedPolicy skips the test because of reason, which applies
// only on machines whose policy enforces ConstrainedLanguage. It fails
// instead on GitHub Actions, whose runners have no such policy, so a skip
// there would hide a failure.
func skipUnderEnforcedPolicy(t *testing.T, h psHost, reason string) {
	t.Helper()
	if os.Getenv("GITHUB_ACTIONS") != "" {
		t.Fatalf("%s enforces ConstrainedLanguage on GitHub Actions: %s", h.name, reason)
	}
	t.Skipf("%s: this machine's policy enforces ConstrainedLanguage for -Command: %s", h.name, reason)
}

// Reasons that requireFullLanguage skips a FullLanguage runner.
const (
	fullLanguageCommandReason = "FullLanguage -Command runners can't run"
	fullLanguageFileReason    = "-File scripts in the test's temporary directory, where install.ps1 is copied, don't run in FullLanguage"
)

// fileCanaryResult is the outcome of running canaryScript with -File.
type fileCanaryResult struct {
	// problem describes why the canary didn't complete, or is empty if it
	// did, which shows that -File scripts where it is run in FullLanguage.
	problem string
	// blocked reports whether the canary failed the way it does in
	// ConstrainedLanguage, rather than in some other way, such as the host
	// not starting.
	blocked bool
}

// fileCanaryResults caches fileCanary for each PowerShell executable.
var fileCanaryResults sync.Map

// fileCanary runs canaryScript with -File from dir in h. The result is cached
// for each host, as every dir is a test's temporary directory. Tests replace
// it.
var fileCanary = func(h psHost, dir string) fileCanaryResult {
	if c, ok := fileCanaryResults.Load(h.exe); ok {
		return c.(fileCanaryResult)
	}
	var c fileCanaryResult
	if script, err := writeCanary(dir); err != nil {
		c.problem = err.Error()
	} else {
		out, err := exec.Command(h.exe, fileArgs(script, nil)...).CombinedOutput()
		c = classifyFileCanary(h, string(out), err)
	}
	stored, _ := fileCanaryResults.LoadOrStore(h.exe, c)
	return stored.(fileCanaryResult)
}

// classifyFileCanary returns the result of a -File canary run in h that
// printed out and returned err. The canary is blocked if it failed the way it
// does in ConstrainedLanguage, and broken if it failed any other way.
func classifyFileCanary(h psHost, out string, err error) fileCanaryResult {
	completed := strings.Contains(out, canaryCompleted)
	if err == nil && completed {
		return fileCanaryResult{}
	}
	return fileCanaryResult{
		problem: fmt.Sprintf("-File canary failed in %s: error %v\n%s", h.name, err, out),
		blocked: strings.Contains(out, constrainedLanguageSignature) && !completed,
	}
}

// requireFullLanguage skips the test if r is a FullLanguage runner that can't
// run in FullLanguage on a machine that enforces ConstrainedLanguage for
// -Command. A -Command runner never can there. A -File runner can only if
// -File scripts in a test's temporary directory, where installScriptPath
// copies install.ps1, run in FullLanguage. It fails the test if the -File
// canary fails other than the way it does in ConstrainedLanguage.
func requireFullLanguage(t *testing.T, r scriptRunner) {
	t.Helper()
	if r.mode != fullLanguage || !enforcesConstrainedLanguage(r.host) {
		return
	}
	if !r.file {
		skipUnderEnforcedPolicy(t, r.host, fullLanguageCommandReason)
	}
	c := fileCanary(r.host, t.TempDir())
	if c.problem == "" {
		return
	}
	if c.blocked {
		skipUnderEnforcedPolicy(t, r.host, fullLanguageFileReason+": "+c.problem)
	}
	t.Fatalf("precondition: %s", c.problem)
}

// runnerKind is a language mode and a way to start scripts.
type runnerKind struct {
	mode string
	// file starts scripts with -File. Only FullLanguage uses it: a language
	// mode set in a session does not apply to -File, so ConstrainedLanguage
	// runners always use -Command.
	file bool
}

var (
	constrainedCommand = runnerKind{mode: constrainedLanguage}
	fullCommand        = runnerKind{mode: fullLanguage}
	fullFile           = runnerKind{mode: fullLanguage, file: true}
)

// constrainedKinds run the full scenario tables.
var constrainedKinds = []runnerKind{constrainedCommand}

func (k runnerKind) String() string {
	if k.file {
		return k.mode + "File"
	}
	return k.mode
}

// scriptRunner runs PowerShell code in one host and language mode.
type scriptRunner struct {
	host psHost
	runnerKind
}

// commandArgs returns the host arguments that run body. They match those of
// goolib.Exec (-ExecutionPolicy Bypass -NonInteractive -NoProfile -Command),
// except that the command first sets the language mode and, after body,
// prints the language mode and exits with $LASTEXITCODE.
func (r scriptRunner) commandArgs(body string) []string {
	var statements []string
	// Setting the language mode fails in a session that already starts in
	// ConstrainedLanguage, as it does under an enforcing policy.
	if r.mode == constrainedLanguage && !enforcesConstrainedLanguage(r.host) {
		statements = append(statements, "$ExecutionContext.SessionState.LanguageMode = 'ConstrainedLanguage'")
	}
	statements = append(statements,
		"$global:LASTEXITCODE = 0",
		body,
		"$runnerExitCode = $LASTEXITCODE",
		"Write-Output ('"+languageModeMarker+"' + $ExecutionContext.SessionState.LanguageMode)",
		"exit $runnerExitCode",
	)
	return []string{"-ExecutionPolicy", "Bypass", "-NonInteractive", "-NoProfile", "-Command", strings.Join(statements, "; ")}
}

// runRaw runs body with env added to the environment and returns its
// combined output.
func (r scriptRunner) runRaw(env []string, body string) (string, error) {
	cmd := exec.Command(r.host.exe, r.commandArgs(body)...)
	if len(env) != 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// splitLanguageMode removes the language mode line from out and returns the
// rest of out and the language mode, or an empty mode if there is no such
// line.
func splitLanguageMode(out string) (string, string) {
	lines := strings.Split(out, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if mode, ok := strings.CutPrefix(strings.TrimSpace(lines[i]), languageModeMarker); ok {
			return strings.Join(append(lines[:i:i], lines[i+1:]...), "\n"), mode
		}
	}
	return out, ""
}

// run runs body with env added to the environment and returns its output
// without the language mode line. It fails the test unless the session was
// still in r.mode after body.
func (r scriptRunner) run(t *testing.T, env []string, body string) (string, error) {
	t.Helper()
	if r.file {
		t.Fatal("run needs a -Command runner")
	}
	rawOut, err := r.runRaw(env, body)
	out, mode := splitLanguageMode(rawOut)
	if mode != r.mode {
		t.Fatalf("%s: language mode after the command = %q, want %q (error %v)\n%s", r.host.name, mode, r.mode, err, rawOut)
	}
	return out, err
}

// psParameterName matches the PowerShell parameter names that tests pass to
// scripts.
var psParameterName = regexp.MustCompile(`^-[A-Za-z]+$`)

// psInvocation returns a PowerShell statement that runs script with args.
// Parameter names are passed as is and all other arguments as literals.
func psInvocation(script string, args []string) string {
	words := []string{"&", psQuote(script)}
	for _, a := range args {
		if psParameterName.MatchString(a) {
			words = append(words, a)
		} else {
			words = append(words, psQuote(a))
		}
	}
	return strings.Join(words, " ")
}

// fileArgs returns the host arguments that run script with args through
// -File.
func fileArgs(script string, args []string) []string {
	return append([]string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", script}, args...)
}

// invoke runs script with args, with env added to the environment, and
// returns its combined output.
func (r scriptRunner) invoke(t *testing.T, env []string, script string, args ...string) (string, error) {
	t.Helper()
	if !r.file {
		return r.run(t, env, psInvocation(script, args))
	}
	cmd := exec.Command(r.host.exe, fileArgs(script, args)...)
	if len(env) != 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// canaryCompleted is the last line canaryScript prints.
const canaryCompleted = "CANARY COMPLETED"

// canaryScript fails only in ConstrainedLanguage, where calling a method of a
// .NET type other than a core type is not allowed.
const canaryScript = "$ErrorActionPreference = 'Stop'\r\n" +
	"$null = [System.IO.Path]::GetFullPath('.')\r\n" +
	"Write-Output '" + canaryCompleted + "'\r\n"

// constrainedLanguageSignature is part of the error that canaryScript fails
// with in ConstrainedLanguage.
const constrainedLanguageSignature = "core types"

// writeCanary writes canaryScript to dir and returns its path.
func writeCanary(dir string) (string, error) {
	script := filepath.Join(dir, "canary.ps1")
	return script, os.WriteFile(script, []byte(canaryScript), 0644)
}

// tempDirFullLanguageReason is why ConstrainedLanguage tests skip where
// scripts in the test's temporary directory run in FullLanguage although the
// host enforces ConstrainedLanguage for -Command.
const tempDirFullLanguageReason = "scripts in the test's temporary directory run in FullLanguage, so these tests can't run install.ps1 in ConstrainedLanguage"

// canaryResult is the outcome of running canaryScript in a runner.
type canaryResult struct {
	// problem describes how the outcome differs from the runner's language
	// mode, or is empty if it matches.
	problem string
	// completed reports whether the canary completed in any run, which it
	// does only in FullLanguage.
	completed bool
}

// ranInFullLanguageUnderPolicy reports whether c, the result of running the
// canary in r, shows that the canary ran in FullLanguage although r is a
// ConstrainedLanguage runner whose host enforces ConstrainedLanguage for
// -Command. There, a script's language mode depends on where the script is,
// not on the runner. It is false for FullLanguage runners.
func (c canaryResult) ranInFullLanguageUnderPolicy(r scriptRunner) bool {
	return r.mode == constrainedLanguage && c.problem != "" && c.completed && enforcesConstrainedLanguage(r.host)
}

// runCanary runs canaryScript from dir in r, both as a script and
// dot-sourced, and reports whether the outcome matches r.mode. Tests replace
// it.
var runCanary = func(r scriptRunner, dir string) canaryResult {
	script, err := writeCanary(dir)
	if err != nil {
		return canaryResult{problem: err.Error()}
	}
	var c canaryResult
	for _, operator := range []string{"&", "."} {
		out, err := r.runRaw(nil, operator+" "+psQuote(script))
		completed := strings.Contains(out, canaryCompleted)
		c.completed = c.completed || completed
		switch r.mode {
		case constrainedLanguage:
			if err == nil || completed || !strings.Contains(out, constrainedLanguageSignature) {
				c.problem = fmt.Sprintf("canary (%s) ran in %s %s: error %v\n%s", operator, r.host.name, r, err, out)
				return c
			}
		case fullLanguage:
			if _, mode := splitLanguageMode(out); err != nil || !completed || mode != fullLanguage {
				c.problem = fmt.Sprintf("canary (%s) failed in %s %s: error %v\n%s", operator, r.host.name, r, err, out)
				return c
			}
		}
	}
	return c
}

// canaryResults caches runCanary for each host and language mode.
var canaryResults sync.Map

// requireConstrainedLanguage fails the test unless a script that calls a .NET
// method fails when r runs it, which shows that scripts r runs really run in
// ConstrainedLanguage. It skips instead, through skipUnderEnforcedPolicy, if
// the host enforces ConstrainedLanguage for -Command but the script runs in
// FullLanguage.
func requireConstrainedLanguage(t *testing.T, r scriptRunner) {
	t.Helper()
	key := r.host.exe + "|" + r.String()
	v, ok := canaryResults.Load(key)
	if !ok {
		v, _ = canaryResults.LoadOrStore(key, runCanary(r, t.TempDir()))
	}
	c := v.(canaryResult)
	if c.problem == "" {
		return
	}
	if c.ranInFullLanguageUnderPolicy(r) {
		skipUnderEnforcedPolicy(t, r.host, tempDirFullLanguageReason)
	}
	t.Fatalf("precondition: %s", c.problem)
}

// forEachRunner runs fn in a <host>/<kind> subtest for each PowerShell host
// and each of kinds.
func forEachRunner(t *testing.T, kinds []runnerKind, fn func(*testing.T, scriptRunner)) {
	t.Helper()
	for _, h := range powerShellHosts() {
		t.Run(h.name, func(t *testing.T) {
			for _, k := range kinds {
				t.Run(k.String(), func(t *testing.T) {
					requireHost(t, h)
					r := scriptRunner{host: h, runnerKind: k}
					requireFullLanguage(t, r)
					if r.mode == constrainedLanguage {
						requireConstrainedLanguage(t, r)
					}
					fn(t, r)
				})
			}
		})
	}
}

// evalEach dot-sources install.ps1 in r without running its main block, runs
// any setup statements, evaluates each PowerShell expression in exprs and
// returns its value as a string, or "ERROR: " followed by the message of the
// exception it throws.
func evalEach(t *testing.T, r scriptRunner, setup, exprs []string) []string {
	t.Helper()
	statements := append([]string{". " + psQuote(installScriptPath(t))}, setup...)
	for i, e := range exprs {
		statements = append(statements, fmt.Sprintf(
			"try { $result = %s; Write-Output ('RESULT %d:' + $result) } catch { Write-Output ('RESULT %d:ERROR: ' + $_.Exception.Message) }", e, i, i))
	}
	out, err := r.run(t, nil, strings.Join(statements, "; "))
	if err != nil {
		t.Fatalf("evaluating install.ps1 functions: %v\n%s", err, out)
	}
	results := make([]string, len(exprs))
	found := make([]bool, len(exprs))
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), "RESULT ")
		if !ok {
			continue
		}
		index, value, ok := strings.Cut(rest, ":")
		i, err := strconv.Atoi(index)
		if !ok || err != nil || i < 0 || i >= len(exprs) || found[i] {
			t.Fatalf("unexpected result line %q in:\n%s", line, out)
		}
		results[i], found[i] = value, true
	}
	for i, ok := range found {
		if !ok {
			t.Fatalf("no result for %s in:\n%s", exprs[i], out)
		}
	}
	return results
}

func TestInstallScriptConstrainedLanguageCanary(t *testing.T) {
	for _, h := range powerShellHosts() {
		t.Run(h.name, func(t *testing.T) {
			requireHost(t, h)
			for _, k := range []runnerKind{constrainedCommand, fullCommand} {
				t.Run(k.String(), func(t *testing.T) {
					r := scriptRunner{host: h, runnerKind: k}
					requireFullLanguage(t, r)
					c := runCanary(r, t.TempDir())
					if c.ranInFullLanguageUnderPolicy(r) {
						skipUnderEnforcedPolicy(t, h, tempDirFullLanguageReason)
					}
					if c.problem != "" {
						t.Error(c.problem)
					}
				})
			}
		})
	}
}

// languageGuardScript parses the script at $Path and prints a line starting
// with VIOLATION for each construct that ConstrainedLanguage blocks or that
// the guard cannot prove safe, so that branches no test reaches are covered
// too. It needs FullLanguage. Every method call is reported because the type
// of the object is not known statically.
const languageGuardScript = `param([string]$Path)
$ErrorActionPreference = 'Stop'
$tokens = $null
$errors = $null
$ast = [System.Management.Automation.Language.Parser]::ParseFile($Path, [ref]$tokens, [ref]$errors)
foreach ($e in $errors) {
  Write-Output ('VIOLATION line ' + $e.Extent.StartLineNumber + ': parse error: ' + $e.Message)
}
# string, string[] and switch type parameters; int converts file attributes.
$allowedTypes = @('string', 'string[]', 'switch', 'int')
$blockedCommands = @('New-Object', 'Add-Type', 'Invoke-Expression', 'iex')
foreach ($node in $ast.FindAll({ $true }, $true)) {
  $where = 'VIOLATION line ' + $node.Extent.StartLineNumber + ': '
  if ($node -is [System.Management.Automation.Language.CommandAst]) {
    $name = $node.GetCommandName()
    if ($name -and ($blockedCommands -contains $name)) {
      Write-Output ($where + 'command ' + $name)
    }
  } elseif ($node -is [System.Management.Automation.Language.InvokeMemberExpressionAst]) {
    Write-Output ($where + 'method call ' + $node.Extent.Text)
  } elseif (($node -is [System.Management.Automation.Language.MemberExpressionAst]) -and $node.Static) {
    Write-Output ($where + 'static member ' + $node.Extent.Text)
  } elseif (($node -is [System.Management.Automation.Language.TypeExpressionAst]) -or
      ($node -is [System.Management.Automation.Language.TypeConstraintAst])) {
    if ($allowedTypes -notcontains $node.TypeName.FullName) {
      Write-Output ($where + 'type ' + $node.TypeName.FullName)
    }
  } elseif ($node -is [System.Management.Automation.Language.TypeDefinitionAst]) {
    Write-Output ($where + 'type definition ' + $node.Name)
  }
}
Write-Output 'GUARD COMPLETED'
`

// guardViolations runs guardScript on targetScript in r and returns the
// VIOLATION lines it reports.
func guardViolations(t *testing.T, r scriptRunner, label, guardScript, targetScript string) []string {
	t.Helper()
	guard := filepath.Join(t.TempDir(), "guard.ps1")
	if err := os.WriteFile(guard, []byte(guardScript), 0644); err != nil {
		t.Fatalf("writing %s script: %v", label, err)
	}
	out, err := r.invoke(t, nil, guard, "-Path", targetScript)
	if err != nil || !strings.Contains(out, "GUARD COMPLETED") {
		t.Fatalf("%s on %s failed: %v\n%s", label, targetScript, err, out)
	}
	var violations []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "VIOLATION") {
			violations = append(violations, line)
		}
	}
	return violations
}

// languageGuardViolations runs languageGuardScript on script in r and returns
// the violations it reports.
func languageGuardViolations(t *testing.T, r scriptRunner, script string) []string {
	t.Helper()
	return guardViolations(t, r, "language guard", languageGuardScript, script)
}

func TestInstallScriptLanguageGuard(t *testing.T) {
	forEachRunner(t, []runnerKind{fullCommand}, func(t *testing.T, r scriptRunner) {
		script := installScriptPath(t)
		if violations := languageGuardViolations(t, r, script); len(violations) != 0 {
			t.Errorf("install.ps1 uses constructs that ConstrainedLanguage may block:\n%s", strings.Join(violations, "\n"))
		}

		// Each mutant appends a function with one blocked construct to
		// install.ps1. The guard is static, so the function is never called.
		original, err := os.ReadFile(script)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range []struct{ name, construct string }{
			{name: "StaticMethod", construct: "$null = [System.IO.Path]::GetFullPath('.')"},
			{name: "NewObject", construct: "$null = New-Object -TypeName System.Object"},
			{name: "Console", construct: "[Console]::Error.WriteLine('x')"},
			{name: "MethodOnAcl", construct: "$null = (Get-Acl -LiteralPath '.').GetSecurityDescriptorSddlForm('All')"},
		} {
			t.Run(m.name, func(t *testing.T) {
				mutant := filepath.Join(t.TempDir(), "install.ps1")
				src := string(original) + "\r\nfunction Invoke-GuardMutant {\r\n  " + m.construct + "\r\n}\r\n"
				if err := os.WriteFile(mutant, []byte(src), 0644); err != nil {
					t.Fatal(err)
				}
				if violations := languageGuardViolations(t, r, mutant); len(violations) == 0 {
					t.Errorf("language guard found nothing in a function with %q", m.construct)
				}
			})
		}
	})
}

// importModuleGuardScript checks that every Import-Module call in $Path loads
// its module from a $PSHOME-rooted Join-Path expression rather than a bare
// module name, so a PSModulePath inherited from another PowerShell version
// cannot select an incompatible copy of the module.
const importModuleGuardScript = `param([string]$Path)
$ErrorActionPreference = 'Stop'
$tokens = $null
$errors = $null
$ast = [System.Management.Automation.Language.Parser]::ParseFile($Path, [ref]$tokens, [ref]$errors)
foreach ($e in $errors) {
  Write-Output ('VIOLATION line ' + $e.Extent.StartLineNumber + ': parse error: ' + $e.Message)
}
$commands = @($ast.FindAll({ param($n) $n -is [System.Management.Automation.Language.CommandAst] }, $true))
foreach ($cmd in $commands) {
  $name = $cmd.GetCommandName()
  if ($name -and ($name -match '^(?:Microsoft\.PowerShell\.Core\\)?(?:Import-Module|ipmo)$')) {
    $text = $cmd.Extent.Text
    if (($text -notmatch '\$PSHOME') -or ($text -notmatch 'Join-Path') -or ($text -notmatch "'Modules'")) {
      Write-Output ('VIOLATION line ' + $cmd.Extent.StartLineNumber + ': Import-Module must use a $PSHOME Modules Join-Path: ' + $text)
    }
  }
}
Write-Output 'GUARD COMPLETED'
`

func importModuleGuardViolations(t *testing.T, r scriptRunner, script string) []string {
	t.Helper()
	return guardViolations(t, r, "import-module guard", importModuleGuardScript, script)
}

func TestInstallScriptImportModuleGuard(t *testing.T) {
	forEachRunner(t, []runnerKind{fullCommand}, func(t *testing.T, r scriptRunner) {
		script := installScriptPath(t)
		if violations := importModuleGuardViolations(t, r, script); len(violations) != 0 {
			t.Errorf("install.ps1 has Import-Module calls without a $PSHOME-rooted path:\n%s", strings.Join(violations, "\n"))
		}
		original, err := os.ReadFile(script)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range []struct{ name, stmt string }{
			{name: "BarePositional", stmt: "Import-Module CimCmdlets"},
			{name: "BareNamed", stmt: "Import-Module -Name 'CimCmdlets'"},
			{name: "AliasIpmo", stmt: "ipmo CimCmdlets"},
			{name: "ModuleQualified", stmt: `Microsoft.PowerShell.Core\Import-Module CimCmdlets`},
		} {
			t.Run(m.name, func(t *testing.T) {
				mutant := filepath.Join(t.TempDir(), "install.ps1")
				src := string(original) + "\r\nfunction Invoke-ImportMutant {\r\n  " + m.stmt + "\r\n}\r\n"
				if err := os.WriteFile(mutant, []byte(src), 0644); err != nil {
					t.Fatal(err)
				}
				if violations := importModuleGuardViolations(t, r, mutant); len(violations) == 0 {
					t.Errorf("importModuleGuardViolations(%q) = [], want non-empty violations", m.stmt)
				}
			})
		}
	})
}

// denyGuardScript parses the script at $Path and prints a line starting with
// VIOLATION for each way in which the repair of the root breaks these rules:
//
//   - No string is /T, so that no icacls.exe call changes a whole tree.
//   - Every icacls.exe invocation passes /L, so that links are never followed.
//   - Exactly one string is /deny. The statement that holds it is the first
//     statement of the body of a try statement, which is the last statement
//     of its block, sets $succeeded only in its last statement,
//     $succeeded = $true, and has a finally block that calls
//     Remove-GooGetRootDeny and no catch clause.
//
// It then prints POINT and the offset of each statement in that body, where
// the Windows tests inject failures. It needs FullLanguage.
const denyGuardScript = `param([string]$Path)
$ErrorActionPreference = 'Stop'
$tokens = $null
$errors = $null
$ast = [System.Management.Automation.Language.Parser]::ParseFile($Path, [ref]$tokens, [ref]$errors)
foreach ($e in $errors) {
  Write-Output ('VIOLATION line ' + $e.Extent.StartLineNumber + ': parse error: ' + $e.Message)
}
$strings = @($ast.FindAll({ param($n)
  ($n -is [System.Management.Automation.Language.StringConstantExpressionAst]) -or
  ($n -is [System.Management.Automation.Language.ExpandableStringExpressionAst]) }, $true))
foreach ($s in $strings) {
  if ($s.Value -match '^/t$') {
    Write-Output ('VIOLATION line ' + $s.Extent.StartLineNumber + ': icacls option ' + $s.Value)
  }
}
$commands = @($ast.FindAll({ param($n) $n -is [System.Management.Automation.Language.CommandAst] }, $true))
foreach ($cmd in $commands) {
  $first = $cmd.CommandElements[0]
  $isIcacls = (($first -is [System.Management.Automation.Language.VariableExpressionAst]) -and ($first.VariablePath.UserPath -eq 'icacls')) -or
      (($null -ne $cmd.GetCommandName()) -and ($cmd.GetCommandName() -match '(^|\\)icacls(\.exe)?$'))
  if (-not $isIcacls) {
    continue
  }
  $hasLink = $false
  foreach ($el in $cmd.CommandElements) {
    if ((($el -is [System.Management.Automation.Language.StringConstantExpressionAst]) -or
        ($el -is [System.Management.Automation.Language.ExpandableStringExpressionAst])) -and
        ($el.Value -match '^/l$')) {
      $hasLink = $true
      break
    }
  }
  if (-not $hasLink) {
    Write-Output ('VIOLATION line ' + $cmd.Extent.StartLineNumber + ': icacls call is missing /L')
  }
}
$denies = @($strings | Where-Object { $_.Value -ceq '/deny' })
if ($denies.Count -ne 1) {
  Write-Output ('VIOLATION: ' + $denies.Count + ' /deny strings, want 1')
} else {
  # The statement that holds the command that the string is an argument of.
  $statement = $denies[0]
  while (($null -ne $statement) -and -not ($statement -is [System.Management.Automation.Language.CommandAst])) {
    $statement = $statement.Parent
  }
  while (($null -ne $statement.Parent) -and -not ($statement.Parent -is [System.Management.Automation.Language.StatementBlockAst])) {
    $statement = $statement.Parent
  }
  $where = 'VIOLATION line ' + $statement.Extent.StartLineNumber + ': '
  $body = $statement.Parent
  $try = $null
  if ($null -ne $body) {
    $try = $body.Parent
  }
  if (-not ($try -is [System.Management.Automation.Language.TryStatementAst]) -or -not [object]::ReferenceEquals($try.Body, $body)) {
    Write-Output ($where + 'the /deny call is not in the body of a try statement')
  } elseif (-not [object]::ReferenceEquals($body.Statements[0], $statement)) {
    Write-Output ($where + 'the /deny call is not the first statement of the try body')
  } elseif ($null -eq $try.Finally) {
    Write-Output ($where + 'the try statement has no finally block')
  } elseif ($try.CatchClauses.Count -ne 0) {
    Write-Output ($where + 'the try statement has a catch clause')
  } elseif ($try.Finally.Extent.Text -notmatch 'Remove-GooGetRootDeny') {
    Write-Output ($where + 'the finally block does not call Remove-GooGetRootDeny')
  } elseif ($body.Statements[$body.Statements.Count - 1].Extent.Text -cne '$succeeded = $true') {
    Write-Output ($where + 'the try body does not end with $succeeded = $true')
  } elseif (@($body.Statements | Where-Object { $_.Extent.Text -match '^\$succeeded\s*=' }).Count -ne 1) {
    Write-Output ($where + 'the try body sets $succeeded more than once')
  } elseif (-not ($try.Parent -is [System.Management.Automation.Language.StatementBlockAst]) -or
      -not [object]::ReferenceEquals($try.Parent.Statements[$try.Parent.Statements.Count - 1], $try)) {
    Write-Output ($where + 'statements follow the try statement')
  } else {
    foreach ($s in $body.Statements) {
      Write-Output ('POINT ' + $s.Extent.StartOffset)
    }
  }
}
Write-Output 'GUARD COMPLETED'
`

// denyGuard runs denyGuardScript on script in r, which must be a FullLanguage
// runner, and returns the violations and failure injection points it
// reports.
func denyGuard(t *testing.T, r scriptRunner, script string) (violations []string, points []int) {
	t.Helper()
	guard := filepath.Join(t.TempDir(), "deny_guard.ps1")
	if err := os.WriteFile(guard, []byte(denyGuardScript), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := r.invoke(t, nil, guard, "-Path", script)
	if err != nil || !strings.Contains(out, "GUARD COMPLETED") {
		t.Fatalf("deny guard on %s failed: %v\n%s", script, err, out)
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "VIOLATION") {
			violations = append(violations, line)
		} else if rest, ok := strings.CutPrefix(line, "POINT "); ok {
			p, err := strconv.Atoi(rest)
			if err != nil {
				t.Fatalf("unexpected line %q in:\n%s", line, out)
			}
			points = append(points, p)
		}
	}
	return violations, points
}

func TestInstallScriptDenyGuard(t *testing.T) {
	forEachRunner(t, []runnerKind{fullCommand}, func(t *testing.T, r scriptRunner) {
		script := installScriptPath(t)
		violations, points := denyGuard(t, r, script)
		if len(violations) != 0 {
			t.Errorf("install.ps1 breaks the rules for the deny entry:\n%s", strings.Join(violations, "\n"))
		}
		if len(points) < 4 {
			t.Errorf("deny guard found %d statements in the try body, want at least 4", len(points))
		}

		original, err := os.ReadFile(script)
		if err != nil {
			t.Fatal(err)
		}
		// Windows checkouts use CRLF while the mutant patterns below use LF.
		src := strings.ReplaceAll(string(original), "\r\n", "\n")
		denyLine := "      Invoke-GooGetIcacls $root @('/deny', \"*${everyoneSid}:(DE,WDAC,WO,WD,AD,WEA,WA)\")\n"
		succeededLine := "      $succeeded = $true\n"
		keepLine := "    $keepDeny = Test-GooGetEveryoneDeny (Get-GooGetRootSddl $root)\n"
		// Each mutant replaces old with new, in order.
		for _, m := range []struct {
			name     string
			old, new []string
		}{
			{name: "RecursiveOption", old: []string{succeededLine}, new: []string{succeededLine + "      Invoke-GooGetIcacls $root @('/reset', '/T')\n"}},
			{name: "MissingLinkOption", old: []string{"  & $icacls $path @arguments /L /Q | Out-Host\n"}, new: []string{"  & $icacls $path @arguments /Q | Out-Host\n"}},
			{name: "SecondDeny", old: []string{keepLine}, new: []string{keepLine + "    Invoke-GooGetIcacls $root @('/deny', 'x')\n"}},
			{name: "DenyBeforeTry", old: []string{denyLine, keepLine}, new: []string{"", keepLine + denyLine}},
			{name: "SucceededEarly", old: []string{denyLine}, new: []string{denyLine + succeededLine}},
			{name: "Catch", old: []string{"    } finally {\n      # The deny entry"}, new: []string{"    } catch {\n      # The deny entry"}},
			{name: "StatementAfterTry", old: []string{"        Remove-GooGetRootDeny $root $keepDeny\n      }\n    }\n"}, new: []string{"        Remove-GooGetRootDeny $root $keepDeny\n      }\n    }\n    Assert-RegularDirectory $root\n"}},
		} {
			t.Run(m.name, func(t *testing.T) {
				mutated := src
				for i, old := range m.old {
					if n := strings.Count(mutated, old); n != 1 {
						t.Fatalf("precondition: install.ps1 has %d copies of %q, want 1", n, old)
					}
					mutated = strings.Replace(mutated, old, m.new[i], 1)
				}
				mutant := filepath.Join(t.TempDir(), "install.ps1")
				if err := os.WriteFile(mutant, []byte(mutated), 0644); err != nil {
					t.Fatal(err)
				}
				if violations, _ := denyGuard(t, r, mutant); len(violations) == 0 {
					t.Errorf("deny guard found nothing in mutant %s", m.name)
				}
			})
		}
	})
}

func TestInstallScriptEveryoneDeny(t *testing.T) {
	var cases []evalCase
	for _, tc := range []struct{ name, sddl, want string }{
		{name: "None", sddl: "O:BAD:P(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;WD)", want: "False"},
		{name: "OtherTrustee", sddl: "O:BAD:P(D;OICI;0x116;;;BU)(A;OICI;FA;;;BA)", want: "False"},
		{name: "Alias", sddl: "O:BAD:P(D;OICI;0x116;;;WD)(A;OICI;FA;;;BA)", want: "True"},
		{name: "SID", sddl: "O:BAD:P(A;OICI;FA;;;BA)(D;;0x2;;;S-1-1-0)", want: "True"},
		{name: "Object", sddl: "O:BAD:P(A;OICI;FA;;;BA)(OD;;0x2;bf967aba-0de6-11d0-a285-00aa003049e2;;WD)", want: "True"},
		{name: "CallbackObject", sddl: "O:BAD:P(A;OICI;FA;;;BA)(ZD;;0x2;bf967aba-0de6-11d0-a285-00aa003049e2;;WD;TRUE)", want: "True"},
		{name: "Unparsable", sddl: "O:BAD:P(XD;;0x2;;;WD;(Exists x))", want: "True"},
	} {
		cases = append(cases, evalCase{name: tc.name, expr: "Test-GooGetEveryoneDeny " + psQuote(tc.sddl), want: tc.want})
	}
	checkEvalCases(t, cases)
}

func TestInstallScriptSddlRights(t *testing.T) {
	var cases []evalCase
	for _, tc := range []struct{ rights, want string }{
		{rights: "FA", want: "2032127"},
		{rights: "FRFX", want: "1179817"},
		{rights: "0x1200a9", want: "1179817"},
		{rights: "0X1200A9", want: "1179817"},
		{rights: "0x80000000", want: "2147483648"},
		{rights: "0xffffffff", want: "4294967295"},
		{rights: "GRGX", want: "2684354560"},
		{rights: "GAGWRCSDWDWO", want: "1343160320"},
		{rights: "CCDCLCSWRPWPDTLOCR", want: "511"},
		{rights: "fa", want: "NULL"},
		{rights: "KA", want: "NULL"},
		{rights: "FAX", want: "NULL"},
		{rights: "0x1g", want: "NULL"},
		{rights: "0x123456789", want: "NULL"},
		{rights: "1179817", want: "NULL"},
		{rights: "", want: "NULL"},
	} {
		expr := fmt.Sprintf("& { $m = ConvertFrom-GooGetSddlRights %s; if ($null -eq $m) { 'NULL' } else { $m } }", psQuote(tc.rights))
		cases = append(cases, evalCase{name: "Rights" + tc.rights, expr: expr, want: tc.want})
	}
	checkEvalCases(t, cases)
}

// psChar returns a PowerShell expression that concatenates parts, which are
// strings or runes. Runes are written as [char] casts so that they do not
// appear on a command line.
func psChar(parts ...any) string {
	var words []string
	for _, p := range parts {
		switch p := p.(type) {
		case string:
			words = append(words, psQuote(p))
		case rune:
			words = append(words, fmt.Sprintf("[char]%d", p))
		}
	}
	return "(" + strings.Join(words, " + ") + ")"
}

func TestInstallScriptPathGrammar(t *testing.T) {
	const unc = "ERROR: must be on a local volume; network (UNC) paths are not supported"
	var cases []evalCase
	for _, tc := range []struct {
		name string
		// input is a PowerShell expression for GooGetRoot.
		input string
		// want is the resolved path, "OK" if it is input unchanged, or
		// "ERROR: " followed by a substring of the error message.
		want string
	}{
		{name: "Drive", input: psQuote(`C:\GooGet`), want: `C:\GooGet`},
		{name: "LowerCaseDrive", input: psQuote(`c:\GooGet`), want: `c:\GooGet`},
		{name: "Nested", input: psQuote(`C:\ProgramData\GooGet`), want: `C:\ProgramData\GooGet`},
		{name: "ForwardSlashes", input: psQuote(`C:/Tmp/GooGet/`), want: `C:\Tmp\GooGet`},
		{name: "TrailingBackslashes", input: psQuote(`C:\Goo Get\\`), want: `C:\Goo Get`},
		{name: "Brackets", input: psQuote(`C:\Goo [1] Get`), want: `C:\Goo [1] Get`},
		{name: "Quote", input: psQuote(`C:\Goo'Get`), want: `C:\Goo'Get`},
		{name: "Dollar", input: psQuote(`C:\Goo$Get`), want: `C:\Goo$Get`},
		{name: "NonASCII", input: psChar(`C:\G`, 'ö', ` G`, 'é', `t `, '€'), want: "OK"},
		{name: "LeadingDot", input: psQuote(`C:\x\.GooGet`), want: `C:\x\.GooGet`},
		{name: "InnerDot", input: psQuote(`C:\x\Goo.Get`), want: `C:\x\Goo.Get`},
		{name: "DeviceNamePrefix", input: psQuote(`C:\x\CONSOLE\NULL\COM10\LPT\AUXILIARY`), want: `C:\x\CONSOLE\NULL\COM10\LPT\AUXILIARY`},
		{name: "ShortName", input: psQuote(`C:\PROGRA~3\GooGet`), want: `C:\PROGRA~3\GooGet`},

		{name: "Empty", input: psQuote(""), want: "ERROR: must not be empty"},
		{name: "Whitespace", input: psQuote("   "), want: "ERROR: must not be empty"},
		{name: "RelativeDot", input: psQuote("."), want: "ERROR: must be an absolute path"},
		{name: "RelativeSubdir", input: psQuote(`.\GooGet`), want: "ERROR: must be an absolute path"},
		{name: "RelativeName", input: psQuote("GooGet"), want: "ERROR: must be an absolute path"},
		{name: "DeviceName", input: psQuote("CON"), want: "ERROR: must be an absolute path"},
		{name: "DriveRelative", input: psQuote("C:GooGet"), want: "ERROR: must be an absolute path"},
		{name: "DriveOnly", input: psQuote("C:"), want: "ERROR: must be an absolute path"},
		{name: "RootRelative", input: psQuote(`\GooGet`), want: "ERROR: must be an absolute path"},
		{name: "ExtendedLengthDevicePrefix", input: psQuote(`\\?\C:\GooGet`), want: "ERROR: must be an absolute path"},
		{name: "LocalDevicePrefix", input: psQuote(`\\.\C:\GooGet`), want: "ERROR: must be an absolute path"},
		{name: "ExtendedLengthUNC", input: psQuote(`\\?\UNC\server\share\GooGet`), want: "ERROR: must be an absolute path"},
		{name: "NTObjectPath", input: psQuote(`\??\C:\GooGet`), want: "ERROR: must be an absolute path"},
		{name: "UNCPathWithDotDotServer", input: psQuote(`\\..\GooGet`), want: "ERROR: must be an absolute path"},
		{name: "UNCPathWithSlashServer", input: psQuote(`\\/\GooGet`), want: "ERROR: must be an absolute path"},
		{name: "UNCPath", input: psQuote(`\\server\share\GooGet`), want: unc},
		{name: "UNCPathForwardSlashes", input: psQuote(`//server/share/GooGet/`), want: unc},
		{name: "UNCPathMixedSlashes", input: psQuote(`\\server/share\GooGet`), want: unc},
		{name: "UNCShareRoot", input: psQuote(`\\server\share`), want: unc},
		{name: "UNCShareRootTrailingBackslash", input: psQuote(`\\server\share\`), want: unc},
		{name: "UNCShareRootForwardSlashes", input: psQuote(`//server/share`), want: unc},
		{name: "UNCServerOnly", input: psQuote(`\\server`), want: unc},
		{name: "AdministrativeShare", input: psQuote(`\\localhost\C$`), want: unc},
		{name: "AdministrativeShareSubdir", input: psQuote(`\\localhost\C$\GooGet`), want: unc},
		{name: "UNCPathWithWildcardShare", input: psQuote(`\\server\sh*re\GooGet`), want: unc},
		{name: "UNCDots", input: psQuote(`\\server\share\...`), want: unc},
		{name: "VolumeRoot", input: psQuote(`C:\`), want: "ERROR: volume root"},
		{name: "VolumeRootForwardSlash", input: psQuote(`C:/`), want: "ERROR: volume root"},
		{name: "VolumeRootBackslashes", input: psQuote(`C:\\\`), want: "ERROR: volume root"},
		{name: "Dots", input: psQuote(`C:\...`), want: "ERROR: invalid segments"},
		{name: "Space", input: psQuote(`C:\ `), want: "ERROR: invalid segments"},
		{name: "Dot", input: psQuote(`C:\.`), want: "ERROR: invalid segments"},
		{name: "DotSpace", input: psQuote(`C:\. .`), want: "ERROR: invalid segments"},
		{name: "TrailingDot", input: psQuote(`C:\GooGet.`), want: "ERROR: invalid segments"},
		{name: "TrailingSpace", input: psQuote(`C:\GooGet `), want: "ERROR: invalid segments"},
		{name: "ParentOfVolumeRoot", input: psQuote(`C:\x\..`), want: "ERROR: invalid segments"},
		{name: "ParentInMiddle", input: psQuote(`C:\x\..\GooGet`), want: "ERROR: invalid segments"},
		{name: "ParentWithSpace", input: psQuote(`C:\x\..\ `), want: "ERROR: invalid segments"},
		{name: "EmptySegment", input: psQuote(`C:\a\\b`), want: "ERROR: invalid segments"},
		{name: "NUL", input: psQuote(`C:\x\NUL`), want: "ERROR: invalid segments"},
		{name: "NULWithExtension", input: psQuote(`C:\x\nul.txt`), want: "ERROR: invalid segments"},
		{name: "NULSpaceExtension", input: psQuote(`C:\x\NUL .txt`), want: "ERROR: invalid segments"},
		{name: "COM1", input: psQuote(`C:\x\COM1`), want: "ERROR: invalid segments"},
		{name: "COMSuperscript", input: psChar(`C:\x\COM`, '¹'), want: "ERROR: invalid segments"},
		{name: "LPT9WithExtension", input: psQuote(`C:\x\lpt9.log`), want: "ERROR: invalid segments"},
		{name: "CONIN", input: psQuote(`C:\x\CONIN$`), want: "ERROR: invalid segments"},
		{name: "CONOUT", input: psQuote(`C:\x\conout$.x`), want: "ERROR: invalid segments"},
		{name: "DeviceNameFirst", input: psQuote(`C:\AUX\GooGet`), want: "ERROR: invalid segments"},
		{name: "AlternateDataStream", input: psQuote(`C:\GooGet:ads`), want: "ERROR: invalid segments"},
		{name: "IndexAllocation", input: psQuote(`C:\GooGet::$INDEX_ALLOCATION`), want: "ERROR: invalid segments"},
		{name: "Asterisk", input: psQuote(`C:\Goo*`), want: "ERROR: invalid segments"},
		{name: "QuestionMark", input: psQuote(`C:\Goo?`), want: "ERROR: invalid segments"},
		{name: "DoubleQuote", input: psChar(`C:\Goo`, '"', `x`), want: "ERROR: invalid segments"},
		{name: "LessThan", input: psQuote(`C:\Goo<x`), want: "ERROR: invalid segments"},
		{name: "Pipe", input: psQuote(`C:\Goo|x`), want: "ERROR: invalid segments"},
		{name: "Tab", input: psChar(`C:\Goo`, '\t', `x`), want: "ERROR: invalid segments"},
	} {
		expr := "Resolve-GooGetRootPath " + tc.input
		if tc.want == "OK" {
			// Values that are not ASCII are compared in PowerShell because
			// the console output encoding can replace them.
			expr = fmt.Sprintf("& { if ((%s) -ceq %s) { 'OK' } else { 'MISMATCH' } }", expr, tc.input)
		}
		cases = append(cases, evalCase{name: tc.name, expr: expr, want: tc.want})
	}
	checkEvalCases(t, cases)
}

// evalCase is a PowerShell expression evaluated after dot-sourcing
// install.ps1 and its expected result.
type evalCase struct {
	name, expr string
	// want is the expected value, or "ERROR: " followed by a substring of the
	// expected error message.
	want string
	// prefix accepts any value that starts with want.
	prefix bool
}

// checkEvalCases evaluates the expressions of cases in ConstrainedLanguage on
// every host, in one process per host, and checks their results.
func checkEvalCases(t *testing.T, cases []evalCase) {
	t.Helper()
	checkEvalCasesWithSetup(t, nil, cases)
}

// checkEvalCasesWithSetup is checkEvalCases with setup statements run right
// after dot-sourcing install.ps1.
func checkEvalCasesWithSetup(t *testing.T, setup []string, cases []evalCase) {
	t.Helper()
	exprs := make([]string, len(cases))
	for i, tc := range cases {
		exprs[i] = tc.expr
	}
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		results := evalEach(t, r, setup, exprs)
		for i, tc := range cases {
			got := results[i]
			if want, ok := strings.CutPrefix(tc.want, "ERROR: "); ok {
				if !strings.HasPrefix(got, "ERROR: ") || !strings.Contains(got, want) {
					t.Errorf("%s: %s = %q, want an error containing %q", tc.name, tc.expr, got, want)
				}
			} else if tc.prefix && !strings.HasPrefix(got, tc.want) || !tc.prefix && got != tc.want {
				t.Errorf("%s: %s = %q, want %q", tc.name, tc.expr, got, tc.want)
			}
		}
	})
}

func TestInstallScriptPathWithRoot(t *testing.T) {
	var cases []evalCase
	for _, tc := range []struct{ name, path, root, want string }{
		{name: "Appends", path: `C:\Windows`, root: `C:\GooGet`, want: `C:\Windows;C:\GooGet`},
		{name: "Present", path: `C:\Windows;C:\GooGet;C:\Tools`, root: `C:\GooGet`, want: "UNCHANGED"},
		{name: "PresentInOtherCase", path: `C:\Windows;c:\googet`, root: `C:\GooGet`, want: "UNCHANGED"},
		{name: "LongerEntry", path: `C:\Windows;C:\GooGet2`, root: `C:\GooGet`, want: `C:\Windows;C:\GooGet2;C:\GooGet`},
		{name: "ShorterEntry", path: `C:\Windows;C:\Goo`, root: `C:\GooGet`, want: `C:\Windows;C:\Goo;C:\GooGet`},
		{name: "Brackets", path: `C:\Windows;C:\Goo [1] Get`, root: `C:\Goo [1] Get`, want: "UNCHANGED"},
		{name: "UnbalancedBracket", path: `C:\Windows`, root: `C:\Goo [Get`, want: `C:\Windows;C:\Goo [Get`},
		{name: "UnbalancedBracketPresent", path: `C:\Goo [Get;C:\Windows`, root: `C:\Goo [Get`, want: "UNCHANGED"},
		{name: "Wildcard", path: `C:\Windows;C:\GooXGet`, root: `C:\Goo?Get`, want: `C:\Windows;C:\GooXGet;C:\Goo?Get`},
		{name: "TrailingBackslash", path: `C:\Windows;C:\GooGet\`, root: `C:\GooGet`, want: "UNCHANGED"},
		{name: "TrailingBackslashes", path: `C:\GooGet\\;C:\Windows`, root: `C:\GooGet`, want: "UNCHANGED"},
		{name: "LongerEntryWithBackslash", path: `C:\Windows;C:\GooGet2\`, root: `C:\GooGet`, want: `C:\Windows;C:\GooGet2\;C:\GooGet`},
		{name: "Empty", path: "", root: `C:\GooGet`, want: `C:\GooGet`},
		{name: "TrailingSemicolon", path: `C:\Windows;`, root: `C:\GooGet`, want: `C:\Windows;C:\GooGet`},
		{name: "TrailingDoubleSemicolon", path: `C:\Windows;;`, root: `C:\GooGet`, want: `C:\Windows;;C:\GooGet`},
		{name: "PreservesVariableEntry", path: `%SystemRoot%\System32;%SystemRoot%`, root: `C:\GooGet`, want: `%SystemRoot%\System32;%SystemRoot%;C:\GooGet`},
	} {
		expr := fmt.Sprintf("& { $p = Get-GooGetPathWithRoot %s %s; if ($null -eq $p) { 'UNCHANGED' } else { $p } }", psQuote(tc.path), psQuote(tc.root))
		cases = append(cases, evalCase{name: tc.name, expr: expr, want: tc.want})
	}

	// Non-ASCII and long (~16K) raw paths are compared inside PowerShell so
	// console output encoding and line lengths cannot distort the result.
	nonASCII := `C:\Prüfung\工具;%SystemRoot%`
	cases = append(cases, evalCase{
		name: "PreservesNonASCII",
		expr: fmt.Sprintf(`& { $want = %s; $p = Get-GooGetPathWithRoot %s %s; if ($p -ceq $want) { 'OK' } elseif ($null -eq $p) { 'MISMATCH:null' } else { "MISMATCH:len=$($p.Length),wantLen=$($want.Length)" } }`,
			psQuote(nonASCII+`;C:\GooGet`), psQuote(nonASCII), psQuote(`C:\GooGet`)),
		want: "OK",
	})
	// Build the ~16K raw Path inside PowerShell so the test command line stays
	// under Windows's CreateProcess 32,767-character limit.
	cases = append(cases, evalCase{
		name: "PreservesLongPath",
		expr: `& { $raw = '%SystemRoot%' + (';C:\LongGooGetSegment' * 750); $want = $raw + ';C:\GooGet'; $p = Get-GooGetPathWithRoot $raw 'C:\GooGet'; if ($p -ceq $want) { 'OK' } elseif ($null -eq $p) { 'MISMATCH:null' } else { "MISMATCH:len=$($p.Length),wantLen=$($want.Length)" } }`,
		want: "OK",
	})
	checkEvalCases(t, cases)
}

func TestInstallScriptExpandedPathHasOtherEntry(t *testing.T) {
	var cases []evalCase
	for _, tc := range []struct {
		name, raw, expanded, target, want string
	}{
		{name: "EmptyExpanded", raw: "", expanded: "", target: `C:\GooGet`, want: "False"},
		{name: "OnlyRootVarExpanded", raw: `C:\Windows;%GooGetRoot%`, expanded: `C:\Windows;C:\GooGet`, target: `C:\GooGet`, want: "False"},
		{name: "OnlyRootVarLowercaseTrailingBackslash", raw: `C:\Windows;%googetroot%\`, expanded: `C:\Windows;C:\GooGet\`, target: `C:\GooGet`, want: "False"},
		{name: "OtherVarExpandsToRoot", raw: `C:\Windows;%ProgramData%\GooGet`, expanded: `C:\Windows;C:\ProgramData\GooGet`, target: `C:\ProgramData\GooGet`, want: "True"},
		{name: "OtherVarAtIndexZeroCaseAndTrailingBackslash", raw: `%ProgramData%\GooGet\;C:\Windows`, expanded: `c:\programdata\googet\\;C:\Windows`, target: `C:\ProgramData\GooGet`, want: "True"},
		{name: "RootVarAndLiteralRoot", raw: `C:\Windows;%GooGetRoot%;C:\GooGet`, expanded: `C:\Windows;C:\GooGet;C:\GooGet`, target: `C:\GooGet`, want: "True"},
		{name: "RootVarAndOtherVarToRoot", raw: `C:\Windows;%GooGetRoot%;%ProgramData%\GooGet`, expanded: `C:\Windows;C:\ProgramData\GooGet;C:\ProgramData\GooGet`, target: `C:\ProgramData\GooGet`, want: "True"},
		{name: "RootVarLongerNameCountsAsOther", raw: `C:\Windows;%GooGetRoot%2`, expanded: `C:\Windows;C:\GooGet`, target: `C:\GooGet`, want: "True"},
		{name: "EntryCountMismatchFallsBack", raw: `%MULTI%`, expanded: `C:\Windows;C:\GooGet`, target: `C:\GooGet`, want: "True"},
	} {
		expr := fmt.Sprintf("Test-GooGetExpandedPathHasOtherEntry %s %s %s", psQuote(tc.raw), psQuote(tc.expanded), psQuote(tc.target))
		cases = append(cases, evalCase{name: tc.name, expr: expr, want: tc.want})
	}
	checkEvalCases(t, cases)
}

func TestInstallScriptStoredPathConsistent(t *testing.T) {
	// Encode CR/LF as [char] casts so -Command arguments stay single-line;
	// keeping the leading '' ensures PowerShell performs string concatenation.
	psArg := func(s string) string {
		if !strings.ContainsAny(s, "\r\n") {
			return psQuote(s)
		}
		expr := strings.ReplaceAll(psQuote(s), "\r", "' + [char]13 + '")
		expr = strings.ReplaceAll(expr, "\n", "' + [char]10 + '")
		return "(" + expr + ")"
	}
	var cases []evalCase
	for _, tc := range []struct {
		name, raw, expanded string
		want                string
	}{
		{name: "Identical", raw: `C:\Windows;C:\Tools`, expanded: `C:\Windows;C:\Tools`, want: "True"},
		{name: "IdenticalEmpty", raw: "", expanded: "", want: "True"},
		{name: "RegSZWithVar", raw: `C:\Windows;%SystemRoot%\x`, expanded: `C:\Windows;%SystemRoot%\x`, want: "True"},
		{name: "ExpandedAtVar", raw: `C:\Windows;%SystemRoot%\x;C:\Prüfung\工具`, expanded: `C:\Windows;C:\Windows\x;C:\Prüfung\工具`, want: "True"},
		{name: "ExpandedPrefixAndSuffixWithRegexChars", raw: `C:\Program Files (x86)\[App]+$1.0\%VAR%\(bin)$2`, expanded: `C:\Program Files (x86)\[App]+$1.0\Expanded\(bin)$2`, want: "True"},
		{name: "ExpandedLonePercentBeforeVarPreservesOuterText", raw: `C:\100%foo%SystemRoot%\bar`, expanded: `C:\100%fooC:\Windows\bar`, want: "True"},
		{name: "ExpandedMultipleVarsPreservesOuterText", raw: `C:\Pre\%A%\Mid\%B%\Post`, expanded: `C:\Pre\One\Mid\Two\Post`, want: "True"},
		{name: "ExpandedValueContainingNewline", raw: `C:\Pre\%VAR%\Post`, expanded: "C:\\Pre\\One\nTwo\\Post", want: "True"},
		{name: "RawMultiVarWithNewlineBetweenVars", raw: "C:\\Pre\\%A%\n%B%\\Post", expanded: "C:\\Pre\\One\nTwo\\Post", want: "True"},
		{name: "TruncatedSuffixFailsClosed", raw: `%SystemRoot%\system32`, expanded: `C:\Windows\system32\Wbem`, want: "False"},
		{name: "MismatchedPrefixFailsClosed", raw: `C:\Wrong\%SystemRoot%\x`, expanded: `C:\Right\C:\Windows\x`, want: "False"},
		{name: "MismatchedSuffixFailsClosed", raw: `%SystemRoot%\Wrong`, expanded: `C:\Windows\Right`, want: "False"},
		{name: "LeadingNewlineInExpandedFailsClosed", raw: `C:\Pre\%SystemRoot%\system32`, expanded: "\nC:\\Pre\\C:\\Windows\\system32", want: "False"},
		{name: "TrailingNewlineInExpandedFailsClosed", raw: `%SystemRoot%\system32`, expanded: "C:\\Windows\\system32\n", want: "False"},
		{name: "TrailingNewlineInRawFailsClosed", raw: "%SystemRoot%\\system32\n", expanded: `C:\Windows\system32`, want: "False"},
		{name: "CaseMismatchInPrefixFailsClosed", raw: `c:\pre\%SystemRoot%\x`, expanded: `C:\pre\C:\Windows\x`, want: "False"},
		{name: "RegexMetacharacterMismatchFailsClosed", raw: `C:\App.1\%VAR%\bin`, expanded: `C:\AppX1\Expanded\bin`, want: "False"},
		{name: "OverlappingPrefixSuffixTruncatedFailsClosed", raw: `abc%VAR%bc`, expanded: `abc`, want: "False"},
		{name: "CountMismatch", raw: `C:\Windows;C:\Tools`, expanded: `C:\Windows;C:\Tools;C:\Extra`, want: "False"},
		{name: "VarExpandingToSemicolonFailsClosed", raw: `C:\Windows;%MULTI%`, expanded: `C:\Windows;C:\A;C:\B`, want: "False"},
		{name: "NonVarEntryMismatch", raw: `C:\Stale;C:\Windows`, expanded: `C:\Fresh;C:\Windows`, want: "False"},
		{name: "LonePercentMismatchFailsClosed", raw: `C:\100%Stale;C:\Windows`, expanded: `C:\100%Fresh;C:\Windows`, want: "False"},
		{name: "EmptyPercentPairMismatchFailsClosed", raw: `C:\100%%Stale;C:\Windows`, expanded: `C:\100%%Fresh;C:\Windows`, want: "False"},
		{name: "EmptyPercentPairSameOuterTextFailsClosed", raw: `C:\100%%Dir;C:\Windows`, expanded: `C:\100Dir;C:\Windows`, want: "False"},
		{name: "TriplePercentSameOuterTextFailsClosed", raw: `C:\100%%%Dir;C:\Windows`, expanded: `C:\100Dir;C:\Windows`, want: "False"},
		{name: "CaseMismatchWithoutVar", raw: `c:\windows`, expanded: `C:\Windows`, want: "False"},
		{name: "EmptyRawNonEmptyExpanded", raw: "", expanded: `C:\Windows`, want: "False"},
	} {
		expr := fmt.Sprintf("Test-GooGetStoredPathConsistent %s %s", psArg(tc.raw), psArg(tc.expanded))
		cases = append(cases, evalCase{name: tc.name, expr: expr, want: tc.want})
	}
	checkEvalCases(t, cases)
}

func TestInstallScriptRegQueryEntryParser(t *testing.T) {
	var cases []evalCase
	for _, tc := range []struct {
		name  string
		lines []string
		val   string
		want  string
	}{
		{
			name: "ExpandSZ",
			lines: []string{
				"",
				`HKEY_LOCAL_MACHINE\SYSTEM\CurrentControlSet\Control\Session Manager\Environment`,
				`    Path    REG_EXPAND_SZ    %SystemRoot%\system32;C:\Tools`,
				"",
			},
			val:  "Path",
			want: `REG_EXPAND_SZ|%SystemRoot%\system32;C:\Tools`,
		},
		{
			name: "UpperCaseNameMatches",
			lines: []string{
				`HKEY_LOCAL_MACHINE\SYSTEM\CurrentControlSet\Control\Session Manager\Environment`,
				`    PATH    REG_EXPAND_SZ    %SystemRoot%\system32`,
			},
			val:  "Path",
			want: `REG_EXPAND_SZ|%SystemRoot%\system32`,
		},
		{
			name: "TabSeparated",
			lines: []string{
				`HKEY_LOCAL_MACHINE\SYSTEM\CurrentControlSet\Control\Session Manager\Environment`,
				"    Path\tREG_EXPAND_SZ\t%SystemRoot%\\system32",
			},
			val:  "Path",
			want: `REG_EXPAND_SZ|%SystemRoot%\system32`,
		},
		{
			name: "PreservesLeadingSpacesInValue",
			lines: []string{
				`HKEY_LOCAL_MACHINE\SYSTEM\CurrentControlSet\Control\Session Manager\Environment`,
				`    Path    REG_EXPAND_SZ        C:\Leading`,
			},
			val:  "Path",
			want: `REG_EXPAND_SZ|    C:\Leading`,
		},
		{
			name: "SkipsPrefixNameMatch",
			lines: []string{
				`HKEY_LOCAL_MACHINE\SYSTEM\CurrentControlSet\Control\Session Manager\Environment`,
				`    PathExt    REG_SZ    .COM;.EXE`,
				`    Path    REG_EXPAND_SZ    %SystemRoot%`,
			},
			val:  "Path",
			want: `REG_EXPAND_SZ|%SystemRoot%`,
		},
		{
			name: "RegSZEmptyValue",
			lines: []string{
				`HKEY_LOCAL_MACHINE\SYSTEM\CurrentControlSet\Control\Session Manager\Environment`,
				`    Path    REG_SZ    `,
			},
			val:  "Path",
			want: "REG_SZ|",
		},
		{
			name: "RegSZTrimmedEmptyValue",
			lines: []string{
				`HKEY_LOCAL_MACHINE\SYSTEM\CurrentControlSet\Control\Session Manager\Environment`,
				`    Path    REG_SZ`,
			},
			val:  "Path",
			want: "REG_SZ|",
		},
		{
			name: "GooGetRootSZ",
			lines: []string{
				`HKEY_LOCAL_MACHINE\SYSTEM\CurrentControlSet\Control\Session Manager\Environment`,
				`    GooGetRoot    REG_SZ    C:\ProgramData\GooGet`,
			},
			val:  "GooGetRoot",
			want: `REG_SZ|C:\ProgramData\GooGet`,
		},
		{
			name: "TrailingNonWhitespaceLineRejected",
			lines: []string{
				`HKEY_LOCAL_MACHINE\SYSTEM\CurrentControlSet\Control\Session Manager\Environment`,
				`    Path    REG_EXPAND_SZ    %SystemRoot%\system32`,
				`C:\ContinuedOnNextLine`,
			},
			val:  "Path",
			want: "ERROR: Cannot read registry entry for machine environment variable Path.",
		},
		{
			name: "DuplicateMatchingLinesRejected",
			lines: []string{
				`    Path    REG_EXPAND_SZ    %SystemRoot%\system32`,
				`    Path    REG_EXPAND_SZ    C:\Tools`,
			},
			val:  "Path",
			want: "ERROR: Cannot read registry entry for machine environment variable Path.",
		},
		{
			name: "LowercaseRegTypeRejected",
			lines: []string{
				`HKEY_LOCAL_MACHINE\SYSTEM\CurrentControlSet\Control\Session Manager\Environment`,
				`    Path    reg_expand_sz    C:\Windows`,
			},
			val:  "Path",
			want: "ERROR: Cannot read registry entry for machine environment variable Path.",
		},
		{
			name: "MalformedSpacingRejected",
			lines: []string{
				`HKEY_LOCAL_MACHINE\SYSTEM\CurrentControlSet\Control\Session Manager\Environment`,
				`    Path    REG_SZ   C:\Windows`,
			},
			val:  "Path",
			want: "ERROR: Cannot read registry entry for machine environment variable Path.",
		},
		{
			name:  "UnexpectedOutputThrows",
			lines: []string{"something unrelated"},
			val:   "Path",
			want:  "ERROR: Cannot read registry entry for machine environment variable Path.",
		},
		{
			name:  "InvalidNameRejected",
			lines: []string{`    Path    REG_SZ    C:\Windows`},
			val:   "Path.*",
			want:  "ERROR: Invalid machine environment variable name: Path.*.",
		},
	} {
		var quoted []string
		for _, l := range tc.lines {
			quoted = append(quoted, psQuote(l))
		}
		expr := fmt.Sprintf("& { $e = ConvertFrom-GooGetRegQueryEntry @(%s) %s; $e.Type + '|' + $e.Value }", strings.Join(quoted, ", "), psQuote(tc.val))
		cases = append(cases, evalCase{name: tc.name, expr: expr, want: tc.want})
	}
	// Verify long (~16K) reg query output parses without truncation inside PowerShell.
	cases = append(cases, evalCase{
		name: "LongValue16K",
		expr: `& { $val = '%SystemRoot%' + (';C:\LongGooGetSegment' * 750); $e = ConvertFrom-GooGetRegQueryEntry @('    Path    REG_EXPAND_SZ    ' + $val) 'Path'; if (($e.Type -ceq 'REG_EXPAND_SZ') -and ($e.Value -ceq $val)) { 'OK' } else { "MISMATCH:type=$($e.Type),len=$($e.Value.Length),wantLen=$($val.Length)" } }`,
		want: "OK",
	})
	checkEvalCases(t, cases)
}

func TestInstallScriptMachineEnvironmentEntry(t *testing.T) {
	checkEvalCases(t, []evalCase{
		{
			name: "LazyToolLookup",
			expr: `& {
  $script:reg = $null
  $script:toolCalls = 0
  function Get-GooGetSystemTool([string]$n) {
    $script:toolCalls++
    if ($n -cne 'reg.exe') { throw "unexpected tool: $n" }
    return 'fake-reg'
  }
  function fake-reg {
    if (($args -join '|') -cne 'query|HKLM\SYSTEM\CurrentControlSet\Control\Session Manager\Environment|/v|Path') {
      throw "unexpected reg args: $($args -join ' ')"
    }
    $global:LASTEXITCODE = 0
    '    Path    REG_EXPAND_SZ    %SystemRoot%'
  }
  try {
    $e1 = Get-GooGetMachineEnvironmentEntry 'Path'
    $e2 = Get-GooGetMachineEnvironmentEntry 'Path'
    "$($script:toolCalls)|$($e1.Type)|$($e2.Value)"
  } finally {
    $script:reg = $null
  }
}`,
			want: `1|REG_EXPAND_SZ|%SystemRoot%`,
		},
		{
			name: "NonZeroExitThrows",
			expr: `& {
  $script:reg = 'fake-reg'
  function fake-reg {
    if (($args -join '|') -cne 'query|HKLM\SYSTEM\CurrentControlSet\Control\Session Manager\Environment|/v|Path') {
      throw "unexpected reg args: $($args -join ' ')"
    }
    $global:LASTEXITCODE = 1
    '    Path    REG_SZ    C:\Windows'
  }
  try {
    Get-GooGetMachineEnvironmentEntry 'Path'
  } finally {
    $script:reg = $null
    $global:LASTEXITCODE = 0
  }
}`,
			want: "ERROR: Cannot read registry entry for machine environment variable Path: reg query exited with code 1.",
		},
	})
}

func TestInstallScriptSetEnvironmentMocked(t *testing.T) {
	// Define the mocked-cmdlet harness once in setup so the combined command
	// line stays well under Windows's CreateProcess 32,767-character limit.
	const harness = `function Invoke-MockedSetEnvironment {
  param([string]$envRoot, $impFn, $itemFn, $cimFn, $regFn, $setFn)
  $savedEnvRoot = $env:GooGetRoot
  $script:writes = @()
  $script:importCalls = 0
  $script:cimCalls = 0
  $script:regQueries = @()
  $script:cimImported = $false
  $wantKey = 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment'
  function Import-Module {
    param($Name, $ErrorAction)
    if ($Name -notmatch '[/\\]Modules[/\\]CimCmdlets$') { throw "unexpected Import-Module: $Name" }
    $script:importCalls++
    & $impFn
  }
  function Get-ItemProperty {
    param([string]$LiteralPath, $ErrorAction)
    if ($LiteralPath -cne $wantKey) { throw "unexpected Get-ItemProperty path: $LiteralPath" }
    & $itemFn
  }
  function Get-CimInstance {
    param([string]$ClassName, [string]$Filter, [int]$OperationTimeoutSec, $ErrorAction)
    if (($ClassName -cne 'Win32_Environment') -or ($Filter -cne "Name='Path' AND SystemVariable=TRUE") -or ($OperationTimeoutSec -ne 30)) {
      throw "unexpected Get-CimInstance: $ClassName / $Filter / $OperationTimeoutSec"
    }
    $script:cimCalls++
    & $cimFn
  }
  function Get-GooGetMachineEnvironmentEntry {
    param([string]$name)
    $script:regQueries += $name
    & $regFn
  }
  function Set-ItemProperty {
    param([string]$LiteralPath, [string]$Name, [string]$Value, [string]$Type)
    if ($LiteralPath -cne $wantKey) { throw "unexpected Set-ItemProperty path: $LiteralPath" }
    & $setFn
  }
  try {
    if ($envRoot -eq '') { Remove-Item Env:GooGetRoot -ErrorAction SilentlyContinue } else { $env:GooGetRoot = $envRoot }
    Set-GooGetEnvironment 'C:\GooGet'
    'OK|import=' + $script:importCalls + '|cim=' + $script:cimCalls + '|reg=' + ($script:regQueries -join ',') + '|writes=' + ($script:writes -join ',')
  } catch {
    'ERR:' + $_.Exception.Message + '|import=' + $script:importCalls + '|cim=' + $script:cimCalls + '|reg=' + ($script:regQueries -join ',') + '|writes=' + ($script:writes -join ',')
  } finally {
    if ($null -eq $savedEnvRoot) { Remove-Item Env:GooGetRoot -ErrorAction SilentlyContinue } else { $env:GooGetRoot = $savedEnvRoot }
  }
}`
	type mockedEnvCase struct {
		name    string
		envRoot string
		imp     string
		item    string
		cim     string
		reg     string
		set     string
		want    string
	}
	runMocked := func(tc mockedEnvCase) string {
		cimBody := tc.cim
		if cimBody == "" {
			cimBody = "throw 'unexpected CIM lookup'"
		}
		regBody := tc.reg
		if regBody == "" {
			regBody = "throw 'unexpected reg entry lookup'"
		}
		setBody := tc.set
		if setBody == "" {
			setBody = `$script:writes += ($Name + '=' + $Value + ':' + $Type)`
		}
		return fmt.Sprintf("Invoke-MockedSetEnvironment %s { %s } { %s } { %s } { %s } { %s }",
			psQuote(tc.envRoot), tc.imp, tc.item, cimBody, regBody, setBody)
	}

	rawCases := []mockedEnvCase{
		{
			name: "MissingPathObjectNull",
			item: "return $null",
			want: "ERR:Cannot update machine Path: the machine Path environment variable is missing or not a string.|import=0|cim=0|reg=|writes=",
		},
		{
			name: "MissingPathProperty",
			item: `return @{ GooGetRoot = 'C:\Old' }`,
			want: "ERR:Cannot update machine Path: the machine Path environment variable is missing or not a string.|import=0|cim=0|reg=|writes=",
		},
		{
			name: "NonStringPathProperty",
			item: `return @{ Path = @('C:\Windows'); GooGetRoot = 'C:\Old' }`,
			want: "ERR:Cannot update machine Path: the machine Path environment variable is missing or not a string.|import=0|cim=0|reg=|writes=",
		},
		{
			name: "CimThrowsFallbackAsciiSucceeds",
			item: `return @{ Path = 'C:\Windows;C:\Tools'; GooGetRoot = 'C:\Old' }`,
			cim:  "throw 'WMI disabled'",
			reg:  `return @{ Type = 'REG_EXPAND_SZ'; Value = '%SystemRoot%;C:\Tools' }`,
			want: `OK|import=1|cim=1|reg=Path|writes=GooGetRoot=C:\GooGet:String,Path=%SystemRoot%;C:\Tools;C:\GooGet:`,
		},
		{
			name: "ImportModuleThrowsFallbackAsciiSucceeds",
			imp:  "throw 'CimCmdlets missing'",
			item: `return @{ Path = 'C:\Windows;C:\Tools'; GooGetRoot = 'C:\Old' }`,
			reg:  `return @{ Type = 'REG_EXPAND_SZ'; Value = '%SystemRoot%;C:\Tools' }`,
			want: `OK|import=1|cim=0|reg=Path|writes=GooGetRoot=C:\GooGet:String,Path=%SystemRoot%;C:\Tools;C:\GooGet:`,
		},
		{
			name: "CimThrowsFallbackRegAlsoFailsClosed",
			item: `return @{ Path = 'C:\Windows'; GooGetRoot = 'C:\Old' }`,
			cim:  "throw 'WMI disabled'",
			reg:  "throw 'reg query failed'",
			want: "ERR:Cannot read stored machine Path: Win32_Environment failed (WMI disabled); reg.exe fallback failed: reg query failed|import=1|cim=1|reg=Path|writes=",
		},
		{
			name: "CimThrowsFallbackNonAsciiFailsClosed",
			item: `return @{ Path = ('C:\Windows;C:\Pr' + [char]252 + 'fung'); GooGetRoot = 'C:\Old' }`,
			cim:  "throw 'WMI disabled'",
			want: "ERR:Cannot read stored machine Path: Win32_Environment failed (WMI disabled) and reg.exe fallback cannot safely read non-ASCII or multi-line Path values.|import=1|cim=1|reg=|writes=",
		},
		{
			name: "CimThrowsFallbackTruncatedRegFailsClosed",
			item: `return @{ Path = 'C:\Windows\system32\Wbem'; GooGetRoot = 'C:\Old' }`,
			cim:  "throw 'WMI disabled'",
			reg:  `return @{ Type = 'REG_EXPAND_SZ'; Value = '%SystemRoot%\system32' }`,
			want: "ERR:Cannot update machine Path: stored Path does not match the registry view.|import=1|cim=1|reg=Path|writes=",
		},
		{
			name: "CimThrowsFallbackUnexpectedTypeFailsClosed",
			item: `return @{ Path = 'C:\Windows'; GooGetRoot = 'C:\Old' }`,
			cim:  "throw 'WMI disabled'",
			reg:  `return @{ Type = 'REG_MULTI_SZ'; Value = 'C:\Windows' }`,
			want: "ERR:Cannot read stored machine Path: Win32_Environment failed (WMI disabled); reg.exe fallback saw unexpected registry type REG_MULTI_SZ.|import=1|cim=1|reg=Path|writes=",
		},
		{
			name: "CimThrowsFallbackQuestionMarkReplacementFailsClosed",
			item: `return @{ Path = 'C:\Windows'; GooGetRoot = 'C:\Old' }`,
			cim:  "throw 'WMI disabled'",
			reg:  `return @{ Type = 'REG_EXPAND_SZ'; Value = '%?%' }`,
			want: "ERR:Cannot read stored machine Path: Win32_Environment failed (WMI disabled); reg.exe output may have lost non-ASCII characters.|import=1|cim=1|reg=Path|writes=",
		},
		{
			name: "CimZeroInstancesFallbackAsciiSucceeds",
			item: `return @{ Path = 'C:\Windows;C:\Tools'; GooGetRoot = 'C:\Old' }`,
			cim:  "return @()",
			reg:  `return @{ Type = 'REG_EXPAND_SZ'; Value = '%SystemRoot%;C:\Tools' }`,
			want: `OK|import=1|cim=1|reg=Path|writes=GooGetRoot=C:\GooGet:String,Path=%SystemRoot%;C:\Tools;C:\GooGet:`,
		},
		{
			name: "CimZeroInstancesFallbackRegSZSucceeds",
			item: `return @{ Path = 'C:\Windows;C:\Tools'; GooGetRoot = 'C:\Old' }`,
			cim:  "return @()",
			reg:  `return @{ Type = 'REG_SZ'; Value = 'C:\Windows;C:\Tools' }`,
			want: `OK|import=1|cim=1|reg=Path|writes=GooGetRoot=C:\GooGet:String,Path=C:\Windows;C:\Tools;C:\GooGet:`,
		},
		{
			name: "CimZeroInstancesFallbackRegFailsClosed",
			item: `return @{ Path = 'C:\Windows'; GooGetRoot = 'C:\Old' }`,
			cim:  "return @()",
			reg:  "throw 'reg query failed'",
			want: "ERR:Cannot read stored machine Path: Win32_Environment returned 0 entries; reg.exe fallback failed: reg query failed|import=1|cim=1|reg=Path|writes=",
		},
		{
			name: "CimZeroInstancesFallbackNonAsciiExpandedFailsClosed",
			item: `return @{ Path = ('C:\Windows;C:\Pr' + [char]252 + 'fung'); GooGetRoot = 'C:\Old' }`,
			cim:  "return @()",
			want: "ERR:Cannot read stored machine Path: Win32_Environment returned 0 entries and reg.exe fallback cannot safely read non-ASCII or multi-line Path values.|import=1|cim=1|reg=|writes=",
		},
		{
			name: "CimZeroInstancesFallbackEmbeddedNewlineFailsClosed",
			item: "return @{ Path = ('C:\\Windows' + [char]13 + [char]10 + 'C:\\Tools'); GooGetRoot = 'C:\\Old' }",
			cim:  "return @()",
			want: "ERR:Cannot read stored machine Path: Win32_Environment returned 0 entries and reg.exe fallback cannot safely read non-ASCII or multi-line Path values.|import=1|cim=1|reg=|writes=",
		},
		{
			name: "CimZeroInstancesFallbackNonAsciiRawFailsClosed",
			item: `return @{ Path = 'C:\Windows'; GooGetRoot = 'C:\Old' }`,
			cim:  "return @()",
			reg:  `return @{ Type = 'REG_EXPAND_SZ'; Value = ('%' + [char]252 + '%') }`,
			want: "ERR:Cannot read stored machine Path: Win32_Environment returned 0 entries; reg.exe output may have lost non-ASCII characters.|import=1|cim=1|reg=Path|writes=",
		},
		{
			name: "CimZeroInstancesFallbackQuestionMarkReplacementFailsClosed",
			item: `return @{ Path = 'C:\Windows'; GooGetRoot = 'C:\Old' }`,
			cim:  "return @()",
			reg:  `return @{ Type = 'REG_EXPAND_SZ'; Value = '%?%' }`,
			want: "ERR:Cannot read stored machine Path: Win32_Environment returned 0 entries; reg.exe output may have lost non-ASCII characters.|import=1|cim=1|reg=Path|writes=",
		},
		{
			name: "CimZeroInstancesFallbackUnexpectedTypeFailsClosed",
			item: `return @{ Path = 'C:\Windows'; GooGetRoot = 'C:\Old' }`,
			cim:  "return @()",
			reg:  `return @{ Type = 'REG_MULTI_SZ'; Value = 'C:\Windows' }`,
			want: "ERR:Cannot read stored machine Path: Win32_Environment returned 0 entries; reg.exe fallback saw unexpected registry type REG_MULTI_SZ.|import=1|cim=1|reg=Path|writes=",
		},
		{
			name: "CimZeroInstancesFallbackStaleMismatchFailsClosed",
			item: `return @{ Path = 'C:\Fresh;C:\Windows'; GooGetRoot = 'C:\Old' }`,
			cim:  "return @()",
			reg:  `return @{ Type = 'REG_EXPAND_SZ'; Value = 'C:\Stale;C:\Windows' }`,
			want: "ERR:Cannot update machine Path: stored Path does not match the registry view.|import=1|cim=1|reg=Path|writes=",
		},
		{
			name: "CimTwoInstancesFailsClosed",
			item: `return @{ Path = 'C:\Windows'; GooGetRoot = 'C:\Old' }`,
			cim:  `return @(@{ VariableValue = 'C:\Windows' }, @{ VariableValue = 'C:\Windows' })`,
			want: "ERR:Cannot read stored machine Path: expected 1 Win32_Environment entry, found 2.|import=1|cim=1|reg=|writes=",
		},
		{
			name: "CimNullVariableValueFailsClosed",
			item: `return @{ Path = 'C:\Windows'; GooGetRoot = 'C:\Old' }`,
			cim:  "return @{ VariableValue = $null }",
			want: "ERR:Cannot read stored machine Path: Win32_Environment VariableValue is not a string.|import=1|cim=1|reg=|writes=",
		},
		{
			name: "CimNonStringVariableValueFailsClosed",
			item: `return @{ Path = 'C:\Windows'; GooGetRoot = 'C:\Old' }`,
			cim:  `return @{ VariableValue = @('a', 'b') }`,
			want: "ERR:Cannot read stored machine Path: Win32_Environment VariableValue is not a string.|import=1|cim=1|reg=|writes=",
		},
		{
			name: "CimStaleMismatchFailsClosed",
			item: `return @{ Path = 'C:\Fresh;C:\Windows'; GooGetRoot = 'C:\Old' }`,
			cim:  `return @{ VariableValue = 'C:\Stale;C:\Windows' }`,
			want: "ERR:Cannot update machine Path: stored Path does not match the registry view.|import=1|cim=1|reg=|writes=",
		},
		{
			name: "RegTypeLookupThrowsFailsClosed",
			item: `return @{ Path = 'C:\Windows;%GooGetRoot%'; GooGetRoot = 'C:\Old' }`,
			cim:  `return @{ VariableValue = 'C:\Windows;%GooGetRoot%' }`,
			reg:  "throw 'reg query failed'",
			want: "ERR:reg query failed|import=1|cim=1|reg=Path|writes=",
		},
		{
			name: "HotPathSkipsCimWhenRootPresent",
			item: `return @{ Path = 'C:\Windows;C:\GooGet'; GooGetRoot = 'C:\Old' }`,
			cim:  "throw 'WMI disabled'",
			want: `OK|import=0|cim=0|reg=|writes=GooGetRoot=C:\GooGet:String`,
		},
		{
			name: "HotPathNoWritesWhenBothMatch",
			item: `return @{ Path = 'C:\Windows;C:\GooGet'; GooGetRoot = 'C:\GooGet' }`,
			cim:  "throw 'WMI disabled'",
			want: "OK|import=0|cim=0|reg=|writes=",
		},
		{
			name:    "HotPathWithProcessEnvRootAndStringRootSkipsCim",
			envRoot: `C:\GooGet`,
			item:    `return @{ Path = 'C:\Windows;C:\GooGet'; GooGetRoot = 'C:\GooGet' }`,
			cim:     "throw 'WMI disabled'",
			reg:     `if ($name -eq 'GooGetRoot') { return @{ Type = 'REG_SZ'; Value = 'C:\GooGet' } }; throw 'unexpected'`,
			want:    "OK|import=0|cim=0|reg=GooGetRoot|writes=",
		},
		{
			name:    "HotPathWithProcessEnvRootAndUnsetMachineRootSkipsRegAndCim",
			envRoot: `C:\GooGet`,
			item:    `return @{ Path = 'C:\Windows;C:\GooGet' }`,
			cim:     "throw 'WMI disabled'",
			want:    `OK|import=0|cim=0|reg=|writes=GooGetRoot=C:\GooGet:String`,
		},
		{
			name:    "HotPathWithOtherProcessEnvRootSkipsRegAndCim",
			envRoot: `C:\Other`,
			item:    `return @{ Path = 'C:\Windows;C:\GooGet'; GooGetRoot = 'C:\GooGet' }`,
			cim:     "throw 'WMI disabled'",
			want:    "OK|import=0|cim=0|reg=|writes=",
		},
		{
			name:    "HotPathWithProcessEnvRootTrailingBackslashAndExpandSZRootAppendsRoot",
			envRoot: `C:\GooGet\`,
			item:    `return @{ Path = 'C:\Windows;C:\GooGet'; GooGetRoot = 'C:\GooGet' }`,
			cim:     `return @{ VariableValue = '%SystemRoot%;%GooGetRoot%' }`,
			reg:     `return @{ Type = 'REG_EXPAND_SZ'; Value = '' }`,
			want:    `OK|import=1|cim=1|reg=GooGetRoot,Path|writes=Path=%SystemRoot%;%GooGetRoot%;C:\GooGet:`,
		},
		{
			name:    "HotPathWithProcessEnvRootAndExpandSZRootAppendsRoot",
			envRoot: `C:\GooGet`,
			item:    `return @{ Path = 'C:\Windows;C:\GooGet'; GooGetRoot = 'C:\GooGet' }`,
			cim:     `return @{ VariableValue = '%SystemRoot%;%GooGetRoot%' }`,
			reg:     `return @{ Type = 'REG_EXPAND_SZ'; Value = '' }`,
			want:    `OK|import=1|cim=1|reg=GooGetRoot,Path|writes=Path=%SystemRoot%;%GooGetRoot%;C:\GooGet:`,
		},
		{
			name:    "HotPathWithProcessEnvRootAndExpandSZRootAlreadyAppendedNoWrites",
			envRoot: `C:\GooGet`,
			item:    `return @{ Path = 'C:\Windows;C:\GooGet;C:\GooGet'; GooGetRoot = 'C:\GooGet' }`,
			cim:     `return @{ VariableValue = '%SystemRoot%;%GooGetRoot%;C:\GooGet' }`,
			reg:     `return @{ Type = 'REG_EXPAND_SZ'; Value = '' }`,
			want:    "OK|import=1|cim=1|reg=GooGetRoot,Path|writes=",
		},
		{
			name:    "HotPathWithProcessEnvRootAndExpandSZRootCoveredByOtherVarNoWrites",
			envRoot: `C:\GooGet`,
			item:    `return @{ Path = 'C:\Windows;C:\GooGet'; GooGetRoot = 'C:\GooGet' }`,
			cim:     `return @{ VariableValue = '%SystemRoot%;%OtherRoot%' }`,
			reg:     `if ($name -eq 'GooGetRoot') { return @{ Type = 'REG_EXPAND_SZ'; Value = '' } }; throw 'unexpected'`,
			want:    "OK|import=1|cim=1|reg=GooGetRoot|writes=",
		},
		{
			name: "MultiStringGooGetRootRewrittenAsString",
			item: `return @{ Path = 'C:\Windows;C:\GooGet'; GooGetRoot = @('C:\GooGet') }`,
			cim:  "throw 'WMI disabled'",
			want: `OK|import=0|cim=0|reg=|writes=GooGetRoot=C:\GooGet:String`,
		},
		{
			name: "EmptyPathSkipsCimAndWritesRootWithoutLeadingSemicolon",
			item: `return @{ Path = ''; GooGetRoot = 'C:\Old' }`,
			cim:  "throw 'WMI disabled'",
			want: `OK|import=0|cim=0|reg=|writes=GooGetRoot=C:\GooGet:String,Path=C:\GooGet:`,
		},
		{
			name: "RootWriteFailureStopsBeforePathWrite",
			item: `return @{ Path = 'C:\Windows'; GooGetRoot = 'C:\Old' }`,
			cim:  `return @{ VariableValue = '%SystemRoot%' }`,
			set:  "if ($Name -eq 'GooGetRoot') { throw 'access denied' }; $script:writes += $Name",
			want: "ERR:access denied|import=1|cim=1|reg=|writes=",
		},
		{
			name: "ExpandSZRootVarWithMatchingStringRootNoWrites",
			item: `return @{ Path = 'C:\Windows;%GooGetRoot%'; GooGetRoot = 'C:\GooGet' }`,
			cim:  `return @{ VariableValue = '%SystemRoot%;%GooGetRoot%' }`,
			reg:  `if ($name -eq 'Path') { return @{ Type = 'REG_EXPAND_SZ'; Value = '' } }; return @{ Type = 'REG_SZ'; Value = '' }`,
			want: "OK|import=1|cim=1|reg=Path,GooGetRoot|writes=",
		},
		{
			name: "ExpandSZRootVarWithOtherMachineRootUpdatesOnlyRoot",
			item: `return @{ Path = 'C:\Windows;%GooGetRoot%'; GooGetRoot = 'C:\Old' }`,
			cim:  `return @{ VariableValue = '%SystemRoot%;%GooGetRoot%' }`,
			reg:  `if ($name -eq 'Path') { return @{ Type = 'REG_EXPAND_SZ'; Value = '' } }; throw 'should not query GooGetRoot type when rewriting'`,
			want: `OK|import=1|cim=1|reg=Path|writes=GooGetRoot=C:\GooGet:String`,
		},
		{
			name: "ExpandSZRootVarWithExpandSZRootAppendsRoot",
			item: `return @{ Path = 'C:\Windows;%GooGetRoot%'; GooGetRoot = 'C:\GooGet' }`,
			cim:  `return @{ VariableValue = '%SystemRoot%;%GooGetRoot%' }`,
			reg:  `return @{ Type = 'REG_EXPAND_SZ'; Value = '' }`,
			want: `OK|import=1|cim=1|reg=Path,GooGetRoot|writes=Path=%SystemRoot%;%GooGetRoot%;C:\GooGet:`,
		},
		{
			name: "RegSZRootVarAppendsRoot",
			item: `return @{ Path = 'C:\Windows;%GooGetRoot%'; GooGetRoot = 'C:\GooGet' }`,
			cim:  `return @{ VariableValue = 'C:\Windows;%GooGetRoot%' }`,
			reg:  `if ($name -eq 'Path') { return @{ Type = 'REG_SZ'; Value = '' } }; throw 'unexpected'`,
			want: `OK|import=1|cim=1|reg=Path|writes=Path=C:\Windows;%GooGetRoot%;C:\GooGet:`,
		},
	}
	cases := make([]evalCase, 0, len(rawCases))
	for _, tc := range rawCases {
		cases = append(cases, evalCase{name: tc.name, expr: runMocked(tc), want: tc.want})
	}
	checkEvalCasesWithSetup(t, []string{harness}, cases)
}

func TestInstallScriptSplitPath(t *testing.T) {
	var cases []evalCase
	for _, tc := range []struct{ name, path, want string }{
		{name: "Nested", path: `C:\x\GooGet`, want: `C:\x|GooGet|False`},
		{name: "DriveRoot", path: `C:\GooGet`, want: `C:\|GooGet|True`},
		{name: "NoParent", path: "GooGet", want: "ERROR: Cannot find the parent of GooGet"},
	} {
		expr := fmt.Sprintf("& { $s = Split-GooGetPath %s; $s.Parent + '|' + $s.Leaf + '|' + $s.ParentIsVolumeRoot }", psQuote(tc.path))
		cases = append(cases, evalCase{name: tc.name, expr: expr, want: tc.want})
	}
	checkEvalCases(t, cases)
}

func TestInstallScriptSDDLParser(t *testing.T) {
	canonical := strings.Join(canonicalRootACEs, "")
	var cases []evalCase
	for _, tc := range []struct {
		name, sddl string
		// want is the exact problem reported, or empty for none.
		want   string
		prefix bool
	}{
		{name: "Canonical", sddl: "O:BAD:P" + canonical},
		{name: "AutoInherited", sddl: "O:BAD:PAI" + canonical},
		{name: "AutoInheritRequired", sddl: "O:BAD:PAR" + canonical},
		{name: "Reordered", sddl: "O:BAD:P(A;OICI;0x1200a9;;;BU)(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"},
		{name: "GroupSegment", sddl: "O:BAG:SYD:PAI" + canonical},
		{name: "GroupAndSACL", sddl: "O:BAG:BAD:PAI" + canonical + "S:AI"},
		{name: "OwnerAsSID", sddl: "O:S-1-5-32-544G:S-1-5-21-1-2-3-513D:P" + canonical},
		{name: "SystemOwner", sddl: "O:SYD:P" + canonical},
		{name: "TrustedInstallerOwner", sddl: "O:S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464D:P" + canonical},
		{name: "FlagsReordered", sddl: "O:BAD:P(A;CIOI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;0x1200a9;;;BU)"},
		{name: "Duplicate", sddl: "O:BAD:P" + canonical + "(A;OICI;FA;;;BA)"},
		{name: "ExtraReadEntry", sddl: "O:BAD:P" + canonical + "(A;OICI;0x1200a9;;;WD)"},
		{name: "UsersOwnerBeforeAdministratorsGroup", sddl: "O:BUG:BAD:P" + canonical, want: "owner is BU"},
		{name: "DomainAccountOwner", sddl: "O:S-1-5-21-1-2-3-500D:P" + canonical, want: "owner is S-1-5-21-1-2-3-500"},
		{name: "NoOwner", sddl: "D:P" + canonical, want: "owner is missing"},
		{name: "Empty", sddl: "", want: "owner is missing"},
		{name: "NoDACL", sddl: "O:BAG:BA", want: "DACL is missing"},
		{name: "NullDACL", sddl: "O:BAD:NO_ACCESS_CONTROL", want: "DACL is NULL"},
		{name: "ProtectedNullDACL", sddl: "O:BAD:PNO_ACCESS_CONTROL", want: "DACL is NULL"},
		{name: "NotProtected", sddl: "O:BAD:" + canonical, want: "DACL is not protected"},
		{name: "NotProtectedAutoInherited", sddl: "O:BAD:AI" + canonical, want: "DACL is not protected"},
		{name: "EmptyDACL", sddl: "O:BAD:P", want: "entry (A;OICI;FA;;;BA) is missing"},
		{name: "MissingEntry", sddl: "O:BAD:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)", want: "entry (A;OICI;0x1200a9;;;BU) is missing"},
		{name: "ExtraWriteEntry", sddl: "O:BAD:P" + canonical + "(A;OICI;0x1301bf;;;WD)", want: "entry for WD allows more than reading: (A;OICI;0x1301bf;;;WD)"},
		{name: "Inherited", sddl: "O:BAD:P(A;OICIID;FA;;;BA)(A;OICIID;FA;;;SY)(A;OICIID;0x1200a9;;;BU)", want: "entry has flags other than OI, CI, NP and IO: (A;OICIID;FA;;;BA)"},
		{name: "ObjectEntry", sddl: "O:BAD:P(OA;OICI;FA;bf967aba-0de6-11d0-a285-00aa003049e2;;BA)(A;OICI;FA;;;SY)(A;OICI;0x1200a9;;;BU)", want: "entry is not an allow entry: (OA;OICI;FA;bf967aba-0de6-11d0-a285-00aa003049e2;;BA)"},
		{name: "UsersModify", sddl: "O:BAD:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;0x1301bf;;;BU)", want: "entry for BU allows more than reading: (A;OICI;0x1301bf;;;BU)"},
		{name: "UsersDeny", sddl: "O:BAD:P" + canonical + "(D;OICI;0x1200a9;;;BU)", want: "entry is not an allow entry: (D;OICI;0x1200a9;;;BU)"},
		{name: "CreatorOwner", sddl: "O:BAD:P" + canonical + "(A;OICIIO;0x1200a9;;;CO)", want: "entry for CO does not belong on the root: (A;OICIIO;0x1200a9;;;CO)"},
		{name: "UnknownRights", sddl: "O:BAD:P" + canonical + "(A;OICI;KA;;;WD)", want: "cannot parse the rights of (A;OICI;KA;;;WD)"},
		{name: "DomainSIDInsteadOfUsers", sddl: "O:BAD:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;0x1200a9;;;S-1-5-21-1-2-3-513)", want: "entry (A;OICI;0x1200a9;;;BU) is missing"},
		{name: "ConditionalEntry", sddl: "O:BAD:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(XA;OICI;0x1200a9;;;BU;(Exists x))", want: "cannot parse ", prefix: true},
		{name: "Garbage", sddl: "garbage", want: "cannot parse garbage"},
		{name: "LowerCaseOwner", sddl: "O:baD:P" + canonical, want: "cannot parse ", prefix: true},
	} {
		cases = append(cases, evalCase{name: tc.name, expr: "Get-GooGetSddlProblem " + psQuote(tc.sddl), want: tc.want, prefix: tc.prefix})
	}
	checkEvalCases(t, cases)
}

func TestInstallScriptEntrySDDLProblems(t *testing.T) {
	inheritedFile := "(A;ID;FA;;;BA)(A;ID;FA;;;SY)(A;ID;0x1200a9;;;BU)"
	var cases []evalCase
	for _, tc := range []struct {
		name, sddl, want string
	}{
		{
			name: "OwnerRightsTrustedOwner",
			sddl: "O:SYD:AI(A;;FA;;;OW)" + inheritedFile,
			want: "|",
		},
		{
			name: "OwnerRightsUntrustedOwner",
			sddl: "O:BUD:AI(A;;FA;;;OW)" + inheritedFile,
			want: "owner is BU|entry for OW allows more than reading: (A;;FA;;;OW)",
		},
		{
			name: "CallbackObjectDenyIgnored",
			sddl: "O:BAD:AI(ZD;;FA;bf967aba-0de6-11d0-a285-00aa003049e2;;WD;TRUE)" + inheritedFile,
			want: "|",
		},
		{
			name: "WriteEntry",
			sddl: "O:BAD:AI(A;;0x1301bf;;;BU)" + inheritedFile,
			want: "|entry for BU allows more than reading: (A;;0x1301bf;;;BU)",
		},
	} {
		expr := fmt.Sprintf("& { $p = Get-GooGetSddlProblems %s 'entry' $false; $p.Owner + '|' + $p.Dacl }", psQuote(tc.sddl))
		cases = append(cases, evalCase{name: tc.name, expr: expr, want: tc.want})
	}
	checkEvalCases(t, cases)
}

// trustCasesFile is the decision table that install.ps1 shares with the Go
// checks of the googet root.
const trustCasesFile = "testdata/root_trust_cases.txt"

// trustCase is one row of trustCasesFile.
type trustCase struct {
	line                       int
	scope, kind, verdict, sddl string
}

func (c trustCase) String() string {
	return fmt.Sprintf("%s line %d: %s %s %s", trustCasesFile, c.line, c.scope, c.kind, c.sddl)
}

// readTrustCases returns the rows of trustCasesFile.
func readTrustCases(t *testing.T) []trustCase {
	t.Helper()
	data, err := os.ReadFile(trustCasesFile)
	if err != nil {
		t.Fatal(err)
	}
	var cases []trustCase
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 4 {
			t.Fatalf("%s line %d: got %d fields, want 4", trustCasesFile, i+1, len(fields))
		}
		c := trustCase{line: i + 1, scope: fields[0], kind: fields[1], verdict: fields[2], sddl: fields[3]}
		if !slices.Contains([]string{"root", "entry"}, c.scope) || !slices.Contains([]string{"dir", "file", "link", "hardlink"}, c.kind) ||
			!slices.Contains([]string{"trusted", "repair-owner", "repair-dacl", "refuse"}, c.verdict) {
			t.Fatalf("%s: unknown scope, kind or verdict", c)
		}
		cases = append(cases, c)
	}
	if len(cases) == 0 {
		t.Fatalf("%s has no cases", trustCasesFile)
	}
	return cases
}

// trustVerdictAdapter defines Get-TestTrustVerdict inside a test PowerShell
// session to map Get-GooGetSddlProblems to the verdict names in
// testdata/root_trust_cases.txt. It returns "repair-owner+repair-dacl" when
// both problems are reported, matching Go's rootVerdict and entryVerdict so
// false-positive DACL errors on repair-owner rows cannot pass undetected.
const trustVerdictAdapter = "function Get-TestTrustVerdict([string]$scope, [string]$kind, [string]$sddl) { " +
	"if ((@('link', 'hardlink') -ccontains $kind) -or (($scope -ceq 'root') -and ($kind -cne 'dir'))) { return 'refuse' }; " +
	"$problems = Get-GooGetSddlProblems $sddl $scope ($kind -ceq 'dir'); " +
	"if ($problems.Owner -and $problems.Dacl) { return 'repair-owner+repair-dacl' }; " +
	"if ($problems.Owner) { return 'repair-owner' }; " +
	"if ($problems.Dacl) { return 'repair-dacl' }; " +
	"return 'trusted' }"

// TestInstallScriptTrustTable checks that install.ps1 reaches the verdict of
// every row of trustCasesFile from the row's descriptor and kind. The Windows
// tests check the rows whose descriptors can be set on files too.
func TestInstallScriptTrustTable(t *testing.T) {
	var cases []evalCase
	for _, c := range readTrustCases(t) {
		cases = append(cases, evalCase{
			name: c.String(),
			expr: fmt.Sprintf("Get-TestTrustVerdict %s %s %s", psQuote(c.scope), psQuote(c.kind), psQuote(c.sddl)),
			want: c.verdict,
		})
	}
	// Dual-problem descriptors must report both problems instead of masking a
	// DACL error behind repair-owner.
	for _, tc := range []struct{ name, scope, kind, sddl string }{
		{
			name:  "RootBothProblems",
			scope: "root",
			kind:  "dir",
			sddl:  "O:BUG:SYD:PAI(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;0x1301bf;;;BU)",
		},
		{
			name:  "EntryBothProblems",
			scope: "entry",
			kind:  "file",
			sddl:  "O:BUD:AI(A;;FA;;;OW)(A;ID;FA;;;BA)(A;ID;FA;;;SY)(A;ID;0x1200a9;;;BU)",
		},
	} {
		cases = append(cases, evalCase{
			name: tc.name,
			expr: fmt.Sprintf("Get-TestTrustVerdict %s %s %s", psQuote(tc.scope), psQuote(tc.kind), psQuote(tc.sddl)),
			want: "repair-owner+repair-dacl",
		})
	}
	checkEvalCasesWithSetup(t, []string{trustVerdictAdapter}, cases)
}

func TestInstallScriptRepairedACEs(t *testing.T) {
	canonical := strings.Join(canonicalRootACEs, "")
	var cases []evalCase
	for _, tc := range []struct{ name, sddl, want string }{
		{name: "Canonical", sddl: "O:BAD:P" + canonical, want: canonical},
		{name: "NullDACL", sddl: "O:BAD:NO_ACCESS_CONTROL", want: canonical},
		{name: "NoDACL", sddl: "O:BA", want: canonical},
		{name: "Unparsable", sddl: "garbage", want: canonical},
		{name: "ReadOnlyKept", sddl: "O:BUD:P(A;OICI;FA;;;BU)(A;OICI;FR;;;S-1-5-21-1-2-3-500)(A;OICI;0x1200a9;;;WD)", want: canonical + "(A;OICI;0x120089;;;S-1-5-21-1-2-3-500)(A;OICI;0x1200a9;;;WD)"},
		{name: "InheritedReadOnlyKept", sddl: "O:BAD:AI(A;OICIID;0x1200a9;;;WD)(A;OICIIOID;GA;;;CO)(A;CIID;0x116;;;BU)", want: canonical + "(A;OICI;0x1200a9;;;WD)"},
		{name: "CanonicalDuplicatesDropped", sddl: "O:BAD:AI(A;OICIID;FA;;;BA)(A;OICIID;FA;;;SY)(A;OICIID;0x1200a9;;;BU)(A;OICI;0x1200a9;;;S-1-5-32-545)", want: canonical},
		{name: "InheritOnlyGenericRead", sddl: "O:BAD:P(A;OICIIO;GRGX;;;WD)", want: canonical + "(A;OICIIO;0xa0000000;;;WD)"},
		{name: "GenericReadNotInheritOnly", sddl: "O:BAD:P(A;OICI;GR;;;WD)", want: canonical},
		{name: "NotInheritableLosesNoPropagate", sddl: "O:BAD:P(A;NP;0x1200a9;;;WD)", want: canonical + "(A;;0x1200a9;;;WD)"},
		{name: "InheritOnlyNotInheritableDropped", sddl: "O:BAD:P(A;IO;0x1200a9;;;WD)", want: canonical},
		{name: "CanonicalTrusteesReadOnlyDropped", sddl: "O:BAD:P(A;;0x1200a9;;;BA)(A;;0x1200a9;;;SY)(A;OICIIOID;0x1200a9;;;BU)(A;;FA;;;BU)", want: canonical},
		{name: "TrustedInstallerReadOnlyKept", sddl: "O:BAD:P(A;;0x1200a9;;;S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464)(A;;FA;;;BU)", want: canonical + "(A;;0x1200a9;;;S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464)"},
		{name: "DroppedEntries", sddl: "O:BAD:P(D;;0x2;;;WD)(A;OICI;0x1301bf;;;AU)(A;OICI;0x1200a9;;;OW)(A;OICI;0;;;WD)(A;OICI;KA;;;WD)", want: canonical},
		{name: "Deduplicated", sddl: "O:BAD:P(A;OICI;FR;;;WD)(A;CIOI;0x120089;;;S-1-1-0)", want: canonical + "(A;OICI;0x120089;;;WD)"},
	} {
		cases = append(cases, evalCase{name: tc.name, expr: "(Get-GooGetRepairedAces " + psQuote(tc.sddl) + ") -join ''", want: tc.want})
	}
	checkEvalCases(t, cases)
}

func TestInstallScriptInheritedACEs(t *testing.T) {
	var cases []evalCase
	for _, tc := range []struct {
		name   string
		parent []string
		isDir  bool
		want   string
	}{
		{
			name:   "FileFiltersByOIAndMapsGeneric",
			parent: []string{"(A;OICIID;0x1200a9;;;BU)", "(A;OI;FR;;;WD)", "(A;CI;0x1200a9;;;AU)", "(A;;0x1200a9;;;WD)", "(A;OICIIO;GRGX;;;S-1-5-21-1-2-3-500)"},
			isDir:  false,
			want:   "(A;;0x1200a9;;;BU)(A;;0x120089;;;WD)(A;;0x1200a9;;;S-1-5-21-1-2-3-500)",
		},
		{
			name:   "DirectoryFiltersByCIAndOIIO",
			parent: []string{"(A;OICIID;0x1200a9;;;BU)", "(A;CI;FR;;;WD)", "(A;OI;GR;;;AU)", "(A;CINP;0x1200a9;;;S-1-5-21-1-2-3-500)", "(A;OINP;0x1200a9;;;S-1-5-21-1-2-3-501)", "(A;;0x1200a9;;;WD)"},
			isDir:  true,
			want:   "(A;OICI;0x1200a9;;;BU)(A;CI;0x120089;;;WD)(A;OIIO;0x80000000;;;AU)(A;;0x1200a9;;;S-1-5-21-1-2-3-500)",
		},
	} {
		quoted := make([]string, len(tc.parent))
		for i, a := range tc.parent {
			quoted[i] = psQuote(a)
		}
		dirFlag := "$false"
		if tc.isDir {
			dirFlag = "$true"
		}
		expr := fmt.Sprintf("(Get-GooGetInheritedAces @(%s) %s) -join ''", strings.Join(quoted, ", "), dirFlag)
		cases = append(cases, evalCase{name: tc.name, expr: expr, want: tc.want})
	}
	checkEvalCases(t, cases)
}

func TestInstallScriptRemovedACEWarnings(t *testing.T) {
	const (
		rootReason  = "Only read access is kept for SIDs other than Administrators, SYSTEM and TrustedInstaller."
		entryReason = "Explicit entries are replaced with permissions inherited from the parent directory."
	)
	var cases []evalCase
	for _, tc := range []struct {
		name   string
		sddl   string
		kept   []string
		reason string
		want   string
	}{
		{name: "None", sddl: "O:BAD:P(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;WD)", kept: []string{"(A;OICI;0x1200a9;;;WD)"}, want: ""},
		{name: "CoveredByCanonical", sddl: "O:BAD:P(A;;0x1200a9;;;BU)(A;OICI;FR;;;BU)(A;OICIIO;GRGX;;;BU)", kept: []string{"(A;OICI;0x1200a9;;;BU)"}, want: ""},
		{name: "WriteEntry", sddl: "O:BAD:P(A;OICI;FA;;;BA)(A;OICI;0x1301bf;;;BU)", want: "Warning: removing the access entry (A;OICI;0x1301bf;;;BU) for BU from C:\\x. " + rootReason},
		{name: "WriteNotCoveredByCanonical", sddl: "O:BAD:P(A;OICI;0x1301bf;;;BU)", kept: []string{"(A;OICI;0x1200a9;;;BU)"}, want: "Warning: removing the access entry (A;OICI;0x1301bf;;;BU) for BU from C:\\x. " + rootReason},
		{name: "DenyEntry", sddl: "O:BAD:P(D;;0x2;;;WD)", want: "Warning: removing the access entry (D;;0x2;;;WD) for WD from C:\\x. " + rootReason},
		{name: "InheritedAndTrustedSkipped", sddl: "O:BAD:AI(A;CIID;0x116;;;BU)(A;OICI;0x1200a9;;;BA)(D;;FA;;;SY)", want: ""},
		{
			name:   "EntryResetSkipsParentInheritedReadOnly",
			sddl:   "O:BAD:P(A;;FA;;;BA)(A;;0x1200a9;;;BU)(A;;FR;;;S-1-5-21-1-2-3-500)(A;;0x1200a9;;;WD)(A;;0x1301bf;;;BU)",
			kept:   []string{"(A;;0x1200a9;;;BU)", "(A;;0x120089;;;S-1-5-21-1-2-3-500)"},
			reason: entryReason,
			want:   "Warning: removing the access entry (A;;0x1200a9;;;WD) for WD from C:\\x. " + entryReason + "|Warning: removing the access entry (A;;0x1301bf;;;BU) for BU from C:\\x. " + entryReason,
		},
		{
			name:   "EntryResetFileSubsetCoveredByInheritedRX",
			sddl:   "O:BAD:P(A;;FR;;;BU)(A;;0x1301bf;;;AU)",
			kept:   []string{"(A;;0x1200a9;;;BU)"},
			reason: entryReason,
			want:   "Warning: removing the access entry (A;;0x1301bf;;;AU) for AU from C:\\x. " + entryReason,
		},
		{
			name:   "EntryResetFileWarnsWhenInheritedLacksExecute",
			sddl:   "O:BAD:P(A;;0x1200a9;;;WD)",
			kept:   []string{"(A;;0x120089;;;WD)"},
			reason: entryReason,
			want:   "Warning: removing the access entry (A;;0x1200a9;;;WD) for WD from C:\\x. " + entryReason,
		},
	} {
		quoted := make([]string, len(tc.kept))
		for i, k := range tc.kept {
			quoted[i] = psQuote(k)
		}
		keptExpr := "@(" + strings.Join(quoted, ", ") + ")"
		var expr string
		if tc.reason != "" {
			expr = fmt.Sprintf("(Write-GooGetRemovedAceWarnings 'C:\\x' %s %s %s 6>&1) -join '|'", psQuote(tc.sddl), keptExpr, psQuote(tc.reason))
		} else {
			expr = fmt.Sprintf("(Write-GooGetRemovedAceWarnings 'C:\\x' %s %s 6>&1) -join '|'", psQuote(tc.sddl), keptExpr)
		}
		cases = append(cases, evalCase{name: tc.name, expr: expr, want: tc.want})
	}
	checkEvalCases(t, cases)
}

func TestInstallScriptSystemPathResolution(t *testing.T) {
	// install.ps1 must not rely on $env:SystemRoot or $env:ProgramFiles for
	// privileged tools or the ACL staging parent.
	src, err := os.ReadFile(installScriptPath(t))
	if err != nil {
		t.Fatal(err)
	}
	envPathRef := regexp.MustCompile(`(?i)\$(?:\{)?env:(?:SystemRoot|ProgramFiles)\b`)
	for i, line := range strings.Split(string(src), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if m := envPathRef.FindString(line); m != "" {
			t.Errorf("install.ps1:%d references %s; resolve privileged paths from HKLM instead", i+1, m)
		}
	}

	dir := t.TempDir()
	sys32 := filepath.Join(dir, "System32")
	if err := os.Mkdir(sys32, 0755); err != nil {
		t.Fatal(err)
	}
	toolFile := filepath.Join(sys32, "icacls.exe")
	if err := os.WriteFile(toolFile, nil, 0644); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(sys32, "subdir")
	if err := os.Mkdir(subDir, 0755); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing")

	mockReg := func(wantPath, wantName, body string) string {
		return fmt.Sprintf("function Get-ItemProperty { param([string]$LiteralPath, [string]$Name, $ErrorAction) "+
			"if (($LiteralPath -cne %s) -or ($Name -cne %s)) { throw \"unexpected registry query $LiteralPath $Name\" }; %s }",
			psQuote(wantPath), psQuote(wantName), body)
	}
	mockSysRoot := func(body string) string {
		return mockReg(`HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion`, "SystemRoot", body)
	}
	mockProgFiles := func(body string) string {
		return mockReg(`HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion`, "ProgramFilesDir", body)
	}

	cases := []evalCase{
		{
			name: "SystemToolNullProps",
			expr: "& { " + mockSysRoot("return $null") + "; Get-GooGetSystemTool 'icacls.exe' }",
			want: "ERROR: Cannot locate the Windows directory.",
		},
		{
			name: "SystemToolEmptyDir",
			expr: "& { " + mockSysRoot("return @{ SystemRoot = '' }") + "; Get-GooGetSystemTool 'icacls.exe' }",
			want: "ERROR: Cannot locate the Windows directory.",
		},
		{
			name: "SystemToolWhitespaceDir",
			expr: "& { " + mockSysRoot("return @{ SystemRoot = '   ' }") + "; Get-GooGetSystemTool 'icacls.exe' }",
			want: "ERROR: Cannot locate the Windows directory.",
		},
		{
			name: "SystemToolNonStringDir",
			expr: "& { " + mockSysRoot("return @{ SystemRoot = @('a', 'b') }") + "; Get-GooGetSystemTool 'icacls.exe' }",
			want: "ERROR: Cannot locate the Windows directory.",
		},
		{
			name: "SystemToolRegistryFailure",
			expr: "& { " + mockSysRoot("throw 'registry read failed'") + "; Get-GooGetSystemTool 'icacls.exe' }",
			want: "ERROR: registry read failed",
		},
		{
			name: "SystemToolMissingWindowsDir",
			expr: "& { " + mockSysRoot("return @{ SystemRoot = "+psQuote(missing)+" }") + "; Get-GooGetSystemTool 'icacls.exe' }",
			want: "ERROR: Cannot find the Windows directory:",
		},
		{
			name: "SystemToolWindowsDirIsFile",
			expr: "& { " + mockSysRoot("return @{ SystemRoot = "+psQuote(toolFile)+" }") + "; Get-GooGetSystemTool 'icacls.exe' }",
			want: "ERROR: Cannot find the Windows directory:",
		},
		{
			name: "SystemToolMissingFile",
			expr: "& { " + mockSysRoot("return @{ SystemRoot = "+psQuote(dir)+" }") + "; Get-GooGetSystemTool 'missing.exe' }",
			want: "ERROR: Required system tool not found:",
		},
		{
			name: "SystemToolIsDirectory",
			expr: "& { " + mockSysRoot("return @{ SystemRoot = "+psQuote(dir)+" }") + "; Get-GooGetSystemTool 'subdir' }",
			want: "ERROR: Required system tool not found:",
		},
		{
			name: "SystemToolValid",
			expr: "& { " + mockSysRoot("return @{ SystemRoot = "+psQuote(dir)+" }") + "; Get-GooGetSystemTool 'icacls.exe' }",
			want: toolFile,
		},
		{
			name: "ProgramFilesNullProps",
			expr: "& { " + mockProgFiles("return $null") + "; Get-GooGetProgramFilesDir }",
			want: "ERROR: Cannot locate the Program Files directory.",
		},
		{
			name: "ProgramFilesEmpty",
			expr: "& { " + mockProgFiles("return @{ ProgramFilesDir = '' }") + "; Get-GooGetProgramFilesDir }",
			want: "ERROR: Cannot locate the Program Files directory.",
		},
		{
			name: "ProgramFilesWhitespace",
			expr: "& { " + mockProgFiles("return @{ ProgramFilesDir = '   ' }") + "; Get-GooGetProgramFilesDir }",
			want: "ERROR: Cannot locate the Program Files directory.",
		},
		{
			name: "ProgramFilesNonString",
			expr: "& { " + mockProgFiles("return @{ ProgramFilesDir = @('a', 'b') }") + "; Get-GooGetProgramFilesDir }",
			want: "ERROR: Cannot locate the Program Files directory.",
		},
		{
			name: "ProgramFilesRegistryFailure",
			expr: "& { " + mockProgFiles("throw 'registry read failed'") + "; Get-GooGetProgramFilesDir }",
			want: "ERROR: registry read failed",
		},
		{
			name: "ProgramFilesMissing",
			expr: "& { " + mockProgFiles("return @{ ProgramFilesDir = "+psQuote(missing)+" }") + "; Get-GooGetProgramFilesDir }",
			want: "ERROR: Cannot find the Program Files directory:",
		},
		{
			name: "ProgramFilesIsFile",
			expr: "& { " + mockProgFiles("return @{ ProgramFilesDir = "+psQuote(toolFile)+" }") + "; Get-GooGetProgramFilesDir }",
			want: "ERROR: Cannot find the Program Files directory:",
		},
		{
			name: "ProgramFilesValid",
			expr: "& { " + mockProgFiles("return @{ ProgramFilesDir = "+psQuote(dir)+" }") + "; Get-GooGetProgramFilesDir }",
			want: dir,
		},
	}
	checkEvalCases(t, cases)
}

// simulateHostCommandMode makes hostCommandMode report mode for every host
// until the test ends.
func simulateHostCommandMode(t *testing.T, mode string) {
	t.Helper()
	orig := hostCommandMode
	hostCommandMode = func(psHost) string { return mode }
	t.Cleanup(func() {
		hostCommandMode = orig
		hostCommandModes.Clear()
	})
}

func TestHostCommandModeProbe(t *testing.T) {
	t.Cleanup(hostCommandModes.Clear)
	missing := filepath.Join(t.TempDir(), "missing-pwsh")
	for _, h := range []psHost{{name: "NotFound"}, {name: "Missing", exe: missing}} {
		if got := hostCommandMode(h); got != "" {
			t.Errorf("hostCommandMode(%+v) = %q, want empty", h, got)
		}
	}
	if mode, ok := hostCommandModes.Load(missing); !ok || mode != "" {
		t.Errorf("cached mode for %s = %v, %v, want empty, true", missing, mode, ok)
	}
	for _, h := range powerShellHosts() {
		t.Run(h.name, func(t *testing.T) {
			requireHost(t, h)
			if got := hostCommandMode(h); got != fullLanguage && got != constrainedLanguage {
				t.Errorf("hostCommandMode(%s) = %q, want %s or %s", h.name, got, fullLanguage, constrainedLanguage)
			}
		})
	}
}

func TestCommandArgsUnderEnforcedPolicy(t *testing.T) {
	const assignment = "$ExecutionContext.SessionState.LanguageMode = 'ConstrainedLanguage'"
	h := psHost{name: "FakeHost", exe: "fake"}
	for _, tc := range []struct {
		hostMode string
		kind     runnerKind
		want     bool
	}{
		{hostMode: fullLanguage, kind: constrainedCommand, want: true},
		{hostMode: "", kind: constrainedCommand, want: true},
		{hostMode: constrainedLanguage, kind: constrainedCommand, want: false},
		{hostMode: fullLanguage, kind: fullCommand, want: false},
		{hostMode: constrainedLanguage, kind: fullCommand, want: false},
	} {
		t.Run(fmt.Sprintf("%s/Host%s", tc.kind, tc.hostMode), func(t *testing.T) {
			simulateHostCommandMode(t, tc.hostMode)
			args := scriptRunner{host: h, runnerKind: tc.kind}.commandArgs("Write-Output 'body'")
			command := args[len(args)-1]
			if got := strings.Contains(command, assignment); got != tc.want {
				t.Errorf("command sets ConstrainedLanguage = %v, want %v: %s", got, tc.want, command)
			}
			if !strings.Contains(command, "Write-Output 'body'") || !strings.Contains(command, languageModeMarker) {
				t.Errorf("command lacks the body or the language mode line: %s", command)
			}
		})
	}
}

func TestInstallScriptPathUnderEnforcedPolicy(t *testing.T) {
	repoScript, err := filepath.Abs("install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(repoScript)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("NotEnforced", func(t *testing.T) {
		simulateHostCommandMode(t, fullLanguage)
		if got := installScriptPath(t); got != repoScript {
			t.Errorf("installScriptPath = %s, want %s", got, repoScript)
		}
	})
	t.Run("Enforced", func(t *testing.T) {
		simulateHostCommandMode(t, constrainedLanguage)
		got := installScriptPath(t)
		if got == repoScript || filepath.Base(got) != "install.ps1" {
			t.Fatalf("installScriptPath = %s, want a copy named install.ps1 outside %s", got, filepath.Dir(repoScript))
		}
		b, err := os.ReadFile(got)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(b, want) {
			t.Errorf("%s differs from %s", got, repoScript)
		}
	})
}

// simulateFileCanary makes fileCanary return c for every host until the test
// ends.
func simulateFileCanary(t *testing.T, c fileCanaryResult) {
	t.Helper()
	orig := fileCanary
	fileCanary = func(psHost, string) fileCanaryResult { return c }
	t.Cleanup(func() {
		fileCanary = orig
		fileCanaryResults.Clear()
	})
}

// simulateCanary makes runCanary return c for every runner until the test
// ends.
func simulateCanary(t *testing.T, c canaryResult) {
	t.Helper()
	orig := runCanary
	runCanary = func(scriptRunner, string) canaryResult { return c }
	t.Cleanup(func() {
		runCanary = orig
		canaryResults.Clear()
	})
}

func TestRanInFullLanguageUnderPolicy(t *testing.T) {
	h := psHost{name: "FakeHost", exe: "fake"}
	completed := canaryResult{problem: "canary completed", completed: true}
	for _, tc := range []struct {
		name     string
		c        canaryResult
		kind     runnerKind
		hostMode string
		want     bool
	}{
		{name: "CompletedUnderPolicy", c: completed, kind: constrainedCommand, hostMode: constrainedLanguage, want: true},
		{name: "Blocked", c: canaryResult{}, kind: constrainedCommand, hostMode: constrainedLanguage},
		{name: "Broken", c: canaryResult{problem: "canary broken"}, kind: constrainedCommand, hostMode: constrainedLanguage},
		{name: "CompletedNoProblem", c: canaryResult{completed: true}, kind: constrainedCommand, hostMode: constrainedLanguage},
		{name: "NotEnforced", c: completed, kind: constrainedCommand, hostMode: fullLanguage},
		{name: "HostModeUnknown", c: completed, kind: constrainedCommand, hostMode: ""},
		{name: "FullLanguageRunner", c: completed, kind: fullCommand, hostMode: constrainedLanguage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			simulateHostCommandMode(t, tc.hostMode)
			r := scriptRunner{host: h, runnerKind: tc.kind}
			if got := tc.c.ranInFullLanguageUnderPolicy(r); got != tc.want {
				t.Errorf("%+v.ranInFullLanguageUnderPolicy(%s) with host mode %q = %v, want %v", tc.c, r, tc.hostMode, got, tc.want)
			}
		})
	}
}

func TestClassifyFileCanary(t *testing.T) {
	h := psHost{name: "FakeHost"}
	failed := errors.New("exit status 1")
	blockedOut := "Cannot invoke method. Method invocation is supported only on core types in this language mode."
	for _, tc := range []struct {
		name        string
		out         string
		err         error
		wantProblem bool
		wantBlocked bool
	}{
		{name: "Completed", out: canaryCompleted + "\r\n"},
		{name: "Blocked", out: blockedOut, err: failed, wantProblem: true, wantBlocked: true},
		{name: "CompletedNonzeroExit", out: canaryCompleted + "\r\n", err: failed, wantProblem: true},
		{name: "CompletedWithSignature", out: blockedOut + "\r\n" + canaryCompleted, err: failed, wantProblem: true},
		{name: "OtherError", out: "The term 'x' is not recognized", err: failed, wantProblem: true},
		{name: "NoOutput", wantProblem: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyFileCanary(h, tc.out, tc.err)
			if (got.problem != "") != tc.wantProblem || got.blocked != tc.wantBlocked {
				t.Errorf("classifyFileCanary(%q, %v) = %+v, want problem %v, blocked %v", tc.out, tc.err, got, tc.wantProblem, tc.wantBlocked)
			}
		})
	}
}

func TestFileCanaryProbe(t *testing.T) {
	t.Cleanup(fileCanaryResults.Clear)
	missing := filepath.Join(t.TempDir(), "missing-pwsh")
	if got := fileCanary(psHost{name: "Missing", exe: missing}, t.TempDir()); got.problem == "" || got.blocked {
		t.Errorf("fileCanary(%s) = %+v, want a problem, not blocked", missing, got)
	}
	if c, ok := fileCanaryResults.Load(missing); !ok || c.(fileCanaryResult).problem == "" || c.(fileCanaryResult).blocked {
		t.Errorf("cached result for %s = %+v, %v, want a problem, not blocked, true", missing, c, ok)
	}
	for _, h := range powerShellHosts() {
		t.Run(h.name, func(t *testing.T) {
			requireHost(t, h)
			c := fileCanary(h, t.TempDir())
			// Without an enforcing policy, every script runs in FullLanguage.
			if !enforcesConstrainedLanguage(h) && c != (fileCanaryResult{}) {
				t.Errorf("fileCanary(%s) = %+v, want no problem", h.name, c)
			}
			if got := fileCanary(h, filepath.Join(t.TempDir(), "unused")); got != c {
				t.Errorf("second fileCanary(%s) = %+v, want the cached %+v", h.name, got, c)
			}
		})
	}
}

// policyHelperEnv names the case that TestInstallScriptPolicyHelper runs in a
// child test process.
const policyHelperEnv = childEnvPrefix + "POLICY_HELPER"

// TestInstallScriptPolicyHelper runs the case named by policyHelperEnv as if
// every PowerShell host enforced ConstrainedLanguage for -Command, so that
// TestInstallScriptEnforcedPolicySkips can check whether it skips or fails.
// It does nothing when policyHelperEnv is unset.
func TestInstallScriptPolicyHelper(t *testing.T) {
	name := os.Getenv(policyHelperEnv)
	if name == "" {
		return
	}
	simulateHostCommandMode(t, constrainedLanguage)
	fake := psHost{name: "FakeHost", exe: "fake"}
	blocked := fileCanaryResult{problem: "canary blocked", blocked: true}
	// A canary that completes in a ConstrainedLanguage runner, as it does
	// where scripts in the test's temporary directory run in FullLanguage.
	// The cases that use it fake runCanary with it, so that their outcome
	// doesn't depend on whether this machine's policy also constrains the
	// temporary directory.
	completed := canaryResult{problem: "canary completed", completed: true}
	switch name {
	case "FullLanguageCommand":
		requireFullLanguage(t, scriptRunner{host: fake, runnerKind: fullCommand})
	case "FullLanguageFile":
		simulateFileCanary(t, fileCanaryResult{})
		requireFullLanguage(t, scriptRunner{host: fake, runnerKind: fullFile})
	case "FullLanguageFileBlocked":
		simulateFileCanary(t, blocked)
		requireFullLanguage(t, scriptRunner{host: fake, runnerKind: fullFile})
	case "FullLanguageFileBroken":
		simulateFileCanary(t, fileCanaryResult{problem: "canary broken"})
		requireFullLanguage(t, scriptRunner{host: fake, runnerKind: fullFile})
	case "ConstrainedCommand":
		requireFullLanguage(t, scriptRunner{host: fake, runnerKind: constrainedCommand})
	case "ConstrainedCanary":
		simulateCanary(t, completed)
		requireConstrainedLanguage(t, scriptRunner{host: fake, runnerKind: constrainedCommand})
	case "CanaryTest":
		simulateCanary(t, completed)
		TestInstallScriptConstrainedLanguageCanary(t)
	case "ForEachRunner":
		forEachRunner(t, []runnerKind{fullCommand}, func(t *testing.T, r scriptRunner) {
			t.Errorf("%s %s ran", r.host.name, r)
		})
	case "ForEachRunnerFileBlocked":
		simulateFileCanary(t, blocked)
		forEachRunner(t, []runnerKind{fullFile}, func(t *testing.T, r scriptRunner) {
			t.Errorf("%s %s ran", r.host.name, r)
		})
	default:
		t.Fatalf("unknown %s case %q", policyHelperEnv, name)
	}
	t.Log("POLICY HELPER RETURNED")
}

func TestInstallScriptEnforcedPolicySkips(t *testing.T) {
	pwsh := powerShell7(t)
	// Fragments of the skip and failure messages.
	skipped := func(h string) string { return h + ": this machine's policy enforces ConstrainedLanguage for -Command" }
	failed := func(h string) string { return h + " enforces ConstrainedLanguage on GitHub Actions" }
	const helperReturn = "POLICY HELPER RETURNED"
	fileSkip := "--- SKIP: TestInstallScriptPolicyHelper/" + pwsh.name + "/" + fullFile.String()
	for _, tc := range []struct {
		name          string
		githubActions bool
		needsHost     bool
		// want are substrings of the child's output; status is the result
		// line of the helper test.
		status string
		want   []string
	}{
		{name: "FullLanguageCommand", status: "--- SKIP", want: []string{skipped("FakeHost"), fullLanguageCommandReason}},
		{name: "FullLanguageCommand", githubActions: true, status: "--- FAIL", want: []string{failed("FakeHost"), fullLanguageCommandReason}},
		{name: "FullLanguageFile", status: "--- PASS", want: []string{helperReturn}},
		{name: "FullLanguageFileBlocked", status: "--- SKIP", want: []string{skipped("FakeHost"), fullLanguageFileReason, "canary blocked"}},
		{name: "FullLanguageFileBlocked", githubActions: true, status: "--- FAIL", want: []string{failed("FakeHost"), fullLanguageFileReason, "canary blocked"}},
		{name: "FullLanguageFileBroken", status: "--- FAIL", want: []string{"precondition: canary broken"}},
		{name: "ConstrainedCommand", status: "--- PASS", want: []string{helperReturn}},
		{name: "ConstrainedCanary", status: "--- SKIP", want: []string{skipped("FakeHost"), tempDirFullLanguageReason}},
		{name: "ConstrainedCanary", githubActions: true, status: "--- FAIL", want: []string{failed("FakeHost"), tempDirFullLanguageReason}},
		{name: "CanaryTest", needsHost: true, status: "--- PASS", want: []string{"--- SKIP: TestInstallScriptPolicyHelper/" + pwsh.name + "/ConstrainedLanguage", tempDirFullLanguageReason, "--- SKIP: TestInstallScriptPolicyHelper/" + pwsh.name + "/FullLanguage", helperReturn}},
		{name: "ForEachRunner", needsHost: true, status: "--- PASS", want: []string{"--- SKIP: TestInstallScriptPolicyHelper/" + pwsh.name + "/FullLanguage", skipped(pwsh.name), fullLanguageCommandReason, helperReturn}},
		{name: "ForEachRunnerFileBlocked", needsHost: true, status: "--- PASS", want: []string{fileSkip, skipped(pwsh.name), fullLanguageFileReason, helperReturn}},
	} {
		name := tc.name
		if tc.githubActions {
			name += "OnGitHubActions"
		}
		t.Run(name, func(t *testing.T) {
			if tc.needsHost {
				requireHost(t, pwsh)
			}
			// skipUnderEnforcedPolicy treats an empty GITHUB_ACTIONS as unset.
			githubActions := ""
			if tc.githubActions {
				githubActions = "true"
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestInstallScriptPolicyHelper$", "-test.v", "-test.count=1")
			cmd.Env = childEnv(map[string]string{
				policyHelperEnv:  tc.name,
				"GITHUB_ACTIONS": githubActions,
				// Under -race, this avoids the race detector's exit delay in
				// every child run.
				"GORACE": strings.TrimSpace(os.Getenv("GORACE") + " atexit_sleep_ms=0"),
			})
			out, err := cmd.CombinedOutput()
			if gotFail := err != nil; gotFail != (tc.status == "--- FAIL") {
				t.Errorf("child error = %v, want status %s", err, tc.status)
			}
			for _, w := range append([]string{tc.status + ": TestInstallScriptPolicyHelper "}, tc.want...) {
				if !strings.Contains(string(out), w) {
					t.Errorf("child output lacks %q:\n%s", w, out)
				}
			}
		})
	}
}
