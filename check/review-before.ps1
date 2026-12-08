# Review check for !8129: the before_script with both suggested changes (UpdateOrchestrator tasks, Stop-Service -NoWait).
"PowerShell {0}; admin: {1}; user: {2}" -f $PSVersionTable.PSVersion, ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator), [Security.Principal.WindowsIdentity]::GetCurrent().Name
"Stop-Service has -NoWait: {0}" -f ((Get-Command Stop-Service).Parameters.ContainsKey('NoWait'))
Write-Host "--- before"
Get-Service -Name wuauserv, UsoSvc, WaaSMedicSvc -ErrorAction SilentlyContinue | Format-Table Name, Status, StartType | Out-String | Write-Host
Get-ScheduledTask -TaskPath '\Microsoft\Windows\UpdateOrchestrator\' -ErrorAction SilentlyContinue | Format-Table TaskName, State | Out-String | Write-Host
# Re-enable the tasks first, so Disable-ScheduledTask is tested against enabled tasks as on the CI images.
foreach ($task in @(Get-ScheduledTask -TaskPath '\Microsoft\Windows\UpdateOrchestrator\' -ErrorAction SilentlyContinue)) {
  try { Enable-ScheduledTask -InputObject $task -ErrorAction Stop > $null } catch { Write-Host "(setup) could not enable $($task.TaskName): $($_.Exception.Message)" }
}
foreach ($name in 'wuauserv', 'UsoSvc') { try { Set-Service -Name $name -StartupType Manual -ErrorAction Stop; Start-Service -Name $name -ErrorAction Stop } catch { Write-Host "(setup) could not start ${name}: $($_.Exception.Message)" } }
Write-Host "--- after setup"
Get-Service -Name wuauserv, UsoSvc -ErrorAction SilentlyContinue | Format-Table Name, Status, StartType | Out-String | Write-Host
Get-ScheduledTask -TaskPath '\Microsoft\Windows\UpdateOrchestrator\' -ErrorAction SilentlyContinue | Format-Table TaskName, State | Out-String | Write-Host

$sw = [Diagnostics.Stopwatch]::StartNew()
# ---- the MR block with the suggestions applied ----
$au = 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\WindowsUpdate\AU'
if (-not (Test-Path $au)) { New-Item -Path $au -Force > $null }
Set-ItemProperty -Path $au -Name NoAutoUpdate -Value 1 -Type DWord
foreach ($name in 'wuauserv', 'UsoSvc') {
  try {
    Set-Service -Name $name -StartupType Disabled -ErrorAction Stop
  } catch {
    Write-Host "Could not disable ${name}: $($_.Exception.Message)"
  }
  try {
    Stop-Service -Name $name -Force -NoWait -ErrorAction Stop
  } catch {
    Write-Host "Could not stop ${name}: $($_.Exception.Message)"
  }
}
foreach ($task in @(Get-ScheduledTask -TaskPath '\Microsoft\Windows\UpdateOrchestrator\' -ErrorAction SilentlyContinue)) {
  try {
    Disable-ScheduledTask -InputObject $task -ErrorAction Stop > $null
  } catch {
    Write-Host "Could not disable task $($task.TaskName): $($_.Exception.Message)"
  }
}
# ----
"block took {0:N1}s" -f $sw.Elapsed.TotalSeconds
Write-Host "--- right after"
Get-Service -Name wuauserv, UsoSvc -ErrorAction SilentlyContinue | Format-Table Name, Status, StartType | Out-String | Write-Host
Start-Sleep -Seconds 10
Write-Host "--- 10 s later"
Get-Service -Name wuauserv, UsoSvc -ErrorAction SilentlyContinue | Format-Table Name, Status, StartType | Out-String | Write-Host
Get-ScheduledTask -TaskPath '\Microsoft\Windows\UpdateOrchestrator\' -ErrorAction SilentlyContinue | Format-Table TaskName, State | Out-String | Write-Host
