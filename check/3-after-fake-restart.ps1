$env:CI_JOB_STATUS = "failed"
$f = Join-Path $env:TEMP "job-$env:CI_JOB_ID-boot.txt"
(Get-Date).ToUniversalTime().AddHours(-3).ToString("o") | Set-Content $f
Write-Host "(boot file set 3h earlier to exercise the restart path)"
if ($env:CI_JOB_STATUS -eq 'failed') {
  $ErrorActionPreference = 'Continue'
  Write-Host "Job failed. Failed tests and host state follow."
  $quarantined = @(Get-Content "ci/.test-failures.$env:WINDOWS_VERSION.txt" -ErrorAction SilentlyContinue)
  $failed = @(Get-ChildItem .splitic -Filter 'junit_*.xml' -ErrorAction SilentlyContinue | ForEach-Object {
    $cases = @(([xml](Get-Content -Raw $_.FullName)).SelectNodes('//testcase'))
    $passed = @($cases | Where-Object { -not $_.failure } | ForEach-Object { "$($_.classname) $($_.name)" })
    $cases | Where-Object { $_.failure -and $_.name -notin $quarantined } |
      ForEach-Object { "$($_.classname) $($_.name)" } | Where-Object { $_ -notin $passed }
  } | Sort-Object -Unique)
  if ($failed.Count -eq 0) {
    Write-Host "No failed test case in the junit report. A test timeout or panic, a step before the tests, or a job timeout leaves none: search this log for 'panic:' and for the first error."
  }
  $failed | Select-Object -First 50 | ForEach-Object { Write-Host "FAILED $_" }
  $os = Get-CimInstance Win32_OperatingSystem
  Write-Host ("Memory MB: free {0} of {1}. Last boot: {2}" -f [math]::Round($os.FreePhysicalMemory / 1KB), [math]::Round($os.TotalVisibleMemorySize / 1KB), $os.LastBootUpTime)
  # The VM boots after the job is created, so compare with the boot time before_script recorded,
  # not with CI_JOB_STARTED_AT.
  $bootFile = Join-Path $env:TEMP "job-$env:CI_JOB_ID-boot.txt"
  if (Test-Path $bootFile) {
    $bootAtStart = [datetime]::Parse((Get-Content $bootFile), [cultureinfo]::InvariantCulture, [Globalization.DateTimeStyles]::RoundtripKind)
    if (($os.LastBootUpTime.ToUniversalTime() - $bootAtStart).TotalMinutes -gt 1) {
      Write-Host ("The host restarted during this job: it booted at {0:u} and again at {1:u}. The data below describes the host after the restart." -f $bootAtStart, $os.LastBootUpTime.ToUniversalTime())
      $updateRestart = Get-WinEvent -FilterHashtable @{LogName = 'System'; Id = 1074; StartTime = $bootAtStart.ToLocalTime()} -ErrorAction SilentlyContinue |
        Where-Object { $_.Message -match '0x80020010' } | Select-Object -First 1
      if ($updateRestart) {
        Write-Host ("Windows Update restarted the host at {0:u}: https://gitlab.com/gitlab-org/gitlab-runner/-/issues/39596" -f $updateRestart.TimeCreated.ToUniversalTime())
      }
    }
  } else {
    Write-Host "before_script did not record the boot time, so a restart during this job can't be detected."
  }
  Write-Host ("Windows Update: NoAutoUpdate={0}" -f (Get-ItemProperty -Path 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\WindowsUpdate\AU' -ErrorAction SilentlyContinue).NoAutoUpdate)
  Get-Service -Name wuauserv, UsoSvc -ErrorAction SilentlyContinue | Format-Table Name, Status, StartType | Out-String | Write-Host
  $showEvent = {
    $text = ($_.Message -replace '\s+', ' ')
    "{0:u} {1} id={2} {3}" -f $_.TimeCreated, $_.ProviderName, $_.Id, $text.Substring(0, [math]::Min(600, $text.Length))
  }
  $since = (Get-Date).AddMinutes(-90)
  Get-PSDrive -PSProvider FileSystem | Format-Table Name, @{n="UsedGB";e={[math]::Round($_.Used/1GB,1)}}, @{n="FreeGB";e={[math]::Round($_.Free/1GB,1)}} | Out-String | Write-Host
  Get-Process | Sort-Object WorkingSet64 -Descending | Select-Object -First 8 | Format-Table Name, Id, @{n="MemMB";e={[math]::Round($_.WorkingSet64/1MB)}} | Out-String | Write-Host
  Get-WinEvent -FilterHashtable @{LogName = 'Application', 'System'; Level = 1, 2; StartTime = $since} -MaxEvents 30 -ErrorAction SilentlyContinue | ForEach-Object $showEvent | Write-Host
  Get-WinEvent -FilterHashtable @{LogName = 'System'; Id = 41, 1074, 6005, 6006, 6008; StartTime = $since} -MaxEvents 10 -ErrorAction SilentlyContinue | ForEach-Object $showEvent | Write-Host
  Get-WinEvent -FilterHashtable @{LogName = 'System'; ProviderName = 'Microsoft-Windows-Resource-Exhaustion-Detector'; StartTime = $since} -MaxEvents 5 -ErrorAction SilentlyContinue | ForEach-Object $showEvent | Write-Host
}
exit 0
