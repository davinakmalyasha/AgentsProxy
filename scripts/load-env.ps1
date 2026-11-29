param([string]$EnvFile = ".env")

# Parse KEY=VALUE only; never evaluate the file. Matches
# scripts/load-env.sh, including the quote stripping that the old
# version omitted (values arrived with literal quotes and broke DSNs).
if (-not (Test-Path -LiteralPath $EnvFile)) { return }

Get-Content -LiteralPath $EnvFile | ForEach-Object {
    $line = $_.Trim()
    if ($line -eq "" -or $line.StartsWith("#")) { return }
    if ($line.StartsWith("export ")) { $line = $line.Substring(7).Trim() }
    $eq = $line.IndexOf("=")
    if ($eq -lt 1) { return }
    $k = $line.Substring(0, $eq).Trim()
    if ($k -notmatch '^[A-Za-z_][A-Za-z0-9_]*$') { return }
    $v = $line.Substring($eq + 1).Trim()
    $quoted = $false
    if ($v.Length -ge 2) {
        $first = $v.Substring(0, 1)
        $last = $v.Substring($v.Length - 1, 1)
        if (($first -eq '"' -and $last -eq '"') -or ($first -eq "'" -and $last -eq "'")) {
            $v = $v.Substring(1, $v.Length - 2)
            $quoted = $true
        }
    }
    if (-not $quoted) {
        # Match load-env.sh: only an unquoted trailing " # comment" is removed.
        $comment = $v.IndexOf(" #")
        if ($comment -ge 0) { $v = $v.Substring(0, $comment).TrimEnd() }
    }
    Set-Item -Path "Env:$k" -Value $v
}
