#Requires -Version 7
#Requires -PSEdition Core

[CmdletBinding(SupportsShouldProcess)]
param(
    [switch] $NoLaunch
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

if (-not $IsWindows) {
    throw 'This installer runs on Windows only.'
}

$source = Join-Path $PSScriptRoot 'whatsapp-mcp.exe'
$repo = Split-Path (Split-Path $PSScriptRoot -Parent) -Parent
$installDir = Join-Path $env:LOCALAPPDATA 'Programs\WhatsApp MCP'
$target = Join-Path $installDir 'whatsapp-mcp.exe'
$programs = Join-Path $env:APPDATA 'Microsoft\Windows\Start Menu\Programs'
$shortcutPath = Join-Path $programs 'WhatsApp MCP.lnk'

$fromArchive = Test-Path -LiteralPath $source -PathType Leaf
if (-not $fromArchive -and -not (Test-Path -LiteralPath (Join-Path $repo 'cmd\whatsapp-mcp\main.go') -PathType Leaf)) {
    throw 'Extract the full Windows ZIP before running install.ps1.'
}

if (-not $PSCmdlet.ShouldProcess($target, 'Install WhatsApp MCP and create a Start menu shortcut')) {
    return
}

New-Item -ItemType Directory -Force -Path $installDir, $programs | Out-Null
if ($fromArchive) {
    if ($source -ne $target) {
        Copy-Item -LiteralPath $source -Destination $target -Force
    }
    $notices = Join-Path $PSScriptRoot 'THIRD_PARTY_NOTICES.txt'
    if ($PSScriptRoot -ne $installDir -and (Test-Path -LiteralPath $notices -PathType Leaf)) {
        Copy-Item -LiteralPath $notices -Destination $installDir -Force
    }
} else {
    & go -C $repo build -trimpath -mod=readonly -o $target ./cmd/whatsapp-mcp
    if ($LASTEXITCODE -ne 0) {
        throw 'Could not build WhatsApp MCP. Check your Go installation and close any running copies.'
    }
}

if ($PSScriptRoot -ne $installDir) {
    Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'uninstall.ps1') -Destination $installDir -Force
}

$shell = New-Object -ComObject WScript.Shell
$shortcut = $shell.CreateShortcut($shortcutPath)
$shortcut.TargetPath = $target
$shortcut.Arguments = 'desktop'
$shortcut.WorkingDirectory = $installDir
$shortcut.Description = 'Open the WhatsApp MCP bridge and pairing controls'
$shortcut.Save()

Write-Output "Installed WhatsApp MCP. Use this executable in your MCP client: $target"
if (-not $NoLaunch) {
    Start-Process -FilePath $target -ArgumentList 'desktop' -WorkingDirectory $installDir
}
