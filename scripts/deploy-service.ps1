#Requires -RunAsAdministrator
# 설치된 Windows 서비스(mySurveillance)의 실행 파일을 새 빌드로 교체한다.
# 카메라, 녹화, 비밀번호, 터널 설정은 그대로 유지된다.
#
# 1) 일반 PowerShell에서 빌드:
#      go build -tags embedffmpeg -o dist\service\mysurveillance.exe .
# 2) 관리자 PowerShell에서 배포:
#      powershell -ExecutionPolicy Bypass -File scripts\deploy-service.ps1
#
# 교체하는 동안 녹화가 몇 초 멈춘다. 새 버전이 응답하지 않으면 이전 버전으로 되돌린다.
$ErrorActionPreference = 'Stop'
$root = Split-Path $PSScriptRoot -Parent
$new = Join-Path $root 'dist\service\mysurveillance.exe'
$name = 'mySurveillance'

$svc = Get-CimInstance Win32_Service -Filter "Name='$name'"
if (-not $svc) { throw "'$name' 서비스가 설치되어 있지 않습니다." }
$m = [regex]::Match($svc.PathName, '^"([^"]+)"')
$dest = if ($m.Success) { $m.Groups[1].Value } else { ($svc.PathName -split ' ')[0] }
$bak = "$dest.bak"
if (-not (Test-Path $new)) { throw "새 빌드가 없습니다: $new (먼저 빌드하세요)" }

# The service is started with "run --data <dir>"; read the same config it uses.
$d = [regex]::Match($svc.PathName, '--data\s+(?:"([^"]+)"|(\S+))')
$dataDir = if ($d.Success) { $d.Groups[1].Value + $d.Groups[2].Value } else { Join-Path $env:ProgramData 'mySurveillance' }
$cfg = Get-Content (Join-Path $dataDir 'config.json') -Raw -Encoding UTF8 | ConvertFrom-Json
# Where this computer reaches the server: the host it is bound to, or
# loopback when it listens on every address (":8787").
$m = [regex]::Match($cfg.listen, '^(?:\[(?<h>[^\]]*)\]|(?<h>[^:]*)):(?<p>\d+)$')
$port = $m.Groups['p'].Value
$hostName = $m.Groups['h'].Value
if (-not $hostName -or $hostName -eq '0.0.0.0' -or $hostName -eq '::') { $hostName = '127.0.0.1' }
if ($hostName.Contains(':')) { $hostName = "[$hostName]" }
# With a certificate configured the port only speaks HTTPS. The certificate is
# issued for the real host name, not this local address, so the check accepts it as is.
$scheme = 'http'
if ($cfg.tlsCert -and $cfg.tlsKey) {
    $scheme = 'https'
    [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
    [Net.ServicePointManager]::ServerCertificateValidationCallback = { $true }
}

function Test-Healthy {
    foreach ($i in 1..30) {
        Start-Sleep -Seconds 1
        try {
            if ((Invoke-WebRequest "${scheme}://${hostName}:$port/" -UseBasicParsing -TimeoutSec 2).Content -match '<title>mySurveillance') { return $true }
        } catch {}
    }
    return $false
}

function Stop-Svc {
    $p = (Get-CimInstance Win32_Service -Filter "Name='$name'").ProcessId
    Stop-Service $name
    if ($p) { Wait-Process -Id $p -Timeout 30 -ErrorAction SilentlyContinue }
}

Write-Host "1/4 서비스 중지 (녹화가 잠시 멈춥니다)"
Stop-Svc

Write-Host "2/4 실행 파일 교체 (기존 파일은 $bak 로 보관)"
try {
    Copy-Item $dest $bak -Force
    Copy-Item $new $dest -Force
    Write-Host "3/4 서비스 시작"
    Start-Service $name
    if (-not (Test-Healthy)) { throw "새 버전이 포트 $port 에서 응답하지 않습니다." }
} catch {
    Write-Host "실패: $_" -ForegroundColor Red
    Write-Host "이전 버전으로 되돌립니다..." -ForegroundColor Yellow
    try { Stop-Svc } catch {}
    Copy-Item $bak $dest -Force
    Start-Service $name
    if (Test-Healthy) { Write-Host "이전 버전으로 복구되어 녹화가 다시 시작되었습니다." -ForegroundColor Yellow }
    else { Write-Host "이전 버전도 응답하지 않습니다. 서비스 상태를 확인하세요: Get-Service $name" -ForegroundColor Red }
    exit 1
}

Write-Host "4/4 카메라별 실시간 영상 확인 (최대 90초)"
$cams = @($cfg.cameras | Where-Object { $_.enabled })
$ok = @{}
$deadline = (Get-Date).AddSeconds(90)
while ($ok.Count -lt $cams.Count -and (Get-Date) -lt $deadline) {
    Start-Sleep -Seconds 5
    foreach ($c in $cams) {
        $live = Join-Path $cfg.storageDir "live\$($c.id)"
        if ((Test-Path (Join-Path $live 'init.mp4')) -and (Get-ChildItem $live -Filter 'seg*.m4s' -ErrorAction SilentlyContinue)) { $ok[$c.id] = $true }
    }
}
foreach ($c in $cams) {
    if ($ok[$c.id]) { Write-Host ("  [정상] " + $c.name) -ForegroundColor Green }
    else { Write-Host ("  [대기] " + $c.name + " - 아직 실시간 영상이 만들어지지 않았습니다. 카메라 연결을 확인하세요.") -ForegroundColor Yellow }
}
Write-Host "배포 완료: ${scheme}://localhost:$port (문제가 있으면 $bak 로 되돌릴 수 있습니다)"
