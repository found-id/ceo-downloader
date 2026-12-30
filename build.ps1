# Builds Ceo Downloader, installs it for this user, and makes the desktop shortcut.
# An installed copy that is downloading is left alone: the update waits until nothing is running.
$ErrorActionPreference = 'Stop'
Set-Location $PSScriptRoot
if (-not (Test-Path bin\aria2c.exe)) {
    $tmp = Join-Path $env:TEMP ("aria2-" + [guid]::NewGuid()); New-Item -ItemType Directory $tmp | Out-Null
    Invoke-WebRequest https://github.com/aria2/aria2/releases/download/release-1.37.0/aria2-1.37.0-win-64bit-build1.zip -OutFile "$tmp\a.zip" -UseBasicParsing
    if ((Get-FileHash "$tmp\a.zip").Hash -ne '67D015301EEF0B612191212D564C5BB0A14B5B9C4796B76454276A4D28D9B288') { throw 'Checksum aria2 tidak cocok' }
    Expand-Archive "$tmp\a.zip" "$tmp\x"; New-Item -ItemType Directory -Force bin | Out-Null
    Copy-Item "$tmp\x\*\aria2c.exe" bin
}
go build -trimpath -ldflags "-s -w -H windowsgui" -o bin\CeoDownloader.exe .
if ($LASTEXITCODE) { throw 'Build gagal' }

$app = "$env:LOCALAPPDATA\Programs\CeoDownloader"; New-Item -ItemType Directory -Force $app | Out-Null
$tokenFile = "$env:LOCALAPPDATA\CeoDownloader\token"
$fresh = -not (Test-Path "$app\CeoDownloader.exe")
function Get-State {
    if (-not (Test-Path $tokenFile)) { return $null }
    try { Invoke-RestMethod http://127.0.0.1:6877/api/state -Headers @{ 'X-Ceo-Token' = (Get-Content $tokenFile -Raw).Trim() } -TimeoutSec 10 } catch { $null }
}
$state = Get-State
if ($state) {
    while ($state -and @($state.jobs | Where-Object { $_.state -eq 'active' -or $_.state -eq 'queued' }).Count) {
        Write-Host 'Menunggu unduhan selesai sebelum memperbarui...'; Start-Sleep 20; $state = Get-State
    }
    if ($state) {
        Invoke-RestMethod http://127.0.0.1:6877/api/quit -Method Post -Body '{}' -Headers @{ 'X-Ceo-Token' = (Get-Content $tokenFile -Raw).Trim() } | Out-Null
        Start-Sleep 7
    }
}
Copy-Item bin\CeoDownloader.exe, bin\aria2c.exe $app -Force
$s = (New-Object -ComObject WScript.Shell).CreateShortcut((Join-Path ([Environment]::GetFolderPath('Desktop')) 'Ceo Downloader.lnk'))
$s.TargetPath = "$app\CeoDownloader.exe"; $s.WorkingDirectory = $app; $s.IconLocation = "$app\CeoDownloader.exe,0"; $s.Save()
ie4uinit.exe -show   # the shortcut shows the new icon at once
# Start at login is switched on once; after that the setting in the app decides.
if ($fresh) { Set-ItemProperty 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Run' CeoDownloader "`"$app\CeoDownloader.exe`" --background" }
if ($state) { Start-Process "$app\CeoDownloader.exe" --background }
Write-Host "Terpasang di $app"
