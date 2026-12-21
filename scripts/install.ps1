& {
    $ErrorActionPreference = 'Stop'
    $PSNativeCommandUseErrorActionPreference = $false
    $url = $env:NEWAPI_BASE_URL
    if (-not $url) { throw 'Set NEWAPI_BASE_URL first.' }
    switch ($env:PROCESSOR_ARCHITECTURE) {
        'AMD64' { $arch = 'amd64' }
        'ARM64' { $arch = 'arm64' }
        default { throw 'Unsupported architecture.' }
    }
    $base = 'https://github.com/haohex/newapi-video-mcp/releases'
    $version = $env:NEWAPI_VIDEO_MCP_VERSION
    if ($version) {
        if ($version -notmatch '^[a-zA-Z0-9._-]+$' -or $version -in '.', '..') { throw 'Invalid release version.' }
        $base = "$base/download/$version"
    } else {
        $base = "$base/latest/download"
    }
    $asset = "newapi-video-mcp_windows_$arch.exe"
    $dir = Join-Path $env:LOCALAPPDATA 'Programs\newapi-video-mcp'
    $bin = Join-Path $dir 'newapi-video-mcp.exe'
    $null = New-Item -ItemType Directory -Force -Path $dir
    $tmp = Join-Path $dir ([Guid]::NewGuid().ToString())
    $null = New-Item -ItemType Directory -Path $tmp
    $protocol = [Net.ServicePointManager]::SecurityProtocol
    try {
        [Net.ServicePointManager]::SecurityProtocol = $protocol -bor [Net.SecurityProtocolType]::Tls12
        $file = Join-Path $tmp $asset
        $checks = Join-Path $tmp 'checksums.txt'
        Invoke-WebRequest -UseBasicParsing -Uri "$base/$asset" -OutFile $file
        Invoke-WebRequest -UseBasicParsing -Uri "$base/checksums.txt" -OutFile $checks
        $pattern = '^([0-9a-fA-F]{64})\s+' + [regex]::Escape($asset) + '$'
        $rows = @(Select-String -LiteralPath $checks -Pattern $pattern)
        if ($rows.Count -ne 1 -or (Get-FileHash -LiteralPath $file -Algorithm SHA256).Hash -ne $rows[0].Matches[0].Groups[1].Value) {
            throw 'SHA256 verification failed.'
        }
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

    & $bin install --base-url $url --no-prompt
    if ($LASTEXITCODE -eq 3) {
        $secret = Read-Host 'API key (New API token or CPR Client Key)' -AsSecureString
        $ptr = [Runtime.InteropServices.Marshal]::SecureStringToBSTR($secret)
        try {
            $OutputEncoding = New-Object System.Text.UTF8Encoding $false
            [Runtime.InteropServices.Marshal]::PtrToStringBSTR($ptr) | & $bin install --base-url $url --api-key-stdin
        } finally {
            [Runtime.InteropServices.Marshal]::ZeroFreeBSTR($ptr)
            $secret.Dispose()
        }
    }
    if ($LASTEXITCODE -ne 0) { throw 'Video MCP installation failed.' }
}
