# Deploys agent\build\mxg-arm to the box over a flaky Wi-Fi/adb link, without Git Bash (PowerShell 5.1):
#   1) pushes the binary in 256 KB chunks, each checked by MD5 and retried until it matches (resumable);
#   2) joins them into /data/mxg/mxg.new on the box and checks the MD5 of the whole file;
#   3) starts agent\deploy\update.sh on the box detached (setsid), which stops, replaces and starts the agent.
# Usage: powershell -ExecutionPolicy Bypass -File scripts\deploy_agent.ps1 [-Box IP:5555] [-Adb path\adb.exe]
# Box address: -Box, then box= in portable\mxg.ini, then box.txt.
param([string]$Box = '', [string]$Adb = '', [int]$Minutes = 45)
$root = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
if (-not $Box) {
    $ini = Join-Path $root 'portable\mxg.ini'
    if (Test-Path $ini) { $m = Select-String -Path $ini -Pattern '^box=(.+)$' | Select-Object -First 1; if ($m) { $Box = $m.Matches[0].Groups[1].Value.Trim() } }
}
if (-not $Box -and (Test-Path (Join-Path $root 'box.txt'))) { $Box = (Get-Content (Join-Path $root 'box.txt') -TotalCount 1).Trim() }
if (-not $Box) { throw 'box address not set: -Box IP:5555, portable\mxg.ini or box.txt' }
if (-not $Adb) {
    foreach ($p in @((Join-Path $root 'portable\adb\adb.exe'), (Join-Path $root 'platform-tools\adb.exe'), 'adb')) {
        if ($p -eq 'adb' -or (Test-Path $p)) { $Adb = $p; break }
    }
}
$bin = Join-Path $root 'agent\build\mxg-arm'
$work = Join-Path $env:TEMP 'mxg-deploy'
New-Item -ItemType Directory -Force $work | Out-Null
Get-ChildItem $work -File | Remove-Item -Force
$bytes = [IO.File]::ReadAllBytes($bin); $size = 256KB; $n = [math]::Ceiling($bytes.Length / $size)
$md5 = [Security.Cryptography.MD5]::Create()
function Get-Md5Hex($b) { ([BitConverter]::ToString($md5.ComputeHash($b)) -replace '-', '').ToLower() }
$parts = for ($i = 0; $i -lt $n; $i++) {
    $len = [math]::Min($size, $bytes.Length - $i * $size)
    $seg = New-Object byte[] $len; [Array]::Copy($bytes, $i * $size, $seg, 0, $len)
    $name = 'p{0:D3}' -f $i; $path = Join-Path $work $name; [IO.File]::WriteAllBytes($path, $seg)
    [pscustomobject]@{ name = $name; path = $path; md5 = (Get-Md5Hex $seg) }
}
$whole = Get-Md5Hex $bytes
"agent $($bytes.Length) bytes, $n chunks, md5 $whole -> $Box"
function Connect-Box {
    $d = & $Adb devices 2>$null
    if (-not ($d -match "$([regex]::Escape($Box))\s+device")) { & $Adb disconnect $Box 2>$null | Out-Null; & $Adb connect $Box 2>$null | Out-Null; Start-Sleep 2 }
}
function Get-RemoteMd5($path) { ((& $Adb -s $Box exec-out "md5sum $path 2>/dev/null" 2>$null) -split ' ')[0] }
$end = (Get-Date).AddMinutes($Minutes)
Connect-Box; & $Adb -s $Box shell 'mkdir -p /data/local/tmp/mxgchunks' 2>$null | Out-Null
$done = @{}
while ($done.Count -lt $n -and (Get-Date) -lt $end) {
    foreach ($p in $parts) {
        if ($done[$p.name] -or (Get-Date) -gt $end) { continue }
        Connect-Box
        $rp = "/data/local/tmp/mxgchunks/$($p.name)"
        if ((Get-RemoteMd5 $rp) -ne $p.md5) { & $Adb -s $Box push $p.path $rp 2>$null | Out-Null }
        if ((Get-RemoteMd5 $rp) -eq $p.md5) { $done[$p.name] = $true; "$(Get-Date -Format HH:mm:ss) $($p.name) ok ($($done.Count)/$n)" }
        else { "$(Get-Date -Format HH:mm:ss) $($p.name) failed, retry later"; Start-Sleep 3 }
    }
}
if ($done.Count -lt $n) { "INCOMPLETE: $($done.Count)/$n chunks - run again, finished chunks are kept"; exit 1 }
$joined = ''
for ($t = 0; $t -lt 10 -and $joined -ne $whole; $t++) {
    Connect-Box
    & $Adb -s $Box shell "cat /data/local/tmp/mxgchunks/p* > /data/mxg/mxg.new && sync" 2>$null | Out-Null
    $joined = Get-RemoteMd5 '/data/mxg/mxg.new'
    if ($joined -ne $whole) { Start-Sleep 5 }
}
if ($joined -ne $whole) { "joined file md5 $joined != $whole - not installed"; exit 1 }
"joined OK"
$fired = $false
for ($t = 0; $t -lt 6 -and -not $fired; $t++) {
    Connect-Box
    & $Adb -s $Box push (Join-Path $root 'agent\deploy\update.sh') /data/local/tmp/update.sh 2>$null | Out-Null
    $o = & $Adb -s $Box shell "busybox setsid busybox nohup sh /data/local/tmp/update.sh $($bytes.Length) </dev/null >/dev/null 2>&1 & sleep 2; echo fired" 2>$null
    if ("$o" -match 'fired') { $fired = $true } else { Start-Sleep 5 }
}
if (-not $fired) { 'could not start update.sh - run the script again'; exit 1 }
Start-Sleep 25
for ($t = 0; $t -lt 6; $t++) {
    Connect-Box
    $o = & $Adb -s $Box exec-out 'tail -n 3 /data/mxg/update.log; grep " start," /data/mxg/mxg.log | tail -n 1; rm -rf /data/local/tmp/mxgchunks' 2>$null
    if ($o) { $o; break }
    Start-Sleep 6
}
