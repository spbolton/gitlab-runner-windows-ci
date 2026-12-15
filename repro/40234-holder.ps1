# gitlab-runner #40234: who holds the job's output pipe when step_script
# hangs on the Windows shell executor with Git Bash?
#
# Mirrors the reporter's setup as closely as we can without their installer:
#  - gitlab-runner.exe and config.toml in C:\gitlab-runner, config copied from
#    the issue (concurrent = 3, builds_dir "/c/gitlab-runner/builds",
#    shell "bash", FF_USE_WINDOWS_JOB_OBJECT = true,
#    FF_USE_WINDOWS_LEGACY_PROCESS_STRATEGY = false, FF_GIT_URLS_WITHOUT_TOKENS)
#    pointing at a local mock of the runner API;
#  - started by a Windows scheduled task whose action is the reporter's exact
#    command: pwsh.exe -ExecutionPolicy Bypass -NoProfile -WindowStyle Hidden
#    -Command "Set-Location ...; & '...gitlab-runner.exe' run --config ...";
#  - each job does a real git fetch, runs before_script.sh, then the
#    reporter's .gitlab-ci.yml script verbatim against a stand-in NSIS
#    installer named MyApp-26.0.0-PREVIEW.exe in windows-installer/.
#
# A case counts as hung when no final job update arrives $diagAfter seconds
# after the script's last line. The harness then records every process
# created since the case started (parent, parent alive, job membership,
# command line, pipe handles), whether bash/cmd/powershell are still running,
# and kills the new processes one at a time, newest first, until the job
# completes. UNBLOCKED_BY names the holder; NOT_UNBLOCKED would point at the
# runner itself.
param(
    [Parameter(Mandatory)] [string] $PreExe,
    [Parameter(Mandatory)] [string] $PostExe,
    [Parameter(Mandatory)] [string] $Work,
    [Parameter(Mandatory)] [string] $Nsis,
    # Job-membership follow-up: fewer cases, pre only, probes at each level.
    [switch] $JobProbe,
    # Installer-free cases, repeated, on pre, post and post without
    # JOB_OBJECT_LIMIT_BREAKAWAY_OK (-NoBreakExe).
    [switch] $Generic,
    [string] $NoBreakExe,
    [int] $Repeat = 5,
    # Built-in-commands-only reproduction (ping), pre and post.
    [switch] $Ping,
    # The same with the PowerShell (pwsh) shell, including the #3121 case
    # (Start-Process -NoNewWindow ping), on pre, post and post without
    # JOB_OBJECT_LIMIT_BREAKAWAY_OK when -NoBreakExe is given.
    [switch] $PwshPing,
    # builds_dir check for the bash shell: main with builds_dir unset,
    # Windows-style and msys-style, and -OldExe (a release before !5958)
    # with builds_dir unset.
    [switch] $BuildsDirCheck,
    [string] $OldExe
)
$shellName = if ($PwshPing) { 'pwsh' } else { 'bash' }
$buildsDir = if ($PwshPing) { 'C:/gitlab-runner/builds' } else { '/c/gitlab-runner/builds' }
$probeCmd = if ($PwshPing) { '& C:\holder-probe\probe.exe' } else { '/c/holder-probe/probe.exe' }
$ErrorActionPreference = 'Continue'
$diagAfter = 20
$port = 18234
$runnerDir = 'C:\gitlab-runner'
$taskName = 'gitlab-runner-40234'
$installDirWin = 'C:\Program Files\MyApp 26'
function Log($m) { Write-Host ('[{0}] {1}' -f (Get-Date -Format 'HH:mm:ss.fff'), $m) }
New-Item -ItemType Directory -Force -Path $Work, $runnerDir | Out-Null
$state = Join-Path $Work 'mock-state'
New-Item -ItemType Directory -Force -Path $state | Out-Null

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
        if (h == IntPtr.Zero) return "unknown";
        try {
            bool r;
            if (!IsProcessInJob(h, IntPtr.Zero, out r)) return "unknown";
            return r ? "yes" : "no";
        } finally { CloseHandle(h); }
    }
}
'@

# --- tools --------------------------------------------------------------
$gitBin = 'C:\Program Files\Git\bin'
# The reporter's runner resolves "bash" from PATH to Git Bash (the script
# uses cygpath). Make sure the scheduled task sees the same.
$machinePath = [Environment]::GetEnvironmentVariable('Path', 'Machine')
if (-not $machinePath.StartsWith($gitBin)) {
    [Environment]::SetEnvironmentVariable('Path', "$gitBin;$machinePath", 'Machine')
}
Log "machine PATH starts: $(([Environment]::GetEnvironmentVariable('Path', 'Machine')).Substring(0, 80))"

$handleExe = $null
try {
    Invoke-WebRequest -UseBasicParsing -Uri 'https://download.sysinternals.com/files/Handle.zip' -OutFile "$Work\Handle.zip" -TimeoutSec 60
    Expand-Archive -Force "$Work\Handle.zip" "$Work\handle"
    $handleExe = "$Work\handle\handle64.exe"
} catch { Log "handle64 unavailable: $($_.Exception.Message)" }

function PipeHandles([string] $label, [int] $targetPid) {
    if (-not $handleExe) { return }
    $lines = @(& $handleExe -accepteula -nobanner -a -p $targetPid 2>&1 | Select-String -Pattern 'NamedPipe')
    Log ('PIPES {0} pid={1} count={2}' -f $label, $targetPid, $lines.Count)
    $lines | Select-Object -First 12 | ForEach-Object { Log "    $($_.Line.Trim())" }
}

function JobHandles([string] $label, [int] $targetPid) {
    if (-not $handleExe) { return }
    $lines = @(& $handleExe -accepteula -nobanner -a -p $targetPid 2>&1 | Select-String -Pattern ': Job ')
    Log ('JOBHANDLES {0} pid={1} count={2}' -f $label, $targetPid, $lines.Count)
    $lines | Select-Object -First 6 | ForEach-Object { Log "    $($_.Line.Trim())" }
}

function GoBuild([string] $name, [string] $source, [string] $out) {
    $dir = Join-Path $Work "src-$name"
    New-Item -ItemType Directory -Force -Path $dir | Out-Null
    Set-Content -Path "$dir\go.mod" -Encoding ascii -Value @("module $name", '', 'go 1.23')
    Set-Content -Path "$dir\main.go" -Encoding ascii -Value $source
    Push-Location $dir
    & go build -o $out . 2>&1 | ForEach-Object { Log "build $name : $_" }
    Pop-Location
    if (-not (Test-Path $out)) { throw "build $name failed" }
}

# Stand-in application. As myapp.exe it starts javaw.exe from its own
# directory (like a launch4j launcher starting the JVM) and waits for it;
# under any other name it just sleeps. Args: seconds.
GoBuild 'app' @'
package main

// Stand-in application and job-membership probe.
//
// On start it records its ancestor chain up to gitlab-runner.exe and, for
// each process, whether it is in any job object and whether it is in one of
// the runner's own job objects (found by duplicating the runner's job
// handles). As probe.exe it only does that. As myapp.exe it then starts
// javaw.exe from its own directory and waits for it (like a launch4j
// launcher); under any other name it sleeps for the given seconds.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var (
	k32             = syscall.NewLazyDLL("kernel32.dll")
	pIsProcessInJob = k32.NewProc("IsProcessInJob")
	pQueryJob       = k32.NewProc("QueryInformationJobObject")
)

type procInfo struct {
	pid, ppid uint32
	name      string
}

func snapshot() map[uint32]procInfo {
	m := map[uint32]procInfo{}
	h, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return m
	}
	defer syscall.CloseHandle(h)
	var e syscall.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = syscall.Process32First(h, &e); err == nil; err = syscall.Process32Next(h, &e) {
		m[e.ProcessID] = procInfo{e.ProcessID, e.ParentProcessID, syscall.UTF16ToString(e.ExeFile[:])}
	}
	return m
}

func inJob(proc, job syscall.Handle) string {
	var r int32
	ok, _, _ := pIsProcessInJob.Call(uintptr(proc), uintptr(job), uintptr(unsafe.Pointer(&r)))
	if ok == 0 {
		return "?"
	}
	if r != 0 {
		return "yes"
	}
	return "no"
}

// runnerJobs duplicates every job-object handle the runner holds.
func runnerJobs(procs map[uint32]procInfo) (uint32, []syscall.Handle) {
	var rpid uint32
	for _, p := range procs {
		if strings.EqualFold(p.name, "gitlab-runner.exe") {
			rpid = p.pid
		}
	}
	if rpid == 0 {
		return 0, nil
	}
	rp, err := syscall.OpenProcess(0x40 /* PROCESS_DUP_HANDLE */, false, rpid)
	if err != nil {
		return rpid, nil
	}
	defer syscall.CloseHandle(rp)
	self, _ := syscall.GetCurrentProcess()
	var jobs []syscall.Handle
	var buf [64]byte
	dups := 0
	for v := uintptr(4); v < 0x10000; v += 4 {
		var d syscall.Handle
		if syscall.DuplicateHandle(rp, syscall.Handle(v), self, &d, 0x4 /* JOB_OBJECT_QUERY */, false, 0) != nil {
			continue
		}
		dups++
		ok, _, _ := pQueryJob.Call(uintptr(d), 1 /* basic accounting */, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0)
		if ok != 0 {
			jobs = append(jobs, d)
		} else {
			syscall.CloseHandle(d)
		}
	}
	dupCount = dups
	return rpid, jobs
}

var dupCount int

func report(label string, toStdout bool) {
	procs := snapshot()
	rpid, jobs := runnerJobs(procs)
	var b strings.Builder
	fmt.Fprintf(&b, "PROBE %s label=%s runner=%d runner_dup_ok=%d runner_jobs=%d chain:", time.Now().Format("15:04:05.000"), label, rpid, dupCount, len(jobs))
	pid := uint32(os.Getpid())
	for i := 0; i < 10 && pid != 0; i++ {
		p, ok := procs[pid]
		if !ok {
			fmt.Fprintf(&b, " [pid %d gone]", pid)
			break
		}
		anyJob, runnerJob := "?", "?"
		if h, err := syscall.OpenProcess(0x1000, false, pid); err == nil {
			anyJob = inJob(h, 0)
			if len(jobs) > 0 {
				runnerJob = "no"
				for _, j := range jobs {
					if inJob(h, j) == "yes" {
						runnerJob = "yes"
					}
				}
			}
			syscall.CloseHandle(h)
		}
		fmt.Fprintf(&b, " [%s:%d any_job=%s runner_job=%s]", p.name, pid, anyJob, runnerJob)
		if pid == rpid {
			break
		}
		pid = p.ppid
	}
	line := b.String()
	if toStdout {
		fmt.Println(line)
	}
	if f, err := os.OpenFile(`C:\holder-probe\probe.log`, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		f.WriteString(line + "\n")
		f.Close()
	}
}

func main() {
	self, _ := os.Executable()
	base := strings.ToLower(filepath.Base(self))
	if base == "probe.exe" {
		label := "probe"
		if len(os.Args) > 1 {
			label = os.Args[1]
		}
		report(label, true)
		return
	}
	report(base, false)
	n := 60
	if len(os.Args) > 1 {
		n, _ = strconv.Atoi(os.Args[1])
	}
	if base == "myapp.exe" {
		c := exec.Command(filepath.Join(filepath.Dir(self), "javaw.exe"), strconv.Itoa(n))
		c.Stdout, c.Stderr = os.Stdout, os.Stderr
		if c.Start() == nil {
			c.Wait()
			return
		}
	}
	time.Sleep(time.Duration(n) * time.Second)
}
'@ "$Work\app.exe"

# NSIS installers: plain; Exec of the app at the end; nsExec starting a
# helper. Installs to C:\Program Files\MyApp 26 like the reporter's job.
$probeDir = 'C:\holder-probe'
New-Item -ItemType Directory -Force -Path $probeDir | Out-Null
Copy-Item -Force "$Work\app.exe" "$probeDir\probe.exe"
Copy-Item -Force "$Work\app.exe" "$probeDir\holder.exe"
$nsi = Join-Path $Work 'myapp.nsi'
Set-Content -Path $nsi -Encoding ascii -Value (@'
Unicode true
Name "MyApp"
OutFile "${OUT}"
InstallDir "$PROGRAMFILES64\MyApp 26"
RequestExecutionLevel admin
Section
  SetOutPath $INSTDIR
  File /oname=myapp.exe "@APP@"
  File /oname=javaw.exe "@APP@"
  File /oname=helper.exe "@APP@"
  File /oname=probe.exe "@APP@"
  ExecWait '"$INSTDIR\probe.exe" inside-installer'
  WriteUninstaller "$INSTDIR\uninstall.exe"
  WriteRegStr HKLM "Software\Microsoft\Windows\CurrentVersion\Uninstall\MyApp40234" "DisplayName" "MyApp"
!ifdef LAUNCH_EXEC
  Exec '"$INSTDIR\myapp.exe" 60'
!endif
!ifdef NSEXEC_HELPER
  nsExec::Exec 'cmd.exe /c start "" /b "$INSTDIR\helper.exe" 60 >NUL 2>&1'
  Pop $0
!endif
SectionEnd
Section "Uninstall"
  Delete "$INSTDIR\myapp.exe"
  Delete "$INSTDIR\javaw.exe"
  Delete "$INSTDIR\helper.exe"
  Delete "$INSTDIR\probe.exe"
  Delete "$INSTDIR\uninstall.exe"
  RMDir "$INSTDIR"
  DeleteRegKey HKLM "Software\Microsoft\Windows\CurrentVersion\Uninstall\MyApp40234"
SectionEnd
'@).Replace('@APP@', "$Work\app.exe")
$installers = @{}
foreach ($kind in 'plain', 'exec', 'nsexec') {
    $out = Join-Path $Work "MyApp-$kind-setup.exe"
    $defs = @("/DOUT=$out")
    if ($kind -eq 'exec') { $defs += '/DLAUNCH_EXEC' }
    if ($kind -eq 'nsexec') { $defs += '/DNSEXEC_HELPER' }
    & $Nsis /V2 @defs $nsi 2>&1 | Select-Object -Last 3 | ForEach-Object { Log "makensis $kind : $_" }
    if (-not (Test-Path $out)) { throw "installer $kind failed" }
    $installers[$kind] = $out
    Log "INSTALLER $kind $out"
}

# Mock runner API: serves released jobs in id order, one per request, and
# records traces and job updates per job id.
GoBuild 'mock' @'
package main

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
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

var idRe = regexp.MustCompile(`/api/v4/jobs/(\d+)`)

func main() {
	var dir, addr string
	flag.StringVar(&dir, "dir", "", "")
	flag.StringVar(&addr, "addr", "127.0.0.1:18234", "")
	flag.Parse()
	var mu sync.Mutex
	served := map[string]bool{}
	sizes := map[string]int{}
	http.ListenAndServe(addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/v4/jobs/request":
			files, _ := filepath.Glob(filepath.Join(dir, "release-*.json"))
			sort.Strings(files)
			for _, f := range files {
				if served[f] {
					continue
				}
				served[f] = true
				data, _ := os.ReadFile(f)
				appendFile(filepath.Join(dir, "served.log"), []byte(f+"\n"))
				w.WriteHeader(201)
				w.Write(data)
				return
			}
			w.WriteHeader(204)
		case r.Method == "PATCH" && strings.HasSuffix(r.URL.Path, "/trace"):
			id := idRe.FindStringSubmatch(r.URL.Path)[1]
			appendFile(filepath.Join(dir, id+".trace"), body)
			sizes[id] += len(body)
			w.Header().Set("Job-Status", "running")
			w.Header().Set("Range", fmt.Sprintf("0-%d", sizes[id]-1))
			w.WriteHeader(202)
		case r.Method == "PUT" && idRe.MatchString(r.URL.Path):
			id := idRe.FindStringSubmatch(r.URL.Path)[1]
			appendFile(filepath.Join(dir, id+".put.log"), append(body, '\n'))
			s := string(body)
			if strings.Contains(s, `"state":"success"`) || strings.Contains(s, `"state":"failed"`) {
				os.WriteFile(filepath.Join(dir, id+".final"), body, 0o644)
			}
			w.Write([]byte(`{"id":` + id + `}`))
		default:
			w.Write([]byte("{}"))
		}
	}))
}
'@ "$Work\mockapi.exe"

$mock = Start-Process -FilePath "$Work\mockapi.exe" -ArgumentList "-dir `"$state`" -addr 127.0.0.1:$port" -NoNewWindow -PassThru
$null = $mock.Handle
Log "mock pid=$($mock.Id)"

# --- runner via scheduled task, as the reporter runs it -------------------
$buildsLine = "  builds_dir = `"$buildsDir`""
function WriteConfig {
Set-Content -Path "$runnerDir\config.toml" -Encoding ascii -Value @"
concurrent = 3
check_interval = 0
shutdown_timeout = 0
listen_address = "127.0.0.1:9252"

[session_server]
  session_timeout = 1800

[[runners]]
  name = "windows-runner-01"
  url = "http://127.0.0.1:$port"
  id = 6
  token = "glrt-mock-40234"
  executor = "shell"
$buildsLine
  shell = "$shellName"
  environment = [
    "FF_GIT_URLS_WITHOUT_TOKENS=1",
  ]
  [runners.feature_flags]
    FF_USE_WINDOWS_JOB_OBJECT = true
    FF_USE_WINDOWS_LEGACY_PROCESS_STRATEGY = false
"@
}
WriteConfig
$pwshExe = (Get-Command pwsh.exe).Source
$taskArgs = "-ExecutionPolicy Bypass -NoProfile -WindowStyle Hidden -Command `"Set-Location -Path '$runnerDir'; & '$runnerDir\gitlab-runner.exe' run --config '$runnerDir\config.toml'`""
Log "TASK action: $pwshExe $taskArgs"
$action = New-ScheduledTaskAction -Execute $pwshExe -Argument $taskArgs
$principal = New-ScheduledTaskPrincipal -UserId "$env:USERDOMAIN\$env:USERNAME" -LogonType S4U -RunLevel Highest
$settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit (New-TimeSpan -Hours 2) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
Register-ScheduledTask -TaskName $taskName -Action $action -Principal $principal -Settings $settings -Force | Out-Null

function RunnerProc { Get-CimInstance Win32_Process -Filter "Name='gitlab-runner.exe'" | Select-Object -First 1 }
function TaskHostProc { Get-CimInstance Win32_Process -Filter "Name='pwsh.exe'" | Where-Object { $_.CommandLine -like '*gitlab-runner.exe*run --config*' } | Select-Object -First 1 }

function StopRunner {
    Stop-ScheduledTask -TaskName $taskName -ErrorAction SilentlyContinue
    Get-Process gitlab-runner -ErrorAction SilentlyContinue | ForEach-Object { & taskkill.exe /PID $_.Id /T /F 2>&1 | Out-Null }
    $th = TaskHostProc
    if ($th) { Stop-Process -Id $th.ProcessId -Force -ErrorAction SilentlyContinue }
    Start-Sleep -Seconds 2
}

function StartRunner([string] $exe, [string] $variant) {
    StopRunner
    Copy-Item -Force $exe "$runnerDir\gitlab-runner.exe"
    Start-ScheduledTask -TaskName $taskName
    $deadline = (Get-Date).AddSeconds(30)
    while ((Get-Date) -lt $deadline -and -not (RunnerProc)) { Start-Sleep -Milliseconds 500 }
    $rp = RunnerProc; $th = TaskHostProc
    if (-not $rp) {
        Log "RUNNER_START_FAILED variant=$variant task=$((Get-ScheduledTaskInfo -TaskName $taskName).LastTaskResult)"
        # Show why, by running the same command in the foreground briefly.
        $p = Start-Process -FilePath "$runnerDir\gitlab-runner.exe" -ArgumentList "run --config `"$runnerDir\config.toml`"" -WorkingDirectory $runnerDir -RedirectStandardOutput "$Work\runner-fg.out" -RedirectStandardError "$Work\runner-fg.err" -NoNewWindow -PassThru
        Start-Sleep -Seconds 8; Stop-Process -Id $p.Id -Force -ErrorAction SilentlyContinue
        Get-Content "$Work\runner-fg.out", "$Work\runner-fg.err" -ErrorAction SilentlyContinue | Select-Object -Last 20 | ForEach-Object { Log "  fg: $_" }
        return $false
    }
    Log ('RUNNER variant={0} runner_pid={1} parent_pid={2} task_host_pid={3} session={4} in_any_job={5}' -f $variant, $rp.ProcessId, $rp.ParentProcessId, $th.ProcessId, $rp.SessionId, [JobProbe]::InAnyJob([int]$rp.ProcessId))
    PipeHandles 'runner-idle' ([int]$rp.ProcessId)
    JobHandles 'runner-idle' ([int]$rp.ProcessId)
    return $true
}

# --- job scripts ------------------------------------------------------------
# Setup only: put the installer and before_script.sh where the reporter's job
# finds them (their job gets the installer from an earlier job's artifacts).
$setupTemplate = @'
mkdir -p windows-installer "$SCRIPTS_DIR"; cp "$(cygpath -u '@INSTALLER@')" windows-installer/MyApp-26.0.0-PREVIEW.exe; printf '#!/bin/bash\necho "before_script: bash=$BASH $(uname -sr)"\n' > "$SCRIPTS_DIR/before_script.sh"; chmod +x "$SCRIPTS_DIR/before_script.sh"
'@

# The reporter's .gitlab-ci.yml script, verbatim.
$reporterScript = @'
MAJOR_VERSION="${CURRENT_VERSION%%.*}"
INSTALL_DIR="/c/Program Files/MyApp ${MAJOR_VERSION}"
EXE="$(find windows-installer -maxdepth 1 -iname 'MyApp-*.exe' -type f)"

echo "=== Removing any previous installation at $INSTALL_DIR ==="
cmd //c "taskkill /F /T /IM myapp.exe /IM javaw.exe /IM java.exe" || true
sleep 2
rm -rf "$INSTALL_DIR"

# Install via a generated .bat so cmd //c only ever sees one simple argument
# (the .bat's own path) - avoids MSYS2/git-bash mangling backslashes in an
# inline multi-quote cmd.exe command line.
echo "=== Silent-installing $EXE ==="
WIN_EXE="$(cygpath -w "$EXE")"
INSTALL_BAT="${TMPDIR:-/tmp}/smoke-install-$$.bat"
{ printf '@echo off\r\n'; printf '"%s" /S\r\n' "$WIN_EXE"; } > "$INSTALL_BAT"
cmd //c "$(cygpath -w "$INSTALL_BAT")"
rm -f "$INSTALL_BAT"

[ -f "$INSTALL_DIR/myapp.exe" ] || { echo "Installer did not produce $INSTALL_DIR/myapp.exe"; exit 1; }

echo "=== Installer produced $INSTALL_DIR/myapp.exe ==="
'@

# The reporter's earlier variant: start the installed app, wait 15s, verify
# it runs, kill it by name. Two ways to start it, as they tried.
$launchCmdStart = @'
echo "=== Starting installed MyApp ==="
cmd //c start "" "$(cygpath -w "$INSTALL_DIR/myapp.exe")" 60
sleep 15
tasklist //FI "IMAGENAME eq myapp.exe" | grep -qi myapp.exe && echo "=== MyApp started successfully from the installed path ==="
cmd //c "taskkill /F /T /IM myapp.exe /IM javaw.exe /IM java.exe" || true
cmd //c "taskkill /F /T /IM myapp.exe /IM javaw.exe /IM java.exe" || true
'@
$launchStartProcess = @'
echo "=== Starting installed MyApp ==="
powershell.exe -NoProfile -Command "Start-Process -FilePath '$(cygpath -w "$INSTALL_DIR/myapp.exe")' -ArgumentList 60"
sleep 15
tasklist //FI "IMAGENAME eq myapp.exe" | grep -qi myapp.exe && echo "=== MyApp started successfully from the installed path ==="
cmd //c "taskkill /F /T /IM myapp.exe /IM javaw.exe /IM java.exe" || true
cmd //c "taskkill /F /T /IM myapp.exe /IM javaw.exe /IM java.exe" || true
'@

$probeItems = @(
    '/c/holder-probe/probe.exe bash-script-start',
    'cmd //c "C:\holder-probe\probe.exe via-cmd"'
)
$cases = @(
    @{ name = 'minimal-plain'; installer = 'plain'; extra = $null },
    @{ name = 'minimal-nsis-exec'; installer = 'exec'; extra = $null },
    @{ name = 'minimal-nsis-nsexec-helper'; installer = 'nsexec'; extra = $null },
    @{ name = 'earlier-cmd-start'; installer = 'plain'; extra = $launchCmdStart },
    @{ name = 'earlier-start-process'; installer = 'plain'; extra = $launchStartProcess },
    @{ name = 'earlier-cmd-start-nsexec-helper'; installer = 'nsexec'; extra = $launchCmdStart }
)

$holderWin = 'C:\holder-probe\holder.exe'
$genericCases = @(
    @{ name = 'g-control-native-sync'; lines = @('cmd //c "C:\holder-probe\holder.exe 1"') },
    @{ name = 'g-cmd-start'; lines = @('cmd //c start "" "C:\holder-probe\holder.exe" 60') },
    @{ name = 'g-cmd-start-b-nul'; lines = @('cmd //c "start /b C:\holder-probe\holder.exe 60 >NUL 2>&1"') },
    @{ name = 'g-bash-bg-native-devnull'; lines = @('/c/holder-probe/holder.exe 60 >/dev/null 2>&1 &') },
    @{ name = 'g-start-process'; lines = @('powershell.exe -NoProfile -Command "Start-Process -FilePath C:\holder-probe\holder.exe -ArgumentList 60"') },
    @{ name = 'g-msys-sleep-bg'; lines = @('sleep 60 &') }
)

$pwshPingCases = @(
    # #3121: the original report, a PowerShell job leaving ping running.
    @{ name = 'w-start-process-nonewwindow'; lines = @('Start-Process -NoNewWindow -FilePath ping.exe -ArgumentList "-n 60 127.0.0.1"', 'echo done') },
    @{ name = 'w-cmd-start-b-nul'; lines = @('cmd /c "start /b ping -n 60 127.0.0.1 >NUL 2>&1"', 'echo done') },
    # A PowerShell job that calls Git for Windows bash.exe (msys2-runtime),
    # which then starts a native program.
    @{ name = 'w-gitbash-cmd-start-b'; lines = @('& "C:\Program Files\Git\bin\bash.exe" -c ''cmd //c "start /b ping -n 60 127.0.0.1 >NUL 2>&1"''', 'echo done') },
    # Control: a new window gets no inherited output handles.
    @{ name = 'w-start-process-window'; lines = @('Start-Process -FilePath ping.exe -ArgumentList "-n 60 127.0.0.1"', 'echo done') }
)
$pingCases = @(
    @{ name = 'p-start-b-ping-nul'; lines = @('cmd //c "start /b ping -n 60 127.0.0.1 >NUL 2>&1"', 'echo done') },
    @{ name = 'p-start-ping'; lines = @('cmd //c start "" ping -n 60 127.0.0.1', 'echo done') },
    # Failing script: the warning must still appear and the job fail with 3.
    @{ name = 'p-start-b-ping-exit3'; lines = @('cmd //c "start /b ping -n 60 127.0.0.1 >NUL 2>&1"', 'echo done'); tail = @('exit 3') }
)

$infraNames = @('WmiPrvSE.exe', 'handle64.exe', 'handle.exe', 'conhost.exe', 'svchost.exe', 'mockapi.exe', 'dllhost.exe', 'smartscreen.exe', 'MpCmdRun.exe', 'gitlab-runner.exe', 'taskhostw.exe', 'sppsvc.exe', 'TiWorker.exe', 'TrustedInstaller.exe', 'WerFault.exe', 'msiexec.exe', 'Runner.Worker.exe', 'Runner.Listener.exe', 'node.exe', 'firefox.exe', 'crashhelper.exe', 'default-browser-agent.exe', 'MoUsoCoreWorker.exe', 'msedge.exe', 'CompatTelRunner.exe', 'WmiApSrv.exe', 'SearchProtocolHost.exe', 'SearchFilterHost.exe', 'backgroundTaskHost.exe', 'RuntimeBroker.exe')

function Candidates($since) {
    $th = TaskHostProc
    $exclude = @($PID, $mock.Id)
    if ($th) { $exclude += [int]$th.ProcessId }
    $me = Get-CimInstance Win32_Process -Filter "ProcessId=$PID"
    if ($me) { $exclude += [int]$me.ParentProcessId }
    Get-CimInstance Win32_Process | Where-Object {
        $_.CreationDate -gt $since -and ($exclude -notcontains [int]$_.ProcessId) -and ($infraNames -notcontains $_.Name)
    } | Sort-Object CreationDate -Descending
}

function Diagnose([string] $case, [string] $variant, $since, [string] $finalFile) {
    $rp = RunnerProc
    Log ('DIAG case={0} variant={1} runner_pid={2}: no final job update {3}s after the script ended' -f $case, $variant, $rp.ProcessId, $diagAfter)
    if ($rp) { PipeHandles 'runner' ([int]$rp.ProcessId); JobHandles 'runner-during-case' ([int]$rp.ProcessId) }
    $all = @(Get-CimInstance Win32_Process)
    $byPid = @{}; foreach ($p in $all) { $byPid[[int]$p.ProcessId] = $p }
    $shells = @($all | Where-Object { @('bash.exe', 'sh.exe', 'cmd.exe', 'powershell.exe') -contains $_.Name -and $_.CreationDate -gt $since })
    Log ('SCRIPT_SHELLS_ALIVE count={0} {1}' -f $shells.Count, (($shells | ForEach-Object { '{0}:{1}' -f $_.Name, $_.ProcessId }) -join ','))
    $cands = @(Candidates $since)
    foreach ($p in $cands) {
        $parent = $byPid[[int]$p.ParentProcessId]
        $parentAlive = ($null -ne $parent -and $parent.CreationDate -le $p.CreationDate)
        $parentName = if ($parentAlive) { $parent.Name } else { '-' }
        Log ('NEWPROC pid={0} name={1} ppid={2} parent_alive={3} parent_name={4} in_any_job={5} created={6:HH:mm:ss.fff} cmd={7}' -f $p.ProcessId, $p.Name, $p.ParentProcessId, $parentAlive, $parentName, [JobProbe]::InAnyJob([int]$p.ProcessId), $p.CreationDate, $p.CommandLine)
        PipeHandles ('newproc-' + $p.Name) ([int]$p.ProcessId)
    }
    foreach ($p in $cands) {
        if (-not (Get-Process -Id $p.ProcessId -ErrorAction SilentlyContinue)) { continue }
        Log ('KILL_PROBE pid={0} name={1}' -f $p.ProcessId, $p.Name)
        Stop-Process -Id $p.ProcessId -Force -ErrorAction SilentlyContinue
        $deadline = (Get-Date).AddSeconds(8)
        while ((Get-Date) -lt $deadline -and -not (Test-Path $finalFile)) { Start-Sleep -Milliseconds 200 }
        if (Test-Path $finalFile) {
            Log ('UNBLOCKED_BY pid={0} name={1} case={2} variant={3}' -f $p.ProcessId, $p.Name, $case, $variant)
            return $p.Name
        }
    }
    Log ('NOT_UNBLOCKED case={0} variant={1}: killing every new process did not let the job finish' -f $case, $variant)
    return 'none'
}

$script:jobSeq = 0
function RunCase([string] $variant, $def) {
    $script:jobSeq++
    $id = 4023500 + $script:jobSeq
    $case = $def.name
    if ($def.lines) {
        $scriptItems = @("$probeCmd bash-script-start") + $def.lines
    } else {
        $setup = $setupTemplate.Replace('@INSTALLER@', $installers[$def.installer]).Trim()
        $scriptItems = @($setup)
        if ($JobProbe) { $scriptItems += $probeItems }
        $scriptItems += @('./${SCRIPTS_DIR}/before_script.sh', $reporterScript)
    }
    Remove-Item -Force "$probeDir\probe.log" -ErrorAction SilentlyContinue
    if ($def.extra) { $scriptItems += $def.extra }
    $scriptStart = Get-Date
    $scriptItems += 'echo "PARENT_EXITING"'
    if ($def.tail) { $scriptItems += $def.tail }
    $job = @{
        id = $id; token = "mock-job-$id"; allow_git_fetch = $true
        job_info = @{ name = 'Smoke Test Windows Installer'; stage = 'build_installer'; project_id = 1; project_name = 'myapp' }
        git_info = @{
            repo_url = 'https://gitlab.com/gitlab-org/ci-cd/gitlab-runner-pipeline-tests/gitlab-test.git'
            ref = 'main'; sha = '69b18e5ed3610cf646119c3e38f462c64ec462b7'; before_sha = '1ea27a9695f80d7816d9e8ce025d9b2df83d0dd7'
            ref_type = 'branch'; refspecs = @('+refs/heads/*:refs/origin/heads/*', '+refs/tags/*:refs/tags/*'); depth = 20
        }
        runner_info = @{ timeout = 600 }
        variables = @(
            @{ key = 'CURRENT_VERSION'; value = '26.0.0-PREVIEW'; public = $true; masked = $false },
            @{ key = 'SCRIPTS_DIR'; value = 'ci-scripts'; public = $true; masked = $false },
            @{ key = 'CI_PROJECT_PATH'; value = 'group/myapp'; public = $true; masked = $false }
        )
        steps = @(@{ name = 'script'; script = $scriptItems; timeout = 600; when = 'on_success'; allow_failure = $true })
        image = @{ name = '' }; services = @(); artifacts = @(); cache = @(); dependencies = @(); hooks = @(); features = @{}
    }
    $finalFile = Join-Path $state "$id.final"
    $traceFile = Join-Path $state "$id.trace"
    $since = Get-Date
    Log "CASE variant=$variant case=$case job=$id"
    $job | ConvertTo-Json -Depth 12 | Set-Content -Path (Join-Path $state "pending-$id.json") -Encoding ascii
    Move-Item (Join-Path $state "pending-$id.json") (Join-Path $state ('release-{0:D8}.json' -f $id))

    # Wait for the script's last line (or a final update, if it failed early).
    $endedAt = $null
    $deadline = (Get-Date).AddSeconds(180)
    while ((Get-Date) -lt $deadline) {
        if (Test-Path $finalFile) { break }
        if ((Test-Path $traceFile) -and (Select-String -Path $traceFile -Pattern 'PARENT_EXITING' -SimpleMatch -Quiet)) { $endedAt = Get-Date; break }
        Start-Sleep -Milliseconds 250
    }
    $holder = '-'; $hung = $false; $restart = $false
    if (-not (Test-Path $finalFile)) {
        if (-not $endedAt) {
            Log "CASE_TIMEOUT case=$case variant=${variant}: script did not reach its last line in 180s"
            $restart = $true
        } else {
            while (((Get-Date) - $endedAt).TotalSeconds -lt $diagAfter -and -not (Test-Path $finalFile)) { Start-Sleep -Milliseconds 250 }
            if (-not (Test-Path $finalFile)) {
                $hung = $true
                $holder = Diagnose $case $variant $since $finalFile
                if ($holder -eq 'none') { $restart = $true }
            }
        }
    }
    $endToFinal = if ($endedAt -and (Test-Path $finalFile)) { [Math]::Round(((Get-Item $finalFile).LastWriteTime - $endedAt).TotalSeconds, 1) } else { '' }

    # Anything the case left running, and whether the install dir can be
    # deleted while it runs (Windows refuses for open or running files).
    Start-Sleep -Seconds 1
    $left = @(Candidates $since)
    Log ('LEFTOVER_PROCESSES case={0} variant={1} count={2} {3}' -f $case, $variant, $left.Count, (($left | ForEach-Object { '{0}:{1}' -f $_.Name, $_.ProcessId }) -join ','))
    if ($left.Count -gt 0 -and (Test-Path $installDirWin)) {
        try { Remove-Item -Recurse -Force $installDirWin -ErrorAction Stop; Log 'DELETE_WHILE_RUNNING install dir removed' }
        catch { Log "DELETE_WHILE_RUNNING failed: $($_.Exception.Message)" }
    }
    $left | ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }

    if (Test-Path $traceFile) {
        (Get-Content $traceFile -Raw) -split "`n" | Where-Object { $_ -match 'background process kept|===|before_script:|Installer did not|SUCCESS:|ERROR|WARNING|Job succeeded|Job failed|PARENT_EXITING|Fetching|Checking out' } | Select-Object -First 30 | ForEach-Object { Log ("  trace: " + ($_ -replace '\x1b\[[0-9;]*[mK]', '').Trim()) }
    }
    if (Test-Path "$probeDir\probe.log") { Get-Content "$probeDir\probe.log" | ForEach-Object { Log "  $_" } }
    $stateText = ''; $exitCode = ''
    if (Test-Path $finalFile) { try { $r = Get-Content $finalFile -Raw | ConvertFrom-Json; $stateText = $r.state; $exitCode = $r.exit_code } catch {} }
    $leftNames = ($left | ForEach-Object { $_.Name } | Sort-Object -Unique) -join '+'
    Log ('RESULT variant={0} case={1} hung_{2}s={3} unblocked_by={4} end_to_final_s={5} state={6} exit_code={7} leftover={8} leftover_names={9}' -f $variant, $case, $diagAfter, $hung, $holder, $endToFinal, $stateText, $exitCode, $left.Count, $leftNames)
    if ($restart) { Log 'restarting runner after unresolved case'; $null = StartRunner $script:currentExe $variant }
    return [pscustomobject]@{ variant = $variant; case = $case; hung = $hung; unblocked_by = $holder; end_to_final_s = $endToFinal; state = $stateText; exit_code = $exitCode; leftover = $left.Count; leftover_names = $leftNames }
}

$variants = @(@{ name = 'pre'; exe = $PreExe }, @{ name = 'post'; exe = $PostExe })
$reps = 1
if ($JobProbe) {
    $cases = @($cases | Where-Object { @('minimal-plain', 'minimal-nsis-exec', 'minimal-nsis-nsexec-helper', 'earlier-cmd-start') -contains $_.name })
    $variants = @($variants[0])
}
if ($Ping) {
    $cases = $pingCases
    $reps = $Repeat
}
if ($BuildsDirCheck) {
    $cases = @(@{ name = 'b-echo'; lines = @('echo "pwd=$PWD"', 'echo done') })
    $reps = $Repeat
    $variants = @(
        @{ name = 'main-unset'; exe = $PreExe; builds = '' },
        @{ name = 'main-windows'; exe = $PreExe; builds = '  builds_dir = "C:/gitlab-runner/builds"' },
        @{ name = 'main-msys'; exe = $PreExe; builds = '  builds_dir = "/c/gitlab-runner/builds"' }
    )
    if ($OldExe) { $variants += @{ name = 'v18.6.0-unset'; exe = $OldExe; builds = '' } }
}
if ($PwshPing) {
    $cases = $pwshPingCases
    $reps = $Repeat
    if ($NoBreakExe) { $variants += @{ name = 'post-nobreakaway'; exe = $NoBreakExe } }
}
if ($Generic) {
    $cases = $genericCases
    $reps = $Repeat
    if ($NoBreakExe) { $variants += @{ name = 'post-nobreakaway'; exe = $NoBreakExe } }
}
$results = @()
foreach ($v in $variants) {
    $script:currentExe = $v.exe
    if ($v.ContainsKey('builds')) { $script:buildsLine = $v.builds; WriteConfig; Log "CONFIG variant=$($v.name) builds_line=[$($v.builds)]" }
    if (-not (StartRunner $v.exe $v.name)) { continue }
    foreach ($def in $cases) {
        for ($i = 1; $i -le $reps; $i++) { $results += RunCase $v.name $def }
    }
}
Log 'AGGREGATE (per variant and case)'
$results | Group-Object variant, case | ForEach-Object {
    $g = $_.Group
    $ends = @($g | Where-Object { $_.end_to_final_s -ne '' } | ForEach-Object { [double]$_.end_to_final_s })
    $maxEnd = if ($ends.Count) { ($ends | Measure-Object -Maximum).Maximum } else { '' }
    Log ('AGG variant={0} case={1} runs={2} hung={3} unblocked_by={4} leftover_runs={5} leftover_names={6} max_end_to_final_s={7}' -f $g[0].variant, $g[0].case, $g.Count, @($g | Where-Object hung).Count, (($g.unblocked_by | Sort-Object -Unique) -join '+'), @($g | Where-Object { $_.leftover -gt 0 }).Count, (($g.leftover_names | Where-Object { $_ } | Sort-Object -Unique) -join '+'), $maxEnd)
}
StopRunner
Unregister-ScheduledTask -TaskName $taskName -Confirm:$false -ErrorAction SilentlyContinue
Stop-Process -Id $mock.Id -Force -ErrorAction SilentlyContinue
Log 'SUMMARY'
$results | Format-Table -AutoSize | Out-String -Width 220 | ForEach-Object { Write-Host $_ }
if ($results.Count -eq 0) { exit 1 }
