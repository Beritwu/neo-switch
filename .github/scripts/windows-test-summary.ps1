param(
  [Parameter(Mandatory = $true)][string]$Log,
  [Parameter(Mandatory = $true)][string]$SummaryPath
)

$ErrorActionPreference = 'Stop'

# Native coverage that must pass on Windows; a skipped or missing test fails the job.
$required = @(
  'github.com/yldm-ai/neo-switch/internal/daemon::TestProcessAlive',
  'github.com/yldm-ai/neo-switch/internal/daemon::TestPIDReuseEndsTheFormerSession',
  'github.com/yldm-ai/neo-switch/internal/daemon::TestUnknownProcessIdentityKeepsTheSession',
  'github.com/yldm-ai/neo-switch/internal/daemon::TestNewProcessAtReusedPIDDoesNotInheritOptIn',
  'github.com/yldm-ai/neo-switch/internal/daemon::TestLoadDropsSavedOptInAfterPIDReuse',
  'github.com/yldm-ai/neo-switch/internal/daemon::TestProcessIdentityIsStableForOwnProcess',
  'github.com/yldm-ai/neo-switch/internal/daemon::TestDaemonTracksAndReclaimsRealProcess',
  'github.com/yldm-ai/neo-switch/cmd/neoswitch::TestLauncherFallsBackToTheCachedNeoSwitch',
  'github.com/yldm-ai/neo-switch/cmd/neoswitch::TestLauncherDownloadsWhenGoCannotBuild',
  'github.com/yldm-ai/neo-switch/cmd/neoswitch::TestSessionStartSaysWhenAnEarlierNeoSwitchRuns',
  'github.com/yldm-ai/neo-switch/cmd/neoswitch::TestLauncherOffWithoutNeoSwitchSaysHowToRemoveItByHand',
  'github.com/yldm-ai/neo-switch/cmd/neoswitch::TestLauncherFailsOtherCommandsWithoutNeoSwitch',
  'github.com/yldm-ai/neo-switch/cmd/neoswitch::TestLauncherAttachDelegatesToStrictlyNewerCachedBinary',
  'github.com/yldm-ai/neo-switch/cmd/neoswitch::TestHooksLeaveOtherLocalProxiesAlone',
  'github.com/yldm-ai/neo-switch/cmd/neoswitch::TestWindowsPluginDownloadVerifiesInstallsAndRunsRelease',
  'github.com/yldm-ai/neo-switch/cmd/neoswitch::TestWindowsPluginRefusesBadChecksumAndKeepsEarlierRelease',
  'github.com/yldm-ai/neo-switch/cmd/neoswitch::TestWindowsPluginOfflineWithoutCacheExplainsRecovery',
  'github.com/yldm-ai/neo-switch/cmd/neoswitch::TestWindowsPluginMissingToolsExplainRecovery',
  'github.com/yldm-ai/neo-switch/cmd/neoswitch::TestWindowsPluginExplainsUnsupportedARM64',
  'github.com/yldm-ai/neo-switch/cmd/neoswitch::TestWindowsPluginConcurrentFirstLaunch',
  'github.com/yldm-ai/neo-switch/cmd/neoswitch::TestWindowsHooksTrackClaudePIDAcrossLifecycle',
  'github.com/yldm-ai/neo-switch/cmd/neoswitch::TestWindowsHooksMapMSYSHookPIDToWindowsPID',
  'github.com/yldm-ai/neo-switch/cmd/neoswitch::TestPluginHooksJSONUsesBashAndClaudePID'
)

$passed = [ordered]@{}
$failed = [ordered]@{}
$skipped = [ordered]@{}
$failedPackages = [ordered]@{}
$outputs = @{}

if (Test-Path -LiteralPath $Log) {
  foreach ($line in Get-Content -LiteralPath $Log -Encoding UTF8) {
    if (-not $line.StartsWith('{')) { continue }
    try { $event = $line | ConvertFrom-Json } catch { continue }
    $action = [string]$event.Action
    $package = [string]$event.Package
    $test = [string]$event.Test
    if ($action -eq 'output' -and $test -ne '') {
      $key = "$package::$test"
      if (-not $outputs.ContainsKey($key)) {
        $outputs[$key] = New-Object 'System.Collections.Generic.List[string]'
      }
      $outputs[$key].Add([string]$event.Output)
      continue
    }
    if ($test -ne '') {
      $key = "$package::$test"
      switch ($action) {
        'pass' { $passed[$key] = $true }
        'fail' { $failed[$key] = $true }
        'skip' { $skipped[$key] = $true }
      }
    } elseif ($action -eq 'fail' -or $action -eq 'build-fail') {
      if ($package -ne '') { $failedPackages[$package] = $true }
    }
  }
}

function Get-SkipReason([string]$key) {
  if (-not $outputs.ContainsKey($key)) { return 'no reason recorded' }
  $lines = $outputs[$key] | Where-Object {
    $_ -match '\S' -and
    $_ -notmatch '^\s*(=== (RUN|PAUSE|CONT)|--- (PASS|FAIL|SKIP):)'
  } | ForEach-Object { ($_.Trim() -replace '\s+', ' ') } | Select-Object -Unique
  if (-not $lines) { return 'no reason recorded' }
  return ($lines -join ' ')
}

$lines = New-Object 'System.Collections.Generic.List[string]'
function Add-Line([string]$text) {
  $lines.Add($text)
}

$runner = if ($env:RUNNER_OS) { $env:RUNNER_OS } else { [System.Environment]::OSVersion.VersionString }
Add-Line '## Windows native tests'
Add-Line ''
Add-Line "- Platform: $runner x64, Go native test job on windows-latest"
Add-Line ''
Add-Line '| Metric | Count |'
Add-Line '|---|---|'
Add-Line "| Passed | $($passed.Count) |"
Add-Line "| Failed | $($failed.Count) |"
Add-Line "| Skipped | $($skipped.Count) |"
Add-Line "| Packages failed | $($failedPackages.Count) |"
Add-Line ''
Add-Line 'Test counts include subtests.'

$missingRequired = @()
foreach ($name in $required) {
  if (-not $passed.Contains($name)) { $missingRequired += $name }
}
Add-Line ''
Add-Line "Required native tests: $($required.Count - $missingRequired.Count)/$($required.Count) passed."
if ($missingRequired.Count -gt 0) {
  Add-Line ''
  Add-Line 'Required native tests not passed:'
  foreach ($name in $missingRequired) {
    $state = if ($skipped.Contains($name)) { 'skipped' } elseif ($failed.Contains($name)) { 'failed' } else { 'missing' }
    Add-Line "- ``$name`` ($state)"
  }
}

if ($skipped.Count -gt 0) {
  Add-Line ''
  Add-Line 'Skipped tests and reasons:'
  foreach ($key in $skipped.Keys) {
    Add-Line "- ``$key``: $(Get-SkipReason $key)"
  }
}

if ($failed.Count -gt 0) {
  Add-Line ''
  Add-Line 'Failed tests:'
  foreach ($key in $failed.Keys) {
    Add-Line "- ``$key``"
  }
}

if ($failedPackages.Count -gt 0) {
  Add-Line ''
  Add-Line 'Failed packages:'
  foreach ($package in $failedPackages.Keys) {
    Add-Line "- ``$package``"
  }
}

$exitCode = 0
if (($passed.Count + $failed.Count + $skipped.Count) -eq 0) {
  Add-Line ''
  Add-Line 'No test results were recorded.'
  $exitCode = 1
}
if ($passed.Count -eq 0 -or $failed.Count -gt 0 -or $failedPackages.Count -gt 0 -or $missingRequired.Count -gt 0) {
  $exitCode = 1
}

foreach ($line in $lines) { Write-Output $line }
if ($SummaryPath) {
  Add-Content -LiteralPath $SummaryPath -Value $lines -Encoding UTF8
}
exit $exitCode
