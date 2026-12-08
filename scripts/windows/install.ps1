<#
.SYNOPSIS
Installs native Jerboa for the current user: the CLI, the daemon, Spark,
burrow and the Rust kernel, into %LOCALAPPDATA%\Programs\Jerboa, and puts the
CLI on the user's PATH. No administrator is needed, except once to turn on
the Windows Hypervisor Platform, which this script checks and explains.

.PARAMETER Source
The unpacked distribution (default: the directory of this script).
#>
param([string]$Source = $PSScriptRoot)
$ErrorActionPreference = 'Stop'

$files = 'jerboa.exe', 'jerboad.exe', 'spark.exe', 'burrow.exe', 'jkernel'
foreach ($f in $files) {
    if (-not (Test-Path (Join-Path $Source $f))) { throw "missing $f in $Source" }
}
$sums = Join-Path $Source 'SHA256SUMS'
if (Test-Path $sums) {
    foreach ($line in Get-Content $sums) {
        $want, $name = $line -split '\s+\*?', 2
        $got = (Get-FileHash -Algorithm SHA256 (Join-Path $Source $name)).Hash.ToLower()
        if ($got -ne $want.ToLower()) { throw "$name does not match SHA256SUMS" }
    }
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
