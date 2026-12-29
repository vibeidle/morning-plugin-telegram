param(
  [switch]$Check,
  [switch]$Json,
  [string]$Channel = "latest",
  [string]$Version = "",
  [string]$ManifestUrl = "",
  [string]$InstallDir = ""
)

$ErrorActionPreference = "Stop"
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor 3072

if (-not $ManifestUrl) {
  if ($env:TELEGRAM_ENGINE_MANIFEST_URL) {
    $ManifestUrl = $env:TELEGRAM_ENGINE_MANIFEST_URL
  } else {
    $ManifestUrl = "https://github.com/vibeidle/morning-plugin-telegram/releases/download/engine-latest/engine-manifest.json"
  }
}

if (-not $InstallDir) {
  if ($env:TELEGRAM_ENGINE_INSTALL_DIR) {
    $InstallDir = $env:TELEGRAM_ENGINE_INSTALL_DIR
  } elseif ($env:MORNING_HOME) {
    $InstallDir = Join-Path $env:MORNING_HOME "bin"
  } else {
    $InstallDir = Join-Path (Join-Path $HOME ".morning") "bin"
  }
}

$arch = if ([Environment]::Is64BitOperatingSystem) {
  if ($env:PROCESSOR_ARCHITECTURE -eq "ARM64") { "arm64" } else { "amd64" }
} else {
  throw "Unsupported 32-bit Windows architecture."
}
$platform = "windows/$arch"

# Retry once after 1.5s on HTTP 404 to ride out the brief clobber window on engine-latest.
function Get-EngineManifest {
  param([string]$Uri)
  for ($attempt = 0; $attempt -lt 2; $attempt++) {
    try {
      return Invoke-RestMethod -UseBasicParsing -Uri $Uri
    } catch {
      $statusCode = $null
      if ($_.Exception.Response -and $_.Exception.Response.StatusCode) {
        $statusCode = [int]$_.Exception.Response.StatusCode
      }
      if ($attempt -eq 0 -and $statusCode -eq 404) {
        Start-Sleep -Milliseconds 1500
        continue
      }
      throw
    }
  }
}

$manifest = Get-EngineManifest -Uri $ManifestUrl
if ($manifest.schemaVersion -ne 1) {
  throw "Unsupported engine manifest schemaVersion: $($manifest.schemaVersion)"
}

$targetVer = if ($Version) { $Version.TrimStart("v") } else { [string]$manifest.channels.$Channel }
if (-not $targetVer) {
  throw "Channel '$Channel' not found in engine manifest."
}
$entry = $manifest.versions.$targetVer
if (-not $entry) {
  throw "Version '$targetVer' not found in engine manifest."
}
$asset = $entry.assets.$platform
if (-not $asset) {
  throw "Platform '$platform' not found in engine manifest version $targetVer."
}

$targetBin = Join-Path $InstallDir "telegram-engine.exe"
if ($Check) {
  $obj = @{
    ok = $true
    installed = $false
    checkOnly = $true
    version = $targetVer
    platform = $platform
    publishedAt = [string]$entry.publishedAt
    binaryPath = $targetBin
    assetURL = [string]$asset.url
  }
  if ($Json) { $obj | ConvertTo-Json -Compress } else { Write-Output "telegram-engine $targetVer ($platform) -> $targetBin" }
  exit 0
}

$tmpDir = Join-Path ([IO.Path]::GetTempPath()) ("telegram-engine-install-" + [Guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Path $tmpDir -Force | Out-Null
try {
  $archivePath = Join-Path $tmpDir "archive.zip"
  Invoke-WebRequest -UseBasicParsing -Uri $asset.url -OutFile $archivePath

  $actualSha = (Get-FileHash -Path $archivePath -Algorithm SHA256).Hash.ToLowerInvariant()
  $wantSha = ([string]$asset.sha256).ToLowerInvariant()
  if ($actualSha -ne $wantSha) {
    throw "SHA-256 mismatch: got $actualSha, want $wantSha"
  }

  $extractDir = Join-Path $tmpDir "extract"
  Expand-Archive -Path $archivePath -DestinationPath $extractDir -Force
  $found = Get-ChildItem -Path $extractDir -Filter "telegram-engine.exe" -Recurse -File | Select-Object -First 1
  if (-not $found) {
    throw "telegram-engine.exe not found inside archive."
  }

  New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
  $staged = Join-Path $InstallDir (".telegram-engine.new." + $PID + ".exe")
  Copy-Item -Path $found.FullName -Destination $staged -Force
  if (Test-Path $targetBin) {
    $backup = "$targetBin.old"
    if (Test-Path $backup) { Remove-Item -Path $backup -Force -ErrorAction SilentlyContinue }
    Move-Item -Path $targetBin -Destination $backup -Force
  }
  Move-Item -Path $staged -Destination $targetBin -Force

  $res = @{
    ok = $true
    installed = $true
    version = $targetVer
    platform = $platform
    publishedAt = [string]$entry.publishedAt
    binaryPath = $targetBin
  }
  if ($Json) { $res | ConvertTo-Json -Compress } else { Write-Output "Installed telegram-engine $targetVer ($platform) to $targetBin" }
} finally {
  Remove-Item -Path $tmpDir -Recurse -Force -ErrorAction SilentlyContinue
}
