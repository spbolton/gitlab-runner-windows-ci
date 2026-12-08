# Who may change each UpdateOrchestrator task: the task's security descriptor and the task file's ACL.
"OS: {0} {1}" -f (Get-CimInstance Win32_OperatingSystem).Caption, (Get-CimInstance Win32_OperatingSystem).BuildNumber
$svc = New-Object -ComObject Schedule.Service; $svc.Connect()
$folder = $svc.GetFolder('\Microsoft\Windows\UpdateOrchestrator')
foreach ($t in $folder.GetTasks(1)) {
  $sddl = $t.GetSecurityDescriptor(4)
  $file = Join-Path $env:windir "System32\Tasks\Microsoft\Windows\UpdateOrchestrator\$($t.Name)"
  $acl = (Get-Acl $file).Access | ForEach-Object { "{0}:{1}" -f $_.IdentityReference, $_.FileSystemRights }
  "{0} | enabled={1}" -f $t.Name, $t.Enabled
  "   task SDDL: $sddl"
  "   file ACL:  $($acl -join '; ')"
}
