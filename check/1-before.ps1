# Each job runs on a new VM, so it has no use for updates, but Windows Update can still restart
# the VM in the middle of the job: https://gitlab.com/gitlab-org/gitlab-runner/-/issues/39596.
# Record the boot time, so after_script can tell whether the host restarted, then stop Windows
# Update from installing or restarting for the rest of the job.
(Get-CimInstance Win32_OperatingSystem).LastBootUpTime.ToUniversalTime().ToString('o') |
  Set-Content -Path (Join-Path $env:TEMP "job-$env:CI_JOB_ID-boot.txt")
$au = 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\WindowsUpdate\AU'
if (-not (Test-Path $au)) { New-Item -Path $au -Force > $null }
Set-ItemProperty -Path $au -Name NoAutoUpdate -Value 1 -Type DWord
# Disable before stopping, so nothing can start the service again in between.
foreach ($name in 'wuauserv', 'UsoSvc') {
  try {
    Set-Service -Name $name -StartupType Disabled -ErrorAction Stop
  } catch {
    Write-Host "Could not disable ${name}: $($_.Exception.Message)"
  }
  try {
    Stop-Service -Name $name -Force -ErrorAction Stop
  } catch {
    Write-Host "Could not stop ${name}: $($_.Exception.Message)"
  }
}
