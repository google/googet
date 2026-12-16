# Sets the owner and permissions of the GooGet root, then adds it to the
# machine GooGetRoot and Path environment variables.
#
# Every ancestor directory of the root is checked to be a regular, non-reparse
# directory before creating or modifying the root, as system.PrepareRoot does.
# These are point-in-time path checks: they don't check who owns or can write
# an ancestor. The root is trusted if its
# owner is Administrators, SYSTEM or TrustedInstaller and its DACL is
# protected, holds the entries in $rootAccess (canonicalRootACEs in
# install_script_test.go) and gives no one else more than read access; see
# Get-GooGetRootDaclProblem. A repair sets an untrusted owner to Administrators
# and replaces an untrusted DACL with the canonical entries and the earlier
# ones that give at most read access. The direct entries of the root and of its
# repos and cache directories are then checked and repaired too (replacing
# untrusted regular files in the root and repos by copy, removing untrusted
# regular files in cache, and repairing directories and active self-upgrade
# backups in place); see Invoke-GooGetEntryCheck. A replace that fails before
# its copy is promoted puts the original back, unless this run already changed
# the original's owner or DACL. Directories are repaired in place, so an open
# handle to a directory keeps the access it had. Only well-known SIDs are used
# because account names are localized.
#
# The script must run under PowerShell Constrained Language Mode, so it uses
# only cmdlets, operators, core types, CimCmdlets, icacls.exe, fsutil.exe,
# fc.exe and reg.exe. install_script_test.go checks this statically, and the
# Windows tests run the script in that mode.
param(
  [string]$GooGetRoot = "${env:ProgramData}\GooGet",
  # Leaves the machine GooGetRoot and Path variables unchanged.
  [switch]$SkipEnvironment
)

$ErrorActionPreference = 'Stop'

# Imported by path so that a PSModulePath inherited from another PowerShell
# version cannot select an incompatible copy of the module.
Import-Module -Name (Join-Path (Join-Path $PSHOME 'Modules') 'Microsoft.PowerShell.Security')

# Resolved lazily on first use from HKLM (and $PSHOME for CimCmdlets) rather
# than $env:, so tests can dot-source the script on any host or override these
# variables.
$icacls = $null
$fsutil = $null
$fc = $null
$reg = $null
$programFiles = $null
$cimImported = $false

# Validates that $dir is a non-empty string naming an existing directory.
function Assert-GooGetDirectoryValue($dir, [string]$label) {
  if (($dir -isnot [string]) -or ($dir -notmatch '\S')) {
    throw "Cannot locate the $label."
  }
  if (-not (Test-Path -LiteralPath $dir -PathType Container)) {
    throw "Cannot find the ${label}: $dir"
  }
  return $dir
}

# Returns the full path of $name in System32 under the Windows directory
# from the machine registry rather than $env:SystemRoot.
function Get-GooGetSystemTool([string]$name) {
  $props = Get-ItemProperty -LiteralPath 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion' -Name 'SystemRoot' -ErrorAction Stop
  $sysRoot = if ($null -ne $props) { $props.SystemRoot } else { $null }
  $sysRoot = Assert-GooGetDirectoryValue $sysRoot 'Windows directory'
  $tool = Join-Path (Join-Path $sysRoot 'System32') $name
  if (-not (Test-Path -LiteralPath $tool -PathType Leaf)) {
    throw "Required system tool not found: $tool"
  }
  return $tool
}

# Returns the Program Files directory from the machine registry rather than
# $env:ProgramFiles.
function Get-GooGetProgramFilesDir {
  $props = Get-ItemProperty -LiteralPath 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion' -Name 'ProgramFilesDir' -ErrorAction Stop
  $dir = if ($null -ne $props) { $props.ProgramFilesDir } else { $null }
  return Assert-GooGetDirectoryValue $dir 'Program Files directory'
}

$administratorsSid = 'S-1-5-32-544'
$systemSid = 'S-1-5-18'
$usersSid = 'S-1-5-32-545'
$everyoneSid = 'S-1-1-0'

$readExecuteMask = 0x1200a9
$denyAceTypes = @('D', 'OD', 'XD', 'ZD')
$allowedRootAceFlags = @('OI', 'CI', 'NP', 'IO')

# Rights are icacls simple rights; $sddlRights maps them to their SDDL form.
$rootAccess = @(
  @{ Sid = $administratorsSid; Alias = 'BA'; Rights = 'F' }
  @{ Sid = $systemSid; Alias = 'SY'; Rights = 'F' }
  @{ Sid = $usersSid; Alias = 'BU'; Rights = 'RX' }
)
$sddlRights = @{ F = 'FA'; RX = "0x$('{0:x}' -f $readExecuteMask)" }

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
$canonicalSids = @($rootAccess | ForEach-Object { $_.Sid })

# The entries of the directory that holds the file for icacls /restore: those
# of the root for Administrators and SYSTEM.
$aclDirectoryAccess = @($rootAccess | Where-Object { @($administratorsSid, $systemSid) -contains $_.Sid })
$aclDirectoryGrants = @(ConvertTo-GooGetGrants $aclDirectoryAccess)
$aclDirectoryAces = @(ConvertTo-GooGetAces $aclDirectoryAccess)

# Prefix of the name of the temporary directory that Set-GooGetRootDacl
# creates in Program Files.
$aclDirectoryPrefix = 'GooGetAcl'

# FILE_ATTRIBUTE_DIRECTORY, FILE_ATTRIBUTE_REPARSE_POINT, and
# FILE_ATTRIBUTE_READONLY | FILE_ATTRIBUTE_HIDDEN | FILE_ATTRIBUTE_SYSTEM.
$directoryAttribute = 0x10
$reparsePointAttribute = 0x400
$protectedFileAttributes = 0x7

# Subdirectories of the root whose direct entries Repair-GooGetEntries checks,
# mapped to how untrusted regular files inside them are handled: 'Replace'
# moves the file aside and writes a fresh copy; 'Remove' deletes it.
$entrySubdirectoryPolicies = @{
  repos = 'Replace'
  cache = 'Remove'
}

# Active self-upgrade backup executables in the root are image-mapped until
# commit or reboot and are repaired in place rather than renamed or removed.
$selfUpgradeBackupPattern = '\.googet-bak[0-9]+$'
# Staging and moved-aside artifacts left behind by an interrupted file repair.
$repairTmpSuffix = '.googet-tmp-'
$repairOldSuffix = '.googet-repair-'
$repairTmpPattern = '\.googet-tmp-[0-9]+$'
$repairOldPattern = '^(.*)\.googet-repair-[0-9]+$'
$entryResetWarningReason = 'Explicit entries are replaced with permissions inherited from the parent directory.'

$reservedNamePattern = '^(CON|PRN|AUX|NUL|COM[1-9\u00B9\u00B2\u00B3]|LPT[1-9\u00B9\u00B2\u00B3]|CONIN\$|CONOUT\$) *(\..*)?$'

function Test-PathSegment([string]$segment) {
  # A trailing dot or space also rules out '.', '..' and blank segments.
  return ($segment -ne '') -and
      ($segment -notmatch '[<>:"/\\|?*\x00-\x1F]') -and
      ($segment -notmatch '[. ]$') -and
      ($segment -notmatch $reservedNamePattern)
}

# Returns $path as X:\segment\... with backslashes and no trailing separator,
# or throws if it is not of that form.
function Resolve-GooGetRootPath([string]$path) {
  if ($path -notmatch '\S') {
    throw 'GooGetRoot must not be empty.'
  }
  $normalized = $path -replace '/', '\'
  if ($normalized -match '^([A-Za-z]:)\\(.*)$') {
    $prefix = $Matches[1]
    $rest = $Matches[2]
  } elseif (($normalized -match '^\\\\([^\\]+)(?:\\|$)') -and (Test-PathSegment $Matches[1])) {
    # fsutil hardlink list, which Get-GooGetLinkCount uses, works only on
    # local volumes. Device paths such as \\?\ and \\.\ do not have a valid
    # server name and get the error below.
    throw "GooGetRoot must be on a local volume; network (UNC) paths are not supported: $path"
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
  $parentIsVolumeRoot = $parent -match '^[A-Za-z]:$'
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

# Throws if the directory listing item $item for $path is not a regular,
# non-reparse file.
function Assert-RegularFileItem([string]$path, $item) {
  $attrs = [int]$item.Attributes
  if ((($attrs -band $directoryAttribute) -ne 0) -or (($attrs -band $reparsePointAttribute) -ne 0)) {
    throw "Refusing to use $path because it is not a regular file (attributes: $($item.Attributes))."
  }
}

function Assert-RegularFileIfPresent([string]$path) {
  $item = Get-ExistingItem $path
  if ($null -eq $item) {
    return
  }
  Assert-RegularFileItem $path $item
}

# Returns every strict ancestor directory of $path (a canonical path returned
# by Resolve-GooGetRootPath), from the volume root down to its parent. Throws
# if $path is not in canonical X:\segment... form.
function Get-GooGetAncestorDirs([string]$path) {
  if ($path -notmatch '\A([A-Za-z]:)\\(.+)\z') {
    throw "Refusing to inspect ancestors of non-canonical path: $path"
  }
  $prefix = $Matches[1]
  $rest = $Matches[2]
  if ($rest -match '\A\\|\\\z|\\\\') {
    throw "Refusing to inspect ancestors of non-canonical path: $path"
  }
  $segments = @($rest -split '\\')
  foreach ($segment in $segments) {
    if (-not (Test-PathSegment $segment)) {
      throw "Refusing to inspect ancestors of non-canonical path: $path"
    }
  }
  $ancestors = @("$prefix\")
  $current = $prefix
  for ($i = 0; $i -lt ($segments.Count - 1); $i++) {
    $current = "$current\$($segments[$i])"
    $ancestors += $current
  }
  return $ancestors
}

# Verifies that every strict ancestor directory of $path (from the volume root
# to its parent) is a regular, non-reparse directory. When -AllowMissing is
# set, stops at the first non-existent intermediate directory so New-Item can
# create missing parents only under trusted existing ancestors. The volume root
# itself must always exist.
function Assert-GooGetAncestors([string]$path, [switch]$AllowMissing) {
  $ancestors = @(Get-GooGetAncestorDirs $path)
  for ($i = 0; $i -lt $ancestors.Count; $i++) {
    $dir = $ancestors[$i]
    if ($i -eq 0) {
      $item = Get-Item -LiteralPath $dir -Force -ErrorAction SilentlyContinue
    } else {
      $item = Get-ExistingItem $dir
    }
    if ($null -eq $item) {
      if ($AllowMissing -and ($i -gt 0)) {
        break
      }
      throw "Refusing to use $path because parent directory $dir does not exist."
    }
    $attrs = [int]$item.Attributes
    if ((($attrs -band $directoryAttribute) -eq 0) -or (($attrs -band $reparsePointAttribute) -ne 0)) {
      throw "Refusing to use $path because parent directory $dir is not a regular directory (attributes: $($item.Attributes))."
    }
  }
}

# Verifies that $path exists as a regular, non-reparse file, returning its
# directory item.
function Assert-RegularFile([string]$path) {
  $item = Get-ExistingItem $path
  if ($null -eq $item) {
    throw "Refusing to use $path because it does not exist."
  }
  Assert-RegularFileItem $path $item
  return $item
}

# Verifies that $path exists as a regular, non-reparse file with a single hard
# link, returning its directory item.
function Assert-RegularSingleLinkFile([string]$path) {
  $item = Assert-RegularFile $path
  $links = Get-GooGetLinkCount $path
  if ($links -ne 1) {
    throw "Refusing to use $path because it has $links hard links. Remove it and run install.ps1 again."
  }
  return $item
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

# The trust rule below is the one that googet itself applies, and
# testdata/root_trust_cases.txt pins its decisions; see
# Get-GooGetSddlProblems.

# Trusted owners, which may also hold any access: Administrators, SYSTEM and
# TrustedInstaller.
$trustedInstallerSid = 'S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464'
$trustedSids = @($administratorsSid, $systemSid, $trustedInstallerSid)

# The SID aliases that the trust rule needs to tell apart.
$sidAliases = @{
  BA = $administratorsSid; SY = $systemSid; BU = $usersSid; WD = $everyoneSid
  AU = 'S-1-5-11'; CO = 'S-1-3-0'; CG = 'S-1-3-1'; OW = 'S-1-3-4'
}

# Returns the SID that the trustee field $sid of an SDDL string names, if it
# is one of $sidAliases, or $sid.
function ConvertTo-GooGetSid([string]$sid) {
  if (($sid -cmatch '^[A-Z]{2}$') -and ($null -ne $sidAliases[$sid])) {
    return $sidAliases[$sid]
  }
  return $sid
}

# The access masks of the SDDL rights aliases. GENERIC_READ is written in
# decimal so that it is not read as a negative 32-bit number.
$sddlRightMasks = @{
  FA = 0x1f01ff; FR = 0x120089; FW = 0x120116; FX = 0x1200a0
  GA = 0x10000000; GR = 2147483648; GW = 0x40000000; GX = 0x20000000
  RC = 0x20000; SD = 0x10000; WD = 0x40000; WO = 0x80000
  CC = 0x1; DC = 0x2; LC = 0x4; SW = 0x8; RP = 0x10; WP = 0x20; DT = 0x40; LO = 0x80; CR = 0x100
}

$hexDigits = @{
  '0' = 0; '1' = 1; '2' = 2; '3' = 3; '4' = 4; '5' = 5; '6' = 6; '7' = 7
  '8' = 8; '9' = 9; 'a' = 10; 'b' = 11; 'c' = 12; 'd' = 13; 'e' = 14; 'f' = 15
}

# Returns the access mask of the rights field of an SDDL access control
# entry, which is a hexadecimal number or a list of aliases, or $null if it
# is neither.
function ConvertFrom-GooGetSddlRights([string]$rights) {
  if ($rights -match '^0x([0-9a-f]{1,8})$') {
    $mask = 0L
    foreach ($digit in @($Matches[1] -split '' | Where-Object { $_ -ne '' })) {
      $mask = $mask * 16 + $hexDigits[$digit]
    }
    return $mask
  }
  if ($rights -cnotmatch '^(?:[A-Z]{2})+$') {
    return $null
  }
  $mask = 0L
  foreach ($alias in @($rights -csplit '(..)' | Where-Object { $_ -ne '' })) {
    if ($null -eq $sddlRightMasks[$alias]) {
      return $null
    }
    $mask = $mask -bor $sddlRightMasks[$alias]
  }
  return $mask
}

# Returns the type, flags, access mask and SID of the SDDL access control
# entry $ace, with the SID converted by ConvertTo-GooGetSid. The mask is $null
# if the rights cannot be parsed.
function ConvertFrom-GooGetAce([string]$ace) {
  $fields = @(($ace -replace '^\(|\)$', '') -split ';')
  return @{
    Type = $fields[0]
    Flags = @($fields[1] -csplit '(..)' | Where-Object { $_ -ne '' })
    Mask = ConvertFrom-GooGetSddlRights $fields[2]
    Trustee = $fields[5]
    Sid = ConvertTo-GooGetSid $fields[5]
  }
}

# Returns whether the entries $a and $b, returned by ConvertFrom-GooGetAce,
# are of the same type and give the same SID the same access with the same
# flags.
function Test-GooGetSameAce($a, $b) {
  return ($a.Type -ceq $b.Type) -and ($a.Sid -ceq $b.Sid) -and ($null -ne $a.Mask) -and ($a.Mask -eq $b.Mask) -and
      ((@($a.Flags | Sort-Object) -join '') -ceq (@($b.Flags | Sort-Object) -join ''))
}

$genericRightMap = @(
  @{ Generic = $sddlRightMasks['GR']; Specific = $sddlRightMasks['FR'] }
  @{ Generic = $sddlRightMasks['GW']; Specific = $sddlRightMasks['FW'] }
  @{ Generic = $sddlRightMasks['GX']; Specific = $sddlRightMasks['FX'] }
  @{ Generic = $sddlRightMasks['GA']; Specific = $sddlRightMasks['FA'] }
)

# Replaces generic access bits in $mask with the corresponding file-system
# rights, as Windows does when an entry applies to an object.
function ConvertTo-GooGetFileRights($mask) {
  foreach ($entry in $genericRightMap) {
    if (($mask -band $entry.Generic) -ne 0) {
      $mask = ($mask -band (-bnot $entry.Generic)) -bor $entry.Specific
    }
  }
  return $mask
}

# Returns whether the allow entry $ace, returned by ConvertFrom-GooGetAce,
# gives at most read access: read, list, traverse and synchronize, which on
# an inherit-only entry may also be GENERIC_READ and GENERIC_EXECUTE.
function Test-GooGetReadOnlyAce($ace) {
  $allowed = $readExecuteMask
  if ($ace.Flags -ccontains 'IO') {
    $allowed = $allowed -bor $sddlRightMasks['GR'] -bor $sddlRightMasks['GX']
  }
  return ($null -ne $ace.Mask) -and (($ace.Mask -band (-bnot $allowed)) -eq 0)
}

# Returns whether the entry $ace, returned by ConvertFrom-GooGetAce, is kept
# by $kept: either the same entry, or a read-only allow entry for the same
# SID whose rights are included in $kept and whose inheritance scope is
# covered by $kept (the same flags, or an unrestricted inheritable entry
# with OI and CI).
function Test-GooGetAceCovered($ace, $kept) {
  if (Test-GooGetSameAce $ace $kept) {
    return $true
  }
  if (($ace.Type -cne 'A') -or ($kept.Type -cne 'A') -or ($ace.Sid -cne $kept.Sid) -or
      ($null -eq $ace.Mask) -or ($ace.Mask -eq 0) -or ($null -eq $kept.Mask) -or
      -not (Test-GooGetReadOnlyAce $ace)) {
    return $false
  }
  $sameFlags = (@($ace.Flags | Sort-Object) -join '') -ceq (@($kept.Flags | Sort-Object) -join '')
  if ($sameFlags) {
    return ($ace.Mask -band $kept.Mask) -eq $ace.Mask
  }
  $effectiveMask = $ace.Mask
  if ($ace.Flags -ccontains 'IO') {
    $effectiveMask = ConvertTo-GooGetFileRights $effectiveMask
  }
  return ($kept.Flags -ccontains 'OI') -and ($kept.Flags -ccontains 'CI') -and
      ($kept.Flags -cnotcontains 'NP') -and ($kept.Flags -cnotcontains 'IO') -and
      (($effectiveMask -band $kept.Mask) -eq $effectiveMask)
}

# Returns the SDDL entries that a direct child of a directory with
# $parentAces inherits when reset, without the ID flag. Generic rights are
# mapped to file-system rights on entries that apply to the child.
function Get-GooGetInheritedAces([string[]]$parentAces, $isDirectory) {
  $inherited = @()
  foreach ($text in $parentAces) {
    $ace = ConvertFrom-GooGetAce $text
    if (($null -eq $ace.Mask) -or (@('A', 'D') -cnotcontains $ace.Type)) {
      continue
    }
    $hasOi = $ace.Flags -ccontains 'OI'
    $hasCi = $ace.Flags -ccontains 'CI'
    $hasNp = $ace.Flags -ccontains 'NP'
    if (-not $isDirectory) {
      if (-not $hasOi) {
        continue
      }
      $flags = @()
      $mask = ConvertTo-GooGetFileRights $ace.Mask
    } elseif ($hasNp) {
      if (-not $hasCi) {
        continue
      }
      $flags = @()
      $mask = ConvertTo-GooGetFileRights $ace.Mask
    } elseif ($hasCi) {
      $flags = @(@('OI', 'CI') | Where-Object { $ace.Flags -ccontains $_ })
      $mask = ConvertTo-GooGetFileRights $ace.Mask
    } elseif ($hasOi) {
      $flags = @('OI', 'IO')
      $mask = $ace.Mask
    } else {
      continue
    }
    $inherited += "($($ace.Type);$($flags -join '');0x$('{0:x}' -f $mask);;;$($ace.Trustee))"
  }
  return $inherited
}

$canonicalAceInfos = @(foreach ($ace in $canonicalAces) { ConvertFrom-GooGetAce $ace })

# Returns an empty string if the owner of $parsed, returned by
# ConvertFrom-GooGetSddl, is trusted, or a description of the problem.
function Get-GooGetOwnerProblem($parsed) {
  if (-not $parsed.Owner) {
    return 'owner is missing'
  }
  if ($trustedSids -cnotcontains (ConvertTo-GooGetSid $parsed.Owner)) {
    return "owner is $($parsed.Owner)"
  }
  return ''
}

# Returns a description of the problem if the DACL of $parsed, returned by
# ConvertFrom-GooGetSddl, is missing or NULL, or an empty string.
function Get-GooGetMissingDaclProblem($parsed) {
  if ($null -eq $parsed.Flags) {
    return 'DACL is missing'
  }
  if ($parsed.Flags -cmatch 'NO_ACCESS_CONTROL') {
    return 'DACL is NULL'
  }
  return ''
}

# Returns an empty string if the DACL of $parsed, the root's descriptor as
# returned by ConvertFrom-GooGetSddl, is trusted, or a description of the
# first problem. It is trusted if it is protected, holds the canonical
# entries, and holds only allow entries with no flags other than OI, CI, NP
# and IO, none of them for a SID in S-1-3 (such as CREATOR OWNER), and none
# that gives a SID other than the trusted ones more than read access.
function Get-GooGetRootDaclProblem($parsed) {
  $problem = Get-GooGetMissingDaclProblem $parsed
  if ($problem) {
    return $problem
  }
  if ($parsed.Flags -cnotmatch 'P') {
    return 'DACL is not protected'
  }
  $infos = @(foreach ($text in $parsed.Aces) { ConvertFrom-GooGetAce $text })
  for ($i = 0; $i -lt $infos.Count; $i++) {
    $ace = $infos[$i]
    $text = $parsed.Aces[$i]
    if ($null -eq $ace.Mask) {
      return "cannot parse the rights of $text"
    }
    if ($ace.Type -cne 'A') {
      return "entry is not an allow entry: $text"
    }
    if (@($ace.Flags | Where-Object { $allowedRootAceFlags -cnotcontains $_ }).Count -ne 0) {
      return "entry has flags other than OI, CI, NP and IO: $text"
    }
    if ($ace.Sid -clike 'S-1-3-*') {
      return "entry for $($ace.Trustee) does not belong on the root: $text"
    }
    if (($trustedSids -cnotcontains $ace.Sid) -and -not (Test-GooGetReadOnlyAce $ace)) {
      return "entry for $($ace.Trustee) allows more than reading: $text"
    }
  }
  for ($c = 0; $c -lt $canonicalAces.Count; $c++) {
    $found = $false
    foreach ($ace in $infos) {
      $found = $found -or (Test-GooGetSameAce $ace $canonicalAceInfos[$c])
    }
    if (-not $found) {
      return "entry $($canonicalAces[$c]) is missing"
    }
  }
  return ''
}

# Returns an empty string if the DACL of $parsed, the descriptor of an entry
# in the root as returned by ConvertFrom-GooGetSddl, is trusted, or a
# description of the first problem. It is trusted unless an allow entry
# gives a SID other than the trusted ones more than read access. An
# inherit-only entry counts only on a directory, $isDirectory, and never for
# CREATOR OWNER or CREATOR GROUP, and an entry for OWNER RIGHTS counts as one
# for the owner if the owner is trusted.
function Get-GooGetEntryDaclProblem($parsed, $isDirectory) {
  $problem = Get-GooGetMissingDaclProblem $parsed
  if ($problem) {
    return $problem
  }
  $ownerTrusted = -not (Get-GooGetOwnerProblem $parsed)
  foreach ($text in $parsed.Aces) {
    $ace = ConvertFrom-GooGetAce $text
    if ($denyAceTypes -ccontains $ace.Type) {
      continue
    }
    if (($ace.Flags -ccontains 'IO') -and ((-not $isDirectory) -or (@('S-1-3-0', 'S-1-3-1') -ccontains $ace.Sid))) {
      continue
    }
    if (Test-GooGetReadOnlyAce $ace) {
      continue
    }
    if (($trustedSids -ccontains $ace.Sid) -or (($ace.Sid -ceq 'S-1-3-4') -and $ownerTrusted)) {
      continue
    }
    if ($null -eq $ace.Mask) {
      return "cannot parse the rights of $text"
    }
    return "entry for $($ace.Trustee) allows more than reading: $text"
  }
  return ''
}

# Returns the owner and DACL problems of the descriptor $sddl of the root, or
# of an entry in it if $scope is entry, each as a description or an empty
# string. $isDirectory is whether an entry is a directory. A descriptor that
# cannot be parsed has both problems.
function Get-GooGetSddlProblems([string]$sddl, [string]$scope, $isDirectory) {
  $parsed = ConvertFrom-GooGetSddl $sddl
  if ($null -eq $parsed) {
    return @{ Owner = "cannot parse $sddl"; Dacl = "cannot parse $sddl" }
  }
  if ($scope -ceq 'entry') {
    $dacl = Get-GooGetEntryDaclProblem $parsed $isDirectory
  } else {
    $dacl = Get-GooGetRootDaclProblem $parsed
  }
  return @{ Owner = Get-GooGetOwnerProblem $parsed; Dacl = $dacl }
}

# Returns an empty string if $sddl, the descriptor of the root, is trusted,
# or a description of the first problem otherwise.
function Get-GooGetSddlProblem([string]$sddl) {
  $problems = Get-GooGetSddlProblems $sddl 'root' $true
  if ($problems.Owner) {
    return $problems.Owner
  }
  return $problems.Dacl
}

# Returns an empty string if $sddl has the owner Administrators and a
# protected DACL with exactly the entries $expected, or a description of the
# first difference otherwise.
function Get-GooGetExactSddlProblem([string]$sddl, [string[]]$expected) {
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
  $problem = Get-GooGetMissingDaclProblem $parsed
  if ($problem) {
    return $problem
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
      return "unexpected entry for $((ConvertFrom-GooGetAce $ace).Trustee): $ace"
    }
    if (@($aces -ceq $ace).Count -ne 1) {
      return "duplicate entry $ace"
    }
  }
  return ''
}

# Returns the DACL entries that a repair of the root, whose descriptor is
# $sddl, writes: the canonical entries, then every allow entry of $sddl that
# gives at most read access and is not for a canonical SID or a SID in
# S-1-3, with only the flags OI, CI, NP and IO. Such an entry without OI and
# CI loses NP, and is left out if it is inherit-only, because it would have
# no effect.
function Get-GooGetRepairedAces([string]$sddl) {
  $aces = @($canonicalAces)
  $infos = @($canonicalAceInfos)
  $parsed = ConvertFrom-GooGetSddl $sddl
  if (($null -eq $parsed) -or (Get-GooGetMissingDaclProblem $parsed)) {
    return $aces
  }
  foreach ($text in $parsed.Aces) {
    $ace = ConvertFrom-GooGetAce $text
    if (($ace.Type -cne 'A') -or (-not $ace.Sid) -or ($canonicalSids -ccontains $ace.Sid) -or ($ace.Sid -clike 'S-1-3-*') -or ($ace.Mask -eq 0) -or -not (Test-GooGetReadOnlyAce $ace)) {
      continue
    }
    $flags = @($allowedRootAceFlags | Where-Object { $ace.Flags -ccontains $_ })
    if (($flags -cnotcontains 'OI') -and ($flags -cnotcontains 'CI')) {
      if ($flags -ccontains 'IO') {
        continue
      }
      $flags = @()
    }
    $kept = "(A;$($flags -join '');0x$('{0:x}' -f $ace.Mask);;;$($ace.Trustee))"
    $keptInfo = ConvertFrom-GooGetAce $kept
    $duplicate = $false
    foreach ($info in $infos) {
      $duplicate = $duplicate -or (Test-GooGetSameAce $info $keptInfo)
    }
    if (-not $duplicate) {
      $aces += $kept
      $infos += $keptInfo
    }
  }
  return $aces
}

# Writes a warning for each explicit entry of $sddl, the descriptor of $path
# before a repair, that is for a SID other than the trusted ones and that the
# repair removes because it is not covered by $kept. $reason explains what
# the repair keeps instead.
function Write-GooGetRemovedAceWarnings(
  [string]$path,
  [string]$sddl,
  [string[]]$kept,
  [string]$reason = 'Only read access is kept for SIDs other than Administrators, SYSTEM and TrustedInstaller.'
) {
  $parsed = ConvertFrom-GooGetSddl $sddl
  if (($null -eq $parsed) -or (Get-GooGetMissingDaclProblem $parsed)) {
    return
  }
  $keptInfos = @(foreach ($text in $kept) { ConvertFrom-GooGetAce $text })
  foreach ($text in $parsed.Aces) {
    $ace = ConvertFrom-GooGetAce $text
    if (($ace.Flags -ccontains 'ID') -or ($trustedSids -ccontains $ace.Sid)) {
      continue
    }
    $isKept = $false
    foreach ($info in $keptInfos) {
      $isKept = $isKept -or (Test-GooGetAceCovered $ace $info)
    }
    if (-not $isKept) {
      Write-Host "Warning: removing the access entry $text for $($ace.Trustee) from $path. $reason"
    }
  }
}

# Runs icacls on $path without following a reparse point. $target, which is
# $path by default, names the entry whose permissions the call changes.
function Invoke-GooGetIcacls([string]$path, [string[]]$arguments, [string]$target = $path) {
  if (-not $icacls) {
    $icacls = Get-GooGetSystemTool 'icacls.exe'
    $script:icacls = $icacls
  }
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

# Replaces the DACL of $root with a protected one that holds the SDDL entries
# $aces, in a single write that leaves its owner, primary group and SACL
# unchanged. icacls cannot remove entries for SIDs that do not map to an
# account, and Get-Acl merges an entry into another entry of the same
# trustee that covers it, so the entries are not removed one by one.
# Instead, icacls /restore writes the DACL from a file, and /L keeps it from
# following a reparse point at $root.
#
# The file is written to a new directory in Program Files that is first
# restricted to Administrators and SYSTEM, and it is read back before it is
# used. Only they can change it before icacls /restore reads it again; such
# a change is written to $root and then reported by the final check in
# Set-GooGetRootPermissions.
function Set-GooGetRootDacl([string]$root, [string[]]$aces) {
  if (-not $programFiles) {
    $programFiles = Get-GooGetProgramFilesDir
    $script:programFiles = $programFiles
  }
  $split = Split-GooGetPath $root
  # The icacls /save format: the name of the entry, then its DACL in SDDL
  # form. P protects the DACL, and AI marks it as auto-inherited, as icacls
  # /inheritance:r does.
  $lines = @($split.Leaf, "D:PAI$($aces -join '')")
  $directory = Join-Path $programFiles "$aclDirectoryPrefix$(Get-Random)"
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
    $problem = Get-GooGetExactSddlProblem $sddl $aclDirectoryAces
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
    Assert-GooGetAncestors $root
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

# Returns whether the DACL in $sddl may have a deny entry for Everyone: it
# has one, or $sddl cannot be parsed.
function Test-GooGetEveryoneDeny([string]$sddl) {
  $parsed = ConvertFrom-GooGetSddl $sddl
  if ($null -eq $parsed) {
    return $true
  }
  foreach ($ace in $parsed.Aces) {
    $info = ConvertFrom-GooGetAce $ace
    if (($denyAceTypes -ccontains $info.Type) -and ($info.Sid -ceq $everyoneSid)) {
      return $true
    }
  }
  return $false
}

# Removes the deny entry for Everyone that Set-GooGetRootPermissions adds to
# $root, after a failed repair. icacls removes every deny entry for Everyone,
# so if $keep is set because the DACL already had one, the entry stays and
# the root stays closed until a repair succeeds. A failure is reported, not
# thrown, so that the error that stopped the repair is the one reported.
function Remove-GooGetRootDeny([string]$root, $keep) {
  if ($keep) {
    Write-Host "Kept the deny entry for Everyone on $root because its DACL already had a deny entry for Everyone. Run install.ps1 again to finish the repair."
    return
  }
  try {
    Assert-GooGetAncestors $root
    Assert-RegularDirectory $root
    Invoke-GooGetIcacls $root @('/remove:d', "*$everyoneSid")
  } catch {
    Write-Host "Could not remove the deny entry for Everyone from ${root}: $($_.Exception.Message)"
  }
}

# Returns the number of hard links of the file $path.
function Get-GooGetLinkCount([string]$path) {
  if (-not $fsutil) {
    $fsutil = Get-GooGetSystemTool 'fsutil.exe'
    $script:fsutil = $fsutil
  }
  $global:LASTEXITCODE = 0
  $names = @(& $fsutil hardlink list $path)
  if ($LASTEXITCODE -ne 0) {
    throw "Refusing to use $path because its hard links cannot be listed: fsutil exited with code $LASTEXITCODE."
  }
  return @($names | Where-Object { $_ -match '\S' }).Count
}

# Returns the problems of the entry $path, whose directory listing item is
# $item, as Get-GooGetSddlProblems returns them, and its descriptor as Sddl.
# A descriptor that cannot be read has both problems. It throws if the entry
# is a reparse point or a file with more than one hard link, which are never
# changed.
function Get-GooGetEntryProblems([string]$path, $item) {
  $attrs = [int]$item.Attributes
  if (($attrs -band $reparsePointAttribute) -ne 0) {
    throw "Refusing to use $path because it is not a regular file or directory (attributes: $($item.Attributes)). Remove it and run install.ps1 again."
  }
  $isDirectory = ($attrs -band $directoryAttribute) -ne 0
  if (-not $isDirectory) {
    $links = Get-GooGetLinkCount $path
    if ($links -ne 1) {
      throw "Refusing to use $path because it has $links hard links. Remove it and run install.ps1 again."
    }
  }
  try {
    $sddl = Get-GooGetRootSddl $path
  } catch {
    # Taking ownership makes the descriptor readable.
    $problem = "cannot read permissions: $($_.Exception.Message)"
    return @{ Owner = $problem; Dacl = $problem; Sddl = '' }
  }
  $problems = Get-GooGetSddlProblems $sddl 'entry' $isDirectory
  $problems.Sddl = $sddl
  return $problems
}

# Allocates a non-colliding sibling path in $directory with the given $prefix,
# retrying a bounded number of times over Get-Random.
function New-GooGetUniqueSiblingPath([string]$directory, [string]$prefix) {
  for ($attempt = 0; $attempt -lt 32; $attempt++) {
    $candidate = "$directory\$prefix$(Get-Random)"
    if ($null -eq (Get-ExistingItem $candidate)) {
      return $candidate
    }
  }
  throw "Could not allocate a unique temporary path in $directory for prefix $prefix."
}

# Repairs an entry's owner and DACL in place without recursion.
function Repair-GooGetInPlaceEntry([string]$path, $problems, $inheritedKept) {
  # Taking ownership before /reset gives Administrators implicit
  # WRITE_DAC even when the entry is owned by SYSTEM or TrustedInstaller
  # and its DACL omits WRITE_DAC for Administrators.
  if ($problems.Owner -or $problems.Dacl) {
    Invoke-GooGetIcacls $path @('/setowner', "*$administratorsSid")
  }
  if ($problems.Dacl) {
    Write-GooGetRemovedAceWarnings $path $problems.Sddl $inheritedKept $entryResetWarningReason
    Invoke-GooGetIcacls $path @('/reset')
  }
}

# Verifies that a newly created staging file at $path has a trusted owner and
# DACL, repairing it in isolation if needed and throwing if it stays untrusted.
# Under a token whose default owner is not Administrators, a newly created file
# can be owned by that user or expand an inherit-only CREATOR OWNER ACE.
function Repair-GooGetStagedFile([string]$path) {
  $item = Assert-RegularFile $path
  $problems = Get-GooGetEntryProblems $path $item
  if (-not ($problems.Owner -or $problems.Dacl)) {
    return
  }
  Invoke-GooGetIcacls $path @('/setowner', "*$administratorsSid")
  if ($problems.Dacl) {
    Invoke-GooGetIcacls $path @('/reset')
  }
  $item = Assert-RegularFile $path
  $problems = Get-GooGetEntryProblems $path $item
  if ($problems.Owner -or $problems.Dacl) {
    $problem = if ($problems.Owner) { $problems.Owner } else { $problems.Dacl }
    throw "Permissions on $path were not applied ($problem)."
  }
}

# Reports whether $path (a path with a parent, as accepted by Split-GooGetPath)
# has a repair-artifact leaf name (*.googet-tmp-N or *.googet-repair-N).
function Test-GooGetRepairArtifactName([string]$path) {
  $leaf = (Split-GooGetPath $path).Leaf
  return ($leaf -match $repairTmpPattern) -or ($leaf -match $repairOldPattern)
}

# Takes ownership of the file $path and resets its DACL to the inherited
# entries. Refuses paths that do not have a repair artifact name
# (*.googet-repair-N or *.googet-tmp-N). $path is checked to be a regular
# single-link file before and after, because a DACL is shared by every hard
# link of a file. If $state is provided, $state.Touched is set once the owner
# has changed, so callers know the file may now look trusted.
function Reset-GooGetIsolatedFile([string]$path, $state = $null) {
  if (-not (Test-GooGetRepairArtifactName $path)) {
    throw "Refusing to reset permissions on non-artifact path $path."
  }
  $null = Assert-RegularSingleLinkFile $path
  Invoke-GooGetIcacls $path @('/setowner', "*$administratorsSid")
  if ($null -ne $state) {
    $state.Touched = $true
  }
  Invoke-GooGetIcacls $path @('/reset')
  $null = Assert-RegularSingleLinkFile $path
}

# Deletes regular file $path (whose directory listing item is $item), verifying
# via $item that $path is a regular, non-reparse file. Callers deleting
# untrusted files must first verify single-link status. Omits -Force when none
# of ReadOnly, Hidden or System are set because Remove-Item -Force writes file
# attributes before deleting, which fails when Administrators lacks
# FILE_WRITE_ATTRIBUTES even though parent FILE_DELETE_CHILD allows deletion.
# When those attributes are set, -AllowReset is passed and $path is at a repair
# artifact name, a failed delete is retried once after Reset-GooGetIsolatedFile
# gives Administrators that access. A protected live file (for example in
# cache) whose delete fails is not reset, so the run fails without making it
# look trusted. Other failures are rethrown unchanged.
function Remove-GooGetRegularFile([string]$path, $item, [switch]$AllowReset) {
  if ($null -eq $item) {
    throw "Refusing to remove $path because its directory item is missing."
  }
  Assert-RegularFileItem $path $item
  if (([int]$item.Attributes -band $protectedFileAttributes) -eq 0) {
    Remove-Item -LiteralPath $path -ErrorAction Stop
    return
  }
  try {
    Remove-Item -LiteralPath $path -Force -ErrorAction Stop
  } catch {
    if ((-not $AllowReset) -or (-not (Test-GooGetRepairArtifactName $path))) {
      throw
    }
    Reset-GooGetIsolatedFile $path
    Remove-Item -LiteralPath $path -Force -ErrorAction Stop
  }
}

# Renames the moved-aside original $old back to $name, the leaf of $path, after
# a replace that did not promote its copy, so a failed repair leaves the file
# where it was and the next run retries it. It does nothing if $path
# reappeared or $old is gone. It never restores a file whose owner this run
# changed ($touched): that file would look trusted while a handle opened before
# the repair could still write to it, so it is left at $old, which the next run
# refuses as an orphan (or if a file with different contents is later created at
# $path). Failures are reported, not thrown, so the error that stopped the
# repair is the one reported.
function Restore-GooGetMovedAsideFile([string]$old, [string]$path, [string]$name, $touched) {
  try {
    if ($null -ne (Get-ExistingItem $path)) {
      return
    }
    $oldItem = Get-ExistingItem $old
    if ($null -eq $oldItem) {
      return
    }
    if ($touched) {
      Write-Host "Left $old in place because its permissions were reset during the failed repair. Close any program that has it open, rename it back to $path and run install.ps1 again."
      return
    }
    Assert-RegularFileItem $old $oldItem
    Rename-Item -LiteralPath $old -NewName $name -Force -ErrorAction Stop
  } catch {
    Write-Host "Could not restore $old to ${path}: $($_.Exception.Message) Rename it back to $path and run install.ps1 again."
  }
}

# Replaces an untrusted regular file at $path by moving the original aside,
# copying its bytes into a fresh file, verifying the new file's owner and DACL
# before promotion, promoting it to $path, and deleting the moved-aside
# original. Pre-existing writable handles move with the renamed original or
# block Rename-Item, so no untrusted handle remains on $path. If the copy fails
# with PermissionDenied, the moved-aside original is reset with
# Reset-GooGetIsolatedFile and copied once more; other copy failures (such as a
# sharing violation or full disk) are rethrown so the original is restored
# untouched. Any failure after the original is moved aside and before the copy
# is promoted removes the copy and restores the original with
# Restore-GooGetMovedAsideFile; a failure after promotion leaves the
# moved-aside original for the next run to remove once verified to match the
# live file.
function Repair-GooGetRegularFile([string]$path, $problems, $fileInherited) {
  $split = Split-GooGetPath $path
  $directory = $split.Parent
  $name = $split.Leaf
  Write-GooGetRemovedAceWarnings $path $problems.Sddl $fileInherited $entryResetWarningReason
  $old = New-GooGetUniqueSiblingPath $directory "$name$repairOldSuffix"
  $oldLeaf = (Split-GooGetPath $old).Leaf
  Rename-Item -LiteralPath $path -NewName $oldLeaf -Force -ErrorAction Stop
  $tmp = $null
  $promoted = $false
  $oldReset = @{ Touched = $false }
  try {
    $null = Assert-RegularSingleLinkFile $old
    $tmp = New-GooGetUniqueSiblingPath $directory "$name$repairTmpSuffix"
    try {
      Copy-Item -LiteralPath $old -Destination $tmp -Force -ErrorAction Stop
    } catch {
      if ($_.CategoryInfo.Category -ne 'PermissionDenied') {
        throw
      }
      Write-Host "Could not copy ${old}: $($_.Exception.Message) Resetting its permissions and copying it again."
      Reset-GooGetIsolatedFile $old $oldReset
      Copy-Item -LiteralPath $old -Destination $tmp -Force -ErrorAction Stop
    }
    Repair-GooGetStagedFile $tmp
    if ($null -ne (Get-ExistingItem $path)) {
      throw "Refusing to replace $path because an entry reappeared during repair."
    }
    Rename-Item -LiteralPath $tmp -NewName $name -Force -ErrorAction Stop
    $promoted = $true
    # Refresh $old's item so attribute changes during copy/staging still select -Force.
    $oldItem = Get-ExistingItem $old
    Remove-GooGetRegularFile $old $oldItem -AllowReset
  } finally {
    if (-not $promoted) {
      if ($null -ne $tmp) {
        try {
          $tmpItem = Get-ExistingItem $tmp
          if ($null -ne $tmpItem) {
            Remove-GooGetRegularFile $tmp $tmpItem -AllowReset
          }
        } catch {
          Write-Host "Could not remove temporary file ${tmp}: $($_.Exception.Message)"
        }
      }
      Restore-GooGetMovedAsideFile $old $path $name $oldReset.Touched
    }
  }
}

# Reports whether $leftPath and $rightPath have identical bytes using fc.exe /B,
# throwing on any exit code other than 0 (identical) or 1 (different). Uses
# fc.exe from System32 rather than Get-FileHash (a script function in Windows
# PowerShell 5.1 that fails under Constrained Language Mode) or bare fc
# (PowerShell's Format-Custom alias). Output is discarded so large diffs do not
# flood the host. The inner block sets ErrorActionPreference to Continue
# (Windows PowerShell 5.1 turns redirected native stderr under Stop into a
# terminating error) and disables PSNativeCommandUseErrorActionPreference
# (PowerShell 7.3+ callers with it enabled would otherwise throw on exit code 1
# or 2). $global:LASTEXITCODE is seeded to -1 rather than 0 so an unupdated exit
# code fails closed instead of matching identical, and reset to 0 in finally so
# non-zero results do not leak to the caller.
function Invoke-GooGetFileCompare([string]$leftPath, [string]$rightPath) {
  if (-not $fc) {
    $fc = Get-GooGetSystemTool 'fc.exe'
    $script:fc = $fc
  }
  try {
    & {
      $ErrorActionPreference = 'Continue'
      $PSNativeCommandUseErrorActionPreference = $false
      $global:LASTEXITCODE = -1
      & $fc /B $leftPath $rightPath *>$null
    }
    $exitCode = $global:LASTEXITCODE
  } finally {
    $global:LASTEXITCODE = 0
  }
  # Guard with -is [int] because PowerShell coerces $false -eq 0, $true -eq 1
  # and '0' -eq 0.
  if ($exitCode -is [int]) {
    if ($exitCode -eq 0) {
      return $true
    }
    if ($exitCode -eq 1) {
      return $false
    }
  }
  throw "Could not compare $leftPath and ${rightPath}: fc.exe exited with code $exitCode."
}

# Reports whether the regular files at $leftPath and $rightPath (with directory
# listing items $leftItem and $rightItem) have the same length and bytes.
# Returns $false when either length is $null or differs, and throws if fc.exe
# cannot compare the files. Always invokes Invoke-GooGetFileCompare when lengths
# match (including 0) so stale cached directory-entry sizes cannot skip reading.
function Test-GooGetSameFileContent([string]$leftPath, $leftItem, [string]$rightPath, $rightItem) {
  if (($null -eq $leftItem.Length) -or ($null -eq $rightItem.Length) -or ($leftItem.Length -ne $rightItem.Length)) {
    return $false
  }
  return Invoke-GooGetFileCompare $leftPath $rightPath
}

# Handles leftover .googet-tmp-* and .googet-repair-* files in Replace
# directories. Callers must first verify via Get-GooGetEntryProblems that $item
# is a regular, non-reparse, single-link file before invoking cleanup. Returns
# $true if the file was a leftover artifact that was removed, $false if it is
# not a repair artifact, or throws on verify-mode remnants, orphaned
# .googet-repair-* files, and .googet-repair-* files whose contents differ from
# the live regular file.
function Invoke-GooGetRepairArtifactCheck([string]$directory, $item, $repair) {
  $name = $item.Name
  $path = "$directory\$name"
  if ($name -match $repairTmpPattern) {
    if (-not $repair) {
      throw "Refusing to use $path because a temporary repair file remains after repair."
    }
    Write-Host "Removing leftover repair file $path."
    Remove-GooGetRegularFile $path $item -AllowReset
    return $true
  }
  if (-not ($name -match $repairOldPattern)) {
    return $false
  }
  if (-not $repair) {
    throw "Refusing to use $path because a moved-aside repair file remains after repair."
  }
  $liveName = $Matches[1]
  if (-not (Test-PathSegment $liveName)) {
    throw "Refusing to continue because orphaned repair file $path has no valid live file. Inspect or remove it and run install.ps1 again."
  }
  $livePath = "$directory\$liveName"
  $liveItem = Get-ExistingItem $livePath
  if (($null -eq $liveItem) -or (([int]$liveItem.Attributes -band ($directoryAttribute -bor $reparsePointAttribute)) -ne 0)) {
    throw "Refusing to continue because orphaned repair file $path exists without $livePath. Inspect or restore it and run install.ps1 again."
  }
  if (-not (Test-GooGetSameFileContent $path $item $livePath $liveItem)) {
    throw "Refusing to remove leftover repair file $path because its contents differ from $livePath. Inspect both files, remove or restore $path and run install.ps1 again."
  }
  Write-Host "Removing leftover repair file $path."
  Remove-GooGetRegularFile $path $item -AllowReset
  return $true
}

# Checks the direct entries of $root, then those of its subdirectories in
# $entrySubdirectoryPolicies, which are checked first as entries of $root. If
# $repair is set, untrusted directories and active self-upgrade backups in the
# root are repaired in place, untrusted regular files in 'Replace' directories
# ($root and repos) are replaced by copy, untrusted regular files in 'Remove'
# directories (cache) are deleted, leftover repair files are cleaned up or
# refused if orphaned or differing from the live file, and the function returns whether it changed anything;
# otherwise any untrusted entry or leftover repair file fails the check. Deeper
# entries are not checked, and links are refused, never followed.
function Invoke-GooGetEntryCheck([string]$root, $repair) {
  $changed = $false
  $directories = @(@{ Path = $root; Policy = 'Replace'; IsRoot = $true })
  for ($i = 0; $i -lt $directories.Count; $i++) {
    $directory = $directories[$i].Path
    $policy = $directories[$i].Policy
    $isRootDir = $directories[$i].IsRoot
    $parentAces = $null
    $fileInherited = $null
    $dirInherited = $null
    foreach ($item in @(Get-ChildItem -LiteralPath $directory -Force)) {
      $path = "$directory\$($item.Name)"
      $isDirectory = ([int]$item.Attributes -band $directoryAttribute) -ne 0
      # Always run Get-GooGetEntryProblems before artifact cleanup so reparse
      # points and multi-hard-link files are rejected before removal runs.
      $problems = Get-GooGetEntryProblems $path $item
      if ((-not $isDirectory) -and ($policy -ceq 'Replace') -and (Invoke-GooGetRepairArtifactCheck $directory $item $repair)) {
        $changed = $true
        continue
      }
      $problem = $problems.Dacl
      if ($problems.Owner) {
        $problem = $problems.Owner
      }
      if ($problem -and (-not $repair)) {
        throw "Permissions on $path were not applied ($problem)."
      }
      if ($problem) {
        $isSelfUpgradeBackup = $isRootDir -and ($item.Name -match $selfUpgradeBackupPattern)
        $isRemove = $policy -ceq 'Remove'
        $replacingFile = (-not $isDirectory) -and (-not $isSelfUpgradeBackup) -and (-not $isRemove)
        if (($problems.Dacl -or $replacingFile) -and ($null -eq $parentAces) -and ($isDirectory -or (-not $isRemove))) {
          $parentParsed = ConvertFrom-GooGetSddl (Get-GooGetRootSddl $directory)
          $parentAces = if ($null -ne $parentParsed) { @($parentParsed.Aces) } else { @() }
          $fileInherited = @(Get-GooGetInheritedAces $parentAces $false)
          $dirInherited = @(Get-GooGetInheritedAces $parentAces $true)
        }
        if ($isDirectory) {
          Write-Host "Setting permissions on $path ($problem)."
          Repair-GooGetInPlaceEntry $path $problems $dirInherited
        } elseif ($isSelfUpgradeBackup) {
          Write-Host "Setting permissions on $path ($problem)."
          Repair-GooGetInPlaceEntry $path $problems $fileInherited
        } elseif ($isRemove) {
          Write-Host "Removing untrusted cache file $path ($problem)."
          Remove-GooGetRegularFile $path $item
        } else {
          Write-Host "Replacing untrusted file $path ($problem)."
          Repair-GooGetRegularFile $path $problems $fileInherited
        }
        $changed = $true
      }
      if ($isRootDir -and $isDirectory -and ($null -ne $entrySubdirectoryPolicies[$item.Name])) {
        $directories += @{ Path = $path; Policy = $entrySubdirectoryPolicies[$item.Name]; IsRoot = $false }
      }
    }
  }
  return $changed
}

# Repairs the entries that Invoke-GooGetEntryCheck checks, and checks them
# again if it changed any.
function Repair-GooGetEntries([string]$root) {
  if (Invoke-GooGetEntryCheck $root $true) {
    $null = Invoke-GooGetEntryCheck $root $false
  }
}

# Throws unless the owner and DACL of $root are trusted.
function Assert-GooGetRootAcl([string]$root) {
  $sddl = Get-GooGetRootSddl $root
  $problem = Get-GooGetSddlProblem $sddl
  if ($problem) {
    throw "Permissions on $root were not applied ($problem): $sddl"
  }
}

function Set-GooGetRootPermissions([string]$root) {
  $root = Resolve-GooGetRootPath $root
  Assert-GooGetAncestors $root -AllowMissing
  $created = $false
  if ($null -eq (Get-ExistingItem $root)) {
    New-Item -ItemType Directory -Path $root | Out-Null
    $created = $true
    Write-Host "Created $root."
  }
  $googetExe = "$root\googet.exe"
  Assert-GooGetAncestors $root
  Assert-RegularDirectory $root
  Assert-RegularFileIfPresent $googetExe
  Assert-ResolvedPath $root

  $sddl = $null
  try {
    $sddl = Get-GooGetRootSddl $root
    $problems = Get-GooGetSddlProblems $sddl 'root' $true
  } catch {
    # Taking ownership below makes the descriptor readable.
    $problem = "cannot read permissions: $($_.Exception.Message)"
    $problems = @{ Owner = $problem; Dacl = $problem }
  }
  if ($problems.Owner -and -not $problems.Dacl) {
    Write-Host "Setting the owner of $root ($($problems.Owner))."
    Invoke-GooGetIcacls $root @('/setowner', "*$administratorsSid")
    Assert-GooGetRootAcl $root
  } elseif ($problems.Dacl) {
    $problem = $problems.Dacl
    if ($problems.Owner) {
      $problem = $problems.Owner
    }
    Write-Host "Setting permissions on $root ($problem)."
    # Each step sets the owner, removes entries, sets canonical ones or adds
    # a deny entry, so no step grants more than the earlier entries plus the
    # canonical ones, unless an administrator changes the file that
    # Set-GooGetRootDacl writes. The final write keeps the earlier allow
    # entries that give at most read access.
    Invoke-GooGetIcacls $root @('/setowner', "*$administratorsSid")
    if ($null -eq $sddl) {
      $sddl = Get-GooGetRootSddl $root
    }
    $aces = Get-GooGetRepairedAces $sddl
    Write-GooGetRemovedAceWarnings $root $sddl $aces
    # Removes inherited entries and replaces the entries of the canonical
    # trustees, so that only explicit entries of other trustees remain until
    # the final write. This also protects the DACL, which must come
    # first: icacls applies the inheritable entries of the parent again when
    # it changes a DACL that is not protected.
    Invoke-GooGetIcacls $root (@('/inheritance:r', '/grant:r') + $canonicalGrants)
    $keepDeny = Test-GooGetEveryoneDeny (Get-GooGetRootSddl $root)
    $succeeded = $false
    try {
      # Denies deleting, renaming, changing the permissions or owner of,
      # adding entries to and writing data or attributes of the root itself
      # to everyone, so that it cannot be replaced or changed before
      # Set-GooGetRootDacl writes it. The entry is not inherited, and the
      # final write removes it. Owners keep their implicit right to change
      # the permissions.
      Invoke-GooGetIcacls $root @('/deny', "*${everyoneSid}:(DE,WDAC,WO,WD,AD,WEA,WA)")
      Assert-RegularDirectory $root
      Set-GooGetRootDacl $root $aces
      Assert-GooGetRootAcl $root
      $succeeded = $true
    } finally {
      # The deny entry would keep googet from creating files in the root.
      # Unlike catch, finally also runs when the pipeline is stopped, and the
      # error is rethrown after it.
      if (-not $succeeded) {
        Remove-GooGetRootDeny $root $keepDeny
      }
    }
  }
  if ($created -and (@(Get-ChildItem -LiteralPath $root -Force).Count -ne 0)) {
    throw "Refusing to use $root because entries were added to it before its permissions were set."
  }
  Repair-GooGetEntries $root
  # The ACL read-back follows a reparse point, so recheck the ancestors, root
  # and googet.exe before updating the environment.
  Assert-GooGetAncestors $root
  Assert-RegularDirectory $root
  Assert-RegularFileIfPresent $googetExe
}

# Reports whether semicolon-delimited $path contains $target, comparing
# entries without trailing backslashes and ignoring case.
function Test-GooGetPathHasEntry([string]$path, [string]$target) {
  if ($path -eq '') {
    return $false
  }
  return @(@($path -split ';') | ForEach-Object { $_ -replace '\\+$', '' }) -contains $target
}

# Reports whether semicolon-delimited $expanded contains $target at an entry
# whose corresponding stored entry in $raw is not %GooGetRoot%.
function Test-GooGetExpandedPathHasOtherEntry([string]$raw, [string]$expanded, [string]$target) {
  if ($expanded -eq '') {
    return $false
  }
  $rawParts = @($raw -split ';')
  $expParts = @($expanded -split ';')
  if ($rawParts.Count -ne $expParts.Count) {
    return Test-GooGetPathHasEntry $expanded $target
  }
  for ($i = 0; $i -lt $expParts.Count; $i++) {
    $rawEntry = $rawParts[$i] -replace '\\+$', ''
    $expEntry = $expParts[$i] -replace '\\+$', ''
    if (($expEntry -eq $target) -and ($rawEntry -ne '%GooGetRoot%')) {
      return $true
    }
  }
  return $false
}

# Returns the stored machine Path with $root appended, or $null if $path
# already contains $root (ignoring case and trailing backslashes). The
# returned string is built solely from $path without modifying existing
# entries: an empty $path becomes $root, a $path ending in ';' gets $root
# appended directly, and any other $path gets ';' + $root.
function Get-GooGetPathWithRoot([string]$path, [string]$root) {
  if (Test-GooGetPathHasEntry $path $root) {
    return $null
  }
  if ($path -eq '') {
    return $root
  }
  if ($path -like '*;') {
    return "${path}${root}"
  }
  return "${path};${root}"
}

# Reports whether stored (unexpanded) machine Path $raw is structurally
# consistent with $expanded read from Get-ItemProperty. Identical values
# always match (covering REG_SZ values with '%' tokens). Otherwise both must
# have the same number of ';'-delimited entries, and at every index the entry
# must either match ordinally or contain a paired '%VAR%' token whose literal
# text before the first '%' and after the last '%' matches the expanded entry
# ordinally. An environment variable whose expansion contains ';' fails closed
# on purpose.
function Test-GooGetStoredPathConsistent([string]$raw, [string]$expanded) {
  if ($raw -ceq $expanded) {
    return $true
  }
  $rawParts = @($raw -split ';')
  $expParts = @($expanded -split ';')
  if ($rawParts.Count -ne $expParts.Count) {
    return $false
  }
  # Escape metacharacters with -replace rather than [regex]::Escape()
  # (blocked by ConstrainedLanguage) or string methods (blocked by the
  # AST guard).
  $reMeta = '([\\^$.|?*+()\[\]{}])'
  for ($i = 0; $i -lt $rawParts.Count; $i++) {
    $rawEntry = $rawParts[$i]
    $expEntry = $expParts[$i]
    if ($rawEntry -ceq $expEntry) {
      continue
    }
    if (($rawEntry -notmatch '%[^%]+%') -or ($rawEntry -notmatch '(?s)\A([^%]*)%.*%([^%]*)\z')) {
      return $false
    }
    $rePrefix = $Matches[1] -replace $reMeta, '\$1'
    $reSuffix = $Matches[2] -replace $reMeta, '\$1'
    if ($expEntry -cnotmatch "(?s)\A${rePrefix}.*${reSuffix}\z") {
      return $false
    }
  }
  return $true
}

# Extracts the registry type token (for example REG_EXPAND_SZ or REG_SZ) and
# raw value text for $name from reg.exe query output lines. Fails closed if
# multiple matching lines or trailing non-whitespace lines appear.
function ConvertFrom-GooGetRegQueryEntry([string[]]$lines, [string]$name) {
  if ($name -notmatch '^[A-Za-z0-9_]+$') {
    throw "Invalid machine environment variable name: $name."
  }
  # reg.exe separates columns with 4 spaces (or a tab on older Windows);
  # matching that delimiter preserves any leading spaces in the value.
  # (?-i:...) keeps the type token uppercase while $name matches
  # case-insensitively.
  $pattern = '^\s+' + $name + '\s+((?-i:REG_[A-Z_]+))(?:(?:    |\t)(.*)|\s*)$'
  $found = $null
  foreach ($line in $lines) {
    if (($line -is [string]) -and ($line -match $pattern)) {
      if ($null -ne $found) {
        throw "Cannot read registry entry for machine environment variable $name."
      }
      $value = if ($null -ne $Matches[2]) { $Matches[2] } else { '' }
      $found = @{ Type = $Matches[1]; Value = $value }
    } elseif (($null -ne $found) -and ($line -is [string]) -and ($line -match '\S')) {
      throw "Cannot read registry entry for machine environment variable $name."
    }
  }
  if ($null -ne $found) {
    return $found
  }
  throw "Cannot read registry entry for machine environment variable $name."
}

# Reads the registry type token and raw value text of $name under the machine
# Environment key via System32 reg.exe. Callers that use Value must guard
# against console code-page loss on non-ASCII values; callers that use only
# Type read only the ASCII type token.
function Get-GooGetMachineEnvironmentEntry([string]$name) {
  if (-not $reg) {
    $reg = Get-GooGetSystemTool 'reg.exe'
    $script:reg = $reg
  }
  $global:LASTEXITCODE = 0
  $lines = @(& $reg query 'HKLM\SYSTEM\CurrentControlSet\Control\Session Manager\Environment' /v $name)
  if ($LASTEXITCODE -ne 0) {
    throw "Cannot read registry entry for machine environment variable ${name}: reg query exited with code $LASTEXITCODE."
  }
  return ConvertFrom-GooGetRegQueryEntry $lines $name
}

# Reads the stored (unexpanded) machine Path from CIM Win32_Environment,
# importing CimCmdlets lazily from $PSHOME so dot-sourcing works on hosts
# without CimCmdlets and an inherited PSModulePath cannot load an incompatible
# copy of the module. When Win32_Environment omits a very long Path or CIM
# fails (for example when WMI is unavailable or times out), falls back to
# System32 reg.exe query only for single-line ASCII-only values so the console
# code page and line splitting cannot alter entries.
function Get-GooGetStoredMachinePath([string]$expanded) {
  $cimReason = $null
  $entries = @()
  try {
    if (-not $cimImported) {
      Import-Module -Name (Join-Path (Join-Path $PSHOME 'Modules') 'CimCmdlets') -ErrorAction Stop
      $script:cimImported = $true
    }
    $entries = @(Get-CimInstance -ClassName 'Win32_Environment' -Filter "Name='Path' AND SystemVariable=TRUE" -OperationTimeoutSec 30 -ErrorAction Stop)
  } catch {
    $cimReason = "Win32_Environment failed ($($_.Exception.Message))"
  }
  if ($null -eq $cimReason) {
    if ($entries.Count -eq 1) {
      $value = $entries[0].VariableValue
      if ($value -isnot [string]) {
        throw 'Cannot read stored machine Path: Win32_Environment VariableValue is not a string.'
      }
      return $value
    }
    if ($entries.Count -gt 1) {
      throw "Cannot read stored machine Path: expected 1 Win32_Environment entry, found $($entries.Count)."
    }
    $cimReason = 'Win32_Environment returned 0 entries'
  }
  if ($expanded -match '[^\x00-\x7F]|[\r\n]') {
    throw "Cannot read stored machine Path: $cimReason and reg.exe fallback cannot safely read non-ASCII or multi-line Path values."
  }
  try {
    $entry = Get-GooGetMachineEnvironmentEntry 'Path'
  } catch {
    throw "Cannot read stored machine Path: ${cimReason}; reg.exe fallback failed: $($_.Exception.Message)"
  }
  if (($entry.Type -cne 'REG_EXPAND_SZ') -and ($entry.Type -cne 'REG_SZ')) {
    throw "Cannot read stored machine Path: ${cimReason}; reg.exe fallback saw unexpected registry type $($entry.Type)."
  }
  $raw = $entry.Value
  if (($raw -match '[^\x00-\x7F]') -or (($raw -match '\?') -and ($expanded -notmatch '\?'))) {
    throw "Cannot read stored machine Path: ${cimReason}; reg.exe output may have lost non-ASCII characters."
  }
  return $raw
}

# Computes the updated stored machine Path value for $root, or $null if no
# Path write is needed. When $updateRoot is true, the caller will write
# machine GooGetRoot as REG_SZ to $root. Fails closed if the stored Path
# cannot be read or does not match $expanded.
function Get-GooGetNextMachinePath([string]$expanded, [string]$root, $updateRoot) {
  if ($expanded -eq '') {
    return Get-GooGetPathWithRoot '' $root
  }
  $rootType = $null
  if (Test-GooGetPathHasEntry $expanded $root) {
    # If $env:GooGetRoot equals $root, Get-ItemProperty may have expanded
    # %GooGetRoot% using the process environment even when HKLM GooGetRoot is
    # REG_EXPAND_SZ (which Windows CreateEnvironmentBlock does not expand inside
    # Path). Verify GooGetRoot is REG_SZ before skipping the raw Path check.
    if ($updateRoot -or ($env:GooGetRoot -isnot [string]) -or (($env:GooGetRoot -replace '\\+$', '') -ne $root)) {
      return $null
    }
    $rootType = (Get-GooGetMachineEnvironmentEntry 'GooGetRoot').Type
    if ($rootType -ceq 'REG_SZ') {
      return $null
    }
  }

  $raw = Get-GooGetStoredMachinePath $expanded
  if (-not (Test-GooGetStoredPathConsistent $raw $expanded)) {
    throw 'Cannot update machine Path: stored Path does not match the registry view.'
  }
  # CreateEnvironmentBlock expands %GooGetRoot% in Path only when Path is
  # REG_EXPAND_SZ and GooGetRoot is REG_SZ (which the caller writes when
  # $updateRoot is true).
  if ((Test-GooGetPathHasEntry $raw '%GooGetRoot%') -and
      ((Get-GooGetMachineEnvironmentEntry 'Path').Type -ceq 'REG_EXPAND_SZ')) {
    if ($updateRoot) {
      return $null
    }
    if ($null -eq $rootType) {
      $rootType = (Get-GooGetMachineEnvironmentEntry 'GooGetRoot').Type
    }
    if ($rootType -ceq 'REG_SZ') {
      return $null
    }
  }
  if (Test-GooGetExpandedPathHasOtherEntry $raw $expanded $root) {
    return $null
  }
  return Get-GooGetPathWithRoot $raw $root
}

# Updates machine GooGetRoot and Path so $root is recorded and reachable on
# Path without expanding stored Path entries. Both values are computed before
# either is written, and any unreadable or inconsistent stored Path fails
# closed before writing. Does not broadcast WM_SETTINGCHANGE because
# SendMessageTimeout requires P/Invoke, which is blocked in ConstrainedLanguage.
function Set-GooGetEnvironment([string]$root) {
  $machineEnv = 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment'
  $current = Get-ItemProperty -LiteralPath $machineEnv -ErrorAction Stop
  if (($null -eq $current) -or ($current.Path -isnot [string])) {
    throw 'Cannot update machine Path: the machine Path environment variable is missing or not a string.'
  }
  $updateRoot = ($current.GooGetRoot -isnot [string]) -or ($current.GooGetRoot -ne $root)
  $newPath = Get-GooGetNextMachinePath $current.Path $root $updateRoot

  if ($updateRoot) {
    # Force REG_SZ so %GooGetRoot% expands in a REG_EXPAND_SZ Path.
    Set-ItemProperty -LiteralPath $machineEnv -Name 'GooGetRoot' -Value $root -Type String
  }
  if ($null -ne $newPath) {
    # Omit -Type to preserve the existing Path kind (REG_EXPAND_SZ or REG_SZ).
    Set-ItemProperty -LiteralPath $machineEnv -Name 'Path' -Value $newPath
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
