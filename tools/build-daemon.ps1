[CmdletBinding()]
param([switch]$Test)
$ErrorActionPreference = 'Stop'
$root = Split-Path $PSScriptRoot -Parent
$image = 'xpush-android-build:r27d-rust1.90'
$dist = (New-Item -ItemType Directory -Force (Join-Path $root 'dist')).FullName
& docker build --platform linux/amd64 --tag $image (Join-Path $PSScriptRoot 'android-build')
if ($LASTEXITCODE -ne 0) { throw 'Android builder image build failed' }

$mounts = @(
    '--mount', "type=bind,src=$(Join-Path $root 'daemon'),dst=/src",
    '--mount', "type=bind,src=$dist,dst=/dist",
    '--mount', 'type=volume,src=xpush-cargo-registry,dst=/usr/local/cargo/registry',
    '--mount', 'type=volume,src=xpush-daemon-target,dst=/target'
)
if ($Test) {
    & docker run --rm --platform linux/amd64 @mounts $image cargo test --locked
    if ($LASTEXITCODE -ne 0) { throw 'Linux host tests failed' }
}
& docker run --rm --platform linux/amd64 @mounts $image sh -ec 'cargo build --locked --release --target aarch64-linux-android && install -m 0755 /target/aarch64-linux-android/release/xpushd /dist/xpushd && wc -c /dist/xpushd && file /dist/xpushd'
if ($LASTEXITCODE -ne 0) { throw 'Android release build failed' }

