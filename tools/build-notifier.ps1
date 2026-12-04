[CmdletBinding()]
param()
$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$sdk = if ($env:ANDROID_HOME) { $env:ANDROID_HOME } else { (Join-Path $env:LOCALAPPDATA 'Android\Sdk') }
$android = Join-Path $sdk 'platforms\android-36\android.jar'
$d8 = Join-Path $sdk 'build-tools\36.1.0\lib\d8.jar'
foreach ($file in $android, $d8) {
    if (-not (Test-Path -LiteralPath $file -PathType Leaf)) { throw "Missing SDK file: $file" }
}
$dist = [IO.Directory]::CreateDirectory((Join-Path $root 'dist')).FullName
$out = [IO.Directory]::CreateDirectory((Join-Path $root ('notifier/out/' + [guid]::NewGuid()))).FullName
try {
    $classes = [IO.Directory]::CreateDirectory((Join-Path $out 'classes')).FullName
    $sources = @(Get-ChildItem -LiteralPath (Join-Path $root 'notifier/src') -Recurse -Filter '*.java' -File | ForEach-Object FullName)
    & javac --release 11 -encoding UTF-8 -cp $android -d $classes @sources
    if ($LASTEXITCODE) { throw "javac exited $LASTEXITCODE" }
    $jar = Join-Path $out 'notifier.jar'
    & jar cf $jar -C $classes .
    if ($LASTEXITCODE) { throw "jar exited $LASTEXITCODE" }
    & java -cp $d8 com.android.tools.r8.D8 --release --min-api 34 --lib $android --output $out $jar
    if ($LASTEXITCODE) { throw "D8 exited $LASTEXITCODE" }
    $dex = Join-Path $dist 'notifier.dex'
    $built = Join-Path $out 'classes.dex'
    if ([IO.File]::Exists($dex)) { [IO.File]::Replace($built, $dex, (Join-Path $out 'previous.dex')) }
    else { [IO.File]::Move($built, $dex) }
    Write-Output ("Built {0} ({1} bytes)" -f $dex, (Get-Item -LiteralPath $dex).Length)
} finally {
    $outRoot = [IO.Path]::GetFullPath((Join-Path $root 'notifier/out'))
    if ((Split-Path -Parent $out) -eq $outRoot) { Remove-Item -LiteralPath $out -Recurse -Force }
}
