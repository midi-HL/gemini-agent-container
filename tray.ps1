# Windows tray wrapper for gemini-agent-container.
# Right-click tray icon: start/stop/restart/copy MCP path/open workspace/quit.
Add-Type -AssemblyName System.Windows.Forms
Add-Type -AssemblyName System.Drawing
$dir = Split-Path -Parent $MyInvocation.MyCommand.Path
$bin = Join-Path $dir "gemini-agent.exe"
if (-not (Test-Path $bin)) { $bin = (Get-ChildItem $dir -Filter "gemini-agent-windows-*.exe" | Select-Object -First 1).FullName }
$script:proc = $null
function Start-Agent {
  if ($script:proc -and -not $script:proc.HasExited) { return $true }
  try {
    $logDir = Join-Path $dir "workspace\logs"
    New-Item -ItemType Directory -Path $logDir -Force -ErrorAction Stop | Out-Null
    if (-not $bin -or -not (Test-Path -LiteralPath $bin -PathType Leaf)) {
      throw "No gemini-agent Windows binary found."
    }
    $stderrLog = Join-Path $logDir "server.stderr.log"
    if (Test-Path -LiteralPath $stderrLog) {
      Move-Item -LiteralPath $stderrLog -Destination ($stderrLog + ".1") -Force -ErrorAction Stop
    }
    $script:proc = Start-Process -FilePath $bin -ArgumentList @("--dir", ('"' + $dir + '"')) -WorkingDirectory $dir -WindowStyle Hidden -PassThru -RedirectStandardError $stderrLog -RedirectStandardOutput (Join-Path $logDir "server.stdout.log") -ErrorAction Stop
    Start-Sleep -Milliseconds 1000
    $script:proc.Refresh()
    if ($script:proc.HasExited) {
      throw "Agent failed to start (exit $($script:proc.ExitCode)); see $stderrLog"
    }
    return $true
  } catch {
    $script:proc = $null
    [System.Windows.Forms.MessageBox]::Show($_.Exception.Message, "Gemini Agent startup failed") | Out-Null
    return $false
  }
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
if (-not (Start-Agent)) { exit 1 }
[System.Windows.Forms.Application]::Run()
