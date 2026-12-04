if ($env:ANDROID_HOME) { return $env:ANDROID_HOME }
if ($env:ANDROID_SDK_ROOT) { return $env:ANDROID_SDK_ROOT }
if ([Environment]::OSVersion.Platform -eq [PlatformID]::Win32NT) {
    return (Join-Path $env:LOCALAPPDATA 'Android\Sdk')
}
throw 'Set ANDROID_HOME or ANDROID_SDK_ROOT to the Android SDK directory.'
