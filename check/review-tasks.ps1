# Variant of the UpdateOrchestrator suggestion that logs refusals on one line.
foreach ($task in @(Get-ScheduledTask -TaskPath '\Microsoft\Windows\UpdateOrchestrator\' -ErrorAction SilentlyContinue)) {
  try { Enable-ScheduledTask -InputObject $task -ErrorAction Stop > $null } catch { }
}
$sw = [Diagnostics.Stopwatch]::StartNew()
$refused = @(foreach ($task in @(Get-ScheduledTask -TaskPath '\Microsoft\Windows\UpdateOrchestrator\' -ErrorAction SilentlyContinue)) {
  try {
    Disable-ScheduledTask -InputObject $task -ErrorAction Stop > $null
  } catch {
    $task.TaskName
  }
})
if ($refused) {
  Write-Host ("Could not disable these UpdateOrchestrator tasks: {0}" -f ($refused -join ', '))
}
"took {0:N1}s" -f $sw.Elapsed.TotalSeconds
Get-ScheduledTask -TaskPath '\Microsoft\Windows\UpdateOrchestrator\' | Format-Table TaskName, State | Out-String | Write-Host
