#Requires -Version 5.1
[CmdletBinding()]
param([switch]$Help)
$ErrorActionPreference = 'Stop'
if ($Help) { Write-Host 'Install Control from GitHub Releases. Optional: CONTROL_RELEASE_REPO, CONTROL_VERSION, CONTROL_INSTALL_DIR.'; return }
$repo = if ($env:CONTROL_RELEASE_REPO) { $env:CONTROL_RELEASE_REPO } else { 'koltyakov/control' }
if ($repo -notmatch '^[a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+$') { throw 'Invalid release repository' }
$nativeArch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
$arch = switch ($nativeArch) { 'AMD64' {'amd64'} 'ARM64' {'arm64'} default { throw 'Unsupported architecture' } }
$base = "https://github.com/$repo/releases/latest/download"
if ($env:CONTROL_VERSION) {
  if ($env:CONTROL_VERSION -notmatch '^[a-zA-Z0-9_.+-]+$') { throw 'Invalid version' }
  $base = "https://github.com/$repo/releases/download/$env:CONTROL_VERSION"
}
$asset = "control_windows_$arch.exe"
$tmp = Join-Path ([IO.Path]::GetTempPath()) ([IO.Path]::GetRandomFileName())
New-Item -ItemType Directory -Path $tmp | Out-Null
try {
  # Child scopes suppress slow PowerShell 5.1 progress without changing the caller.
  $manifest = & {
    $ProgressPreference = 'SilentlyContinue'
    Invoke-RestMethod -Uri "$base/control-manifest.json"
  }
  $tag = $manifest.version
  if ($tag -isnot [string] -or $tag -cnotmatch '\A[a-zA-Z0-9][a-zA-Z0-9_.+-]*\z' -or
      ($env:CONTROL_VERSION -and $tag -cne $env:CONTROL_VERSION)) { throw 'Invalid release manifest version' }
  $base = "https://github.com/$repo/releases/download/$tag"
  $metadata = @($manifest.assets | Where-Object { $_.file -eq $asset })
  if ($metadata.Count -ne 1) { throw 'Release does not contain this platform' }
  $exe = Join-Path $tmp 'control.exe'
  & {
    $ProgressPreference = 'SilentlyContinue'
    Invoke-WebRequest -UseBasicParsing -Uri "$base/$asset" -OutFile $exe
  }
  if ((Get-FileHash -Algorithm SHA256 -LiteralPath $exe).Hash.ToLowerInvariant() -ne $metadata[0].sha256) { throw 'Binary checksum mismatch' }
  & $exe install-self
  if ($LASTEXITCODE -ne 0) { throw 'Installation failed' }
  $installDir = if ($env:CONTROL_INSTALL_DIR) { [IO.Path]::GetFullPath($env:CONTROL_INSTALL_DIR) } else { Join-Path $env:LOCALAPPDATA 'Programs\control' }
  if (($env:Path -split ';') -notcontains $installDir) { $env:Path = "$installDir;$env:Path" }
  Write-Host 'Next, to work on your machines from here: control login --gateway https://YOUR_GATEWAY'
  Write-Host 'Then connect your AI client: control install-mcp claude (or codex, opencode, agents)'
  Write-Host 'Only if this machine should also run work for others, in Administrator PowerShell: control setup --gateway https://YOUR_GATEWAY --name NAME'
  Write-Host 'Open a new terminal to pick up the saved user PATH. Other applications may need a new login session.'
} finally { Remove-Item -LiteralPath $tmp -Recurse -Force }
