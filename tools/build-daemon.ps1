[CmdletBinding()]
param(
    [switch]$Test,
    [ValidateSet('arm64', 'x86_64')][string]$Abi = 'arm64'
)
$ErrorActionPreference = 'Stop'
$root = Split-Path $PSScriptRoot -Parent
$image = 'xpush-android-build:r27d-rust1.90'
$dist = [IO.Directory]::CreateDirectory((Join-Path $root 'dist')).FullName
$daemon = (Get-Item -LiteralPath (Join-Path $root 'daemon')).FullName
& docker build --platform linux/amd64 --tag $image (Join-Path $PSScriptRoot 'android-build')
if ($LASTEXITCODE -ne 0) { throw 'Android builder image build failed' }

$mounts = @(
    '--mount', "type=bind,src=$daemon,dst=/src,readonly",
    '--mount', "type=bind,src=$dist,dst=/dist",
    '--mount', 'type=volume,src=xpush-cargo-registry,dst=/usr/local/cargo/registry',
    '--mount', 'type=volume,src=xpush-daemon-target,dst=/target'
)
if ($Test) {
    & docker run --rm --platform linux/amd64 @mounts $image cargo test --locked
    if ($LASTEXITCODE -ne 0) { throw 'Linux host tests failed' }
}
$target = if ($Abi -eq 'x86_64') { 'x86_64-linux-android' } else { 'aarch64-linux-android' }
$binary = if ($Abi -eq 'x86_64') { 'xpushd-x86_64' } else { 'xpushd' }
& docker run --rm --platform linux/amd64 @mounts $image sh -ec 'cargo build --locked --release --target "$1" && install -m 0755 "/target/$1/release/xpushd" "/dist/$2" && wc -c "/dist/$2" && file "/dist/$2"' -- $target $binary
if ($LASTEXITCODE -ne 0) { throw 'Android release build failed' }

