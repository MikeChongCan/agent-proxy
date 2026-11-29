# Install agent-proxy on Windows from GitHub Releases.
#   irm https://raw.githubusercontent.com/MikeChongCan/fleet-central/main/install.ps1 | iex
# Options (environment):
#   $env:AGENTPROXY_VERSION = "v0.2.0"        a release tag (default: latest)
#   $env:AGENTPROXY_INSTALL_DIR = "C:\tools"  target folder (default: $env:LOCALAPPDATA\Programs\agent-proxy)
#   $env:AGENTPROXY_NO_MODIFY_PATH = "1"      do not add the folder to the user PATH
#   $env:AGENTPROXY_BASE_URL = "https://..."  download from a mirror (folder with the zip and checksums.txt)
& {
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue'
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

    $repo = 'MikeChongCan/fleet-central'
    $version = if ($env:AGENTPROXY_VERSION) { $env:AGENTPROXY_VERSION } else { 'latest' }
    $dir = if ($env:AGENTPROXY_INSTALL_DIR) { $env:AGENTPROXY_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA 'Programs\agent-proxy' }

    $cpu = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
    switch ($cpu) {
        'AMD64' { $arch = 'amd64' }
        'ARM64' { $arch = 'arm64' }
        default { throw "agent-proxy: unsupported CPU $cpu (amd64 and arm64 only)" }
    }

    $name = "agent-proxy_windows_$arch"
    if ($env:AGENTPROXY_BASE_URL) {
        $base = $env:AGENTPROXY_BASE_URL.TrimEnd('/')
    } elseif ($version -eq 'latest') {
        $base = "https://github.com/$repo/releases/latest/download"
    } else {
        $base = "https://github.com/$repo/releases/download/$version"
    }

    $tmp = Join-Path ([IO.Path]::GetTempPath()) ("agent-proxy-" + [guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $tmp | Out-Null
    try {
        Write-Host "agent-proxy: downloading $name ($version)"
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
        if (-not $want -or $want -ne $got) { throw 'agent-proxy: checksum mismatch, nothing installed' }

        Expand-Archive -Path $zip -DestinationPath $tmp -Force
        New-Item -ItemType Directory -Force -Path $dir | Out-Null
        $exe = Join-Path $dir 'agent-proxy.exe'
        try {
            Copy-Item -Force (Join-Path $tmp "$name\agent-proxy.exe") $exe
        } catch {
            throw "agent-proxy: cannot replace $exe (is the daemon running? stop it with: taskkill /F /IM agent-proxy.exe)"
        }
        Copy-Item -Force (Join-Path $tmp "$name\README.md") $dir
        Copy-Item -Force -Recurse (Join-Path $tmp "$name\skills") $dir
        # Upgrade path: an old install used the name "agentproxy.exe". Keep that
        # name working as a copy of the new binary.
        $oldExe = Join-Path $dir 'agentproxy.exe'
        if (Test-Path $oldExe) {
            Copy-Item -Force $exe $oldExe
            Write-Host "agent-proxy: replaced the old agentproxy.exe with a copy of agent-proxy.exe"
        }
    } finally {
        Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
    }

    $ver = & $exe version
    Write-Host "agent-proxy: installed $ver to $exe"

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
            Write-Host "agent-proxy: added $dir to your user PATH (open a new terminal to use it)"
        }
    } finally {
        $key.Close()
    }
    if (($env:Path -split ';') -notcontains $dir) { $env:Path = "$env:Path;$dir" }
}