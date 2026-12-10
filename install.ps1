# ovnfs installer for Windows
# Usage: irm https://stencil.so/ovnfs.ps1 | iex
#        & ([scriptblock]::Create((irm https://stencil.so/ovnfs.ps1))) -Version v0.2.3
#
# Downloads the release binary from Stencil's build service
# ($env:OVNFS_BUILD_URL, default https://build.stencil.so), checks it against
# the SHA-256 of the release's build manifest, whose signature by Stencil Labs'
# release key it checks, installs it as $env:OVNFS_INSTALL_DIR\ovnfs.exe
# (default %LOCALAPPDATA%\Programs\ovnfs\ovnfs.exe) and adds that folder to
# the user PATH. The latest install refuses a release older than $MinVersion.
# `ovnfs update` later replaces it with the latest release.

param(
    [string]$Version
)

$ErrorActionPreference = "Stop"
# Windows PowerShell 5.1 downloads crawl while it draws a progress bar.
$ProgressPreference = "SilentlyContinue"

if ($PSVersionTable.PSVersion -lt [version]"5.1") {
    throw "Windows PowerShell 5.1 or newer is required (found $($PSVersionTable.PSVersion)). Install PowerShell 7 from https://aka.ms/powershell and re-run the installer."
}
# The build service requires TLS 1.2, which Windows PowerShell 5.1 does not always offer by default.
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

# The oldest release a latest install accepts, so a build service replaying an
# older signed release cannot hand it out. Before each release is tagged,
# `go run ./internal/release/floor <tag>` sets it to the newest release of an
# earlier minor version.
$MinVersion = "0.12.0"

$InstallDir = if ($env:OVNFS_INSTALL_DIR) { $env:OVNFS_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA "Programs\ovnfs" }
$BuildUrl = if ($env:OVNFS_BUILD_URL) { $env:OVNFS_BUILD_URL.TrimEnd("/") } else { "https://build.stencil.so" }

# PROCESSOR_ARCHITEW6432 holds the OS architecture when 32-bit PowerShell runs
# on 64-bit Windows.
$RawArchitecture = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
$Target = switch ($RawArchitecture) {
    "AMD64" { "windows-x86_64" }
    "ARM64" { "windows-arm64" }
    default { throw "Unsupported Windows architecture: $RawArchitecture" }
}
# The release binary for this host, named by the Go platform (release.Targets).
$BinaryName = switch ($Target) {
    "windows-x86_64" { "ovnfs-windows-amd64.exe" }
    "windows-arm64" { "ovnfs-windows-arm64.exe" }
}

# Stencil Labs, Inc.'s release signing key (RSA modulus and exponent); the same
# key ovnfs pins (internal/release/signed/stencil-release.pem).
$StencilReleaseKeyModulus = "2TicY6aI2WCeyXRkWzQiGpiMU4R7kFR0bF2oj1zlZaG8zlftHHxmlAuJix+AUsalrkBKrJhmsjI3nr1c9aWbvVhDJsiSh7z9u3BEoiGjgqFOp9XwkcCjKeG8MkkoMlWXLEsAk0XqeI3U+7j1CU+0nKabtTHUM1yF/gh2MAOW1p/4Gi1JH+GaB+RR6u0WfxRDxvdNNlgeZ6GW/xGDn/9NeEzFcf6ZH40E4NYrlxDsQrxJvX3Q6pwA47MH1k0cbzOMWp5JK/UC6wDDPtZoCgkSKM3+qMdfOJS5J0CoALTRm4caW5iecqPB/CA+aTY+MM9iRGvcWbWndcUZnMr9Ux+1K94E5/tVkTnCsPUwaYHEpB2tsXjfqLldV4XTeEzI1RXt0xf7cgdmDOyvze49ub6QDpC9u9oPwOa+sAeydeYpBuFPC9PL53xMtmrsfYCTo0OgJJaDdNxM1tLPf4BPxGoQc6riTAkyoC9llu8ohDNiAp5oZsvM+cAk/3QK/ZsLUD97"
$StencilReleaseKeyExponent = "AQAB"

# The body at $Uri, read while it streams in and refused once it passes $Limit
# bytes, whatever length the server announces (or none, when chunked).
function Get-CappedBytes {
    param([string]$Uri, [int]$Limit)
    $Request = [System.Net.WebRequest]::Create($Uri)
    $Request.Timeout = 60000
    $Request.ReadWriteTimeout = 60000
    $Response = $Request.GetResponse()
    try {
        $Stream = $Response.GetResponseStream()
        $Buffer = New-Object System.IO.MemoryStream
        $Chunk = New-Object byte[] 8192
        while (($Read = $Stream.Read($Chunk, 0, $Chunk.Length)) -gt 0) {
            $Buffer.Write($Chunk, 0, $Read)
            if ($Buffer.Length -gt $Limit) {
                throw "$Uri is larger than $Limit bytes"
            }
        }
        return , $Buffer.ToArray()
    } finally {
        $Response.Close()
    }
}

# The sha256 the signed manifest of ovnfs $Version lists for $FileName on
# $Target, after checking the manifest's signature against the pinned key.
# A non-empty $Channel must match the manifest's. Throws on any mismatch.
# The manifest is lines of a key and space-separated values: product, version,
# channel and source exactly once each, then `file <sha256> <size> <target>
# <name>` for every file; lines with other keys are later additions, ignored.
function Get-SignedSha256 {
    param([string]$Version, [string]$FileName, [string]$Target, [string]$Channel)
    $Base = "$BuildUrl/web/ovnfs/$Version"
    $Manifest = Get-CappedBytes -Uri "$Base/ovnfs-build-manifest.txt" -Limit 65536
    $Signature = Get-CappedBytes -Uri "$Base/ovnfs-build-manifest.txt.sig" -Limit 1024

    $Context = [System.Text.Encoding]::UTF8.GetBytes("stencil.build-manifest.v1`n")
    $Message = New-Object byte[] ($Context.Length + $Manifest.Length)
    [System.Array]::Copy($Context, 0, $Message, 0, $Context.Length)
    [System.Array]::Copy($Manifest, 0, $Message, $Context.Length, $Manifest.Length)
    $KeyParameters = New-Object System.Security.Cryptography.RSAParameters
    $KeyParameters.Modulus = [System.Convert]::FromBase64String($StencilReleaseKeyModulus)
    $KeyParameters.Exponent = [System.Convert]::FromBase64String($StencilReleaseKeyExponent)
    $Rsa = [System.Security.Cryptography.RSA]::Create()
    try {
        $Rsa.ImportParameters($KeyParameters)
        $Valid = $Rsa.VerifyData(
            $Message,
            $Signature,
            [System.Security.Cryptography.HashAlgorithmName]::SHA256,
            [System.Security.Cryptography.RSASignaturePadding]::Pkcs1)
    } finally {
        $Rsa.Dispose()
    }
    if (-not $Valid) { throw "The signed manifest of ovnfs $Version does not verify with the release key" }

    foreach ($Byte in $Manifest) {
        if (($Byte -lt 0x20 -or $Byte -gt 0x7e) -and $Byte -ne 0x0a) {
            throw "The signed manifest of ovnfs $Version is not printable ASCII lines"
        }
    }
    $Text = [System.Text.Encoding]::ASCII.GetString($Manifest)
    if (-not $Text.EndsWith("`n")) {
        throw "The signed manifest of ovnfs $Version does not end with a line feed"
    }
    $Singles = New-Object 'System.Collections.Generic.Dictionary[string,string]'
    $Names = New-Object 'System.Collections.Generic.HashSet[string]'
    $Sha256 = ""
    foreach ($Line in ($Text.Substring(0, $Text.Length - 1) -split "`n")) {
        $Fields = $Line -split " "
        # An empty field is an empty line or a leading, trailing or doubled space.
        if (@($Fields | Where-Object { $_ -eq "" }).Count -gt 0) {
            throw "The signed manifest of ovnfs $Version has a malformed line: $Line"
        }
        $Key = $Fields[0]
        if ($Key -ceq "product" -or $Key -ceq "version" -or $Key -ceq "channel" -or $Key -ceq "source") {
            if ($Fields.Count -ne 2 -or $Singles.ContainsKey($Key)) {
                throw "The signed manifest of ovnfs $Version has a malformed or repeated $Key line"
            }
            $Singles[$Key] = $Fields[1]
        } elseif ($Key -ceq "file") {
            if ($Fields.Count -ne 5 -or $Fields[1] -cnotmatch '^[0-9a-f]{64}$' -or $Fields[2] -cnotmatch '^[1-9][0-9]{0,15}$' -or [long]$Fields[2] -gt 9007199254740991 -or
                $Fields[3] -cnotmatch '^[a-z0-9]+(-[a-z0-9_]+)+$' -or $Fields[4] -cnotmatch '^[A-Za-z0-9][A-Za-z0-9._-]*$') {
                throw "The signed manifest of ovnfs $Version has a malformed line: $Line"
            }
            if (-not $Names.Add($Fields[4])) {
                throw "The signed manifest of ovnfs $Version lists $($Fields[4]) twice"
            }
            if ($Fields[4] -ceq $FileName -and $Fields[3] -ceq $Target) {
                $Sha256 = $Fields[1]
            }
        }
        # Lines with any other key are later additions to the format.
    }
    if ($Singles.Count -ne 4) {
        throw "The signed manifest of ovnfs $Version lacks a product, version, channel or source line"
    }
    if ($Singles["product"] -cne "ovnfs" -or $Singles["version"] -cne $Version) {
        throw "The signed manifest is not for ovnfs $Version"
    }
    if ($Singles["channel"] -cne "stable" -and $Singles["channel"] -cne "canary") {
        throw "The signed manifest of ovnfs $Version has no valid channel"
    }
    if ($Channel -and $Singles["channel"] -cne $Channel) {
        throw "The signed manifest of ovnfs $Version is for the $($Singles["channel"]) channel, not $Channel"
    }
    if ($Singles["source"] -cnotmatch '^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+@[0-9a-f]{40}$') {
        throw "The signed manifest of ovnfs $Version has no valid source"
    }
    if (-not $Sha256) {
        throw "The signed manifest of ovnfs $Version lists no $FileName for $Target"
    }
    return $Sha256
}

$RequestedVersion = ""
if ($Version) {
    if ($Version -notmatch '^v?(\d+\.\d+\.\d+)$') {
        throw "Not a release tag: $Version"
    }
    $RequestedVersion = $Matches[1]
    Write-Host "Fetching ovnfs v$RequestedVersion..."
    $ApiUrl = "$BuildUrl/api/products/ovnfs/versions/$RequestedVersion/$Target"
} else {
    Write-Host "Fetching the latest release..."
    $ApiUrl = "$BuildUrl/api/products/ovnfs/latest/${Target}?channel=stable"
}
try {
    $Answer = Invoke-RestMethod -Uri $ApiUrl -TimeoutSec 60
} catch {
    throw "Failed to find an ovnfs build for $Target at ${ApiUrl}: $_"
}
$Version = "$($Answer.build.version)"
$DownloadUrl = $Answer.download
if ($Version -cnotmatch '^\d+\.\d+\.\d+$' -or "$($Answer.file.name)" -cne $BinaryName -or -not $DownloadUrl) {
    throw "Unexpected answer from $ApiUrl"
}
if ($RequestedVersion -and $Version -cne $RequestedVersion) {
    throw "$ApiUrl answered version $Version, not $RequestedVersion"
}
# The build service is not trusted with the checksum: it comes from the
# release's signed manifest. Latest installs only accept a stable build.
$RequiredChannel = if ($RequestedVersion) { "" } else { "stable" }
try {
    $ExpectedSha256 = Get-SignedSha256 -Version $Version -FileName $BinaryName -Target $Target -Channel $RequiredChannel
} catch {
    throw "ovnfs v$Version has no valid release signature for $BinaryName ($Target); refusing to install it: $_"
}
Write-Host "ovnfs v${Version}: release signature verified"
if (-not $RequestedVersion -and [version]$Version -lt [version]$MinVersion) {
    throw "The build service offered ovnfs v$Version as the latest release, older than v$MinVersion; refusing to install it (-Version installs an older release on purpose)"
}

$Exe = Join-Path $InstallDir "ovnfs.exe"
$Old = "$Exe.old"
# Downloaded beside the destination and renamed into place only once it checks
# out, so a bad download never replaces a working ovnfs.
$Staged = Join-Path $InstallDir ".ovnfs-download-$PID.exe"
$Upgrade = Test-Path -LiteralPath $Exe
New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
try {
    Write-Host "Downloading ovnfs v$Version ($Target)..."
    Invoke-WebRequest -UseBasicParsing -Uri $DownloadUrl -OutFile $Staged -TimeoutSec 900
    $ActualSha256 = (Get-FileHash -Algorithm SHA256 -LiteralPath $Staged).Hash.ToLowerInvariant()
    if ($ActualSha256 -ne $ExpectedSha256) {
        throw "Checksum mismatch for ovnfs v${Version}: expected $ExpectedSha256, got $ActualSha256"
    }
    & $Staged version | Out-Null
    if ($LASTEXITCODE -ne 0) {
        throw "ovnfs v$Version does not run here"
    }
    # Windows refuses to overwrite a running executable, such as the daemon's,
    # but lets it be renamed; the old one is removed once nothing runs it.
    Remove-Item -Force -LiteralPath $Old -ErrorAction SilentlyContinue
    if ($Upgrade) {
        Move-Item -Force -LiteralPath $Exe -Destination $Old
    }
    try {
        Move-Item -LiteralPath $Staged -Destination $Exe
    } catch {
        if ($Upgrade) {
            Move-Item -LiteralPath $Old -Destination $Exe
        }
        throw
    }
    Remove-Item -Force -LiteralPath $Old -ErrorAction SilentlyContinue
} finally {
    Remove-Item -Force -LiteralPath $Staged -ErrorAction SilentlyContinue
}

Write-Host ""
Write-Host "[OK] Installed ovnfs v$Version to $Exe" -ForegroundColor Green

$UserPath = [Environment]::GetEnvironmentVariable("Path", "User")
if (($UserPath -split ";") -notcontains $InstallDir) {
    $NewPath = if ($UserPath) { "$UserPath;$InstallDir" } else { $InstallDir }
    [Environment]::SetEnvironmentVariable("Path", $NewPath, "User")
    $env:Path = "$env:Path;$InstallDir"
    Write-Host "Added $InstallDir to your user PATH; terminals opened before this one need a restart to see it"
}
if ($Upgrade) {
    Write-Host "A running ovnfs daemon keeps the old version until 'ovnfs restart'"
}
