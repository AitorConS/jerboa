<#
.SYNOPSIS
Installs native Jerboa for the current user: the CLI, the daemon, Spark,
burrow and the Rust kernel, into %LOCALAPPDATA%\Programs\Jerboa, and puts the
CLI on the user's PATH. No administrator is needed, except once to turn on
the Windows Hypervisor Platform, which this script checks and explains.

.PARAMETER Source
The unpacked distribution (default: the directory of this script).

.PARAMETER SumsSha256
The SHA-256 of the distribution's SHA256SUMS, as package.sh printed it for
whoever built the zip. SHA256SUMS travels inside the zip, so on its own it
only catches a damaged copy: anyone who can change the zip can change it
too. Given this digest from a source you trust, the files are checked
against sums that you trust. The zip is not signed and is not part of the
signed release.
#>
param([string]$Source = $PSScriptRoot, [string]$SumsSha256 = '')
$ErrorActionPreference = 'Stop'

$files = 'jerboa.exe', 'jerboad.exe', 'spark.exe', 'burrow.exe', 'jkernel'
foreach ($f in $files) {
    if (-not (Test-Path (Join-Path $Source $f))) { throw "missing $f in $Source" }
}
$sums = Join-Path $Source 'SHA256SUMS'
if (-not (Test-Path $sums)) { throw "missing SHA256SUMS in ${Source}: this is not a complete distribution" }
if ($SumsSha256) {
    $got = (Get-FileHash -Algorithm SHA256 $sums).Hash.ToLower()
    if ($got -ne $SumsSha256.Trim().ToLower()) { throw "SHA256SUMS does not match the digest given with -SumsSha256" }
} else {
    Write-Warning 'No -SumsSha256 given: the files are checked against the SHA256SUMS inside the zip, which catches a damaged copy but not a changed one.'
}
# Only the files installed are looked up, by their exact names: no path is
# ever built from what SHA256SUMS says.
$want = @{}
foreach ($line in Get-Content $sums) {
    if ($line -match '^([0-9a-fA-F]{64}) [ *]?(\S+)$') { $want[$Matches[2]] = $Matches[1].ToLower() }
}
foreach ($f in $files) {
    if (-not $want.ContainsKey($f)) { throw "SHA256SUMS has no sum for $f" }
    $got = (Get-FileHash -Algorithm SHA256 (Join-Path $Source $f)).Hash.ToLower()
    if ($got -ne $want[$f]) { throw "$f does not match SHA256SUMS" }
}

$dest = Join-Path $env:LOCALAPPDATA 'Programs\Jerboa'
New-Item -ItemType Directory -Force -Path $dest | Out-Null
# A running daemon holds its executable open: stop it first.
$cli = Join-Path $dest 'jerboa.exe'
if (Test-Path $cli) { & $cli daemon stop 2>$null | Out-Null }
foreach ($f in $files) { Copy-Item -Force (Join-Path $Source $f) $dest }

$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
if (-not (($userPath -split ';') -contains $dest)) {
    [Environment]::SetEnvironmentVariable('Path', ($userPath.TrimEnd(';') + ';' + $dest).TrimStart(';'), 'User')
    Write-Host "Added $dest to your PATH (open a new terminal to use it)."
}
Write-Host "Installed Jerboa in $dest"

# The Windows Hypervisor Platform: the only step that needs an administrator.
$feature = $null
try { $feature = (Get-WindowsOptionalFeature -Online -FeatureName HypervisorPlatform -ErrorAction Stop).State } catch { }
if ($feature -and $feature -ne 'Enabled') {
    Write-Warning "The Windows Hypervisor Platform is $feature. As administrator, run:"
    Write-Warning '  Enable-WindowsOptionalFeature -Online -FeatureName HypervisorPlatform -All'
    Write-Warning 'then restart Windows.'
} else {
    Write-Host 'Next: jerboa doctor, then jerboa daemon start'
}
