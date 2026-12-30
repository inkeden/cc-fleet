<#
.SYNOPSIS
  One-click install of a TightVNC server on a Windows target machine, listening
  on loopback 127.0.0.1 only, for cc-fleet's browser remote desktop (noVNC over
  /ws/vnc) to bridge to.

.DESCRIPTION
  cc-fleet's agent only ever dials 127.0.0.1 (anti-SSRF), so this configures the
  VNC server to accept loopback connections only (LoopbackOnly) and sets an
  access password. The network cannot reach the VNC port directly; access stays
  gated by cc-fleet login.

  Run from an elevated ("Administrator") PowerShell. When it finishes, go back to
  the cc-fleet panel and click "Retry".

.PARAMETER Password
  VNC access password. TightVNC's VNC-auth password is at most 8 chars (protocol
  limit); longer is truncated. If omitted, you are prompted (no echo).

.PARAMETER Port
  VNC listen port, default 5900. For a non-5900 port, use "Open by port" in the
  cc-fleet panel.

.PARAMETER MsiUrl
  TightVNC installer URL. Defaults to a known stable build; if it 404s, get the
  latest 64-bit MSI URL from https://www.tightvnc.com/download.php and pass it.

.EXAMPLE
  powershell -ExecutionPolicy Bypass -File .\install-vnc.ps1 -Password hunter8
#>
[CmdletBinding()]
param(
  [string]$Password,
  [int]$Port = 5900,
  [string]$MsiUrl = "https://www.tightvnc.com/download/2.8.84/tightvnc-2.8.84-gpl-setup-64bit.msi"
)

$ErrorActionPreference = "Stop"

function Assert-Admin {
  $id = [Security.Principal.WindowsIdentity]::GetCurrent()
  $p  = New-Object Security.Principal.WindowsPrincipal($id)
  if (-not $p.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    throw "Run this script from an elevated PowerShell (right-click PowerShell -> Run as administrator)."
  }
}

Assert-Admin

if ([string]::IsNullOrEmpty($Password)) {
  $sec = Read-Host -AsSecureString "Set VNC access password (max 8 chars, hidden)"
  $Password = [Runtime.InteropServices.Marshal]::PtrToStringAuto(
    [Runtime.InteropServices.Marshal]::SecureStringToBSTR($sec))
}
if ([string]::IsNullOrEmpty($Password)) { throw "Password cannot be empty." }
# The password is passed as an msiexec property; spaces/quotes would be rewritten
# by Start-Process argument joining and silently set a different password. A VNC
# auth password is a short token anyway, so allow only visible ASCII, no spaces.
if ($Password -match '[\s"]' -or $Password -notmatch '^[\x21-\x7e]+$') {
  throw "VNC password must be visible ASCII with no spaces or quotes (VNC auth password is max 8 chars)."
}
if ($Password.Length -gt 8) {
  Write-Warning "VNC auth password is max 8 chars; only the first 8 take effect."
  $Password = $Password.Substring(0, 8)
}
if ($Port -lt 1 -or $Port -gt 65535) { throw "Invalid port: $Port" }

# TLS 1.2: some older Windows do not enable it by default, which breaks the download.
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12

$msi = Join-Path $env:TEMP "tightvnc-ccfleet.msi"
Write-Host "Downloading TightVNC: $MsiUrl"
try {
  Invoke-WebRequest -Uri $MsiUrl -OutFile $msi -UseBasicParsing
} catch {
  throw ("Download failed ($MsiUrl): {0}. Get the latest 64-bit MSI URL from " +
         "https://www.tightvnc.com/download.php and pass it via -MsiUrl.") -f $_.Exception.Message
}

# Silent install: Server only; loopback only; no HTTP; set VNC password; set port.
# These SET_*/VALUE_OF_* are TightVNC MSI's documented configuration properties.
$msiArgs = @(
  "/i", "`"$msi`"", "/quiet", "/norestart",
  "ADDLOCAL=Server",
  "SET_ACCEPTHTTPCONNECTIONS=1", "VALUE_OF_ACCEPTHTTPCONNECTIONS=0",
  "SET_ALLOWLOOPBACK=1",         "VALUE_OF_ALLOWLOOPBACK=1",
  "SET_LOOPBACKONLY=1",          "VALUE_OF_LOOPBACKONLY=1",
  "SET_RFBPORT=1",               "VALUE_OF_RFBPORT=$Port",
  "SET_USEVNCAUTHENTICATION=1",  "VALUE_OF_USEVNCAUTHENTICATION=1",
  "SET_PASSWORD=1",              "VALUE_OF_PASSWORD=$Password",
  "SET_USECONTROLAUTHENTICATION=1", "VALUE_OF_USECONTROLAUTHENTICATION=0"
)
Write-Host "Installing TightVNC silently (loopback 127.0.0.1:$Port only, password set)..."
$p = Start-Process msiexec.exe -ArgumentList $msiArgs -Wait -PassThru
if ($p.ExitCode -ne 0) { throw "msiexec exit code $($p.ExitCode); install failed." }
Remove-Item $msi -ErrorAction SilentlyContinue

# Make sure the service is running.
$svc = Get-Service -Name "tvnserver" -ErrorAction SilentlyContinue
if ($svc) {
  if ($svc.Status -ne "Running") { Start-Service tvnserver }
  Write-Host "TightVNC service tvnserver status: $((Get-Service tvnserver).Status)"
}

# Verify loopback is reachable. Note: TightVNC's LoopbackOnly often still listens
# on 0.0.0.0 and rejects non-loopback at the app layer, so do not judge by the
# listen LocalAddress; connect from 127.0.0.1 directly -- that is exactly the path
# cc-fleet's agent uses, so a successful connect means it works.
Start-Sleep -Seconds 1
$ok = $false
try {
  $c = New-Object Net.Sockets.TcpClient
  $c.Connect("127.0.0.1", $Port)
  $ok = $c.Connected
  $c.Close()
} catch { $ok = $false }
if ($ok) {
  Write-Host "OK: VNC reachable on 127.0.0.1:$Port. Go back to the cc-fleet panel and click 'Retry'." -ForegroundColor Green
  Write-Host "    If the web remote desktop reports a wrong password, open the TightVNC control panel (Configuration -> Server) to confirm/reset the access password."
} else {
  Write-Warning "Could not connect to loopback $Port. Check that service tvnserver is running and the port is free; if needed, confirm 'loopback only' and the port in its control panel."
}
