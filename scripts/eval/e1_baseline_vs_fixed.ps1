param(
    [int]$S1StaggerMs = 4,
    [int]$S1Rounds = 100,
    [int]$S2Concurrency = 100,
    [int]$S3Pairs = 50,
    [int]$S4Rounds = 10,
    [string]$OutPath = "",
    [int]$PgBaselinePort = 15432,
    [int]$PgFixedPort = 15433,
    [int]$RedisBaselinePort = 16379,
    [int]$RedisFixedPort = 16380
)

$ErrorActionPreference = "Stop"

$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..\..")).Path
if ([string]::IsNullOrWhiteSpace($OutPath)) {
    $OutPath = Join-Path $RepoRoot "artifacts\eval\e1_before_after.json"
}

$RunId = "$PID-$(Get-Date -Format 'yyyyMMddHHmmss')"
$WorktreeDir = Join-Path $env:TEMP "goshop-e1-baseline-$RunId"
$BinDir = Join-Path $env:TEMP "goshop-e1-bin-$RunId"
$EmptyEnvFile = Join-Path $BinDir "e1.env"

$PgBaselineName = "e1-pg-baseline-$RunId"
$PgFixedName = "e1-pg-fixed-$RunId"
$RedisBaselineName = "e1-redis-baseline-$RunId"
$RedisFixedName = "e1-redis-fixed-$RunId"

# Ports are configurable via script parameters (defaults: 15432/15433/16379/16380).
$ApiBaselinePort = 18888
$GrpcBaselinePort = 18890
$ApiFixedPort = 18889
$GrpcFixedPort = 18891
$FakeStripeAddr = "127.0.0.1:19191"
$WebhookSecret = "whsec_e1_test"

$BaselineProc = $null
$FixedProc = $null

$EnvKeys = @(
    "CONFIG_FILE", "environment", "http_port", "grpc_port",
    "database_uri", "redis_uri", "redis_password", "redis_db",
    "auth_secret", "auth_mode",
    "stripe_secret_key", "stripe_webhook_secret", "stripe_publishable_key", "stripe_api_base",
    "rate_limit_requests", "rate_limit_window_seconds"
)
$SavedEnv = @{}
foreach ($k in $EnvKeys) {
    $SavedEnv[$k] = [System.Environment]::GetEnvironmentVariable($k, "Process")
}

function Wait-Postgres {
    param([string]$ContainerName)
    $prev = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        $consecutiveOK = 0
        for ($i = 0; $i -lt 60; $i++) {
            $null = docker exec $ContainerName psql -U postgres -d goshop -c "SELECT 1" 2>&1
            if ($LASTEXITCODE -eq 0) {
                $consecutiveOK++
                if ($consecutiveOK -ge 2) {
                    return
                }
            } else {
                $consecutiveOK = 0
            }
            Start-Sleep -Milliseconds 500
        }
    } finally {
        $ErrorActionPreference = $prev
    }
    throw "PostgreSQL container $ContainerName did not become ready in time"
}

function Wait-Redis {
    param([string]$ContainerName)
    $prev = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        for ($i = 0; $i -lt 30; $i++) {
            $pong = docker exec $ContainerName redis-cli ping 2>&1
            if ($LASTEXITCODE -eq 0 -and ($pong -join "") -match "PONG") {
                return
            }
            Start-Sleep -Milliseconds 300
        }
    } finally {
        $ErrorActionPreference = $prev
    }
    throw "Redis container $ContainerName did not become ready in time"
}

function Wait-Health {
    param([string]$Url, [System.Diagnostics.Process]$Proc, [string]$StdErrLog, [string]$StdOutLog)
    for ($i = 0; $i -lt 60; $i++) {
        if ($Proc.HasExited) {
            $errTail = ""
            if (Test-Path $StdErrLog) { $errTail = (Get-Content $StdErrLog -Tail 30) -join "`n" }
            $outTail = ""
            if (Test-Path $StdOutLog) { $outTail = (Get-Content $StdOutLog -Tail 30) -join "`n" }
            throw "API process exited prematurely with code $($Proc.ExitCode):`nSTDERR:`n$errTail`nSTDOUT:`n$outTail"
        }
        try {
            $resp = Invoke-WebRequest -Uri $Url -UseBasicParsing -TimeoutSec 2
            if ($resp.StatusCode -eq 200) {
                return
            }
        } catch {
        }
        Start-Sleep -Milliseconds 300
    }
    throw "API health endpoint $Url did not become ready in time"
}

function Apply-Schema {
    param([string]$ContainerName, [string]$MigrationsDir)
    $prev = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        $useMigrate = $false
        $null = docker image inspect migrate/migrate:v4.18.1 2>&1
        if ($LASTEXITCODE -eq 0) {
            $useMigrate = $true
        }

        if ($useMigrate) {
            docker run --rm --network "container:$ContainerName" -v "${MigrationsDir}:/migrations:ro" migrate/migrate:v4.18.1 -path /migrations -database "postgres://postgres:postgres@127.0.0.1:5432/goshop?sslmode=disable" up 2>&1 | Out-Host
            if ($LASTEXITCODE -ne 0) {
                throw "migrate/migrate failed for $ContainerName"
            }
            return "migrate/migrate:v4.18.1"
        }

        $sqlFiles = Get-ChildItem -Path $MigrationsDir -Filter "*.up.sql" | Sort-Object Name
        if ($sqlFiles.Count -eq 0) {
            throw "no *.up.sql migration files found in $MigrationsDir"
        }
        foreach ($f in $sqlFiles) {
            $out = Get-Content $f.FullName -Raw | docker exec -i $ContainerName psql -U postgres -d goshop -v ON_ERROR_STOP=1 2>&1
            if ($LASTEXITCODE -ne 0) {
                throw "psql schema migration failed on $($f.Name) for $($ContainerName): $($out -join "`n")"
            }
        }
        return "psql ($($sqlFiles.Count) up.sql migrations)"
    } finally {
        $ErrorActionPreference = $prev
    }
}

function Start-ApiProcess {
    param(
        [string]$ExePath,
        [string]$WorkDir,
        [int]$HttpPort,
        [int]$GrpcPort,
        [string]$DbUri,
        [string]$RedisUri,
        [string]$OutLog,
        [string]$ErrLog
    )
    $env:CONFIG_FILE = $EmptyEnvFile
    $env:environment = "production"
    $env:http_port = "$HttpPort"
    $env:grpc_port = "$GrpcPort"
    $env:database_uri = $DbUri
    $env:redis_uri = $RedisUri
    $env:redis_password = ""
    $env:redis_db = "0"
    $env:auth_secret = "e1-benchmark-secret"
    $env:auth_mode = "jwt"
    $env:stripe_secret_key = "sk_test_e1"
    $env:stripe_webhook_secret = $WebhookSecret
    $env:stripe_publishable_key = "pk_test_e1"
    $env:stripe_api_base = "http://$FakeStripeAddr"
    $env:rate_limit_requests = "0"
    $env:rate_limit_window_seconds = "60"

    return Start-Process -FilePath $ExePath -WorkingDirectory $WorkDir -RedirectStandardOutput $OutLog -RedirectStandardError $ErrLog -NoNewWindow -PassThru
}

try {
    New-Item -ItemType Directory -Force -Path $BinDir | Out-Null
    [System.IO.File]::WriteAllText($EmptyEnvFile, "")

    Write-Host "[E1] Creating detached worktree for baseline e0e20a5 at $WorktreeDir"
    $prevEap = $ErrorActionPreference; $ErrorActionPreference = "Continue"
    git -C $RepoRoot worktree add --detach $WorktreeDir e0e20a5 2>&1 | Out-Null
    $wtExit = $LASTEXITCODE
    $ErrorActionPreference = $prevEap
    if ($wtExit -ne 0) {
        throw "Failed to create detached git worktree at e0e20a5"
    }

    $BaselineBin = Join-Path $BinDir "goshop-api-baseline.exe"
    $FixedBin = Join-Path $BinDir "goshop-api-fixed.exe"

    Write-Host "[E1] Building baseline cmd/api (e0e20a5)..."
    Push-Location $WorktreeDir
    try {
        go build -o $BaselineBin ./cmd/api
        if ($LASTEXITCODE -ne 0) { throw "go build baseline failed" }
    } finally {
        Pop-Location
    }

    Write-Host "[E1] Building fixed cmd/api (working tree)..."
    Push-Location $RepoRoot
    try {
        go build -o $FixedBin ./cmd/api
        if ($LASTEXITCODE -ne 0) { throw "go build fixed failed" }
    } finally {
        Pop-Location
    }

    Write-Host "[E1] Starting isolated pgvector/pgvector:pg16 + redis:7.4-alpine containers (identical images on both arms)..."
    docker run -d --name $PgBaselineName -e POSTGRES_USER=postgres -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=goshop -p "127.0.0.1:${PgBaselinePort}:5432" pgvector/pgvector:pg16 | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "Failed to start $PgBaselineName" }

    docker run -d --name $PgFixedName -e POSTGRES_USER=postgres -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=goshop -p "127.0.0.1:${PgFixedPort}:5432" pgvector/pgvector:pg16 | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "Failed to start $PgFixedName" }

    docker run -d --name $RedisBaselineName -p "127.0.0.1:${RedisBaselinePort}:6379" redis:7.4-alpine | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "Failed to start $RedisBaselineName" }

    docker run -d --name $RedisFixedName -p "127.0.0.1:${RedisFixedPort}:6379" redis:7.4-alpine | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "Failed to start $RedisFixedName" }

    Wait-Postgres -ContainerName $PgBaselineName
    Wait-Postgres -ContainerName $PgFixedName
    Wait-Redis -ContainerName $RedisBaselineName
    Wait-Redis -ContainerName $RedisFixedName

    Write-Host "[E1] Applying schema migrations..."
    $migBase = Apply-Schema -ContainerName $PgBaselineName -MigrationsDir (Join-Path $WorktreeDir "migrations")
    $migFixed = Apply-Schema -ContainerName $PgFixedName -MigrationsDir (Join-Path $RepoRoot "migrations")
    $MigrationTool = if ($migBase -eq $migFixed) { $migBase } else { "$migBase / $migFixed" }
    Write-Host "[E1] Schema applied via: $MigrationTool"

    $BaselineDsn = "postgres://postgres:postgres@127.0.0.1:${PgBaselinePort}/goshop?sslmode=disable"
    $FixedDsn = "postgres://postgres:postgres@127.0.0.1:${PgFixedPort}/goshop?sslmode=disable"

    $BaseOutLog = Join-Path $BinDir "baseline.out.log"
    $BaseErrLog = Join-Path $BinDir "baseline.err.log"
    $FixOutLog = Join-Path $BinDir "fixed.out.log"
    $FixErrLog = Join-Path $BinDir "fixed.err.log"

    Write-Host "[E1] Starting baseline API on :$ApiBaselinePort and fixed API on :$ApiFixedPort..."
    $BaselineProc = Start-ApiProcess -ExePath $BaselineBin -WorkDir $BinDir -HttpPort $ApiBaselinePort -GrpcPort $GrpcBaselinePort -DbUri $BaselineDsn -RedisUri "127.0.0.1:${RedisBaselinePort}" -OutLog $BaseOutLog -ErrLog $BaseErrLog
    $FixedProc = Start-ApiProcess -ExePath $FixedBin -WorkDir $BinDir -HttpPort $ApiFixedPort -GrpcPort $GrpcFixedPort -DbUri $FixedDsn -RedisUri "127.0.0.1:${RedisFixedPort}" -OutLog $FixOutLog -ErrLog $FixErrLog

    Wait-Health -Url "http://127.0.0.1:${ApiBaselinePort}/health" -Proc $BaselineProc -StdErrLog $BaseErrLog -StdOutLog $BaseOutLog
    Wait-Health -Url "http://127.0.0.1:${ApiFixedPort}/health" -Proc $FixedProc -StdErrLog $FixErrLog -StdOutLog $FixOutLog

    $BaselineCommit = (git -C $RepoRoot rev-parse e0e20a5).Trim()
    $FixedCommit = (git -C $RepoRoot rev-parse HEAD).Trim()
    $DirtyLines = @(git -C $RepoRoot status --porcelain | Where-Object { $_ -and ($_ -notmatch '^\s*\S+\s+artifacts/eval/') })
    if ($DirtyLines.Count -gt 0) {
        $FixedCommit = "$FixedCommit+dirty"
    }

    Write-Host "[E1] Running black-box concurrency & security driver (Part 1: S3, S4, S2)..."
    Push-Location $RepoRoot
    try {
        go run ./scripts/eval/e1_driver `
            -phase "part1" `
            -baseline-url "http://127.0.0.1:${ApiBaselinePort}" `
            -baseline-dsn $BaselineDsn `
            -baseline-commit $BaselineCommit `
            -fixed-url "http://127.0.0.1:${ApiFixedPort}" `
            -fixed-dsn $FixedDsn `
            -fixed-commit $FixedCommit `
            -webhook-secret $WebhookSecret `
            -fake-stripe-addr $FakeStripeAddr `
            -s1-rounds $S1Rounds `
            -s1-stagger-ms $S1StaggerMs `
            -s2-concurrency $S2Concurrency `
            -s3-pairs $S3Pairs `
            -s4-rounds $S4Rounds `
            -migration-tool $MigrationTool `
            -postgres-image "pgvector/pgvector:pg16" `
            -redis-image "redis:7.4-alpine" `
            -out $OutPath
        if ($LASTEXITCODE -ne 0) {
            if (Test-Path $BaseErrLog) {
                Write-Host "=== Baseline stderr tail ==="
                Get-Content $BaseErrLog -Tail 30
            }
            if (Test-Path $FixErrLog) {
                Write-Host "=== Fixed stderr tail ==="
                Get-Content $FixErrLog -Tail 30
            }
            throw "e1_driver part1 failed with exit code $LASTEXITCODE"
        }
    } finally {
        Pop-Location
    }

    Write-Host "[E1] Restarting both API processes symmetrically before Part 2 (S1)..."
    foreach ($p in @($BaselineProc, $FixedProc)) {
        if ($null -ne $p -and -not $p.HasExited) {
            Stop-Process -Id $p.Id -Force -ErrorAction SilentlyContinue
            $p.WaitForExit(5000) | Out-Null
        }
    }

    $BaselineProc = Start-ApiProcess -ExePath $BaselineBin -WorkDir $BinDir -HttpPort $ApiBaselinePort -GrpcPort $GrpcBaselinePort -DbUri $BaselineDsn -RedisUri "127.0.0.1:${RedisBaselinePort}" -OutLog $BaseOutLog -ErrLog $BaseErrLog
    $FixedProc = Start-ApiProcess -ExePath $FixedBin -WorkDir $BinDir -HttpPort $ApiFixedPort -GrpcPort $GrpcFixedPort -DbUri $FixedDsn -RedisUri "127.0.0.1:${RedisFixedPort}" -OutLog $FixOutLog -ErrLog $FixErrLog

    Wait-Health -Url "http://127.0.0.1:${ApiBaselinePort}/health" -Proc $BaselineProc -StdErrLog $BaseErrLog -StdOutLog $BaseOutLog
    Wait-Health -Url "http://127.0.0.1:${ApiFixedPort}/health" -Proc $FixedProc -StdErrLog $FixErrLog -StdOutLog $FixOutLog

    Write-Host "[E1] Running black-box concurrency & security driver (Part 2: S1 delayed webhook vs cancel)..."
    Push-Location $RepoRoot
    try {
        go run ./scripts/eval/e1_driver `
            -phase "part2" `
            -baseline-url "http://127.0.0.1:${ApiBaselinePort}" `
            -baseline-dsn $BaselineDsn `
            -baseline-commit $BaselineCommit `
            -fixed-url "http://127.0.0.1:${ApiFixedPort}" `
            -fixed-dsn $FixedDsn `
            -fixed-commit $FixedCommit `
            -webhook-secret $WebhookSecret `
            -fake-stripe-addr $FakeStripeAddr `
            -s1-rounds $S1Rounds `
            -s1-stagger-ms $S1StaggerMs `
            -s2-concurrency $S2Concurrency `
            -s3-pairs $S3Pairs `
            -s4-rounds $S4Rounds `
            -migration-tool $MigrationTool `
            -postgres-image "pgvector/pgvector:pg16" `
            -redis-image "redis:7.4-alpine" `
            -out $OutPath
        if ($LASTEXITCODE -ne 0) {
            if (Test-Path $BaseErrLog) {
                Write-Host "=== Baseline stderr tail ==="
                Get-Content $BaseErrLog -Tail 30
            }
            if (Test-Path $FixErrLog) {
                Write-Host "=== Fixed stderr tail ==="
                Get-Content $FixErrLog -Tail 30
            }
            throw "e1_driver part2 failed with exit code $LASTEXITCODE"
        }
    } finally {
        Pop-Location
    }

    Write-Host "[E1] Completed successfully. Report: $OutPath"
} finally {
    $ErrorActionPreference = "Continue"
    Write-Host "[E1] Cleaning up processes, containers, and temporary worktree..."
    foreach ($p in @($BaselineProc, $FixedProc)) {
        if ($null -ne $p -and -not $p.HasExited) {
            try { Stop-Process -Id $p.Id -Force -ErrorAction SilentlyContinue } catch {}
        }
    }
    foreach ($k in $EnvKeys) {
        [System.Environment]::SetEnvironmentVariable($k, $SavedEnv[$k], "Process")
    }
    foreach ($c in @($PgBaselineName, $PgFixedName, $RedisBaselineName, $RedisFixedName)) {
        $null = docker rm -f $c 2>&1
    }
    if (Test-Path $WorktreeDir) {
        $null = git -C $RepoRoot worktree remove --force $WorktreeDir 2>&1
    }
    $null = git -C $RepoRoot worktree prune 2>&1
    if (Test-Path $BinDir) {
        Remove-Item -Recurse -Force $BinDir -ErrorAction SilentlyContinue
    }
}
