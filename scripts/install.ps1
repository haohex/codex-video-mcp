& {
    $ErrorActionPreference = 'Stop'
    $PSNativeCommandUseErrorActionPreference = $false
    $url = $env:CODEX_VIDEO_BASE_URL
    if (-not $url -and -not $env:CODEX_VIDEO_API_KEY) { $url = $env:NEWAPI_BASE_URL }
    if (-not $url) { throw 'Set CODEX_VIDEO_BASE_URL first.' }
    switch ($env:PROCESSOR_ARCHITECTURE) {
        'AMD64' { $arch = 'amd64' }
        'ARM64' { $arch = 'arm64' }
        default { throw 'Unsupported architecture.' }
    }
    $base = 'https://github.com/haohex/codex-video-mcp/releases'
    $version = $env:CODEX_VIDEO_MCP_VERSION
    if (-not $version) { $version = $env:NEWAPI_VIDEO_MCP_VERSION }
    if ($version) {
        if ($version -notmatch '^[a-zA-Z0-9._-]+$' -or $version -in '.', '..') { throw 'Invalid release version.' }
        $base = "$base/download/$version"
    } else {
        $base = "$base/latest/download"
    }
    $asset = "codex-video-mcp_windows_$arch.exe"
    $dir = Join-Path $env:LOCALAPPDATA 'Programs\codex-video-mcp'
    $bin = Join-Path $dir 'codex-video-mcp.exe'
    $null = New-Item -ItemType Directory -Force -Path $dir
    $tmp = Join-Path $dir ('.codex-video-' + [Guid]::NewGuid().ToString())
    $null = New-Item -ItemType Directory -Path $tmp
    $protocol = [Net.ServicePointManager]::SecurityProtocol
    $color = -not [Console]::IsOutputRedirected -and -not $env:NO_COLOR -and $env:TERM -ne 'dumb' -and ($env:WT_SESSION -or $env:TERM_PROGRAM)
    function Write-Step($symbol, $plain, $shade, $message) {
        if ($color) {
            Write-Host "  $symbol" -ForegroundColor $shade -NoNewline
            Write-Host " $message"
        } else {
            Write-Host "  $plain $message"
        }
    }
    try {
        [Net.ServicePointManager]::SecurityProtocol = $protocol -bor [Net.SecurityProtocolType]::Tls12
        $file = Join-Path $tmp $asset
        $checks = Join-Path $tmp 'checksums.txt'
        Write-Step ([char]0x203a) '[..]' Cyan "Downloading codex-video-mcp (windows/$arch)"
        Invoke-WebRequest -UseBasicParsing -Uri "$base/$asset" -OutFile $file
        Invoke-WebRequest -UseBasicParsing -Uri "$base/checksums.txt" -OutFile $checks
        $pattern = '^([0-9a-fA-F]{64})\s+' + [regex]::Escape($asset) + '$'
        $rows = @(Select-String -LiteralPath $checks -Pattern $pattern)
        if ($rows.Count -ne 1 -or (Get-FileHash -LiteralPath $file -Algorithm SHA256).Hash -ne $rows[0].Matches[0].Groups[1].Value) {
            throw 'SHA256 verification failed.'
        }
        Write-Step ([char]0x2713) '[ok]' Green 'Downloaded and verified (sha256)'
        if ([System.IO.File]::Exists($bin)) {
            try {
                [System.IO.File]::Replace($file, $bin, (Join-Path $tmp 'previous.exe'))
            } catch {
                throw 'Quit Codex and run the installer again'
            }
        } else {
            [System.IO.File]::Move($file, $bin)
        }
    } finally {
        [Net.ServicePointManager]::SecurityProtocol = $protocol
        Remove-Item -LiteralPath $tmp -Force -Recurse
    }

    if (($env:Path -split ';') -notcontains $dir) {
        $display = $dir
        if ($dir.StartsWith("$HOME\", [StringComparison]::OrdinalIgnoreCase)) { $display = '~' + $dir.Substring($HOME.Length) }
        $tip = "  Tip: add $display to PATH to run codex-video-mcp directly"
        if ($color) { Write-Host $tip -ForegroundColor DarkGray } else { Write-Host $tip }
    }
    $cleanupArgs = @()
    $oldDir = Join-Path $env:LOCALAPPDATA 'Programs\newapi-video-mcp'
    $old = Join-Path $oldDir 'newapi-video-mcp.exe'
    try {
        if (Test-Path -LiteralPath $oldDir) {
            if ((Get-Item -Force -LiteralPath $oldDir).Attributes -band [IO.FileAttributes]::ReparsePoint) {
                Write-Warning "Skipping redirected directory $oldDir"
            } elseif (Test-Path -LiteralPath $old -PathType Leaf) {
                if ((Get-Item -Force -LiteralPath $old).Attributes -band [IO.FileAttributes]::ReparsePoint) {
                    Write-Warning "Skipping redirected file $old"
                } else {
                    $cleanupArgs = @('--remove-legacy-binary')
                }
            }
        }
    } catch {
        Write-Warning "Check the previous binary manually: $old"
    }
    $previousLookup = $env:CODEX_VIDEO_MCP_PS_LOOKUP
    try {
        $env:CODEX_VIDEO_MCP_PS_LOOKUP = '1'
        & $bin install --base-url $url --no-prompt @cleanupArgs
    } finally {
        $env:CODEX_VIDEO_MCP_PS_LOOKUP = $previousLookup
    }
    if ($LASTEXITCODE -eq 3) {
        $secret = Read-Host 'Paste your API key (New API token or CPR Client Key, input hidden)' -AsSecureString
        $ptr = [Runtime.InteropServices.Marshal]::SecureStringToBSTR($secret)
        try {
            $OutputEncoding = New-Object System.Text.UTF8Encoding $false
            [Runtime.InteropServices.Marshal]::PtrToStringBSTR($ptr) | & $bin install --base-url $url --api-key-stdin @cleanupArgs
        } finally {
            [Runtime.InteropServices.Marshal]::ZeroFreeBSTR($ptr)
            $secret.Dispose()
        }
    }
    if ($LASTEXITCODE -ne 0) { throw 'Video MCP installation failed.' }
}
