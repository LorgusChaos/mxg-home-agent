# Builds everything: agent for the box (linux/arm, GOARM=7: arm64 builds crash with SIGILL on this kernel),
# the probe, the PC viewer, and the portable viewer folder. Output: agent\build\ and portable\.
# The BLE bridge APK is built by bmsbridge\build.ps1.
#
# portable\ (what the owner starts: a double click on MXG.exe, nothing else):
#   MXG.exe   viewer without a console window (-H windowsgui)
#   adb\      adb.exe + AdbWinApi.dll + AdbWinUsbApi.dll, copied from platform-tools\ next to this project
#             (not in the repository: Google's platform-tools licence does not allow redistributing them)
#   mxg.ini   box address; seeded from box.txt on the first build, later changed on the page
#   data\     created by MXG.exe itself
$ErrorActionPreference = 'Continue'
$go = 'C:\Program Files\Go\bin\go.exe'
$root = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
Push-Location (Join-Path $root 'agent')
try {
    $env:GOOS = ''; $env:GOARCH = ''
    & $go test ./internal/...
    if ($LASTEXITCODE) { throw 'tests failed' }
    $env:CGO_ENABLED = '0'; $env:GOOS = 'linux'; $env:GOARCH = 'arm'; $env:GOARM = '7'
    & $go vet ./...
    & $go build -trimpath -ldflags='-s -w' -o build/mxg-arm ./cmd/mxg
    & $go build -trimpath -ldflags='-s -w' -o build/mustprobe-arm ./cmd/mustprobe
    $env:GOOS = 'windows'; $env:GOARCH = 'amd64'
    & $go vet ./cmd/mxgview
    & $go build -trimpath -ldflags='-s -w -H windowsgui' -o build/mxgview.exe ./cmd/mxgview
    if ($LASTEXITCODE) { throw 'mxgview build failed' }
    Get-ChildItem build | Select-Object Name, Length, LastWriteTime | Format-Table -AutoSize
} finally {
    Remove-Item Env:GOOS, Env:GOARCH, Env:GOARM, Env:CGO_ENABLED -ErrorAction SilentlyContinue
    Pop-Location
}

# ---- portable folder ----
$pt = Join-Path $root 'portable'
New-Item -ItemType Directory -Force (Join-Path $pt 'adb') | Out-Null
try {
    Copy-Item (Join-Path $root 'agent\build\mxgview.exe') (Join-Path $pt 'MXG.exe') -Force -ErrorAction Stop
} catch {
    Write-Warning "portable\MXG.exe is in use - press «Выход» on the page (or wait 5 min after closing it) and run the build again."
}
$tools = Join-Path $root 'platform-tools'
foreach ($f in 'adb.exe', 'AdbWinApi.dll', 'AdbWinUsbApi.dll') {
    $from = Join-Path $tools $f; $to = Join-Path $pt "adb\$f"
    if (Test-Path $from) {
        if (-not (Test-Path $to) -or (Get-Item $from).Length -ne (Get-Item $to).Length) {
            try { Copy-Item $from $to -Force -ErrorAction Stop } catch { Write-Warning "$f is in use (adb running) - kept the old copy" }
        }
    } elseif (-not (Test-Path $to)) {
        Write-Warning "no $from - put Android platform-tools (adb.exe, AdbWinApi.dll, AdbWinUsbApi.dll) into portable\adb\"
    }
}
$ini = Join-Path $pt 'mxg.ini'
$boxTxt = Join-Path $root 'box.txt'
if (-not (Test-Path $ini) -and (Test-Path $boxTxt)) {
    $b = (Get-Content $boxTxt -TotalCount 1).Trim()
    [IO.File]::WriteAllText($ini, "box=$b`r`nport=8787`r`n")
}
Get-ChildItem $pt | Select-Object Name, Length, LastWriteTime | Format-Table -AutoSize
