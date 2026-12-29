[CmdletBinding(SupportsShouldProcess = $true)]
param(
  [string]$Bundle,
  [Parameter(Mandatory = $true)][string]$Destination,
  [Parameter(Mandatory = $true)][string]$BackupDirectory,
  [switch]$Apply,
  [switch]$Rollback
)
$ErrorActionPreference = 'Stop'
$dest = (Resolve-Path -LiteralPath $Destination).Path
$runtime = Join-Path $dest 'runtime'
$backup = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($BackupDirectory)
$names = @('Comic_PC.exe', 'PORTABLE_README.txt', 'manifest-sha256.json')
function Assert-Directory([string]$Path) {
  $item = Get-Item -LiteralPath $Path -Force
  if (!$item.PSIsContainer -or ($item.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
    throw "Unexpected or linked directory: $Path"
  }
}
Assert-Directory $dest
Assert-Directory $runtime
if ($backup.TrimEnd('\').Equals($dest.TrimEnd('\'), [StringComparison]::OrdinalIgnoreCase) -or
    $backup.StartsWith($dest.TrimEnd('\') + '\', [StringComparison]::OrdinalIgnoreCase)) {
  throw 'Backup directory must be outside the deployment directory.'
}
if (Test-Path -LiteralPath (Join-Path $runtime 'chromium')) {
  throw 'The destination contains a bundled browser; the browser-free deployment does not remove files.'
}
$running = Get-Process Comic_PC -ErrorAction SilentlyContinue | Where-Object Path -EQ (Join-Path $dest 'Comic_PC.exe')
if ($running) { throw 'Close the application before deployment or rollback.' }

function Get-Digest([string]$Path) {
  (Get-FileHash -LiteralPath $Path -Algorithm SHA256).Hash
}
function Install-Files([string]$Source) {
  foreach ($name in $names) {
    $target = Join-Path $dest $name
    $inputFile = Join-Path $Source $name
    $temporary = Join-Path $dest ('.deploy-' + [Guid]::NewGuid().ToString('N') + '-' + $name)
    $previous = $temporary + '.previous'
    try {
      [IO.File]::Copy($inputFile, $temporary)
      [IO.File]::Replace($temporary, $target, $previous)
      if ((Get-Digest $target) -ne (Get-Digest $inputFile)) { throw "Installed checksum differs: $name" }
    } finally {
      if (Test-Path -LiteralPath $temporary) { Remove-Item -LiteralPath $temporary }
      if (Test-Path -LiteralPath $previous) { Remove-Item -LiteralPath $previous }
    }
  }
}

if ($Rollback) {
  Assert-Directory $backup
  foreach ($name in $names) { Get-Item -LiteralPath (Join-Path $backup $name) | Out-Null }
  if ($Apply -and $PSCmdlet.ShouldProcess($dest, 'Restore previous application files')) { Install-Files $backup }
  Write-Output "Rollback EXE SHA256: $(Get-Digest (Join-Path $backup 'Comic_PC.exe'))"
  return
}
if (!$Bundle) { throw 'Specify the extracted browser-free bundle directory.' }
$source = (Resolve-Path -LiteralPath $Bundle).Path
Assert-Directory $source
if ((Split-Path -Leaf $source) -notmatch '^Comic_PC_Portable_NoBrowser_\d{14}$' -or
    (Test-Path -LiteralPath (Join-Path $source 'runtime\chromium'))) {
  throw 'Only verified browser-free packages can be deployed.'
}
$manifestName = 'manifest-sha256.json'
$manifest = [IO.File]::ReadAllText((Join-Path $source $manifestName)) | ConvertFrom-Json
$actual = @(Get-ChildItem -LiteralPath $source -Recurse -Force)
if ($actual | Where-Object { ($_.Attributes -band [IO.FileAttributes]::ReparsePoint) -or
    $_.Name -match '^(chrome|chromium|msedge|brave|headless_shell|chrome-headless-shell|firefox|MiniBrowser)\.exe$' }) {
  throw 'Package contains a linked item or browser executable.'
}
if (@($actual | Where-Object { !$_.PSIsContainer }).Count -ne $manifest.Count + 1) {
  throw 'Package file count differs from the manifest.'
}
$listed = [Collections.Generic.HashSet[string]]::new([StringComparer]::OrdinalIgnoreCase)
foreach ($file in $manifest) {
  $relative = $file.Path
  if (!$relative -or [IO.Path]::IsPathRooted($relative) -or $relative.Contains(':') -or
      $relative -match '(^|[\\/])\.\.?([\\/]|$)' -or !$listed.Add($relative.Replace('/','\')) -or $relative -eq $manifestName) {
    throw "Unexpected or duplicate manifest path: $relative"
  }
  $from = Join-Path $source $relative
  if ((Get-Item -LiteralPath $from -Force).Length -ne $file.Size -or (Get-Digest $from) -ne $file.SHA256) {
    throw "Package checksum differs: $relative"
  }
  if ($relative -notin $names) {
    $existing = Join-Path $dest $relative
    if (!(Test-Path -LiteralPath $existing -PathType Leaf) -or (Get-Digest $existing) -ne $file.SHA256) {
      throw "Installed dependency or configuration differs; not overwriting: $relative"
    }
  }
}
foreach ($name in $names) {
  if ($name -ne $manifestName -and !$listed.Contains($name)) { throw "Required package member missing: $name" }
  $installed = Get-Item -LiteralPath (Join-Path $dest $name) -Force
  if ($installed.PSIsContainer -or ($installed.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
    throw "Unexpected or linked application file: $name"
  }
}
$state = Join-Path $runtime 'comic_downloader_state.json'
$stateHash = if (Test-Path -LiteralPath $state -PathType Leaf) { Get-Digest $state }
Write-Output "Verified browser-free deployment: $source -> $dest"
if (!$Apply -or !$PSCmdlet.ShouldProcess($dest, 'Deploy verified browser-free application files')) { return }
if (Test-Path -LiteralPath $backup) { throw "Backup path already exists: $backup" }
[void][IO.Directory]::CreateDirectory($backup)
foreach ($name in $names) {
  $installed = Join-Path $dest $name
  $save = Join-Path $backup $name
  [IO.File]::Copy($installed, $save)
  if ((Get-Digest $installed) -ne (Get-Digest $save)) { throw "Backup checksum differs: $name" }
}
try {
  Install-Files $source
  if ($stateHash -and $stateHash -ne (Get-Digest $state)) { throw 'The task state changed during deployment.' }
} catch {
  Install-Files $backup
  throw
}
Write-Output "Production EXE SHA256: $(Get-Digest (Join-Path $dest 'Comic_PC.exe'))"
if ($stateHash) { Write-Output "Task state unchanged: $stateHash" }
