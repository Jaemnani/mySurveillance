# Builds the setup wizard: dist\mySurveillance-Setup-<version>.exe
#
#   powershell -ExecutionPolicy Bypass -File scripts\build-installer.ps1
#
# Needs Inno Setup 6 (winget install JRSoftware.InnoSetup).
$ErrorActionPreference = 'Stop'
$root = Split-Path $PSScriptRoot -Parent

$go = Join-Path $env:LOCALAPPDATA 'Programs\go\bin'
if (Test-Path $go) { $env:Path = "$go;$env:Path" }

$iscc = @("$env:LOCALAPPDATA\Programs\Inno Setup 6\ISCC.exe", "${env:ProgramFiles(x86)}\Inno Setup 6\ISCC.exe") |
    Where-Object { Test-Path $_ } | Select-Object -First 1
if (-not $iscc) { throw 'Inno Setup 6 not found. Install it with: winget install JRSoftware.InnoSetup' }

# Built to a separate name so a running dist\mysurveillance.exe is not in the way.
$exe = Join-Path $root 'dist\installer\mysurveillance.exe'
New-Item -ItemType Directory -Force (Split-Path $exe) | Out-Null
Push-Location $root
try {
    go build -tags embedffmpeg -o $exe .
    if ($LASTEXITCODE -ne 0) { throw 'build failed' }
} finally { Pop-Location }
$version = (& $exe version).Trim()

& $iscc /Qp "/DAppVersion=$version" "/DExeDir=$(Split-Path $exe)" (Join-Path $root 'installer\mysurveillance.iss')
if ($LASTEXITCODE -ne 0) { throw 'installer compile failed' }
Write-Host (Join-Path $root "dist\mySurveillance-Setup-$version.exe")
