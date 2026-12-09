$ErrorActionPreference = 'Stop'
$projectRoot = Split-Path -Parent $PSScriptRoot
Set-Location -LiteralPath $projectRoot

$version = (Get-Content -LiteralPath VERSION -Raw).Trim()
if ($version -notmatch '^\d+\.\d+\.\d+$') { throw 'Invalid VERSION' }
if ($env:GITHUB_REF_TYPE -eq 'tag' -and $env:GITHUB_REF_NAME -ne "v$version") { throw 'Tag must match VERSION' }
if ((Get-Content -LiteralPath wails.json -Raw | ConvertFrom-Json).info.productVersion -ne $version) { throw 'Version mismatch' }

New-Item -ItemType Directory -Force bin,build/windows,.tools/bin | Out-Null

& go mod tidy
if ($LASTEXITCODE -ne 0) { throw 'MTS Link Go dependencies failed' }
& go test ./internal/...
if ($LASTEXITCODE -ne 0) { throw 'Desktop backend tests failed' }
& go test ./cmd/mtslink-client
if ($LASTEXITCODE -ne 0) { throw 'MTS Link client tests failed' }
& go build -trimpath -ldflags '-s -w' -o bin/mtslink-client.exe ./cmd/mtslink-client
if ($LASTEXITCODE -ne 0) { throw 'MTS Link client build failed' }

& go -C packet-proxy mod download
if ($LASTEXITCODE -ne 0) { throw 'Packet proxy dependencies failed' }
& go -C packet-proxy test ./...
if ($LASTEXITCODE -ne 0) { throw 'Packet proxy tests failed' }
& go -C packet-proxy build -trimpath -ldflags '-s -w' -o ../bin/packet-proxy.exe .
if ($LASTEXITCODE -ne 0) { throw 'Packet proxy build failed' }

& go run scripts/package.go wintun
if ($LASTEXITCODE -ne 0) { throw 'Official Wintun download or SHA-256 verification failed' }

Copy-Item -LiteralPath assets/icons/CS_logo.png -Destination build/appicon.png -Force
Copy-Item -LiteralPath assets/icons/CSQTT.ico -Destination build/windows/icon.ico -Force

$wails = Join-Path $projectRoot '.tools/bin/wails.exe'
if (-not (Test-Path -LiteralPath $wails)) {
 $previousGoBin = $env:GOBIN
 try {
  $env:GOBIN = Split-Path -Parent $wails
  & go install github.com/wailsapp/wails/v2/cmd/wails@v2.16.0
  if ($LASTEXITCODE -ne 0) { throw 'Wails install failed' }
 } finally { $env:GOBIN = $previousGoBin }
}

Push-Location frontend
try {
 if (-not (Test-Path node_modules)) {
  & npm.cmd ci --no-audit --no-fund
  if ($LASTEXITCODE -ne 0) { throw 'Frontend install failed' }
 }
 & npm.cmd run build
 if ($LASTEXITCODE -ne 0) { throw 'Frontend build failed' }
} finally { Pop-Location }

& $wails build -s -skipbindings -trimpath -platform windows/amd64 -webview2 embed
if ($LASTEXITCODE -ne 0) { throw 'Wails build failed' }

$packageDir = Join-Path $projectRoot 'dist/CSQTT-MTS'
if (Test-Path -LiteralPath $packageDir) {
 $resolvedPackage = (Resolve-Path -LiteralPath $packageDir).Path
 if (-not $resolvedPackage.StartsWith($projectRoot + [IO.Path]::DirectorySeparatorChar, [StringComparison]::OrdinalIgnoreCase)) { throw 'Package must stay inside workspace' }
 Remove-Item -LiteralPath $resolvedPackage -Recurse -Force
}
New-Item -ItemType Directory -Force "$packageDir/bin","$packageDir/_internal" | Out-Null
Copy-Item -LiteralPath build/bin/CSQTT-MTS.exe -Destination $packageDir -Force
foreach ($file in @('mtslink-client.exe','packet-proxy.exe','wintun.dll')) {
 Copy-Item -LiteralPath "bin/$file" -Destination "$packageDir/bin" -Force
}
Copy-Item -LiteralPath "$env:SystemRoot/System32/vcruntime140.dll" -Destination "$packageDir/bin/VCRUNTIME140.dll" -Force
Copy-Item -LiteralPath VERSION -Destination "$packageDir/_internal" -Force

& go run scripts/package.go notices $packageDir
if ($LASTEXITCODE -ne 0) { throw 'Third-party notices collection failed' }
$smoke = Start-Process -FilePath "$packageDir/CSQTT-MTS.exe" -ArgumentList '--smoke' -WindowStyle Hidden -PassThru
if (-not $smoke.WaitForExit(15000)) { $smoke.Kill(); throw 'GUI startup timeout' }
if ($smoke.ExitCode -ne 0) { throw 'GUI startup failed' }

& go run scripts/package.go zip $packageDir "CSQTT-MTS-v$version-Win10-x64.zip"
if ($LASTEXITCODE -ne 0) { throw 'ZIP packaging failed' }
