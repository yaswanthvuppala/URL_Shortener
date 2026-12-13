param(
    [string]$BaseUrl = "http://localhost:8000",
    [ValidateSet("all", "hot", "cold", "write", "ratelimit")]
    [string]$Scenario = "all",
    [int]$ColdCount = 5000,
    [ValidateSet("auto", "http", "db", "skip")]
    [string]$SeedMode = "auto",
    [switch]$CapturePprof,
    [string]$PprofAddr = "127.0.0.1:6060",
    [switch]$CaptureDockerStats,
    [int]$HotVUs = 50,
    [string]$HotDuration = "30s",
    [int]$ColdVUs = 20,
    [int]$WriteVUs = 20,
    [string]$WriteDuration = "30s"
)

$ErrorActionPreference = "Stop"

$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..")).Path
$Timestamp = Get-Date -Format "yyyyMMdd-HHmmss"
$ResultsDir = Join-Path $PSScriptRoot ("results\" + $Timestamp)
New-Item -ItemType Directory -Force -Path $ResultsDir | Out-Null

Write-Host "==> Benchmark results directory: $ResultsDir" -ForegroundColor Cyan

# 1. Verify target server health
try {
    $health = Invoke-RestMethod -Uri ($BaseUrl.TrimEnd('/') + "/health") -Method Get -TimeoutSec 5
    Write-Host "==> Target healthy: $($health.status) at $BaseUrl" -ForegroundColor Green
} catch {
    throw "Target server is not reachable at $BaseUrl/health. Start the app first (e.g. 'go run ./cmd/server' or 'docker compose up -d')."
}

# 2. Helper: Query Redis INFO stats via docker compose or local redis-cli
function Get-RedisStats {
    $raw = $null
    $prevPref = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        $raw = docker compose -f (Join-Path $RepoRoot "docker-compose.yml") exec -T redis redis-cli INFO stats 2>$null
        if ($LASTEXITCODE -ne 0) { $raw = $null }
    } catch {
        $raw = $null
    } finally {
        $ErrorActionPreference = $prevPref
    }
    if (-not $raw -and (Get-Command redis-cli -ErrorAction SilentlyContinue)) {
        try {
            $raw = redis-cli INFO stats 2>$null
        } catch {
            $raw = $null
        }
    }
    if (-not $raw) {
        return $null
    }

    $hits = 0L
    $misses = 0L
    foreach ($line in ($raw -split "`r?`n")) {
        if ($line -match "^keyspace_hits:(\d+)") { $hits = [int64]$Matches[1] }
        if ($line -match "^keyspace_misses:(\d+)") { $misses = [int64]$Matches[1] }
    }
    return @{ Hits = $hits; Misses = $misses }
}

function Clear-RedisCache {
    $flushed = $false
    $prevPref = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        docker compose -f (Join-Path $RepoRoot "docker-compose.yml") exec -T redis redis-cli FLUSHDB 2>$null | Out-Null
        if ($LASTEXITCODE -eq 0) { $flushed = $true }
    } catch {
        $flushed = $false
    } finally {
        $ErrorActionPreference = $prevPref
    }
    if (-not $flushed -and (Get-Command redis-cli -ErrorAction SilentlyContinue)) {
        redis-cli FLUSHDB | Out-Null
        if ($LASTEXITCODE -eq 0) { $flushed = $true }
    }
    if ($flushed) {
        Write-Host "==> Redis FLUSHDB complete" -ForegroundColor Yellow
    } else {
        Write-Warning "Could not run Redis FLUSHDB automatically. Flush Redis manually before Scenario B if needed."
    }
}

# 3. Determine k6 runner (native CLI vs grafana/k6 Docker)
$UseNativeK6 = [bool](Get-Command k6 -ErrorAction SilentlyContinue)
if ($UseNativeK6) {
    Write-Host "==> Using local k6 CLI" -ForegroundColor Green
} else {
    Write-Host "==> Local k6 CLI not found; falling back to Docker image grafana/k6" -ForegroundColor Yellow
}

function Invoke-K6Scenario {
    param(
        [string]$ScenarioName
    )

    $summaryRel = "results/$Timestamp/summary-$ScenarioName.json"
    $beforeStats = Get-RedisStats

    $statsJob = $null
    if ($CaptureDockerStats) {
        $statsCsv = Join-Path $ResultsDir "docker-stats-$ScenarioName.csv"
        $statsJob = Start-Job -ScriptBlock {
            param($OutFile)
            "timestamp,name,cpu_perc,mem_usage,mem_perc,net_io" | Out-File -FilePath $OutFile -Encoding utf8
            while ($true) {
                $ts = Get-Date -Format "o"
                $lines = docker stats --no-stream --format "{{.Name}},{{.CPUPerc}},{{.MemUsage}},{{.MemPerc}},{{.NetIO}}" 2>$null
                foreach ($l in $lines) {
                    "$ts,$l" | Out-File -FilePath $OutFile -Append -Encoding utf8
                }
                Start-Sleep -Seconds 2
            }
        } -ArgumentList $statsCsv
    }

    $pprofJob = $null
    if ($CapturePprof -and ($ScenarioName -eq "hot" -or $ScenarioName -eq "write")) {
        $cpuOut = Join-Path $ResultsDir "cpu-$ScenarioName.pb.gz"
        $pprofUrl = "http://$PprofAddr/debug/pprof/profile?seconds=15"
        $pprofJob = Start-Job -ScriptBlock {
            param($Url, $OutPath)
            Start-Sleep -Seconds 5
            try {
                Invoke-WebRequest -Uri $Url -OutFile $OutPath -TimeoutSec 30
            } catch {
                # Ignore if pprof is not enabled
            }
        } -ArgumentList $pprofUrl, $cpuOut
    }

    try {
        if ($UseNativeK6) {
            Push-Location $RepoRoot
            try {
                k6 run `
                    -e BASE_URL=$BaseUrl `
                    -e SCENARIO=$ScenarioName `
                    -e HOT_VUS=$HotVUs `
                    -e HOT_DURATION=$HotDuration `
                    -e COLD_VUS=$ColdVUs `
                    -e COLD_ITERATIONS=$ColdCount `
                    -e WRITE_VUS=$WriteVUs `
                    -e WRITE_DURATION=$WriteDuration `
                    -e SUMMARY_FILE="benchmarks/$summaryRel" `
                    benchmarks/loadtest.js
            } finally {
                Pop-Location
            }
        } else {
            # Rewrite localhost/127.0.0.1 for Docker Desktop on Windows
            $dockerTarget = $BaseUrl -replace "://localhost", "://host.docker.internal" -replace "://127\.0\.0\.1", "://host.docker.internal"
            $benchMount = (Join-Path $RepoRoot "benchmarks") + ":/benchmarks"
            docker run --rm `
                --add-host=host.docker.internal:host-gateway `
                -v $benchMount `
                -w /benchmarks `
                grafana/k6 run `
                -e BASE_URL=$dockerTarget `
                -e SCENARIO=$ScenarioName `
                -e HOT_VUS=$HotVUs `
                -e HOT_DURATION=$HotDuration `
                -e COLD_VUS=$ColdVUs `
                -e COLD_ITERATIONS=$ColdCount `
                -e WRITE_VUS=$WriteVUs `
                -e WRITE_DURATION=$WriteDuration `
                -e SUMMARY_FILE="/benchmarks/$summaryRel" `
                /benchmarks/loadtest.js
        }
    } finally {
        if ($statsJob) {
            Stop-Job $statsJob -ErrorAction SilentlyContinue
            Remove-Job $statsJob -Force -ErrorAction SilentlyContinue
        }
        if ($pprofJob) {
            Wait-Job $pprofJob -Timeout 25 | Out-Null
            Remove-Job $pprofJob -Force -ErrorAction SilentlyContinue
        }
    }

    if ($CapturePprof) {
        $heapOut = Join-Path $ResultsDir "heap-$ScenarioName.pb.gz"
        try {
            Invoke-WebRequest -Uri "http://$PprofAddr/debug/pprof/heap" -OutFile $heapOut -TimeoutSec 10
        } catch {
            Write-Warning "Could not capture heap profile from http://$PprofAddr/debug/pprof/heap (is ENABLE_PPROF=true?)."
        }
    }

    $afterStats = Get-RedisStats
    if ($beforeStats -and $afterStats) {
        $dHits = $afterStats.Hits - $beforeStats.Hits
        $dMisses = $afterStats.Misses - $beforeStats.Misses
        $total = $dHits + $dMisses
        $ratio = if ($total -gt 0) { [math]::Round(($dHits / $total) * 100, 2) } else { 0 }
        $redisReport = "Scenario=$ScenarioName | keyspace_hits_delta=$dHits | keyspace_misses_delta=$dMisses | cache_hit_ratio=$ratio%"
        Write-Host "==> Redis Cache Stats: $redisReport" -ForegroundColor Magenta
        $redisReport | Out-File -FilePath (Join-Path $ResultsDir "redis-cache-stats.txt") -Append -Encoding utf8
    }
}

# 4. Seed cold codes if running cold or all
if (($Scenario -eq "all" -or $Scenario -eq "cold") -and $SeedMode -ne "skip") {
    $effectiveSeedMode = $SeedMode
    if ($SeedMode -eq "auto") {
        # Use 'http' mode by default when targeting containerized/remote servers so Docker volumes are populated,
        # then FLUSHDB Redis so keys are strictly cold.
        $effectiveSeedMode = "http"
    }

    Write-Host "==> Seeding $ColdCount cold URLs using mode='$effectiveSeedMode'..." -ForegroundColor Cyan
    Push-Location $RepoRoot
    try {
        go run ./benchmarks/seed_cold.go -count $ColdCount -mode $effectiveSeedMode -base-url $BaseUrl
        if ($LASTEXITCODE -ne 0) {
            throw "seed_cold.go failed with exit code $LASTEXITCODE"
        }
    } finally {
        Pop-Location
    }

    if ($effectiveSeedMode -eq "http") {
        Clear-RedisCache
    }
}

# 5. Execute requested scenario(s)
if ($Scenario -eq "all") {
    # Run hot -> flush/cold -> write sequentially so each scenario gets clean Redis hit/miss metrics
    Write-Host "`n==> [1/3] Running Scenario A: hot_redirects" -ForegroundColor Cyan
    Invoke-K6Scenario -ScenarioName "hot"

    Write-Host "`n==> [2/3] Flushing Redis before Scenario B: cold_redirects" -ForegroundColor Cyan
    Clear-RedisCache
    Invoke-K6Scenario -ScenarioName "cold"

    Write-Host "`n==> [3/3] Running Scenario C: write_throughput" -ForegroundColor Cyan
    Invoke-K6Scenario -ScenarioName "write"
} else {
    Invoke-K6Scenario -ScenarioName $Scenario
}

Write-Host "`n==> Benchmark run complete! Artifacts saved to: $ResultsDir" -ForegroundColor Green
