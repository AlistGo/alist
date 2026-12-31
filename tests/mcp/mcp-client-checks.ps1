#requires -Version 7.2
# Only called by mcp-upgrade.ps1 -ClientChecks on its ephemeral installation.
if(!$ClientChecks -or !$p -or $p.HasExited -or $base -ne "http://127.0.0.1:$port" -or !$mount){
  throw 'Run mcp-upgrade.ps1 -ClientChecks'
}
$headers=@{}
$headers.Authorization=(Invoke-AlistDemoApi POST 'auth/login' @{username='admin';password=$secret}).token
$setting=Invoke-AlistDemoApi GET 'admin/setting/get?key=search_index'
$setting.value='database_non_full_text'
$null=Invoke-AlistDemoApi POST 'admin/setting/save' @($setting)
$null=Invoke-AlistDemoApi POST 'admin/index/build' @{}
for($i=0;$i -lt 80;$i++){
  Start-Sleep -Milliseconds 150
  $progress=Invoke-AlistDemoApi GET 'admin/index/progress'
  if($progress.is_done -and $progress.obj_count -ge 4){break}
}
if(!$progress.is_done -or $progress.error -or $progress.obj_count -lt 4){throw 'Index did not finish'}
$headers=@{Authorization=$login.token}
$project="$root/project"
$archive="$root/archive"
$report="$project/report.txt"
$allOps=@('browse','read_text','analyze')
$mine='me/mcp-keys'
$until=[datetime]::UtcNow.AddMinutes(10)
$sample=New-SampleConnection $until @($project,$archive) $allOps
$route="$mine/$($sample.metadata.id)"
Connect-SampleClient $sample.key
$originalSID=$h.'Mcp-Session-Id'
$browse=@('fs_get','fs_list','fs_search')
Test-SampleTools ($browse+@('fs_read_text','fs_search_content','fs_directory_usage','fs_find_duplicates','fs_largest_files'))
$listing=Invoke-SampleTool fs_list @{path=$root}
if($listing.total -ne 2 -or $listing.content.name -cnotcontains 'project' -or $listing.content.name -cnotcontains 'archive'){throw 'Root isolation mismatch'}
$found=Invoke-SampleTool fs_search @{path='/';keywords='report'}
if($found.content.Count -ne 2 -or $found.content.path -cnotcontains $report -or $found.content.path -cnotcontains "$archive/report-old.txt"){throw 'Filename search mismatch'}
$match=Invoke-SampleTool fs_search_content @{path='/';keywords='星河'}
if($match.matches.Count -ne 1 -or $match.matches[0].path -cne $report -or $match.coverage -ne 'complete'){throw 'Content match mismatch'}
$read=Invoke-SampleTool fs_read_text @{path=$report}
if($read.text -cne (Get-Content -Raw -LiteralPath "$mount/project/report.txt") -or $read.truncated){throw 'Text mismatch'}
$usage=Invoke-SampleTool fs_directory_usage @{path='/'}
if($usage.coverage -ne 'complete' -or $usage.totals.files -ne 3 -or $usage.totals.known_bytes -ne ($read.total_bytes+7)){throw 'Usage mismatch'}
$largest=Invoke-SampleTool fs_largest_files @{path='/';limit=1}
if($largest.files.Count -ne 1 -or $largest.files[0].path -cne $report){throw 'Largest file mismatch'}
Invoke-SampleTool fs_read_text @{path="$root/project2/report-hidden.txt"} -Denied
Invoke-SampleTool fs_directory_usage @{path="$root/project2"} -Denied
Write-Output 'PASS: user scope, filename and content search, UTF-8 read, exact usage, largest file, sibling denied'
$null=Invoke-AlistDemoApi PUT "${route}?revision=0" @{label='Client smoke';roots=@($project);operations=@('browse');policy_version=1;expires_at=$until.ToString('o')}
Test-SampleTools $browse
Invoke-SampleTool fs_read_text @{path=$report} -Denied
Invoke-SampleTool fs_get @{path="$archive/report-old.txt"} -Denied
$found=Invoke-SampleTool fs_search @{path='/';keywords='report'}
if($found.content.Count -ne 1 -or $found.content[0].path -cne $report){throw 'Search did not narrow'}
$connection=((Invoke-AlistDemoRpc 5 'resources/read' @{uri='alist://connection'}).Content | ConvertFrom-Json).result.contents[0].text | ConvertFrom-Json
if($connection.mode -ne 'limited' -or $connection.operations.Count -ne 1 -or $connection.operations[0] -ne 'browse' -or
   $connection.roots.Count -ne 1 -or $connection.roots[0] -cne $project){throw 'Resource did not narrow'}
$null=Invoke-AlistDemoApi PUT "$route/state?revision=1" @{paused=$true;policy_version=1}
Test-BlockedConnection $sample.key $originalSID
$null=Invoke-AlistDemoApi PUT "$route/state?revision=2" @{paused=$false;policy_version=1}
Connect-SampleClient $sample.key
Test-SampleTools $browse
Write-Output 'PASS: live scope reduction, pause, resume and reconnect'
$grace=Invoke-AlistDemoApi POST "$route/rotate?revision=3" @{grace=$true}
Test-SampleTools $browse
Connect-SampleClient $grace.key
Test-SampleTools $browse
$graceSID=$h.'Mcp-Session-Id'
$latest=Invoke-AlistDemoApi POST "$route/rotate?revision=4" @{grace=$false}
Test-BlockedConnection $sample.key $originalSID
Test-BlockedConnection $grace.key $graceSID
Connect-SampleClient $latest.key
Test-SampleTools $browse
$null=Invoke-AlistDemoApi DELETE $route
Test-BlockedConnection $latest.key $h.'Mcp-Session-Id'
Write-Output 'PASS: grace rotation, immediate rotation, reconnect and revocation'
$deadline=[datetime]::UtcNow.AddSeconds(4)
$short=New-SampleConnection $deadline @($project) $allOps
Connect-SampleClient $short.key
$null=Invoke-SampleTool fs_get @{path=$report}
Start-Sleep -Milliseconds ([math]::Max(0,($deadline-[datetime]::UtcNow).TotalMilliseconds+200))
Test-BlockedConnection $short.key $h.'Mcp-Session-Id'
Write-Output 'PASS: real expiry rejects the active session and a fresh initialize'
