[CmdletBinding()]
param([ValidateSet('arm64', 'x86_64')][string]$Abi = 'arm64')
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.IO.Compression
Add-Type -AssemblyName System.IO.Compression.FileSystem
$root = Split-Path -Parent $PSScriptRoot
$module = Join-Path $root 'module'
$dist = [IO.Directory]::CreateDirectory((Join-Path $root 'dist')).FullName
$dex = Get-Item -LiteralPath (Join-Path $dist 'notifier.dex') -ErrorAction Stop
$props = Get-Content -Raw -Encoding utf8 -LiteralPath (Join-Path $module 'module.prop') | ConvertFrom-StringData
if ($props.version -notmatch '^v[0-9]+\.[0-9]+\.[0-9]+$') { throw 'Invalid module version' }
$suffix = if ($Abi -eq 'x86_64') { '-x86_64' } else { '' }
$zip = Join-Path $dist ("xpush-" + $props.version + $suffix + ".zip")
$stage = [IO.Directory]::CreateDirectory((Join-Path $dist ("pack-" + [guid]::NewGuid()))).FullName
$utf8 = New-Object System.Text.UTF8Encoding($false)
try {
    $sdk = & (Join-Path $PSScriptRoot 'android-sdk.ps1')
    $ndk = if ($env:ANDROID_NDK_HOME) { $env:ANDROID_NDK_HOME } else {
        (Get-ChildItem -Directory -LiteralPath (Join-Path $sdk 'ndk') |
            Sort-Object { [version]$_.Name } -Descending | Select-Object -First 1).FullName
    }
    $prebuiltClang = if ([Environment]::OSVersion.Platform -eq [PlatformID]::Win32NT) {
        'windows-x86_64/bin/clang.exe'
    } else {
        'linux-x86_64/bin/clang'
    }
    $clang = Join-Path $ndk "toolchains/llvm/prebuilt/$prebuiltClang"
    $waiter = Join-Path $stage 'service-wait'
    $target = if ($Abi -eq 'x86_64') { 'x86_64-linux-android31' } else { 'aarch64-linux-android31' }
    & $clang "--target=$target" -Os -Wall -Wextra -Werror '-Wl,-s' '-Wl,-z,max-page-size=16384' (Join-Path $PSScriptRoot 'service-wait.c') -o $waiter
    if ($LASTEXITCODE) { throw "Building service-wait failed ($LASTEXITCODE)" }

    $files = [ordered]@{}
    foreach ($f in (Get-ChildItem -LiteralPath $module -File -Recurse | Sort-Object FullName)) {
        $name = $f.FullName.Substring($module.Length + 1).Replace('\', '/')
        $files.Add($name, $f.FullName)
    }
    $files.Add('notifier.dex', $dex.FullName)
    $files.Add('bin/service-wait', $waiter)
    $notes = Join-Path $stage 'module-notes.txt'
    $python = if ([Environment]::OSVersion.Platform -eq [PlatformID]::Win32NT) { 'python' } else { 'python3' }
    Push-Location -LiteralPath $root
    try {
        & $python (Join-Path $PSScriptRoot 'release-metadata.py') --module-notes $props.version $notes
        if ($LASTEXITCODE) { throw "Extracting module changelog failed ($LASTEXITCODE)" }
    } finally { Pop-Location }
    $files.Add('changelog.md', $notes)
    $daemon = Join-Path $dist "xpushd$suffix"
    if (-not (Test-Path -LiteralPath $daemon -PathType Leaf)) {
        if ($Abi -eq 'x86_64') { throw "Missing emulator binary: $daemon" }
        Write-Warning 'dist/xpushd missing: packaging a placeholder. This ZIP cannot run the daemon.'
        $daemon = Join-Path $stage 'xpushd'
        [IO.File]::WriteAllText($daemon, "#!/system/bin/sh`necho 'xpushd binary missing' >&2`nexit 78`n", $utf8)
    }
    $files.Add('bin/xpushd', $daemon)
    $pending = Join-Path $stage 'module.zip'
    $archive = [IO.Compression.ZipFile]::Open($pending, 'Create')
    try {
        foreach ($name in $files.Keys) {
            $entry = $archive.CreateEntry($name, 'Optimal')
            $stream = $entry.Open()
            try {
                if ($name.EndsWith('.sh') -or $name.StartsWith('META-INF/')) {
                    $lf = [IO.File]::ReadAllText($files[$name]).Replace("`r`n", "`n").Replace("`r", "`n")
                    $bytes = $utf8.GetBytes($lf)
                    $stream.Write($bytes, 0, $bytes.Length)
                } else {
                    $inputFile = [IO.File]::OpenRead($files[$name])
                    try { $inputFile.CopyTo($stream) } finally { $inputFile.Dispose() }
                }
            } finally { $stream.Dispose() }
        }
    } finally { $archive.Dispose() }
    $archive = [IO.Compression.ZipFile]::OpenRead($pending)
    try {
        foreach ($required in 'module.prop','changelog.md','bin/xpushd','bin/service-wait','notifier.dex','service.sh','service-lib.sh','customize.sh','uninstall.sh','action.sh','config.example.toml','webroot/index.html','META-INF/com/google/android/update-binary','META-INF/com/google/android/updater-script') {
            $entry = $archive.GetEntry($required)
            if (-not $entry -or -not $entry.Length) { throw "Missing or empty: $required" }
        }
        foreach ($entry in $archive.Entries) {
            if ($entry.FullName -match '(^/|\\|(^|/)\.\.(/|$))') { throw "Invalid path: $($entry.FullName)" }
            if ($entry.FullName.EndsWith('.sh') -or $entry.FullName.StartsWith('META-INF/')) {
                $reader = New-Object IO.StreamReader($entry.Open())
                try { if ($reader.ReadToEnd().Contains("`r")) { throw "CR in $($entry.FullName)" } }
                finally { $reader.Dispose() }
            }
            Write-Output ("{0,8}  {1}" -f $entry.Length, $entry.FullName)
        }
    } finally { $archive.Dispose() }
    if ([IO.File]::Exists($zip)) { [IO.File]::Replace($pending, $zip, (Join-Path $stage 'previous.zip')) }
    else { [IO.File]::Move($pending, $zip) }
    Write-Output ("Built {0} ({1} bytes)" -f $zip, (Get-Item -LiteralPath $zip).Length)
} finally {
    if ((Split-Path -Parent $stage) -eq $dist) { Remove-Item -LiteralPath $stage -Recurse -Force }
}
