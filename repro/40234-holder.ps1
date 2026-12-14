# gitlab-runner #40234: who holds the job's stdout/stderr write end when
# step_script hangs on the Windows shell executor (bash)?
#
# Runs the real gitlab-runner (run-single, shell executor, Git Bash,
# FF_USE_WINDOWS_JOB_OBJECT=true) against a local mock of the runner API.
# For any case still running after $diagAt seconds it records every process
# created since the case started (parent, parent alive, job membership,
# command line), the runner's pipe handles, whether bash/cmd/powershell are
# still running, and then kills the new processes one at a time, newest
# first, to find the one whose death lets the step finish. If none does,
# that is logged as NOT_UNBLOCKED, which would point at the runner itself.
#
# Arguments: -PreExe/-PostExe (runner binaries), -Work (scratch dir),
# -Nsis (makensis.exe path, optional).
param(
    [Parameter(Mandatory)] [string] $PreExe,
    [string] $PostExe,
    [Parameter(Mandatory)] [string] $Work,
    [string] $Nsis
)
$ErrorActionPreference = 'Continue'
$diagAt = 20
$watchdogAt = 75
function Log($m) { Write-Host ('[{0}] {1}' -f (Get-Date -Format 'HH:mm:ss.fff'), $m) }
New-Item -ItemType Directory -Force -Path $Work | Out-Null

Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;
public static class JobProbe {
    [DllImport("kernel32.dll", SetLastError = true)]
    static extern IntPtr OpenProcess(uint access, bool inherit, int pid);
    [DllImport("kernel32.dll", SetLastError = true)]
    static extern bool IsProcessInJob(IntPtr process, IntPtr job, out bool result);
    [DllImport("kernel32.dll")]
    static extern bool CloseHandle(IntPtr h);
    public static string InAnyJob(int pid) {
        IntPtr h = OpenProcess(0x1000, false, pid);
        if (h == IntPtr.Zero) return "unknown(" + Marshal.GetLastWin32Error() + ")";
        try {
            bool r;
            if (!IsProcessInJob(h, IntPtr.Zero, out r)) return "unknown";
            return r ? "yes" : "no";
        } finally { CloseHandle(h); }
    }
}
'@

# --- tools --------------------------------------------------------------
$bashExe = 'C:\Program Files\Git\bin\bash.exe'
if (-not (Test-Path $bashExe)) { Log 'VERDICT FAIL Git Bash missing'; exit 1 }
$bashDir = Split-Path $bashExe
& $bashExe --version 2>&1 | Select-Object -First 1 | ForEach-Object { Log "bash: $_" }

$handleExe = $null
try {
    Invoke-WebRequest -UseBasicParsing -Uri 'https://download.sysinternals.com/files/Handle.zip' -OutFile "$Work\Handle.zip" -TimeoutSec 60
    Expand-Archive -Force "$Work\Handle.zip" "$Work\handle"
    $handleExe = "$Work\handle\handle64.exe"
} catch { Log "handle64 unavailable: $($_.Exception.Message)" }

function PipeHandles($label, [int]$targetPid) {
    if (-not $handleExe) { return }
    $lines = & $handleExe -accepteula -nobanner -a -p $targetPid 2>&1 | Select-String -Pattern 'NamedPipe'
    Log ("PIPES {0} pid={1} count={2}" -f $label, $targetPid, @($lines).Count)
    $lines | Select-Object -First 12 | ForEach-Object { Log "    $($_.Line.Trim())" }
}

# Long-lived stand-in for an application or helper: sleeps N seconds.
$sleeperDir = Join-Path $Work 'sleeper'
New-Item -ItemType Directory -Force -Path $sleeperDir | Out-Null
Set-Content -Path "$sleeperDir\go.mod" -Encoding ascii -Value @('module sleeper', '', 'go 1.23')
Set-Content -Path "$sleeperDir\main.go" -Encoding ascii -Value @(
    'package main',
    'import ("os"; "strconv"; "time")',
    'func main() { n := 60; if len(os.Args) > 1 { n, _ = strconv.Atoi(os.Args[1]) }; time.Sleep(time.Duration(n) * time.Second) }'
)
$sleeper = "$Work\sleeper.exe"
Push-Location $sleeperDir; & go build -o $sleeper . 2>&1 | ForEach-Object { Log "sleeper build: $_" }; Pop-Location
if (-not (Test-Path $sleeper)) { Log 'VERDICT FAIL sleeper build failed'; exit 1 }

# NSIS installers: plain, Exec-launch, nsExec helper.
$installers = @{}
if ($Nsis -and (Test-Path $Nsis)) {
    $nsi = Join-Path $Work 'myapp.nsi'
    $sleeperNsis = $sleeper
    Set-Content -Path $nsi -Encoding ascii -Value @(
        'Unicode true',
        'Name "MyApp"',
        'OutFile "${OUT}"',
        'InstallDir "C:\myapp-default"',
        'RequestExecutionLevel admin',
        'Section',
        '  SetOutPath $INSTDIR',
        ('  File /oname=myapp.exe "' + $sleeperNsis + '"'),
        ('  File /oname=helper.exe "' + $sleeperNsis + '"'),
        '  WriteUninstaller "$INSTDIR\uninstall.exe"',
        '  WriteRegStr HKLM "Software\Microsoft\Windows\CurrentVersion\Uninstall\MyApp40234" "DisplayName" "MyApp"',
        '!ifdef LAUNCH_EXEC',
        '  Exec ''"$INSTDIR\myapp.exe" 60''',
        '!endif',
        '!ifdef NSEXEC_HELPER',
        '  nsExec::Exec ''cmd.exe /c start "" /b "$INSTDIR\helper.exe" 60 >NUL 2>&1''',
        '  Pop $0',
        '!endif',
        'SectionEnd'
    )
    foreach ($kind in 'plain', 'exec', 'nsexec') {
        $out = Join-Path $Work "MyApp-$kind-setup.exe"
        $defs = @("/DOUT=$out")
        if ($kind -eq 'exec') { $defs += '/DLAUNCH_EXEC' }
        if ($kind -eq 'nsexec') { $defs += '/DNSEXEC_HELPER' }
        & $Nsis /V2 @defs $nsi 2>&1 | Select-Object -Last 3 | ForEach-Object { Log "makensis[$kind]: $_" }
        if (Test-Path $out) { $installers[$kind] = $out; Log "INSTALLER $kind $out" } else { Log "INSTALLER $kind build FAILED" }
    }
} else { Log 'NSIS not available: installer cases skipped' }

# --- mock runner API ------------------------------------------------------
$mockDir = Join-Path $Work 'mock'
New-Item -ItemType Directory -Force -Path $mockDir | Out-Null
Set-Content -Path "$mockDir\go.mod" -Encoding ascii -Value @('module mockapi', '', 'go 1.23')
Set-Content -Path "$mockDir\main.go" -Encoding ascii -Value @'
package main

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
)

func appendFile(path string, data []byte) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	f.Write(data)
}

func main() {
	var jobFile, traceFile, resultFile, addr string
	flag.StringVar(&jobFile, "job", "", "")
	flag.StringVar(&traceFile, "trace", "", "")
	flag.StringVar(&resultFile, "result", "", "")
	flag.StringVar(&addr, "addr", "127.0.0.1:18080", "")
	flag.Parse()
	var mu sync.Mutex
	served := false
	total := 0
	http.ListenAndServe(addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/health":
			w.Write([]byte("ok"))
		case r.Method == "POST" && r.URL.Path == "/api/v4/jobs/request":
			if served {
				w.WriteHeader(204)
				return
			}
			served = true
			data, _ := os.ReadFile(jobFile)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(201)
			w.Write(data)
		case r.Method == "PATCH" && strings.HasSuffix(r.URL.Path, "/trace"):
			appendFile(traceFile, body)
			total += len(body)
			w.Header().Set("Job-Status", "running")
			if total > 0 {
				w.Header().Set("Range", fmt.Sprintf("0-%d", total-1))
			}
			w.WriteHeader(202)
		case r.Method == "PUT" && strings.HasPrefix(r.URL.Path, "/api/v4/jobs/"):
			os.WriteFile(resultFile, body, 0o644)
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"id":4023401}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte("{}"))
		}
	}))
}
'@
$mockExe = "$Work\mockapi.exe"
Push-Location $mockDir; & go build -o $mockExe . 2>&1 | ForEach-Object { Log "mock build: $_" }; Pop-Location
if (-not (Test-Path $mockExe)) { Log 'VERDICT FAIL mock build failed'; exit 1 }

# --- cases ------------------------------------------------------------------
function ToUnix($p) { '/' + $p.Substring(0, 1).ToLowerInvariant() + $p.Substring(2).Replace('\', '/') }

# The reporter's job shape: taskkill by name, rm -rf the install dir, run an
# installer through a generated .bat via cmd //c, check the result.
function InstallerLines($installerWin, $installDirWin) {
    $installDirUnix = ToUnix $installDirWin
    return @(
        ('INSTALL_DIR="' + $installDirUnix + '"'),
        ('INSTALLER_WIN="' + $installerWin + '"'),
        'echo "=== Removing any previous installation at $INSTALL_DIR ==="',
        'cmd //c "taskkill /F /T /IM myapp.exe /IM javaw.exe /IM java.exe" || true',
        'rm -rf "$INSTALL_DIR" || echo "RM_FAILED $INSTALL_DIR"',
        'INSTALL_BAT="${TMPDIR:-/tmp}/smoke-install-$$.bat"',
        '{ printf ''@echo off\r\n''; printf ''"%s" /S /D=%s\r\n'' "$INSTALLER_WIN" "$(cygpath -w "$INSTALL_DIR")"; } > "$INSTALL_BAT"',
        'cmd //c "$(cygpath -w "$INSTALL_BAT")"',
        'rm -f "$INSTALL_BAT"',
        '[ -f "$INSTALL_DIR/myapp.exe" ] || { echo "Installer did not produce $INSTALL_DIR/myapp.exe"; exit 1; }',
        'echo "=== Installer produced $INSTALL_DIR/myapp.exe ==="'
    )
}

function CaseLines($case, $caseDir) {
    $installDir = Join-Path $caseDir 'install'
    $lines = @('echo "CASE_START case=' + $case + ' bash_pid=$$"')
    switch ($case) {
        'shape-trivial' {
            # Reporter's minimal shape; the .bat runs a short synchronous exe.
            $lines += @(
                'cmd //c "taskkill /F /T /IM myapp.exe /IM javaw.exe /IM java.exe" || true',
                'INSTALL_BAT="${TMPDIR:-/tmp}/smoke-install-$$.bat"',
                ('{ printf ''@echo off\r\n''; printf ''"%s" 1\r\n'' "' + $sleeper + '"; } > "$INSTALL_BAT"'),
                'cmd //c "$(cygpath -w "$INSTALL_BAT")"',
                'rm -f "$INSTALL_BAT"',
                'echo "=== trivial install step done ==="'
            )
        }
        'start-b-redirected' {
            # A detached process whose own output is redirected to NUL.
            $lines += @(
                ('cmd //c "start /b ' + $sleeper + ' 60 >NUL 2>&1"'),
                'echo "=== started detached process with output redirected to NUL ==="'
            )
        }
        'nsis-plain' { $lines += InstallerLines $installers['plain'] $installDir }
        'nsis-exec-launch' { $lines += InstallerLines $installers['exec'] $installDir }
        'nsis-helper-then-kill' {
            # Reporter's earlier variant: install, start the app, kill it by
            # name, then confirm no bash/cmd/powershell child is left.
            $lines += InstallerLines $installers['nsexec'] $installDir
            $lines += @(
                'echo "=== Starting installed MyApp ==="',
                'cmd //c "start /b $(cygpath -w "$INSTALL_DIR/myapp.exe") 60 >NUL 2>&1"',
                'sleep 3',
                'cmd //c "taskkill /F /T /IM myapp.exe /IM javaw.exe /IM java.exe" || true',
                'echo "=== remaining script-related processes (tasklist) ==="',
                'tasklist //FI "IMAGENAME eq myapp.exe" //NH',
                'echo "=== script done ==="'
            )
        }
    }
    $lines += 'echo "PARENT_EXITING"'
    return $lines
}

$infraNames = @('WmiPrvSE.exe', 'handle64.exe', 'handle.exe', 'tasklist.exe', 'conhost.exe', 'pwsh.exe', 'powershell.exe', 'svchost.exe', 'mockapi.exe', 'dllhost.exe', 'smartscreen.exe', 'MpCmdRun.exe', 'git.exe')

function NewProcesses($since, [int[]]$exclude) {
    Get-CimInstance Win32_Process | Where-Object {
        $_.CreationDate -gt $since -and ($exclude -notcontains [int]$_.ProcessId)
    } | Sort-Object CreationDate -Descending
}

function Diagnose($case, $variant, $since, $runner, $mock) {
    Log "DIAG case=$case variant=$variant runner_pid=$($runner.Id) still running at ${diagAt}s"
    PipeHandles 'runner' $runner.Id
    $all = Get-CimInstance Win32_Process
    $byPid = @{}; foreach ($p in $all) { $byPid[[int]$p.ProcessId] = $p }
    $script = @($all | Where-Object { @('bash.exe', 'cmd.exe', 'powershell.exe', 'sh.exe') -contains $_.Name -and $_.CreationDate -gt $since })
    Log ("SCRIPT_SHELLS_ALIVE count={0} {1}" -f $script.Count, (($script | ForEach-Object { "$($_.Name):$($_.ProcessId)" }) -join ','))
    $new = @(NewProcesses $since @($runner.Id, $mock.Id, $PID))
    foreach ($p in $new) {
        $parent = $byPid[[int]$p.ParentProcessId]
        $parentAlive = ($null -ne $parent -and $parent.CreationDate -le $p.CreationDate)
        Log ("NEWPROC pid={0} name={1} ppid={2} parent_alive={3} parent_name={4} in_any_job={5} created={6:HH:mm:ss.fff} cmd={7}" -f $p.ProcessId, $p.Name, $p.ParentProcessId, $parentAlive, ($(if ($parentAlive) { $parent.Name } else { '-' })), [JobProbe]::InAnyJob([int]$p.ProcessId), $p.CreationDate, $p.CommandLine)
        if ($infraNames -notcontains $p.Name) { PipeHandles "newproc:$($p.Name)" ([int]$p.ProcessId) }
    }
    Log ("BASELINE in_any_job mock={0} runner={1}" -f [JobProbe]::InAnyJob($mock.Id), [JobProbe]::InAnyJob($runner.Id))
    foreach ($p in $new) {
        if ($infraNames -contains $p.Name) { continue }
        if (-not (Get-Process -Id $p.ProcessId -ErrorAction SilentlyContinue)) { continue }
        Log "KILL_PROBE pid=$($p.ProcessId) name=$($p.Name)"
        Stop-Process -Id $p.ProcessId -Force -ErrorAction SilentlyContinue
        $deadline = (Get-Date).AddSeconds(6)
        while ((Get-Date) -lt $deadline -and -not $runner.HasExited) {
            # The runner exits once the job finishes (run-single --max-builds 1).
            Start-Sleep -Milliseconds 200
        }
        if ($runner.HasExited) {
            Log "UNBLOCKED_BY pid=$($p.ProcessId) name=$($p.Name) case=$case variant=$variant"
            return "$($p.Name)"
        }
    }
    Log "NOT_UNBLOCKED case=$case variant=$variant: killing every new non-infrastructure process did not end the step"
    return 'none'
}

$results = @()
$index = 0
function RunCase($variant, $exe, $case) {
    $script:index++
    $caseDir = Join-Path $Work "case-$variant-$case"
    New-Item -ItemType Directory -Force -Path $caseDir | Out-Null
    $lines = CaseLines $case $caseDir
    $job = @{
        id = 4023400 + $script:index; token = "mock-job-$($script:index)"; allow_git_fetch = $false
        job_info = @{ name = "holder-$variant-$case"; stage = 'test'; project_id = 1; project_name = 'mock/holder' }
        git_info = @{ repo_url = ''; ref = 'main'; sha = '0' * 40; before_sha = '0' * 40; ref_type = 'branch'; refspecs = @() }
        runner_info = @{ timeout = 600 }
        variables = @(
            @{ key = 'FF_USE_WINDOWS_JOB_OBJECT'; value = 'true'; public = $true; masked = $false },
            @{ key = 'GIT_STRATEGY'; value = 'none'; public = $true; masked = $false }
        )
        steps = @(@{ name = 'script'; script = @($lines); timeout = 600; when = 'on_success'; allow_failure = $false })
        image = @{ name = '' }; services = @(); artifacts = @(); cache = @(); dependencies = @(); hooks = @(); features = @{}
    }
    $jobFile = "$caseDir\job.json"; $traceFile = "$caseDir\trace.log"; $resultFile = "$caseDir\result.json"
    $job | ConvertTo-Json -Depth 12 | Set-Content -Path $jobFile -Encoding ascii
    $port = 18100 + $script:index
    $mock = Start-Process -FilePath $mockExe -ArgumentList "-addr 127.0.0.1:$port -job `"$jobFile`" -trace `"$traceFile`" -result `"$resultFile`"" -NoNewWindow -PassThru
    $null = $mock.Handle
    Start-Sleep -Milliseconds 500
    $env:PATH = "$bashDir;C:\Program Files\Git\usr\bin;$env:PATH"
    $env:FF_USE_WINDOWS_JOB_OBJECT = 'true'
    $buildsRel = "case-builds/$variant-$case"
    $runnerArgs = "run-single --url http://127.0.0.1:$port --token mock-runner-$($script:index) --executor shell --shell bash --builds-dir `"$buildsRel`" --cache-dir `"$buildsRel-cache`" --max-builds 1 --wait-timeout 10"
    Log "CASE variant=$variant case=$case port=$port"
    $since = Get-Date
    $sw = [Diagnostics.Stopwatch]::StartNew()
    $runner = Start-Process -FilePath $exe -ArgumentList $runnerArgs -WorkingDirectory $Work -RedirectStandardOutput "$caseDir\runner.out.log" -RedirectStandardError "$caseDir\runner.err.log" -NoNewWindow -PassThru
    $null = $runner.Handle
    $holder = '-'; $watchdog = $false; $diagDone = $false
    while (-not $runner.HasExited) {
        if (-not $diagDone -and $sw.Elapsed.TotalSeconds -ge $diagAt) {
            $diagDone = $true
            $holder = Diagnose $case $variant $since $runner $mock
        }
        if ($sw.Elapsed.TotalSeconds -ge $watchdogAt) {
            $watchdog = $true
            Log "WATCHDOG case=$case variant=$variant"
            & taskkill.exe /PID $runner.Id /T /F 2>&1 | Out-Null
            break
        }
        Start-Sleep -Milliseconds 250
    }
    $runner.WaitForExit(); $sw.Stop()
    $hung = $diagDone
    # Clean up anything the case left, then try the install dir: Windows
    # refuses to delete files a live process has open or is running from.
    $left = @(NewProcesses $since @($mock.Id, $PID) | Where-Object { $infraNames -notcontains $_.Name })
    Log ("LEFTOVER_PROCESSES count={0} {1}" -f $left.Count, (($left | ForEach-Object { "$($_.Name):$($_.ProcessId)" }) -join ','))
    $installDir = Join-Path $caseDir 'install'
    if ($left.Count -gt 0 -and (Test-Path $installDir)) {
        try { Remove-Item -Recurse -Force $installDir -ErrorAction Stop; Log 'DELETE_WHILE_RUNNING install dir removed' }
        catch { Log "DELETE_WHILE_RUNNING failed (expected on Windows): $($_.Exception.Message)" }
    }
    $left | ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }
    if (-not $mock.HasExited) { Stop-Process -Id $mock.Id -Force -ErrorAction SilentlyContinue }
    $trace = if (Test-Path $traceFile) { Get-Content $traceFile -Raw } else { '' }
    ($trace -split "`n") | Where-Object { $_ -match 'CASE_START|===|RM_FAILED|PARENT_EXITING|INFO:|SUCCESS|ERROR|WARNING|Job succeeded|Job failed' } | Select-Object -First 25 | ForEach-Object { Log "  trace: $($_.Trim())" }
    $state = ''; $exitCode = ''
    if (Test-Path $resultFile) { try { $r = Get-Content $resultFile -Raw | ConvertFrom-Json; $state = $r.state; $exitCode = $r.exit_code } catch {} }
    $res = [pscustomobject]@{ variant = $variant; case = $case; seconds = [Math]::Round($sw.Elapsed.TotalSeconds, 1); hung_at_diag = $hung; unblocked_by = $holder; watchdog = $watchdog; state = $state; exit_code = $exitCode; leftover = $left.Count }
    Log ("RESULT variant={0} case={1} seconds={2} hung_at_{3}s={4} unblocked_by={5} watchdog={6} state={7} exit_code={8} leftover={9}" -f $res.variant, $res.case, $res.seconds, $diagAt, $res.hung_at_diag, $res.unblocked_by, $res.watchdog, $res.state, $res.exit_code, $res.leftover)
    return $res
}

$preCases = @('shape-trivial', 'start-b-redirected')
if ($installers.Count -eq 3) { $preCases += @('nsis-plain', 'nsis-exec-launch', 'nsis-helper-then-kill') }
foreach ($c in $preCases) { $results += RunCase 'pre' $PreExe $c }
if ($PostExe) {
    $postCases = @('start-b-redirected')
    if ($installers.Count -eq 3) { $postCases += 'nsis-helper-then-kill' }
    foreach ($c in $postCases) { $results += RunCase 'post' $PostExe $c }
}
Log 'SUMMARY'
$results | Format-Table -AutoSize | Out-String -Width 200 | ForEach-Object { Write-Host $_ }
