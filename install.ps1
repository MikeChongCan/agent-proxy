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

    $name = "fleet-central_windows_$arch"
    if ($env:AGENTPROXY_BASE_URL) {
        $base = $env:AGENTPROXY_BASE_URL.TrimEnd('/')
    } elseif ($version -eq 'latest') {
        $base = "https://github.com/$repo/releases/latest/download"
    } else {
        $base = "https://github.com/$repo/releases/download/$version"
    }

    $tmp = Join-Path ([IO.Path]::GetTempPath()) ("fleet-central-" + [guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $tmp | Out-Null
    try {
        Write-Host "fleet-central: downloading $name ($version)"
        $zip = Join-Path $tmp "$name.zip"
        $sums = Join-Path $tmp 'checksums.txt'
        Invoke-WebRequest -UseBasicParsing -Uri "$base/$name.zip" -OutFile $zip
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
            Copy-Item -Force (Join-Path $tmp "$name\fleet-central.exe") $exe
        } catch {
            throw "fleet-central: cannot replace $exe (is the daemon running? stop it with: taskkill /F /IM fleet-central.exe)"
        }
        Copy-Item -Force (Join-Path $tmp "$name\README.md") $dir
        Copy-Item -Force -Recurse (Join-Path $tmp "$name\skills") $dir
        # Old names keep working: copies of the new binary (Windows has no cheap links).
        # A running old daemon locks its exe; then the copy is skipped with a warning.
        foreach ($old in 'agent-proxy.exe', 'agentproxy.exe') {
            try {
                Copy-Item -Force $exe (Join-Path $dir $old)
            } catch {
                Write-Warning "fleet-central: could not update $old (is it running?): $_"
            }
        }
        Write-Host "fleet-central: copied fleet-central.exe to agent-proxy.exe and agentproxy.exe"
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