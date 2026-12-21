# sbx-runner guest bootstrap. Runs inside Windows Sandbox as NT AUTHORITY\SYSTEM
# (wsb exec -r System), started by the host with:
#   powershell -NoProfile -NonInteractive -ExecutionPolicy Bypass -File C:\sbx\in\bootstrap.ps1
#
# Layout (shared from the host): C:\sbx\in (read-only), C:\sbx\out (read-write),
# C:\sbx\tools (read-only tool cache). Everything the job touches is on
# guest-local disk under C:\work.
#
# The host learns the result from files in C:\sbx\out:
#   job-started    created when the runner reports it fetched a task
#   status.json    exit code, timings and any bootstrap error
#   bootstrap.log  this script's log
#   runner.log     forgejo-runner output
# This script exits with the runner's exit code, or 70 if bootstrap itself failed.

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

$in = 'C:\sbx\in'
$out = 'C:\sbx\out'
$work = 'C:\work'
$toolsRoot = 'C:\tools'
$clock = [System.Diagnostics.Stopwatch]::StartNew()
$bootstrapLog = Join-Path $out 'bootstrap.log'

# Windows PowerShell 5.1 writes a byte-order mark with -Encoding UTF8, which
# breaks JSON parsers on the host. Write through .NET without one.
$utf8 = New-Object System.Text.UTF8Encoding($false)

function Write-Log([string]$Message) {
    $line = '{0} {1}' -f (Get-Date).ToUniversalTime().ToString('o'), $Message
    [System.IO.File]::AppendAllText($bootstrapLog, $line + [Environment]::NewLine, $utf8)
}

# The runner's output goes to guest-local files (the runner holds them open).
# Copy what is new to out\runner.log as it appears, so the host can show it live
# instead of only after the runner exits.
$runnerLog = Join-Path $out 'runner.log'
$logOffsets = @{}
function Sync-RunnerLog {
    foreach ($log in @($stdoutLog, $stderrLog)) {
        if (-not (Test-Path -LiteralPath $log)) { continue }
        try {
            $offset = [long]$logOffsets[$log]
            $stream = [System.IO.File]::Open($log, 'Open', 'Read', 'ReadWrite')
            try {
                $count = [int]($stream.Length - $offset)
                if ($count -le 0) { continue }
                $null = $stream.Seek($offset, 'Begin')
                $buffer = New-Object byte[] $count
                $read = $stream.Read($buffer, 0, $count)
            }
            finally { $stream.Dispose() }
            $logOffsets[$log] = $offset + $read
            [System.IO.File]::AppendAllText($runnerLog, $utf8.GetString($buffer, 0, $read), $utf8)
        }
        catch { }   # best effort: never fail the job over a log copy
    }
}

function Install-Tool($Tool) {
    $name = $Tool.name
    $file = $Tool.file
    $dest = Join-Path $toolsRoot $name
    $started = $clock.Elapsed.TotalSeconds
    Write-Log "installing $name ($($Tool.kind))"

    if (-not (Test-Path -LiteralPath $file)) {
        throw "tool ${name}: $file is missing from the tool cache; run 'sbx-runner tools sync' on the host"
    }
    New-Item -ItemType Directory -Force -Path $dest | Out-Null

    switch ($Tool.kind) {
        'copy' {
            Copy-Item -LiteralPath $file -Destination $dest -Force
        }
        'zip' {
            Expand-Archive -LiteralPath $file -DestinationPath $dest -Force
        }
        'msi' {
            $extra = if ($Tool.install) { $Tool.install } else { '/qn /norestart' }
            $p = Start-Process -FilePath 'msiexec.exe' -ArgumentList "/i `"$file`" $extra" -Wait -PassThru
            if ($p.ExitCode -notin 0, 3010) { throw "tool ${name}: msiexec exited with code $($p.ExitCode)" }
        }
        'exe' {
            $p = Start-Process -FilePath $file -ArgumentList $Tool.install -Wait -PassThru
            if ($p.ExitCode -notin 0, 3010) { throw "tool ${name}: installer exited with code $($p.ExitCode)" }
        }
        'script' {
            $ToolFile = $file
            $ToolDir = $dest
            & ([scriptblock]::Create($Tool.install))
        }
        default {
            throw "tool ${name}: unknown kind '$($Tool.kind)'"
        }
    }

    foreach ($p in @($Tool.path_add)) {
        if (-not $p) { continue }
        $dir = if ([System.IO.Path]::IsPathRooted($p)) { $p } else { Join-Path $dest $p }
        $env:Path = "$dir;$env:Path"
    }
    Write-Log ('installed {0} in {1:n1}s' -f $name, ($clock.Elapsed.TotalSeconds - $started))
}

# Network policy (sandbox.network: restricted). Windows Firewall evaluates the
# profile default (block) when no allow rule matches, so the policy is: allow the
# public internet, DNS to the guest's resolvers and the plan's allow list, and
# let everything else, notably the private ranges and the NAT gateway (the
# host), fall to the block default. A guest administrator can undo this, so it
# is defence in depth, not a boundary (DESIGN section 7).
function Resolve-AllowEntry([string]$Entry) {
    # An IP address or CIDR range is used as is. A name is resolved now, while
    # DNS still works, to the addresses it has at this moment.
    if ($Entry -match '^[0-9a-fA-F:.]+(/\d{1,3})?$' -and ($Entry -split '/')[0] -as [System.Net.IPAddress]) { return @($Entry) }
    try { $addrs = @([System.Net.Dns]::GetHostAddresses($Entry) | ForEach-Object { $_.IPAddressToString }) }
    catch { throw "network policy: could not resolve '$Entry' ($($_.Exception.InnerException.Message))" }
    if ($addrs.Count -eq 0) { throw "network policy: '$Entry' did not resolve" }
    return $addrs
}

function Set-NetworkPolicy($Network) {
    # Resolve first: a name that does not resolve fails the cycle before the
    # firewall is touched, rather than leaving a half-applied policy.
    $allow = New-Object System.Collections.Generic.List[string]
    foreach ($entry in @($Network.allow)) {
        if (-not $entry) { continue }
        foreach ($a in Resolve-AllowEntry $entry) { $allow.Add($a) }
        Write-Log "network policy: allow $entry"
    }
    $dns = @(Get-DnsClientServerAddress | ForEach-Object { $_.ServerAddresses } | Where-Object { $_ } | Select-Object -Unique)

    Get-NetFirewallRule -Group 'sbx-network' -ErrorAction SilentlyContinue | Remove-NetFirewallRule
    $common = @{ Direction = 'Outbound'; Action = 'Allow'; Group = 'sbx-network'; Profile = 'Any' }
    # Everything except 0/8, 10/8, 100.64/10 (CGNAT), 127/8, 169.254/16
    # (link-local), 172.16/12, 192.168/16, multicast and reserved.
    New-NetFirewallRule @common -DisplayName 'sbx public IPv4' -RemoteAddress @(
        '1.0.0.0-9.255.255.255', '11.0.0.0-100.63.255.255', '100.128.0.0-126.255.255.255',
        '128.0.0.0-169.253.255.255', '169.255.0.0-172.15.255.255', '172.32.0.0-192.167.255.255',
        '192.169.0.0-223.255.255.255') | Out-Null
    New-NetFirewallRule @common -DisplayName 'sbx public IPv6' -RemoteAddress '2000::/3' | Out-Null
    if ($dns.Count -gt 0) {
        # The resolver is usually the NAT gateway, which is a private address.
        New-NetFirewallRule @common -DisplayName 'sbx dns udp' -Protocol UDP -RemotePort 53 -RemoteAddress $dns | Out-Null
        New-NetFirewallRule @common -DisplayName 'sbx dns tcp' -Protocol TCP -RemotePort 53 -RemoteAddress $dns | Out-Null
    }
    if ($allow.Count -gt 0) {
        New-NetFirewallRule @common -DisplayName 'sbx allowed hosts' -RemoteAddress $allow.ToArray() | Out-Null
    }

    # The sandbox image ships an interface-scoped "Container: allow outbound"
    # rule that allows everything, which would make the block default moot.
    Get-NetFirewallRule -Direction Outbound -Action Allow -Enabled True | Where-Object { $_.DisplayName -like 'Container:*' } | Disable-NetFirewallRule
    Set-NetFirewallProfile -Profile Domain, Private, Public -Enabled True -DefaultOutboundAction Block

    # Fail closed if any other rule still allows all outbound traffic. The
    # filters are read in bulk (one query each) and joined on the rule name;
    # asking per rule takes tens of seconds.
    $addr = @{}; Get-NetFirewallAddressFilter -All | ForEach-Object { $addr[$_.InstanceID] = $_ }
    $port = @{}; Get-NetFirewallPortFilter -All | ForEach-Object { $port[$_.InstanceID] = $_ }
    $app = @{}; Get-NetFirewallApplicationFilter -All | ForEach-Object { $app[$_.InstanceID] = $_ }
    $svc = @{}; Get-NetFirewallServiceFilter -All | ForEach-Object { $svc[$_.InstanceID] = $_ }
    foreach ($r in Get-NetFirewallRule -Direction Outbound -Action Allow -Enabled True | Where-Object { $_.Group -ne 'sbx-network' -and -not $_.Owner }) {
        $n = $r.Name
        if (@($addr[$n].RemoteAddress) -contains 'Any' -and $port[$n].Protocol -eq 'Any' -and $app[$n].Program -eq 'Any' -and $svc[$n].Service -eq 'Any') {
            throw "network policy: rule '$($r.DisplayName)' still allows all outbound traffic"
        }
    }
    foreach ($p in Get-NetFirewallProfile -All) {
        if ([string]$p.DefaultOutboundAction -ne 'Block' -or [string]$p.Enabled -ne 'True') {
            throw "network policy: the $($p.Name) firewall profile did not take the block policy"
        }
    }
    Write-Log "network policy applied (dns: $($dns -join ', '))"
}

function Write-Status([int]$ExitCode, [bool]$JobStarted, $BootstrapSeconds, [string]$Failure) {
    $status = [ordered]@{
        exit_code         = $ExitCode
        job_started       = $JobStarted
        bootstrap_seconds = $BootstrapSeconds
        total_seconds     = [math]::Round($clock.Elapsed.TotalSeconds, 1)
        error             = $Failure
    } | ConvertTo-Json
    [System.IO.File]::WriteAllText((Join-Path $out 'status.json'), $status, $utf8)
}

$exitCode = 70
$jobStarted = $false
$bootstrapSeconds = $null
$failure = $null
$stdoutLog = Join-Path $work 'runner.out.log'
$stderrLog = Join-Path $work 'runner.err.log'

try {
    Write-Log 'bootstrap starting'
    $plan = Get-Content -LiteralPath (Join-Path $in 'plan.json') -Raw | ConvertFrom-Json

    # First, before any tool or job code runs. A failure here fails the cycle.
    if ($plan.network -and $plan.network.restricted) { Set-NetworkPolicy $plan.network }

    # The SYSTEM profile is not a usable home: point everything at guest-local disk.
    foreach ($d in $work, $toolsRoot, "$work\home", "$work\tmp", "$work\cache", "$work\jobs", "$work\toolcache", "$work\npm") {
        New-Item -ItemType Directory -Force -Path $d | Out-Null
    }
    $env:HOME = "$work\home"
    $env:USERPROFILE = "$work\home"
    $env:TEMP = "$work\tmp"
    $env:TMP = "$work\tmp"
    $env:RUNNER_TOOL_CACHE = "$work\toolcache"
    $env:npm_config_cache = "$work\npm"

    foreach ($tool in @($plan.tools)) { Install-Tool $tool }

    if (Get-Command git.exe -ErrorAction SilentlyContinue) {
        & git.exe config --system safe.directory '*'
    }

    $runner = (Get-Command forgejo-runner.exe -ErrorAction Stop).Source
    $bootstrapSeconds = [math]::Round($clock.Elapsed.TotalSeconds, 1)
    Write-Log "bootstrap finished in ${bootstrapSeconds}s; starting $runner one-job --wait"

    $process = Start-Process -FilePath $runner `
        -ArgumentList @('one-job', '--wait', '-c', (Join-Path $in 'config.yml')) `
        -RedirectStandardOutput $stdoutLog -RedirectStandardError $stderrLog `
        -NoNewWindow -PassThru
    $null = $process.Handle   # keep the handle so ExitCode is readable after exit

    # The runner logs this line when Forgejo hands it a job. Tell the host by
    # creating a marker, so the host never has to read a log the runner holds open.
    while (-not $process.WaitForExit(500)) {
        Sync-RunnerLog
        if (-not $jobStarted -and (Select-String -Path $stdoutLog, $stderrLog -Pattern 'fetched one task' -Quiet -ErrorAction SilentlyContinue)) {
            $jobStarted = $true
            New-Item -ItemType File -Force -Path (Join-Path $out 'job-started') | Out-Null
            Write-Log 'runner fetched a task'
        }
    }
    $process.WaitForExit()
    if (-not $jobStarted -and (Select-String -Path $stdoutLog, $stderrLog -Pattern 'fetched one task' -Quiet -ErrorAction SilentlyContinue)) {
        $jobStarted = $true
        New-Item -ItemType File -Force -Path (Join-Path $out 'job-started') | Out-Null
    }
    $exitCode = $process.ExitCode
    Write-Log "runner exited with code $exitCode"
}
catch {
    $failure = $_.Exception.Message
    Write-Log "bootstrap failed: $failure"
    $exitCode = 70
}
finally {
    Sync-RunnerLog
    Write-Status -ExitCode $exitCode -JobStarted $jobStarted -BootstrapSeconds $bootstrapSeconds -Failure $failure
}

exit $exitCode
