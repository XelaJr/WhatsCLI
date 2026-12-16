# Instalador oficial de WhatsCLI para Windows 11 x64.
# Descarga el binario nativo desde GitHub Releases y verifica su SHA-256.
param(
    [string]$Version = $env:WHATSCLI_VERSION,
    [string]$BinDir = $(if ($env:WHATSCLI_INSTALL_DIR) { $env:WHATSCLI_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA 'Programs\WhatsCLI' }),
    [string]$Repo = $(if ($env:WHATSCLI_REPO) { $env:WHATSCLI_REPO } else { 'XelaJr/WhatsCLI' }),
    [string]$BaseUrl = $env:WHATSCLI_BASE_URL,
    [switch]$NoPath
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

if ($PSVersionTable.PSVersion.Major -lt 5) {
    throw 'Se requiere PowerShell 5.1 o superior.'
}
if ($env:OS -ne 'Windows_NT' -or -not [Environment]::Is64BitOperatingSystem) {
    throw 'Usa PowerShell en Windows x64 (64 bits).'
}
if (-not $NoPath -and $env:WHATSCLI_NO_PATH -and $env:WHATSCLI_NO_PATH -ne '0') {
    $NoPath = $true
}

try {
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
} catch {
}

function Add-WhatsCliUserBin {
    param([string]$Directory)
    # Conserva variables %...%, entradas existentes y tipo del valor en el registro.
    $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
    try {
        $raw = $key.GetValue('Path', '', 'DoNotExpandEnvironmentNames')
        foreach ($entry in ([Environment]::ExpandEnvironmentVariables($raw) -split ';')) {
            if ($entry.Trim().TrimEnd('\') -eq $Directory.TrimEnd('\')) { return }
        }
        $kind = if ($key.GetValueNames() -contains 'Path') { $key.GetValueKind('Path') } else { 'ExpandString' }
        $newPath = if ($raw) { $raw.TrimEnd(';') + ';' + $Directory } else { $Directory }
        $key.SetValue('Path', $newPath, $kind)
    } finally {
        $key.Dispose()
    }
    if (-not ('WhatsCli.EnvironmentChange' -as [type])) {
        Add-Type -Namespace WhatsCli -Name EnvironmentChange -MemberDefinition @'
[System.Runtime.InteropServices.DllImport("user32.dll", CharSet = System.Runtime.InteropServices.CharSet.Unicode)]
public static extern System.IntPtr SendMessageTimeout(System.IntPtr hwnd, uint message, System.IntPtr wParam,
    string lParam, uint flags, uint timeout, out System.IntPtr result);
'@
    }
    $result = [IntPtr]::Zero
    [void][WhatsCli.EnvironmentChange]::SendMessageTimeout([IntPtr]0xffff, 0x1a, [IntPtr]::Zero, 'Environment', 2, 1000, [ref]$result)
}

function Resolve-WhatsCliLatestTag {
    param([string]$Repository)
    $latestUrl = "https://github.com/$Repository/releases/latest"
    try {
        $req = [System.Net.HttpWebRequest]::Create($latestUrl)
        $req.Method = 'HEAD'
        $req.AllowAutoRedirect = $true
        $req.UserAgent = 'WhatsCLI-Installer'
        $resp = $req.GetResponse()
        try {
            $finalUrl = $resp.ResponseUri.AbsoluteUri
        } finally {
            $resp.Close()
        }
        if ($finalUrl -match '/releases/tag/([^/?#]+)$') {
            return $Matches[1]
        }
    } catch {
    }
    try {
        $headers = @{ 'User-Agent' = 'WhatsCLI-Installer'; 'Accept' = 'application/vnd.github+json' }
        $rel = Invoke-RestMethod -Uri "https://api.github.com/repos/$Repository/releases/latest" -Headers $headers
        if ($rel -and $rel.tag_name) {
            return [string]$rel.tag_name
        }
    } catch {
    }
    throw "No se pudo obtener la ultima release de https://github.com/$Repository. Verifica que haya una release publicada (si el repositorio es privado, define `$env:GITHUB_TOKEN)."
}

function Invoke-WhatsCliDownload {
    param(
        [string]$Uri,
        [string]$OutFile,
        [hashtable]$Headers
    )
    $params = @{
        Uri     = $Uri
        OutFile = $OutFile
        Headers = $Headers
    }
    if ($PSVersionTable.PSVersion.Major -lt 6) {
        $params['UseBasicParsing'] = $true
    }
    Invoke-WebRequest @params
}

function Invoke-WhatsCliPrivateAssetDownload {
    param(
        [string]$AssetUrl,
        [string]$OutFile,
        [string]$AuthToken
    )
    $signedUrl = ''
    $req = [System.Net.HttpWebRequest]::Create($AssetUrl)
    $req.Method = 'GET'
    $req.AllowAutoRedirect = $false
    $req.UserAgent = 'WhatsCLI-Installer'
    $req.Accept = 'application/octet-stream'
    $req.Headers['Authorization'] = "Bearer $AuthToken"
    $req.Headers['X-GitHub-Api-Version'] = '2022-11-28'
    try {
        $resp = $req.GetResponse()
        try {
            $signedUrl = $resp.Headers['Location']
        } finally {
            $resp.Close()
        }
    } catch [System.Net.WebException] {
        $errResp = $_.Exception.Response
        if ($errResp -and $errResp.Headers['Location']) {
            $signedUrl = $errResp.Headers['Location']
            $errResp.Close()
        } else {
            throw
        }
    }
    if ($signedUrl) {
        Invoke-WhatsCliDownload -Uri $signedUrl -OutFile $OutFile -Headers @{ 'User-Agent' = 'WhatsCLI-Installer' }
    } else {
        $assetHeaders = @{
            'Authorization'        = "Bearer $AuthToken"
            'Accept'               = 'application/octet-stream'
            'X-GitHub-Api-Version' = '2022-11-28'
            'User-Agent'           = 'WhatsCLI-Installer'
        }
        Invoke-WhatsCliDownload -Uri $AssetUrl -OutFile $OutFile -Headers $assetHeaders
    }
}

$token = if ($env:GITHUB_TOKEN) { $env:GITHUB_TOKEN } elseif ($env:GH_TOKEN) { $env:GH_TOKEN } else { '' }
$prevProgress = $ProgressPreference
$ProgressPreference = 'SilentlyContinue'
$tmpDir = Join-Path ([IO.Path]::GetTempPath()) ('whatscli-install-' + [Guid]::NewGuid().ToString('N'))

try {
    [void][IO.Directory]::CreateDirectory($tmpDir)

    $tag = ''
    $ver = ''
    if ($Version) {
        $ver = $Version.TrimStart('v')
        $tag = "v$ver"
    }

    $checksumsPath = Join-Path $tmpDir 'checksums.txt'
    $archiveName = ''
    $archivePath = ''

    if ($BaseUrl) {
        if (-not $ver) {
            throw 'Define -Version o $env:WHATSCLI_VERSION cuando uses -BaseUrl.'
        }
        $archiveName = "whatscli_${ver}_windows_amd64.zip"
        $archivePath = Join-Path $tmpDir $archiveName
        $baseClean = $BaseUrl.TrimEnd('/')
        $headers = @{ 'User-Agent' = 'WhatsCLI-Installer' }
        Write-Host "Descargando WhatsCLI v$ver (windows/amd64)..."
        Invoke-WhatsCliDownload -Uri "$baseClean/$archiveName" -OutFile $archivePath -Headers $headers
        Invoke-WhatsCliDownload -Uri "$baseClean/checksums.txt" -OutFile $checksumsPath -Headers $headers
    } elseif ($token) {
        $apiHeaders = @{
            'Authorization'        = "Bearer $token"
            'Accept'               = 'application/vnd.github+json'
            'X-GitHub-Api-Version' = '2022-11-28'
            'User-Agent'           = 'WhatsCLI-Installer'
        }
        $apiUrl = if ($tag) {
            "https://api.github.com/repos/$Repo/releases/tags/$tag"
        } else {
            "https://api.github.com/repos/$Repo/releases/latest"
        }
        $release = Invoke-RestMethod -Uri $apiUrl -Headers $apiHeaders
        if (-not $tag) {
            if (-not $release -or -not $release.tag_name) {
                throw "No se encontro ninguna release publicada en $Repo."
            }
            $tag = [string]$release.tag_name
            $ver = $tag.TrimStart('v')
        }
        $archiveName = "whatscli_${ver}_windows_amd64.zip"
        $archivePath = Join-Path $tmpDir $archiveName
        $archiveAsset = $release.assets | Where-Object { $_.name -eq $archiveName } | Select-Object -First 1
        $checksumAsset = $release.assets | Where-Object { $_.name -eq 'checksums.txt' } | Select-Object -First 1
        if (-not $archiveAsset) { throw "No se encontro $archiveName en la release $tag." }
        if (-not $checksumAsset) { throw "No se encontro checksums.txt en la release $tag." }

        Write-Host "Descargando WhatsCLI $tag (windows/amd64)..."
        Invoke-WhatsCliPrivateAssetDownload -AssetUrl $archiveAsset.url -OutFile $archivePath -AuthToken $token
        Invoke-WhatsCliPrivateAssetDownload -AssetUrl $checksumAsset.url -OutFile $checksumsPath -AuthToken $token
    } else {
        if (-not $tag) {
            $tag = Resolve-WhatsCliLatestTag -Repository $Repo
            $ver = $tag.TrimStart('v')
        }
        $archiveName = "whatscli_${ver}_windows_amd64.zip"
        $archivePath = Join-Path $tmpDir $archiveName
        $downloadBase = "https://github.com/$Repo/releases/download/$tag"
        $headers = @{ 'User-Agent' = 'WhatsCLI-Installer' }
        Write-Host "Descargando WhatsCLI $tag (windows/amd64)..."
        Invoke-WhatsCliDownload -Uri "$downloadBase/$archiveName" -OutFile $archivePath -Headers $headers
        Invoke-WhatsCliDownload -Uri "$downloadBase/checksums.txt" -OutFile $checksumsPath -Headers $headers
    }

    $expectedSha = ''
    $escapedName = [regex]::Escape($archiveName)
    foreach ($line in (Get-Content -LiteralPath $checksumsPath)) {
        if ($line -match "^([0-9a-fA-F]{64})\s+\*?$escapedName\s*$") {
            $expectedSha = $Matches[1].ToLowerInvariant()
            break
        }
    }
    if (-not $expectedSha) {
        throw "No se encontro una suma SHA-256 valida para $archiveName en checksums.txt."
    }

    $actualSha = (Get-FileHash -LiteralPath $archivePath -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($actualSha -ne $expectedSha) {
        throw "La verificacion SHA-256 fallo para $archiveName (esperado: $expectedSha, obtenido: $actualSha)."
    }
    Write-Host 'Suma SHA-256 verificada.'

    $extractDir = Join-Path $tmpDir 'extract'
    Expand-Archive -LiteralPath $archivePath -DestinationPath $extractDir -Force

    $extractedExe = Join-Path $extractDir 'whatscli.exe'
    if (-not (Test-Path -LiteralPath $extractedExe -PathType Leaf)) {
        throw 'El archivo descargado no contiene whatscli.exe.'
    }

    $resolvedBinDir = [IO.Path]::GetFullPath($BinDir)
    [void][IO.Directory]::CreateDirectory($resolvedBinDir)
    $target = Join-Path $resolvedBinDir 'whatscli.exe'
    try {
        Copy-Item -LiteralPath $extractedExe -Destination $target -Force
    } catch {
        throw "No se pudo escribir $target. Cierra las sesiones abiertas de whatscli y vuelve a intentarlo. Detalle: $($_.Exception.Message)"
    }

    if ((Get-FileHash -LiteralPath $extractedExe -Algorithm SHA256).Hash -ne (Get-FileHash -LiteralPath $target -Algorithm SHA256).Hash) {
        throw 'Error al verificar el ejecutable instalado.'
    }

    if (-not $NoPath) {
        Add-WhatsCliUserBin -Directory $resolvedBinDir
        $sessionEntries = ($env:Path -split ';') | ForEach-Object { $_.Trim().TrimEnd('\') }
        if ($sessionEntries -notcontains $resolvedBinDir.TrimEnd('\')) {
            $env:Path = "$env:Path;$resolvedBinDir"
        }
    }

    $versionOut = & $target --version
    if ($LASTEXITCODE -ne 0) {
        throw "El ejecutable instalado en $target devolvio codigo $LASTEXITCODE."
    }

    Write-Host "Instalado correctamente: $target ($versionOut)"
    Write-Host ''
    Write-Host 'Prueba la demo con:  whatscli --demo'
    Write-Host 'O inicia tu cuenta:  whatscli'
    # Las versiones fijadas con -Version pueden no incluir el comando.
    if ((& $target --help | Out-String) -match 'update --check') {
        Write-Host 'Para actualizar:     whatscli update'
    }
    if (-not $NoPath) {
        Write-Host 'Si tenias otra terminal abierta, vuelve a abrirla para recoger el nuevo PATH.'
    }
} finally {
    $ProgressPreference = $prevProgress
    if (Test-Path -LiteralPath $tmpDir) {
        Remove-Item -LiteralPath $tmpDir -Recurse -Force -ErrorAction SilentlyContinue
    }
}
