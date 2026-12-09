# Copies the token of a named Cloudflare tunnel to the clipboard, so it can be
# pasted into Settings > 외부 접속 > 고정 주소 설정. The token is not printed.
#
#   powershell -ExecutionPolicy Bypass -File scripts\copy-tunnel-token.ps1 [name]
param([string]$Name = 'mysurveillance')
$root = Split-Path $PSScriptRoot -Parent
$cf = Join-Path $root 'third_party\cloudflared\cloudflared.exe'
$tok = (& $cf tunnel token $Name 2>$null | Out-String).Trim()
if (-not $tok) { throw "Could not get the token of tunnel '$Name'. Run 'cloudflared tunnel login' first." }
Set-Clipboard -Value $tok
Write-Host "Copied the token of tunnel '$Name' to the clipboard ($($tok.Length) characters)."
