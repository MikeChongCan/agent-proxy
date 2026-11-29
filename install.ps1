# Install fleet-central on Windows from GitHub Releases.
#   irm https://raw.githubusercontent.com/MikeChongCan/fleet-central/main/install.ps1 | iex
# Options (environment):
#   $env:AGENTPROXY_VERSION = "v0.2.0"        a release tag (default: latest)
#   $env:AGENTPROXY_INSTALL_DIR = "C:\tools"  target folder (default: $env:LOCALAPPDATA\Programs\fleet-central, or the old Programs\agent-proxy if it exists)
#   $env:AGENTPROXY_NO_MODIFY_PATH = "1"      do not add the folder to the user PATH
#   $env:AGENTPROXY_BASE_URL = "https://..."  download from a mirror (folder with the zip and checksums.txt)
& {
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue'
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

    $repo = 'MikeChongCan/fleet-central'
    $version = if ($env:AGENTPROXY_VERSION) { $env:AGENTPROXY_VERSION } else { 'latest' }
    $dir = if ($env:AGENTPROXY_INSTALL_DIR) { $env:AGENTPROXY_INSTALL_DIR } else {
        # an old install lives in Programs\agent-proxy: upgrade it in place, so its folder stays on PATH
        $oldDir = Join-Path $env:LOCALAPPDATA 'Programs\agent-proxy'
        if (Test-Path $oldDir) { $oldDir } else { Join-Path $env:LOCALAPPDATA 'Programs\fleet-central' }
    }

    $cpu = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
    switch ($cpu) {
        'AMD64' { $arch = 'amd64' }
        'ARM64' { $arch = 'arm64' }
        default { throw "fleet-central: unsupported CPU $cpu (amd64 and arm64 only)" }
    }

    if ($env:AGENTPROXY_BASE_URL) {
        $base = $env:AGENTPROXY_BASE_URL.TrimEnd('/')
    } elseif ($version -eq 'latest') {
        $base = "https://github.com/$repo/releases/latest/download"
    } else {
        $base = "https://github.com/$repo/releases/download/$version"
    }

    # Download a file; return 404 when the server says so (a release older than
    # the rename), 200 on success. Any other failure is thrown.
    function Get-File($uri, $out) {
        try {
            Invoke-WebRequest -UseBasicParsing -Uri $uri -OutFile $out
            return 200
        } catch {
            $resp = $_.Exception.Response
            if ($resp -and [int]$resp.StatusCode -eq 404) { return 404 }
            throw
        }
    }

    # A running exe cannot be overwritten or deleted, but it can be renamed:
    # move it to <path>.old (an older .old is removed first; a locked one is
    # skipped for .old2 .. .old9). Returns the new place, or $null if nothing was there.
    function Move-Aside($path) {
        if (-not (Test-Path $path)) { return $null }
        foreach ($suffix in '.old', '.old2', '.old3', '.old4', '.old5', '.old6', '.old7', '.old8', '.old9') {
            $aside = "$path$suffix"
            Remove-Item -Force $aside -ErrorAction SilentlyContinue
            if (Test-Path $aside) { continue }
            try { Move-Item -Force -Path $path -Destination $aside -ErrorAction Stop; return $aside } catch { continue }
        }
        throw "cannot move $path aside (is it locked?)"
    }

    # Put $src at $dst. The old file is moved aside first; if the copy fails it is moved back.
    function Install-Exe($src, $dst) {
        $aside = Move-Aside $dst
        try {
            Copy-Item -Force $src $dst -ErrorAction Stop
        } catch {
            if ($aside -and -not (Test-Path $dst)) { Move-Item -Force -Path $aside -Destination $dst -ErrorAction SilentlyContinue }
            throw
        }
    }

    $tmp = Join-Path ([IO.Path]::GetTempPath()) ("fleet-central-" + [guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $tmp | Out-Null
    try {
        # The archive is <cmd>_windows_<arch> with <cmd>.exe. Releases from before the
        # rename publish other names: v0.4.0 agent-proxy_*, v0.1.0 to v0.3.0 agentproxy_*.
        # Try the new name first; a 404 means "try the next one".
        $code = 0
        foreach ($cmd in 'fleet-central', 'agent-proxy', 'agentproxy') {
            $name = "${cmd}_windows_$arch"
            $binName = "$cmd.exe"
            if ($cmd -eq 'fleet-central') {
                Write-Host "fleet-central: downloading $name ($version)"
            } else {
                Write-Host "fleet-central: no fleet-central archive in this release, trying $name"
            }
            $zip = Join-Path $tmp "$name.zip"
            $code = Get-File "$base/$name.zip" $zip
            if ($code -ne 404) { break }
        }
        if ($code -ne 200) { throw "fleet-central: download failed: HTTP $code for $base/$name.zip (is the release $version published?)" }
        $sums = Join-Path $tmp 'checksums.txt'
        Invoke-WebRequest -UseBasicParsing -Uri "$base/checksums.txt" -OutFile $sums

        $want = $null
        foreach ($line in Get-Content $sums) {
            $parts = $line -split '\s+', 2
            if ($parts.Count -eq 2 -and $parts[1].TrimStart('*') -eq "$name.zip") { $want = $parts[0].ToLower() }
        }
        $got = (Get-FileHash -Algorithm SHA256 -Path $zip).Hash.ToLower()
        if (-not $want -or $want -ne $got) { throw 'fleet-central: checksum mismatch, nothing installed' }

        Expand-Archive -Path $zip -DestinationPath $tmp -Force
        New-Item -ItemType Directory -Force -Path $dir | Out-Null
        $exe = Join-Path $dir 'fleet-central.exe'
        try {
            Install-Exe (Join-Path $tmp "$name\$binName") $exe
        } catch {
            throw "fleet-central: cannot replace $exe ($_)"
        }
        if (Test-Path (Join-Path $tmp "$name\README.md")) { Copy-Item -Force (Join-Path $tmp "$name\README.md") $dir }
        if (Test-Path (Join-Path $tmp "$name\skills")) { Copy-Item -Force -Recurse (Join-Path $tmp "$name\skills") $dir }
        # Old names keep working: copies of the new binary (Windows has no cheap links).
        # A running old daemon keeps its renamed file; a copy that still fails is a warning.
        $copied = @()
        foreach ($oldName in 'agent-proxy.exe', 'agentproxy.exe') {
            try {
                Install-Exe $exe (Join-Path $dir $oldName)
                $copied += $oldName
            } catch {
                Write-Warning "fleet-central: could not update $oldName (is it running?): $_"
            }
        }
        if ($copied.Count -gt 0) {
            Write-Host "fleet-central: copied fleet-central.exe to $($copied -join ' and ')"
        }
    } finally {
        Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
    }

    $ver = & $exe version
    Write-Host "fleet-central: installed $ver to $exe"

    if ($env:AGENTPROXY_NO_MODIFY_PATH) { return }
    # Read and write the raw registry value, so %VARS% in the user PATH stay unexpanded.
    $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
    try {
        $userPath = [string]$key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
        $entries = @($userPath -split ';' | Where-Object { $_ -ne '' })
        if ($entries -notcontains $dir) {
            $key.SetValue('Path', (($entries + $dir) -join ';'), [Microsoft.Win32.RegistryValueKind]::ExpandString)
            # Tell Explorer and new terminals that the environment changed.
            [Environment]::SetEnvironmentVariable('AGENTPROXY_INSTALL_TMP', '1', 'User')
            [Environment]::SetEnvironmentVariable('AGENTPROXY_INSTALL_TMP', $null, 'User')
            Write-Host "fleet-central: added $dir to your user PATH (open a new terminal to use it)"
        }
    } finally {
        $key.Close()
    }
    if (($env:Path -split ';') -notcontains $dir) { $env:Path = "$env:Path;$dir" }
}