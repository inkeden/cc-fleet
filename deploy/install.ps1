<#
.SYNOPSIS
  cc-fleet agent installer for Windows.

.DESCRIPTION
  Downloads the cc-fleet agent for this machine's CPU architecture into
  %LOCALAPPDATA%\cc-fleet\, stores the hub URL and token in agent.env, and
  registers + starts the agent as a Windows service (auto-start, auto-restart).

  Registering a Windows service needs Administrator rights: run this from an
  elevated PowerShell ("Run as administrator").

.EXAMPLE
  # From an elevated PowerShell:
  $env:CCF_HUB='https://cc-tools.example.com'; $env:CCF_TOKEN='ccf_...'; `
    iwr https://cc-tools.example.com/dl/install.ps1 -UseBasicParsing | iex

.EXAMPLE
  powershell -ExecutionPolicy Bypass -File install.ps1 -Hub https://HUB -Token ccf_xxx

.NOTES
  Uninstall:  & "$env:LOCALAPPDATA\cc-fleet\cc-fleet-agent.exe" service uninstall
              Remove-Item -Recurse "$env:LOCALAPPDATA\cc-fleet"
#>

[CmdletBinding()]
param(
  [string]$Hub   = $env:CCF_HUB,
  [string]$Token = $env:CCF_TOKEN
)

$ErrorActionPreference = 'Stop'

function Say($m)  { Write-Host "[cc-fleet] $m" }
function Die($m)  { Write-Error "[cc-fleet] error: $m"; exit 1 }

# --- validate inputs ---------------------------------------------------------
if ([string]::IsNullOrWhiteSpace($Hub))   { Die "Set -Hub or environment variable CCF_HUB (e.g. https://cc-tools.example.com)" }
if ([string]::IsNullOrWhiteSpace($Token)) { Die "Set -Token or environment variable CCF_TOKEN (create one in the web UI: Machines -> Add machine)" }
if ($Token -notlike 'ccf_*')              { Die "CCF_TOKEN has the wrong format (it must start with 'ccf_')" }
$Hub = $Hub.TrimEnd('/')

# --- require administrator (service registration needs it) -------------------
$admin = ([Security.Principal.WindowsPrincipal] `
  [Security.Principal.WindowsIdentity]::GetCurrent()
).IsInRole([Security.Principal.WindowsBuiltinRole]::Administrator)
if (-not $admin) {
  Die "Administrator rights are required to register the Windows service. Re-run from an elevated PowerShell (Run as administrator)."
}

# --- detect architecture -----------------------------------------------------
switch ($env:PROCESSOR_ARCHITECTURE) {
  'AMD64' { $arch = 'amd64' }
  'ARM64' { $arch = 'arm64' }
  'x86'   { Die "32-bit x86 is not supported" }
  default { Die "Unsupported CPU architecture: $($env:PROCESSOR_ARCHITECTURE)" }
}

# --- paths -------------------------------------------------------------------
$dir = Join-Path $env:LOCALAPPDATA 'cc-fleet'
$exe = Join-Path $dir 'cc-fleet-agent.exe'
$env_file = Join-Path $dir 'agent.env'
New-Item -ItemType Directory -Force -Path $dir | Out-Null

# --- download ----------------------------------------------------------------
$url = "$Hub/dl/cc-fleet-agent-windows-$arch.exe"
Say "Downloading cc-fleet-agent (windows/$arch) ..."
# Temp name MUST end in .exe: Windows decides executability by extension, so a
# file like cc-fleet-agent.exe.download cannot be launched by `& $tmp` and the
# smoke test below would fail even though the binary is fine.
$tmp = Join-Path $dir 'cc-fleet-agent.new.exe'
try {
  [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
  Invoke-WebRequest -Uri $url -OutFile $tmp -UseBasicParsing
} catch {
  Die "Download failed: $url`n$($_.Exception.Message)"
}

# --- verify it runs, then move into place ------------------------------------
try { & $tmp --version | Out-Null } catch { Remove-Item -Force $tmp -ErrorAction SilentlyContinue; Die "The downloaded agent failed to run: $($_.Exception.Message)" }

# A running exe cannot be overwritten; stop the service first if it exists.
$svc = Get-Service -Name 'cc-fleet-agent' -ErrorAction SilentlyContinue
if ($svc) {
  Say "Stopping the existing service to upgrade ..."
  try { & $exe service uninstall | Out-Null } catch {}
  Start-Sleep -Seconds 1
}
Move-Item -Force $tmp $exe

# --- write agent.env (hub URL + token; machine name defaults to hostname) ----
# Written as plain KEY=VALUE lines that the service's env loader parses.
$lines = @(
  "CCF_HUB=$Hub",
  "CCF_TOKEN=$Token"
)
Set-Content -Path $env_file -Value $lines -Encoding ascii
# Restrict the token file to the current user + SYSTEM + Administrators.
try {
  icacls $env_file /inheritance:r /grant:r "$($env:USERNAME):F" "SYSTEM:F" "Administrators:F" | Out-Null
} catch { Say "Note: could not tighten agent.env permissions ($($_.Exception.Message))" }

# --- register + start the Windows service ------------------------------------
Say "Registering and starting Windows service cc-fleet-agent ..."
& $exe service install
if ($LASTEXITCODE -ne 0) { Die "Service install failed (exit code $LASTEXITCODE)" }

Say "Done."
Say "Status:    Get-Service cc-fleet-agent"
Say "Logs:      Get-Content -Wait `"$dir\agent.log`""
Say "Uninstall: & `"$exe`" service uninstall ; Remove-Item -Recurse `"$dir`""
