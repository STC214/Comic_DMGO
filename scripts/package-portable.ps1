param(
  [Parameter(Mandatory = $true)][ValidatePattern('^\d{14}$')][string]$Version,
  [string]$ChromiumSource = $env:COMIC_CHROMIUM_SOURCE,
  [string]$PlaywrightDriver = "$env:LOCALAPPDATA\ms-playwright-go\1.61.1",
  [string]$ExecutablePath,
  [switch]$WithoutBrowser
)
$ErrorActionPreference = 'Stop'
$root = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..')).Path
$source = Join-Path $root 'src'
if (!$ChromiumSource) { $ChromiumSource = Join-Path $root 'runtime\chromium' }
$exe = if ($ExecutablePath) { (Resolve-Path -LiteralPath $ExecutablePath).Path } else { Join-Path $root 'bin\ComicPC.exe' }
if (!(Test-Path -LiteralPath $exe -PathType Leaf)) { throw "Missing executable: $exe" }
$receiptPath = $exe + '.build.json'
if (!(Test-Path -LiteralPath $receiptPath -PathType Leaf)) { throw 'Missing build receipt; run scripts/build.ps1 first' }
$receipt = [IO.File]::ReadAllText($receiptPath) | ConvertFrom-Json
if ($receipt.version -cne $Version -or $receipt.sha256 -ne (Get-FileHash -LiteralPath $exe -Algorithm SHA256).Hash) {
  throw 'Build receipt, requested version, or executable checksum mismatch; rebuild before packaging'
}
if (!$WithoutBrowser -and !(Test-Path -LiteralPath (Join-Path $ChromiumSource 'chrome.exe') -PathType Leaf)) { throw "Missing Chromium: $ChromiumSource" }
if (!(Test-Path -LiteralPath (Join-Path $PlaywrightDriver 'node.exe') -PathType Leaf) -or
    !(Test-Path -LiteralPath (Join-Path $PlaywrightDriver 'package\cli.js') -PathType Leaf)) {
  throw "Missing Playwright driver: $PlaywrightDriver"
}
$config = Join-Path $source 'config.json'
$assets = Join-Path $source 'assets'
if (!(Test-Path -LiteralPath $config -PathType Leaf)) { throw "Missing config.json: $config" }
if (!(Test-Path -LiteralPath $assets -PathType Container)) { throw "Missing assets: $assets" }
$distRoot = Join-Path $root 'dist'
$bundleName = if ($WithoutBrowser) { "Comic_PC_Portable_NoBrowser_$Version" } else { "Comic_PC_Portable_$Version" }
$finalBundle = Join-Path $distRoot $bundleName
$finalZip = $finalBundle + '.zip'
if (Test-Path -LiteralPath $finalBundle) { throw "Bundle already exists: $finalBundle" }
if (Test-Path -LiteralPath $finalZip) { throw "Archive already exists: $finalZip" }

$stageName = '.package-stage-' + [Guid]::NewGuid().ToString('N')
$stageRoot = Join-Path $distRoot $stageName
$bundle = Join-Path $stageRoot $bundleName
$zip = $bundle + '.zip'
[void][IO.Directory]::CreateDirectory($distRoot)
if ((Get-Item -LiteralPath $distRoot).Attributes -band [IO.FileAttributes]::ReparsePoint) {
  throw "Distribution directory is a filesystem link: $distRoot"
}
New-Item -ItemType Directory -Path $stageRoot | Out-Null
try {
New-Item -ItemType Directory -Force -Path $bundle,(Join-Path $bundle 'runtime'),(Join-Path $bundle 'workers'),(Join-Path $bundle 'download'),(Join-Path $bundle 'logs'),(Join-Path $bundle '.tmp') | Out-Null
Copy-Item -LiteralPath $exe -Destination (Join-Path $bundle 'Comic_PC.exe')
if ((Get-FileHash -LiteralPath (Join-Path $bundle 'Comic_PC.exe') -Algorithm SHA256).Hash -ne $receipt.sha256) {
  throw 'Copied executable checksum changed while packaging'
}
Copy-Item -LiteralPath $config -Destination $bundle
Copy-Item -LiteralPath $assets -Destination $bundle -Recurse
if (!$WithoutBrowser) {
  $portableChromium = Join-Path $bundle 'runtime\chromium'
  Copy-Item -LiteralPath $ChromiumSource -Destination $portableChromium -Recurse
  if (!(Test-Path -LiteralPath (Join-Path $portableChromium 'chrome.exe') -PathType Leaf)) {
    throw 'Packaged Chromium is missing runtime\chromium\chrome.exe'
  }
}
$portableDriver = Join-Path $bundle 'runtime\playwright\driver'
New-Item -ItemType Directory -Force -Path (Split-Path -Parent $portableDriver) | Out-Null
Copy-Item -LiteralPath $PlaywrightDriver -Destination $portableDriver -Recurse
if (!(Test-Path -LiteralPath (Join-Path $portableDriver 'node.exe') -PathType Leaf) -or
    !(Test-Path -LiteralPath (Join-Path $portableDriver 'package\cli.js') -PathType Leaf)) {
  throw 'Packaged Playwright driver is incomplete'
}
if ($WithoutBrowser) {
  $unexpectedBrowser = Get-ChildItem -LiteralPath $bundle -Recurse -File -Force |
      Where-Object { $_.Name -match '^(chrome|chromium|msedge|brave|headless_shell|chrome-headless-shell|firefox|MiniBrowser)\.exe$' } |
      Select-Object -First 1
  if ($unexpectedBrowser) { throw "Unexpected browser executable in the browser-free package: $($unexpectedBrowser.FullName)" }
}
Set-Content -LiteralPath (Join-Path $bundle 'workers\.keep') -Value 'Portable-root marker; Go myreading workers are built into Comic_PC.exe.' -Encoding UTF8
$browserRequirements = '不要求安装 Go、Node.js、Python、Playwright、Chrome 或 Edge。'
$browserComponent = '- 浏览器：runtime\chromium\chrome.exe'
$browserBehavior = '程序最高优先级使用本目录内的 Chromium。'
if ($WithoutBrowser) {
  $browserRequirements = '不包含浏览器。计算机需安装兼容的 Edge、Chrome 或 Chromium，也可在顶部「浏览器」选择已有的浏览器。无需安装 Go、Node.js 或 Python。'
  $browserComponent = '- 浏览器：不随包分发'
  $browserBehavior = '未手动选择浏览器时，程序会尝试检测已有的兼容浏览器。'
}
$portableReadme = @"
Comic PC 便携版 $Version

【启动】
解压完整目录后直接运行 Comic_PC.exe。

【环境】
$browserRequirements

【内置组件】
$browserComponent
- Playwright 驱动和 Node.js：runtime\playwright\driver
- 下载线路：Rod（默认）和 Playwright-Go
- 配置：config.json，可将 engine 设置为 rod 或 playwright

【运行行为】
${browserBehavior}普通任务启动时浏览器保持隐藏；检测到验证时才显示窗口，验证完成后重新隐藏并继续下载。
下载结果默认写入 download，日志、状态、profile 和缩略图保留在本目录内。

【完整性】
manifest-sha256.json 记录包内文件的大小和 SHA256。
"@
$portableReadme | Set-Content -LiteralPath (Join-Path $bundle 'PORTABLE_README.txt') -Encoding UTF8
$manifest = @(Get-ChildItem -LiteralPath $bundle -Recurse -File -Force | ForEach-Object {
  [pscustomobject]@{ Path = $_.FullName.Substring($bundle.Length + 1); Size = $_.Length; SHA256 = (Get-FileHash -LiteralPath $_.FullName -Algorithm SHA256).Hash }
})
$manifestName = 'manifest-sha256.json'
$manifestPath = Join-Path $bundle $manifestName
ConvertTo-Json -InputObject $manifest -Depth 3 | Set-Content -LiteralPath $manifestPath -Encoding UTF8

# Compress-Archive skips hidden files. Add the whole tree and verify every
# archived file against the staged manifest before exposing either output.
Add-Type -AssemblyName System.IO.Compression.FileSystem
[IO.Compression.ZipFile]::CreateFromDirectory($bundle, $zip, [IO.Compression.CompressionLevel]::Optimal, $true)
$expected = [Collections.Generic.Dictionary[string,object]]::new([StringComparer]::Ordinal)
foreach ($file in $manifest) {
  $expected.Add("$bundleName/" + $file.Path.Replace('\','/'), $file)
}
$expected.Add("$bundleName/$manifestName", [pscustomobject]@{
  Size = (Get-Item -LiteralPath $manifestPath).Length
  SHA256 = (Get-FileHash -LiteralPath $manifestPath -Algorithm SHA256).Hash
})
$archive = [IO.Compression.ZipFile]::OpenRead($zip)
$sha = [Security.Cryptography.SHA256]::Create()
try {
  foreach ($entry in $archive.Entries) {
    $name = $entry.FullName.Replace('\','/')
    if ($name.EndsWith('/')) { continue }
    if (!$expected.ContainsKey($name)) { throw "Unexpected or duplicate ZIP entry: $name" }
    $file = $expected[$name]
    if ($entry.Length -ne $file.Size) { throw "ZIP entry size mismatch: $name" }
    $stream = $entry.Open()
    try {
      $hash = [BitConverter]::ToString($sha.ComputeHash($stream)).Replace('-', '')
    } finally { $stream.Dispose() }
    if ($hash -ne $file.SHA256) { throw "ZIP entry checksum mismatch: $name" }
    [void]$expected.Remove($name)
  }
  if ($expected.Count) { throw "ZIP entries missing: $($expected.Keys -join ', ')" }
} finally {
  $sha.Dispose()
  $archive.Dispose()
}
# Neither final path is reserved until both staged outputs are complete.
# Move fails instead of replacing an output from a concurrent packager.
[IO.Directory]::Move($bundle, $finalBundle)
try {
  [IO.File]::Move($zip, $finalZip)
} catch {
  try {
    [IO.Directory]::Move($finalBundle, $bundle)
  } catch {
    Write-Warning "Could not withdraw this invocation's bundle at $finalBundle : $_"
  }
  throw
}
} finally {
  $stage = Get-Item -LiteralPath $stageRoot -ErrorAction SilentlyContinue
  if ($stage -and $stage.Name -ceq $stageName -and $stage.Parent.FullName -eq $distRoot -and
      !(($stage.Attributes -bor $stage.Parent.Attributes) -band [IO.FileAttributes]::ReparsePoint)) {
    try {
      [IO.Directory]::Delete($stage.FullName, $true)
    } catch {
      Write-Warning "Could not clean package staging at $stageRoot : $_"
    }
  }
}
Write-Output "Bundle: $finalBundle"
Write-Output "Archive: $finalZip"
Get-FileHash -LiteralPath $finalZip -Algorithm SHA256
