$ErrorActionPreference='Stop'
Add-Type -AssemblyName System.IO.Compression.FileSystem
$root=(Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..\..')).Path
$fixture=Join-Path $root ('artifacts\package-regression-' + [guid]::NewGuid().ToString('N'))
$folders=@('scripts','src\assets','bin','chrome-win64','driver[fixture]\package')
foreach ($dir in $folders) { New-Item -ItemType Directory -Path (Join-Path $fixture $dir) -Force | Out-Null }
Copy-Item -LiteralPath (Join-Path $root 'scripts\package-portable.ps1') -Destination (Join-Path $fixture 'scripts')
$exe=Join-Path $fixture 'bin\ComicPC.exe'
[IO.File]::WriteAllBytes($exe,[byte[]](1,2,3,4))
[IO.File]::WriteAllText((Join-Path $fixture 'src\config.json'),'{}')
foreach ($file in @('driver[fixture]\node.exe','driver[fixture]\package\cli.js','chrome-win64\chrome.exe','src\assets\fixture.txt')) {
    [IO.File]::WriteAllBytes((Join-Path $fixture $file),[byte[]](1))
}
$hiddenNode=Join-Path $fixture 'driver[fixture]\node.exe'
$hiddenFolder=Join-Path $fixture 'src\assets\optional'
[void][IO.Directory]::CreateDirectory($hiddenFolder)
[IO.File]::WriteAllBytes((Join-Path $hiddenFolder 'fixture.dat'),[byte[]](5,6,7))
[IO.File]::SetAttributes($hiddenNode,[IO.FileAttributes]::Hidden)
[IO.File]::SetAttributes($hiddenFolder,[IO.FileAttributes]::Directory -bor [IO.FileAttributes]::Hidden)
$version='20261203000001'
$hash=(Get-FileHash -LiteralPath $exe).Hash
$receipt=@{version=$version; sha256=$hash}|ConvertTo-Json -Compress
[IO.File]::WriteAllText($exe+'.build.json',$receipt)
$pack=Join-Path $fixture 'scripts\package-portable.ps1'
$driver=Join-Path $fixture 'driver[fixture]'
$prev=$ErrorActionPreference
try {
    $ErrorActionPreference='Continue'
    $result=powershell.exe -NoProfile -File $pack -Version '20261203000002' -PlaywrightDriver $driver -ChromiumSource (Join-Path $fixture 'chrome-win64') 2>&1
    $code=$LASTEXITCODE
} finally { $ErrorActionPreference=$prev }
if ($code -eq 0 -or !(($result|Out-String).Contains('checksum mismatch'))) { throw 'Wrong version did not fail its receipt check' }
"PASS wrong requested version rejected (exit=$code)"
$bundle=Join-Path $fixture "dist\Comic_PC_Portable_$version"
$config=Join-Path $fixture 'src\config.json'
$savedConfig=$config+'.fixture'
$chrome=Join-Path $fixture 'chrome-win64'
function Invoke-ExpectedPackFailure([string]$Expected) {
    $ErrorActionPreference='Continue'
    $output=powershell.exe -NoProfile -File $pack -Version $version -PlaywrightDriver $driver -ChromiumSource $chrome 2>&1 | Out-String
    if (!$LASTEXITCODE -or $output -notmatch $Expected) { throw "Unexpected package result: $output" }
}
function Assert-NoPartialPackage {
    if ((Test-Path -LiteralPath $bundle) -or (Test-Path -LiteralPath ($bundle+'.zip'))) {
        throw 'Failed attempt published a partial package'
    }
    $dist=Join-Path $fixture 'dist'
    if ((Test-Path -LiteralPath $dist) -and @(Get-ChildItem -LiteralPath $dist -Force -Filter '.package-stage-*').Count) {
        throw 'Failed attempt left a staging directory'
    }
}
[IO.File]::Move($config,$savedConfig)
try {
    Invoke-ExpectedPackFailure 'config\.json'
    Assert-NoPartialPackage
} finally { [IO.File]::Move($savedConfig,$config) }
'PASS: missing config does not reserve the version'
$lockedFile=Join-Path $fixture 'src\assets\fixture.txt'
$locked=[IO.File]::Open($lockedFile, [IO.FileMode]::Open, [IO.FileAccess]::Read, [IO.FileShare]::None)
try {
    Invoke-ExpectedPackFailure 'fixture\.txt|Copy-Item'
    Assert-NoPartialPackage
} finally { $locked.Dispose() }
'PASS: in-stage copy failure leaves no partial package or staging'
powershell.exe -NoProfile -File $pack -Version $version -PlaywrightDriver $driver -ChromiumSource (Join-Path $fixture 'chrome-win64')
if ($LASTEXITCODE -ne 0) { throw 'Fixture package failed' }
$bundle=Join-Path $fixture "dist\Comic_PC_Portable_$version"
$entry=(Get-Content -Raw -LiteralPath (Join-Path $bundle 'manifest-sha256.json')|ConvertFrom-Json) | Where-Object { $_.Path -eq 'Comic_PC.exe' }
if ($entry.SHA256 -ne $hash -or !(Test-Path -LiteralPath ($bundle+'.zip'))) { throw 'Manifest or zip invalid' }
"PASS matching version packaged with expected executable checksum"
$expected=Join-Path $bundle 'runtime\chromium\chrome.exe'
$misplaced=Join-Path $bundle 'runtime\chrome-win64\chrome.exe'
if (!(Test-Path -LiteralPath $expected) -or (Test-Path -LiteralPath $misplaced)) { throw 'Nonstandard Chromium source was not put in runtime\chromium' }
$entries=[IO.Compression.ZipFile]::OpenRead($bundle+'.zip')
try {
    if (!($entries.Entries|Where-Object { ($_.FullName.Replace('\','/')).EndsWith('/runtime/chromium/chrome.exe') })) { throw 'ZIP lacks a working Chromium layout' }
    foreach ($suffix in @('/runtime/playwright/driver/node.exe','/runtime/playwright/driver/package/cli.js')) {
        if (!($entries.Entries | Where-Object { $_.FullName.Replace('\','/').EndsWith($suffix) })) {
            throw "ZIP lacks Playwright file $suffix"
        }
    }
} finally { $entries.Dispose() }
'PASS: chrome-win64 input produces runtime/chromium/chrome.exe in both the folder and ZIP'
$unpacked=Join-Path $fixture 'unpacked'
[IO.Compression.ZipFile]::ExtractToDirectory($bundle+'.zip',$unpacked)
$extracted=Join-Path $unpacked ([IO.Path]::GetFileName($bundle))
$inventory=Get-Content -Raw -LiteralPath (Join-Path $extracted 'manifest-sha256.json') | ConvertFrom-Json
foreach ($required in 'runtime\playwright\driver\node.exe','assets\optional\fixture.dat') {
    $row=@($inventory | Where-Object { $_.Path -eq $required })
    if ($row.Count -ne 1) { throw "Hidden file absent from archive manifest: $required" }
}
foreach ($row in $inventory) {
    $stagedFile=Get-Item -LiteralPath (Join-Path $bundle $row.Path) -Force
    $extractedFile=Get-Item -LiteralPath (Join-Path $extracted $row.Path) -Force
    if ($row.Size -ne $extractedFile.Length -or $row.SHA256 -ne (Get-FileHash -LiteralPath $extractedFile.FullName).Hash -or
        $row.SHA256 -ne (Get-FileHash -LiteralPath $stagedFile.FullName).Hash) {
        throw "Extracted file does not match the manifest: $($row.Path)"
    }
}
foreach ($tree in $bundle,$extracted) {
    if (@(Get-ChildItem -LiteralPath $tree -Recurse -File -Force).Count -ne (@($inventory).Count + 1)) {
        throw "File count does not match manifest: $tree"
    }
}
'PASS: hidden dependency and nested hidden assets match manifest after extraction'
if (!(Test-Path -LiteralPath (Join-Path $bundle 'runtime\playwright\driver\node.exe') -PathType Leaf) -or
    !(Test-Path -LiteralPath (Join-Path $bundle 'runtime\playwright\driver\package\cli.js') -PathType Leaf)) {
    throw 'Packaged Playwright driver is incomplete when source has literal brackets'
}
'PASS: exact Playwright paths preserved for bracketed source folder'
$zipHash=(Get-FileHash -LiteralPath ($bundle+'.zip')).Hash
Invoke-ExpectedPackFailure 'Bundle already exists'
if ((Get-FileHash -LiteralPath ($bundle+'.zip')).Hash -ne $zipHash) { throw 'Retry modified a completed archive' }
'PASS: same version succeeds after fixing inputs; an existing completed package is preserved'
