# Windows tray wrapper for gemini-agent-container.
# Right-click tray icon: start/stop/restart/copy MCP path/open workspace/quit.
Add-Type -AssemblyName System.Windows.Forms
Add-Type -AssemblyName System.Drawing
$dir = Split-Path -Parent $MyInvocation.MyCommand.Path
$bin = Join-Path $dir "gemini-agent.exe"
if (-not (Test-Path $bin)) { $bin = (Get-ChildItem $dir -Filter "gemini-agent-windows-*.exe" | Select-Object -First 1).FullName }
$script:proc = $null
function Start-Agent {
  if ($script:proc -and -not $script:proc.HasExited) { return }
  $script:proc = Start-Process -FilePath $bin -WorkingDirectory $dir -WindowStyle Hidden -PassThru
}
function Stop-Agent {
  if ($script:proc -and -not $script:proc.HasExited) { Stop-Process -Id $script:proc.Id -Force }
  $script:proc = $null
}
$icon = New-Object System.Windows.Forms.NotifyIcon
$icon.Icon = [System.Drawing.SystemIcons]::Application
$icon.Text = "Gemini Agent Container"
$icon.Visible = $true
$menu = New-Object System.Windows.Forms.ContextMenuStrip
$menu.Items.Add("Start", $null, { Start-Agent }) | Out-Null
$menu.Items.Add("Stop", $null, { Stop-Agent }) | Out-Null
$menu.Items.Add("Restart", $null, { Stop-Agent; Start-Agent }) | Out-Null
$menu.Items.Add("Copy MCP path", $null, {
  $secret = (Get-Content (Join-Path $dir "workspace\secret.key") -Raw).Trim()
  [System.Windows.Forms.Clipboard]::SetText("/mcp/$secret")
}) | Out-Null
$menu.Items.Add("Open workspace", $null, { Start-Process explorer.exe (Join-Path $dir "workspace") }) | Out-Null
$menu.Items.Add("Quit", $null, { Stop-Agent; $icon.Visible = $false; [System.Windows.Forms.Application]::Exit() }) | Out-Null
$icon.ContextMenuStrip = $menu
Start-Agent
[System.Windows.Forms.Application]::Run()
