#requires -Version 5.1
[CmdletBinding()]
param(
    [ValidateSet('build', 'check', 'install')]
    [string]$Action = 'build',
    [string]$BinDir = (Join-Path $env:LOCALAPPDATA 'Programs\WhatsCLI'),
    [switch]$NoPath
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest
$root = Split-Path -Parent $PSScriptRoot
$exe = Join-Path $root 'bin\whatscli.exe'
$previous = @{}
foreach ($name in 'Path', 'CC', 'CGO_ENABLED', 'CGO_LDFLAGS', 'GOOS', 'GOARCH') {
    $previous[$name] = [Environment]::GetEnvironmentVariable($name, 'Process')
}

function Invoke-Checked {
    param([string]$Command, [string[]]$Arguments)
    & $Command @Arguments
    if ($LASTEXITCODE -ne 0) { throw "$Command fallo con codigo $LASTEXITCODE" }
}

function Add-UserBin {
    param([string]$Directory)
    # Keep any existing %VARIABLES%, path entries and registry value type.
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
    # Notify Explorer so new terminals pick up the change without a sign-out.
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

Push-Location -LiteralPath $root
try {
    if ($env:OS -ne 'Windows_NT' -or -not [Environment]::Is64BitOperatingSystem) {
        throw 'Usa PowerShell en Windows 11 x64.'
    }
    # Prefer project-local tools, then a configured PATH or standard MSYS2.
    $localGo = Join-Path $root '.tools\go\bin'
    if (Test-Path -LiteralPath "$localGo\go.exe") { $env:Path = "$localGo;$env:Path" }
    if (-not (Get-Command go.exe -CommandType Application -ErrorAction SilentlyContinue)) {
        throw 'Instala Go 1.27.5 para Windows x64.'
    }
    $toolDirs = @(
        (Join-Path $root '.tools\ucrt64\bin'),
        (Join-Path $root '.tools\msys64\ucrt64\bin'),
        'C:\msys64\ucrt64\bin'
    )
    foreach ($toolDir in $toolDirs) {
        if (Test-Path -LiteralPath "$toolDir\gcc.exe") {
            $env:Path = "$toolDir;$env:Path"
            break
        }
    }
    if (-not (Get-Command gcc.exe -CommandType Application -ErrorAction SilentlyContinue) -or
        (& gcc.exe -dumpmachine) -notmatch '^x86_64-w64-mingw32' -or
        (& gcc.exe '-print-file-name=libcrypto.a') -eq 'libcrypto.a') {
        throw 'Instala gcc y openssl de MSYS2 UCRT64 y agrega su carpeta bin al PATH de la terminal.'
    }
    $env:GOOS = 'windows'
    $env:GOARCH = 'amd64'
    $env:CC = 'gcc'
    $env:CGO_ENABLED = '1'
    $env:CGO_LDFLAGS = '-static -lcrypto -lws2_32 -lgdi32 -lcrypt32 -ladvapi32 -lbcrypt'

    if ($Action -eq 'check') {
        Invoke-Checked go.exe @('mod', 'verify')
        Invoke-Checked go.exe @('mod', 'tidy', '-diff')
        Invoke-Checked go.exe @('vet', '-mod=readonly', './...')
        Invoke-Checked go.exe @('test', '-mod=readonly', '-race', '-shuffle=on', '-count=1', './...')
    }
    [void][IO.Directory]::CreateDirectory((Split-Path -Parent $exe))
    Invoke-Checked go.exe @('build', '-mod=readonly', '-trimpath', '-ldflags=-s -w', '-o', $exe, './cmd/whatscli')
    $imports = & objdump.exe -p $exe | Select-String 'DLL Name:'
    if ($LASTEXITCODE -ne 0 -or -not $imports -or ($imports -match 'libcrypto|libssl|libgcc|libwinpthread|msys-')) {
        throw 'No se pudo verificar el enlace estatico del ejecutable.'
    }
    $env:Path = $previous['Path']
    Invoke-Checked $exe @('--version')
    if ($Action -eq 'check') {
        Invoke-Checked python.exe @('-B', 'scripts/smoke.py', $exe)
        Invoke-Checked python.exe @('-B', 'scripts/smoke_windows.py', $exe)
    }
    if ($Action -eq 'install') {
        $BinDir = [IO.Path]::GetFullPath($BinDir)
        [void][IO.Directory]::CreateDirectory($BinDir)
        $target = Join-Path $BinDir 'whatscli.exe'
        Copy-Item -LiteralPath $exe -Destination $target -Force
        if ((Get-FileHash -LiteralPath $exe).Hash -ne (Get-FileHash -LiteralPath $target).Hash) {
            throw 'Error al verificar el ejecutable instalado.'
        }
        if (-not $NoPath) {
            Add-UserBin $BinDir
            if (($previous['Path'] -split ';') -notcontains $BinDir) {
                $previous['Path'] += ";$BinDir"
            }
        }
        Write-Host "Instalado en $target"
    } else {
        Write-Host "Ejecutable en $exe"
    }
} finally {
    foreach ($name in $previous.Keys) {
        [Environment]::SetEnvironmentVariable($name, $previous[$name], 'Process')
    }
    Pop-Location
}
