#Requires -Version 7
#Requires -PSEdition Core

[CmdletBinding(SupportsShouldProcess)]
param()

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

if (-not $IsWindows) {
    throw 'This uninstaller runs on Windows only.'
}

$installDir = Join-Path $env:LOCALAPPDATA 'Programs\WhatsApp MCP'
$shortcut = Join-Path $env:APPDATA 'Microsoft\Windows\Start Menu\Programs\WhatsApp MCP.lnk'
$runKey = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Run'

if (-not $PSCmdlet.ShouldProcess($installDir, 'Uninstall WhatsApp MCP for this account and keep its data')) {
    return
}

if (Test-Path -LiteralPath $installDir) {
    $dir = Get-Item -LiteralPath $installDir -Force
    if (-not $dir.PSIsContainer -or ($dir.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        throw "Unexpected install directory: $installDir"
    }
    $exe = Join-Path $installDir 'whatsapp-mcp.exe'
    if (Test-Path -LiteralPath $exe -PathType Leaf) {
        try {
            Remove-Item -LiteralPath $exe -Force
        } catch {
            throw "Could not remove $exe. Quit WhatsApp MCP and close your MCP clients, then try again. $_"
        }
    }
}

if (Test-Path -LiteralPath $runKey) {
    $key = Get-Item -LiteralPath $runKey
    if ($key.GetValue('WhatsApp MCP') -match '(?:^|[\\/])whatsapp-mcp\.exe"? desktop -login$') {
        Remove-ItemProperty -LiteralPath $runKey -Name 'WhatsApp MCP'
    }
}

foreach ($path in $shortcut, (Join-Path $installDir 'THIRD_PARTY_NOTICES.txt'), (Join-Path $installDir 'uninstall.ps1')) {
    if (Test-Path -LiteralPath $path -PathType Leaf) {
        Remove-Item -LiteralPath $path -Force
    }
}
if ((Test-Path -LiteralPath $installDir) -and -not (Get-ChildItem -LiteralPath $installDir -Force)) {
    [IO.Directory]::Delete($installDir)
}

Write-Output 'Removed WhatsApp MCP for this account. Your linked device and local data are unchanged.'
