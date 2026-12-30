# Builds Ceo Downloader, installs it for this user, and makes the desktop shortcut.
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
Copy-Item bin\CeoDownloader.exe, bin\aria2c.exe $app -Force
$s = (New-Object -ComObject WScript.Shell).CreateShortcut((Join-Path ([Environment]::GetFolderPath('Desktop')) 'Ceo Downloader.lnk'))
$s.TargetPath = "$app\CeoDownloader.exe"; $s.WorkingDirectory = $app; $s.Save()
Set-ItemProperty 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Run' CeoDownloader "`"$app\CeoDownloader.exe`" --background"
Write-Host "Terpasang di $app"
