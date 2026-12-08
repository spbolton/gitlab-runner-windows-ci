# Review check for !8129: what Properties[0] of event 1074 holds.
$ev = (Get-WinEvent -ListProvider User32).Events | Where-Object Id -eq 1074 | Select-Object -First 1
Write-Host "1074 template:"; Write-Host $ev.Template; Write-Host "1074 message:"; Write-Host $ev.Description
$real = @(Get-WinEvent -FilterHashtable @{LogName = 'System'; Id = 1074} -MaxEvents 5 -ErrorAction SilentlyContinue)
"real 1074 events on this VM: {0}" -f $real.Count
foreach ($e in $real) {
  "{0:u} code match 0x80020010: {1}" -f $e.TimeCreated.ToUniversalTime(), ($e.Message -match '0x80020010')
  for ($i = 0; $i -lt $e.Properties.Count; $i++) { "  [{0}] {1}" -f $i, $e.Properties[$i].Value }
  Write-Host ("A planned OS update restarted the host at {0:u}, started by {1}: https://gitlab.com/gitlab-org/gitlab-runner/-/issues/39596" -f $e.TimeCreated.ToUniversalTime(), $e.Properties[0].Value)
}
