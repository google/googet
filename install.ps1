# Sets the owner and permissions of the GooGet root, then adds it to the
# machine GooGetRoot and Path environment variables.
#
# The owner is Administrators and the DACL is protected and holds exactly the
# entries in $rootAccess (canonicalRootACEs in install_script_test.go). Only
# well-known SIDs are used because account names are localized.
#
# The script must run under PowerShell Constrained Language Mode, so it uses
# only cmdlets, operators, core types and icacls.exe. install_script_test.go
# checks this statically, and the Windows tests run the script in that mode.
param(
  [string]$GooGetRoot = "${env:ProgramData}\GooGet",
  # Leaves the machine GooGetRoot and Path variables unchanged.
  [switch]$SkipEnvironment
)

$ErrorActionPreference = 'Stop'

# Imported by path so that a PSModulePath inherited from another PowerShell
# version cannot select an incompatible copy of the module.
Import-Module -Name (Join-Path (Join-Path $PSHOME 'Modules') 'Microsoft.PowerShell.Security')

$icacls = "$env:SystemRoot\System32\icacls.exe"

$administratorsSid = 'S-1-5-32-544'
$systemSid = 'S-1-5-18'
$usersSid = 'S-1-5-32-545'

# Rights are icacls simple rights; $sddlRights maps them to their SDDL form.
$rootAccess = @(
  @{ Sid = $administratorsSid; Alias = 'BA'; Rights = 'F' }
  @{ Sid = $systemSid; Alias = 'SY'; Rights = 'F' }
  @{ Sid = $usersSid; Alias = 'BU'; Rights = 'RX' }
)
$sddlRights = @{ F = 'FA'; RX = '0x1200a9' }

# ConvertTo-GooGetGrants and ConvertTo-GooGetAces return the icacls grant
# arguments and the SDDL entries for an access table such as $rootAccess.
# ConvertTo-GooGetAces maps the rights with $sddlRights.
function ConvertTo-GooGetGrants($access) {
  return @(foreach ($entry in $access) { "*$($entry.Sid):(OI)(CI)$($entry.Rights)" })
}
function ConvertTo-GooGetAces($access) {
  return @(foreach ($entry in $access) { "(A;OICI;$($sddlRights[$entry.Rights]);;;$($entry.Alias))" })
}

$canonicalGrants = @(ConvertTo-GooGetGrants $rootAccess)
$canonicalAces = @(ConvertTo-GooGetAces $rootAccess)

# The entries of the directory that holds the file for icacls /restore: those
# of the root for Administrators and SYSTEM.
$aclDirectoryAccess = @($rootAccess | Where-Object { @($administratorsSid, $systemSid) -contains $_.Sid })
$aclDirectoryGrants = @(ConvertTo-GooGetGrants $aclDirectoryAccess)
$aclDirectoryAces = @(ConvertTo-GooGetAces $aclDirectoryAccess)

# Prefix of the name of the temporary directory that Set-GooGetRootDacl
# creates in Program Files.
$aclDirectoryPrefix = 'GooGetAcl'

# FILE_ATTRIBUTE_DIRECTORY and FILE_ATTRIBUTE_REPARSE_POINT.
$directoryAttribute = 0x10
$reparsePointAttribute = 0x400

$reservedNamePattern = '^(CON|PRN|AUX|NUL|COM[1-9\u00B9\u00B2\u00B3]|LPT[1-9\u00B9\u00B2\u00B3]|CONIN\$|CONOUT\$) *(\..*)?$'

function Test-PathSegment([string]$segment) {
  # A trailing dot or space also rules out '.', '..' and blank segments.
  return ($segment -ne '') -and
      ($segment -notmatch '[<>:"/\\|?*\x00-\x1F]') -and
      ($segment -notmatch '[. ]$') -and
      ($segment -notmatch $reservedNamePattern)
}

# Returns $path as X:\segment\... or \\server\share\segment\... with
# backslashes and no trailing separator, or throws if it is not of that form.
function Resolve-GooGetRootPath([string]$path) {
  if ($path -notmatch '\S') {
    throw 'GooGetRoot must not be empty.'
  }
  $normalized = $path -replace '/', '\'
  if ($normalized -match '^([A-Za-z]:)\\(.*)$') {
    $prefix = $Matches[1]
    $rest = $Matches[2]
  } elseif ($normalized -match '^\\\\([^\\]+)\\([^\\]+)(?:\\(.*))?$') {
    $server = $Matches[1]
    $share = $Matches[2]
    $rest = $Matches[3]
    if (-not ((Test-PathSegment $server) -and (Test-PathSegment $share))) {
      throw "GooGetRoot must be an absolute path: $path"
    }
    $prefix = "\\$server\$share"
  } else {
    throw "GooGetRoot must be an absolute path: $path"
  }
  $rest = $rest -replace '\\+$', ''
  if ($rest -eq '') {
    throw "Refusing to use volume root $path as GooGetRoot."
  }
  $segments = @($rest -split '\\')
  foreach ($segment in $segments) {
    if (-not (Test-PathSegment $segment)) {
      throw "GooGetRoot must be an absolute path without empty, relative, reserved or invalid segments: $path"
    }
  }
  return $prefix + '\' + ($segments -join '\')
}

# Returns the parent and leaf of $path, a path returned by
# Resolve-GooGetRootPath, and whether the parent is a volume root, in which
# case it ends with a backslash.
function Split-GooGetPath([string]$path) {
  if ($path -notmatch '^(.*)\\([^\\]+)$') {
    throw "Cannot find the parent of $path."
  }
  $parent = $Matches[1]
  $leaf = $Matches[2]
  $parentIsVolumeRoot = $parent -match '^([A-Za-z]:|\\\\[^\\]+\\[^\\]+)$'
  if ($parentIsVolumeRoot) {
    $parent += '\'
  }
  return @{ Parent = $parent; Leaf = $leaf; ParentIsVolumeRoot = $parentIsVolumeRoot }
}

# Returns the item at $path, a path returned by Resolve-GooGetRootPath, or
# $null if it does not exist. A path is reported as absent only if its parent
# is absent or a listing of its parent does not contain it, so dangling links
# are reported as present and access errors fail closed.
function Get-ExistingItem([string]$path) {
  $item = Get-Item -LiteralPath $path -Force -ErrorAction SilentlyContinue
  if ($null -ne $item) {
    return $item
  }
  $split = Split-GooGetPath $path
  $parent = $split.Parent
  $leaf = $split.Leaf
  if (-not $split.ParentIsVolumeRoot) {
    $parentItem = Get-ExistingItem $parent
    if (($null -eq $parentItem) -or (-not $parentItem.PSIsContainer)) {
      return $null
    }
  }
  foreach ($child in @(Get-ChildItem -LiteralPath $parent -Force)) {
    if ($child.Name -eq $leaf) {
      return $child
    }
  }
  return $null
}

function Assert-RegularDirectory([string]$path) {
  $item = Get-ExistingItem $path
  if ($null -eq $item) {
    throw "Refusing to use $path because it does not exist."
  }
  $attrs = [int]$item.Attributes
  if ((($attrs -band $directoryAttribute) -eq 0) -or (($attrs -band $reparsePointAttribute) -ne 0)) {
    throw "Refusing to use $path because it is not a regular directory (attributes: $($item.Attributes))."
  }
}

function Assert-RegularFileIfPresent([string]$path) {
  $item = Get-ExistingItem $path
  if ($null -eq $item) {
    return
  }
  $attrs = [int]$item.Attributes
  if ((($attrs -band $directoryAttribute) -ne 0) -or (($attrs -band $reparsePointAttribute) -ne 0)) {
    throw "Refusing to use $path because it is not a regular file (attributes: $($item.Attributes))."
  }
}

# Checks that the existing directory $path is not a volume root and that
# Windows resolves it to the same path.
function Assert-ResolvedPath([string]$path) {
  $item = Get-Item -LiteralPath $path -Force
  if ($null -eq $item.Parent) {
    throw "Refusing to use volume root $($item.FullName) as GooGetRoot."
  }
  if ($item.FullName -eq $path) {
    return
  }
  $resolved = @($item.FullName -split '\\')
  $expected = @($path -split '\\')
  $same = $resolved.Count -eq $expected.Count
  for ($i = 0; $same -and ($i -lt $expected.Count); $i++) {
    # Windows PowerShell expands 8.3 short names in FullName.
    $same = ($resolved[$i] -eq $expected[$i]) -or ($expected[$i] -match '~')
  }
  if (-not $same) {
    throw "Refusing to use $path because it resolves to $($item.FullName)."
  }
}

function Get-GooGetRootSddl([string]$path) {
  return (Get-Acl -LiteralPath $path).Sddl
}

# Returns the owner, DACL flags and DACL entries of an SDDL string, or $null if
# it cannot be parsed.
function ConvertFrom-GooGetSddl([string]$sddl) {
  $sid = '(?:[A-Z]{2}|S(?:-[0-9]+)+)'
  $acl = '[A-Z_]*(?:\([^()]*\))*'
  if ($sddl -cnotmatch "^(?:O:(?<owner>$sid))?(?:G:$sid)?(?:D:(?<flags>[A-Z_]*)(?<aces>(?:\([^()]*\))*))?(?:S:$acl)?$") {
    return $null
  }
  return @{
    Owner = $Matches['owner']
    Flags = $Matches['flags']
    Aces = @($Matches['aces'] -split '(?<=\))' | Where-Object { $_ -ne '' })
  }
}

# Returns the trustee field of an SDDL access control entry.
function Get-AceTrustee([string]$ace) {
  return @(($ace -replace '^\(|\)$', '') -split ';')[5]
}

# Returns an empty string if $sddl has the owner Administrators and a
# protected DACL with exactly the entries $expected, which are the canonical
# ones by default, or a description of the first difference otherwise.
function Get-GooGetSddlProblem([string]$sddl, [string[]]$expected = $canonicalAces) {
  $parsed = ConvertFrom-GooGetSddl $sddl
  if ($null -eq $parsed) {
    return "cannot parse $sddl"
  }
  if (-not $parsed.Owner) {
    return 'owner is missing'
  }
  if (($parsed.Owner -cne 'BA') -and ($parsed.Owner -cne $administratorsSid)) {
    return "owner is $($parsed.Owner)"
  }
  if ($null -eq $parsed.Flags) {
    return 'DACL is missing'
  }
  if ($parsed.Flags -cmatch 'NO_ACCESS_CONTROL') {
    return 'DACL is NULL'
  }
  if ($parsed.Flags -cnotmatch 'P') {
    return 'DACL is not protected'
  }
  $aces = $parsed.Aces
  if ($aces.Count -ne $expected.Count) {
    return "DACL has $($aces.Count) entries"
  }
  foreach ($ace in $aces) {
    if ($expected -cnotcontains $ace) {
      return "unexpected entry for $(Get-AceTrustee $ace): $ace"
    }
    if (@($aces -ceq $ace).Count -ne 1) {
      return "duplicate entry $ace"
    }
  }
  return ''
}

# Returns an empty string if the owner and DACL of $path are canonical, or a
# description of the first difference otherwise.
function Get-GooGetRootAclProblem([string]$path) {
  return Get-GooGetSddlProblem (Get-GooGetRootSddl $path)
}

# Runs icacls on $path without following a reparse point. $target, which is
# $path by default, names the entry whose permissions the call changes.
function Invoke-GooGetIcacls([string]$path, [string[]]$arguments, [string]$target = $path) {
  $global:LASTEXITCODE = 0
  & $icacls $path @arguments /L /Q | Out-Host
  if ($LASTEXITCODE -ne 0) {
    throw "Permissions on $target were not applied: icacls $($arguments -join ' ') exited with code $LASTEXITCODE."
  }
}

# Throws if the directory $directory has entries, naming the refused $action.
function Assert-EmptyDirectory([string]$directory, [string]$action) {
  if (@(Get-ChildItem -LiteralPath $directory -Force).Count -ne 0) {
    throw "Refusing to $action $directory because entries were added to it."
  }
}

# Removes $file, if it exists, and then the empty directory $directory. The
# directory is never removed recursively, because any other entries in it
# were not created by this script.
function Remove-GooGetAclDirectory([string]$directory, [string]$file) {
  Assert-RegularDirectory $directory
  Assert-RegularFileIfPresent $file
  if ($null -ne (Get-ExistingItem $file)) {
    Remove-Item -LiteralPath $file -Force
  }
  Assert-EmptyDirectory $directory 'remove'
  Remove-Item -LiteralPath $directory -Force
}

# Replaces the DACL of $root with the canonical one in a single write that
# leaves its owner, primary group and SACL unchanged. icacls cannot remove
# entries for SIDs that do not map to an account, and Get-Acl merges an
# entry into another entry of the same trustee that covers it, so the
# entries are not removed one by one. Instead, icacls /restore writes the
# canonical DACL from a file, and /L keeps it from following a reparse point
# at $root.
#
# The file is written to a new directory in Program Files that is first
# restricted to Administrators and SYSTEM, and it is read back before it is
# used. Only they can change it before icacls /restore reads it again; such
# a change is written to $root and then reported by the final check in
# Set-GooGetRootPermissions.
function Set-GooGetRootDacl([string]$root) {
  if (-not $env:ProgramFiles) {
    throw "Permissions on $root were not applied (ProgramFiles is not set)."
  }
  $split = Split-GooGetPath $root
  # The icacls /save format: the name of the entry, then its DACL in SDDL
  # form. P protects the DACL, and AI marks it as auto-inherited, as icacls
  # /inheritance:r does.
  $lines = @($split.Leaf, "D:PAI$($canonicalAces -join '')")
  $directory = Join-Path $env:ProgramFiles "$aclDirectoryPrefix$(Get-Random)"
  $file = Join-Path $directory 'acl.txt'
  # New-Item fails if the path exists.
  New-Item -ItemType Directory -Path $directory | Out-Null
  $written = $false
  try {
    Assert-RegularDirectory $directory
    Invoke-GooGetIcacls $directory @('/setowner', "*$administratorsSid")
    Assert-RegularDirectory $directory
    Invoke-GooGetIcacls $directory (@('/inheritance:r', '/grant:r') + $aclDirectoryGrants)
    Assert-RegularDirectory $directory
    $sddl = Get-GooGetRootSddl $directory
    $problem = Get-GooGetSddlProblem $sddl $aclDirectoryAces
    if ($problem) {
      throw "Refusing to use $directory ($problem): $sddl"
    }
    Assert-EmptyDirectory $directory 'use'
    Set-Content -LiteralPath $file -Value $lines -Encoding Unicode
    Assert-RegularFileIfPresent $file
    $content = @(Get-Content -LiteralPath $file -Encoding Unicode)
    if (($content.Count -ne 2) -or ($content[0] -cne $lines[0]) -or ($content[1] -cne $lines[1])) {
      throw "Permissions on $root were not applied (unexpected content in $file)."
    }
    Assert-RegularDirectory $root
    Invoke-GooGetIcacls $split.Parent @('/restore', $file) $root
    $written = $true
  } finally {
    # Unlike catch, finally also runs when the pipeline is stopped.
    try {
      Remove-GooGetAclDirectory $directory $file
    } catch {
      # A failed removal fails the repair if the DACL was written, and is
      # otherwise reported without hiding the first error.
      if ($written) {
        throw
      }
      Write-Host "Could not remove ${directory}: $($_.Exception.Message)"
    }
  }
}

function Set-GooGetRootPermissions([string]$root) {
  $root = Resolve-GooGetRootPath $root
  $created = $false
  if ($null -eq (Get-ExistingItem $root)) {
    New-Item -ItemType Directory -Path $root | Out-Null
    $created = $true
    Write-Host "Created $root."
  }
  $googetExe = "$root\googet.exe"
  Assert-RegularDirectory $root
  Assert-RegularFileIfPresent $googetExe
  Assert-ResolvedPath $root

  try {
    $problem = Get-GooGetRootAclProblem $root
  } catch {
    # Taking ownership below makes the descriptor readable.
    $problem = "cannot read permissions: $($_.Exception.Message)"
  }
  if ($problem) {
    Write-Host "Setting permissions on $root ($problem)."
    # Each step sets the owner, removes entries, sets canonical ones or adds
    # a deny entry, so no step grants more than the earlier entries plus the
    # canonical ones, unless an administrator changes the file that
    # Set-GooGetRootDacl writes.
    Invoke-GooGetIcacls $root @('/setowner', "*$administratorsSid")
    # Removes inherited entries and replaces the entries of the canonical
    # trustees, so that only explicit entries of other trustees remain until
    # the final write. This also protects the DACL, which must come
    # first: icacls applies the inheritable entries of the parent again when
    # it changes a DACL that is not protected.
    Invoke-GooGetIcacls $root (@('/inheritance:r', '/grant:r') + $canonicalGrants)
    # Denies deleting, renaming, changing the permissions or owner of, adding
    # entries to and writing data or attributes of the root itself to
    # everyone, so that it cannot be replaced or changed before
    # Set-GooGetRootDacl writes it. The entry is not inherited, and the final
    # write removes it. Owners keep their implicit right to change the
    # permissions.
    Invoke-GooGetIcacls $root @('/deny', '*S-1-1-0:(DE,WDAC,WO,WD,AD,WEA,WA)')
    Assert-RegularDirectory $root
    Set-GooGetRootDacl $root
    $sddl = Get-GooGetRootSddl $root
    $problem = Get-GooGetSddlProblem $sddl
    if ($problem) {
      throw "Permissions on $root were not applied ($problem): $sddl"
    }
  }
  if ($created -and (@(Get-ChildItem -LiteralPath $root -Force).Count -ne 0)) {
    throw "Refusing to use $root because entries were added to it before its permissions were set."
  }
  # The ACL read-back follows a reparse point, so recheck the root and
  # googet.exe before updating the environment.
  Assert-RegularDirectory $root
  Assert-RegularFileIfPresent $googetExe
}

# Returns $path with $root appended, or $null if an entry of $path is $root.
# Entries are compared without trailing backslashes, ignoring case.
function Get-GooGetPathWithRoot([string]$path, [string]$root) {
  if (@(@($path -split ';') | ForEach-Object { $_ -replace '\\+$', '' }) -contains $root) {
    return $null
  }
  return $path + ";${root}"
}

# Both values are computed before either is written.
function Set-GooGetEnvironment([string]$root) {
  $machineEnv = 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment'
  $current = Get-ItemProperty -LiteralPath $machineEnv
  $path = Get-GooGetPathWithRoot $current.Path $root
  if ($current.GooGetRoot -ne $root) {
    Set-ItemProperty -LiteralPath $machineEnv -Name 'GooGetRoot' -Value $root
  }
  if ($null -ne $path) {
    Set-ItemProperty -LiteralPath $machineEnv -Name 'Path' -Value $path
  }
}

if ($MyInvocation.InvocationName -ne '.') {
  try {
    $root = Resolve-GooGetRootPath $GooGetRoot
    Set-GooGetRootPermissions $root
    if (-not $SkipEnvironment) {
      Set-GooGetEnvironment $root
    }
  } catch {
    # Written line by line because Windows PowerShell wraps formatted errors,
    # which splits long words.
    Write-Host $_.Exception.Message
    Write-Host $_.InvocationInfo.PositionMessage
    Write-Host "$($_.CategoryInfo)"
    exit 1
  }
}
