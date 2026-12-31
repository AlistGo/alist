#requires -Version 7.2
# Run only in the isolated SQLite + Local installation from mcp-upgrade.ps1.
if(!$ReviewChecks -or !$p -or $p.HasExited -or $base -ne "http://127.0.0.1:$port" -or
   !$mount -or $mount.Parent.FullName -ne $testDir.FullName -or $r.id -le 3 -or $root -ne '/Local'){
  throw 'Run mcp-upgrade.ps1 -ReviewChecks'
}
$dir=New-Item -ItemType Directory -Path (Join-Path $mount.FullName 'review')
$folder="$root/review"
$mine='me/mcp-keys'
$headers=@{}
$adminToken=(Invoke-AlistDemoApi POST 'auth/login' @{username='admin';password=$secret}).token
$headers.Authorization=$login.token
function Set-SampleRole([int]$permission){
  $headers=@{Authorization=$adminToken}
  $null=Invoke-AlistDemoApi POST 'admin/role/update' @{id=$r.id;name=$roleName;permission_scopes=@(@{path=$root;permission=$permission});default=$false}
}
# MCP access and management, write, rename, move, copy. No remove permission.
$reviewPermission=32768+65536+8+16+32+64
$ops=@('browse','request_mkdir','request_organize','request_write')
$expires=[datetime]::UtcNow.AddMinutes(12)
function Get-SampleTree {
  $entries=foreach($item in (Get-ChildItem -LiteralPath $mount.FullName -Recurse -Force | Sort-Object FullName)){
    $relative=[IO.Path]::GetRelativePath($mount.FullName,$item.FullName)
    if($item.PSIsContainer){"D $relative"}else{"F $relative $((Get-FileHash -LiteralPath $item.FullName).Hash)"}
  }
  return ($entries -join '|')
}
function Assert-SampleUnchanged($snapshot){
  if((Get-SampleTree) -cne $snapshot){throw 'Unexpected change to the test mount'}
}
function Assert-SampleFile($relative,$expected){
  $file=Join-Path $dir.FullName $relative
  if(!(Test-Path -LiteralPath $file -PathType Leaf) -or
    [Convert]::ToBase64String([IO.File]::ReadAllBytes($file)) -cne [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($expected))){
    throw "Incorrect file or bytes at $relative"
  }
}
function New-SamplePlan($operation,$parameters){
  $before=Get-SampleTree
  $plan=Invoke-SampleTool "fs_plan_$operation" $parameters
  if($plan.state -ne 'pending' -or !$plan.task_id -or $plan.key_id -ne $reviewKey.metadata.id -or !$plan.items.Count){
    throw "No pending $operation proposal: $($plan.state) $($plan.items.state)"
  }
  $id=$plan.task_id
  $summary=@(Invoke-AlistDemoApi GET "$mine/tasks" | Where-Object task_id -CEQ $id)
  if($summary.Count -ne 1 -or $summary[0].operation -ne $operation -or $summary[0].state -ne 'pending' -or
     ($summary | ConvertTo-Json -Depth 6).Contains($folder)){throw "Bad $operation task summary"}
  $preview=@(Invoke-AlistDemoApi GET "${plans}?task_id=$id")
  if($preview.Count -ne 1 -or $preview[0].task_id -cne $id -or $preview[0].items.Count -ne $plan.items.Count){throw 'Task detail mismatch'}
  for($i=0;$i -lt $plan.items.Count;$i++){
    $item=$plan.items[$i]
    $web=$preview[0].items[$i]
    if($item.state -ne 'ready' -or $web.source -cne $item.source -or $web.target -cne $item.target -or !$item.target){throw 'Task path mismatch'}
  }
  $status=Invoke-SampleTool fs_task_status @{task_id=$id}
  if($status.state -ne 'pending' -or $status.text -or $plan.text){throw 'Unexpected pending status or exposed draft'}
  if($operation -eq 'text' -and $preview[0].text -cne $parameters.text){throw 'Draft content mismatch'}
  Assert-SampleUnchanged $before
  return $plan
}
function Wait-SampleTask($plan,$expected){
  $id=$plan.task_id
  for($i=0;$i -lt 100;$i++){
    $status=Invoke-SampleTool fs_task_status @{task_id=$id}
    if($status.state -notin 'running','queued'){break}
    Start-Sleep -Milliseconds 60
  }
  if($status.state -ne $expected){throw "$($plan.operation) task expected $expected, got $($status.state) $($status.items.state)"}
  $detail=Invoke-AlistDemoApi GET "${plans}?task_id=$id"
  $summary=Invoke-AlistDemoApi GET "$mine/tasks" | Where-Object task_id -CEQ $id
  if($detail.state -ne $expected -or $summary.state -ne $expected -or $detail.text -or
     $summary.total -ne $plan.items.Count -or $summary.succeeded -ne @($status.items | Where-Object state -EQ succeeded).Count){
    throw 'Task status, private preview and overview disagree'
  }
  if($expected -eq 'succeeded' -and $summary.succeeded -ne $summary.total){throw 'Incomplete execution'}
  return $status
}
function Get-SampleApprovalRoute($plan){
  $route="$plans/$($plan.task_id)/approve"
  if($plan.operation){$route+="?operation=$($plan.operation)"}
  return $route
}
function Approve-SamplePlan($plan,$expected='succeeded'){
  $route=Get-SampleApprovalRoute $plan
  $queued=Invoke-AlistDemoApi POST $route
  if($queued.state -ne 'queued' -or $queued.text){throw 'Expected queue receipt without draft'}
  $null=Invoke-AlistDemoApi POST $route $null 409
  $result=Wait-SampleTask $plan $expected
  $null=Invoke-AlistDemoApi POST $route $null 409
  return $result
}
function Test-SampleDoubleApproval($plan){
  $uri="$base/api/$(Get-SampleApprovalRoute $plan)"
  $handler=[Net.Http.HttpClientHandler]::new()
  $handler.UseProxy=$false
  $handler.AllowAutoRedirect=$false
  $client=[Net.Http.HttpClient]::new($handler)
  try{
    $client.Timeout=[TimeSpan]::FromSeconds(10)
    $null=$client.DefaultRequestHeaders.TryAddWithoutValidation('Authorization',[string]$headers.Authorization)
    $a=$client.PostAsync($uri,$null)
    $b=$client.PostAsync($uri,$null)
    $codes=foreach($pending in @($a,$b)){
      $reply=$pending.GetAwaiter().GetResult()
      try{($reply.Content.ReadAsStringAsync().GetAwaiter().GetResult() | ConvertFrom-Json).code}finally{$reply.Dispose()}
    }
    if((($codes | Sort-Object) -join ',') -ne '200,409'){throw "Expected one successful approval, got $codes"}
    $null=Wait-SampleTask $plan succeeded
  }finally{$client.Dispose()}
}
$reviewKey=$null
try{
  Set-SampleRole $reviewPermission
  $reviewKey=New-SampleConnection $expires @($folder) $ops
  $keyRoute="$mine/$($reviewKey.metadata.id)"
  $plans="$keyRoute/plans"
  Connect-SampleClient $reviewKey.key
  Test-SampleTools @('fs_get','fs_list','fs_search','fs_plan_mkdir','fs_plan_move','fs_plan_organize','fs_plan_rename','fs_plan_copy','fs_plan_text','fs_task_status')
  $content='隔离验收：仅处理此模拟文件。'
  Set-Content -LiteralPath "$dir/report.txt" -Value $content -NoNewline -Encoding utf8NoBOM
  $plan=New-SamplePlan mkdir @{base_dir=$folder;paths=@('docs/inbox','docs/archive')}
  $before=Get-SampleTree
  # Only the owner can review. Even the administrator's own task list is separate.
  & {
    $headers=@{Authorization=$adminToken}
    $otherTasks=@(Invoke-AlistDemoApi GET "$mine/tasks")
    if($otherTasks.task_id -ccontains $plan.task_id){throw 'Task visible to a different account'}
    $null=Invoke-AlistDemoApi POST (Get-SampleApprovalRoute $plan) $null 404
  }
  $null=Invoke-AlistDemoApi POST "$plans/$($plan.task_id)/approve?operation=rename" $null 409
  $null=Invoke-AlistDemoApi POST "$plans/$($plan.task_id)/approve" $null 409
  Assert-SampleUnchanged $before
  $null=Approve-SamplePlan $plan
  foreach($name in 'inbox','archive'){
    if(!(Test-Path "$dir/docs/$name" -PathType Container)){throw 'Missing approved folder'}
  }
  $plan=New-SamplePlan rename @{sources=@("$folder/report.txt");rule=@{prefix='已审-'}}
  Test-SampleDoubleApproval $plan
  if(Test-Path "$dir/report.txt"){throw 'Original name still present'}
  Assert-SampleFile '已审-report.txt' $content
  $inbox="$folder/docs/inbox"
  $archiveDir="$folder/docs/archive"
  $plan=New-SamplePlan move @{sources=@("$folder/已审-report.txt");dst_dir=$inbox}
  $null=Approve-SamplePlan $plan
  if(Test-Path "$dir/已审-report.txt"){throw 'Source not moved'}
  Assert-SampleFile 'docs/inbox/已审-report.txt' $content
  $plan=New-SamplePlan organize @{sources=@("$inbox/已审-report.txt");rules=@(@{extension='txt';dst_dir=$archiveDir})}
  $null=Approve-SamplePlan $plan
  if(Test-Path "$dir/docs/inbox/已审-report.txt"){throw 'Source not sorted'}
  Assert-SampleFile 'docs/archive/已审-report.txt' $content
  Write-Output 'PASS: pending snapshots, operation binding, nested mkdir, concurrent approval, rename, move, sort and exact bytes'
  $plan=New-SamplePlan copy @{sources=@("$archiveDir/已审-report.txt");dst_dir=$inbox}
  $null=Approve-SamplePlan $plan
  Assert-SampleFile 'docs/archive/已审-report.txt' $content
  Assert-SampleFile 'docs/inbox/已审-report.txt' $content
  $plan=New-SamplePlan text @{path="$folder/memo.md";text=$content}
  $null=Approve-SamplePlan $plan
  Assert-SampleFile 'memo.md' $content
  Write-Output 'PASS: reviewed copy, private draft, text creation and duplicate approval rejection'
  $before=Get-SampleTree
  $plan=New-SamplePlan rename @{items=@(@{path="$folder/memo.md";name='declined.md'})}
  $rejectRoute="$plans/$($plan.task_id)/reject"
  $null=Invoke-AlistDemoApi POST $rejectRoute
  $null=Wait-SampleTask $plan rejected
  $null=Invoke-AlistDemoApi POST $rejectRoute $null 409
  $null=Invoke-AlistDemoApi POST (Get-SampleApprovalRoute $plan) $null 409
  Assert-SampleUnchanged $before
  $count=@(Invoke-AlistDemoApi GET "$mine/tasks").Count
  $blocked=Invoke-SampleTool fs_plan_move @{sources=@("$inbox/已审-report.txt");dst_dir=$archiveDir}
  if($blocked.state -ne 'blocked' -or $blocked.task_id -or $blocked.items[0].state -ne 'conflict'){throw 'Existing name not blocked'}
  if(@(Invoke-AlistDemoApi GET "$mine/tasks").Count -ne $count){throw 'Blocked preview entered queue'}
  Assert-SampleUnchanged $before
  Write-Output 'PASS: rejection is final, same-name target blocked before queueing'
  Set-Content -LiteralPath "$dir/first.txt" -Value 'first' -NoNewline -Encoding utf8NoBOM
  Set-Content -LiteralPath "$dir/second.txt" -Value 'second' -NoNewline -Encoding utf8NoBOM
  $plan=New-SamplePlan move @{sources=@("$folder/first.txt","$folder/second.txt");dst_dir=$inbox}
  Set-Content -LiteralPath "$dir/docs/inbox/second.txt" -Value 'keep' -NoNewline -Encoding utf8NoBOM
  $before=Get-SampleTree
  $result=Approve-SamplePlan $plan failed
  if($result.items[0].state -ne 'cancelled' -or $result.items[1].state -ne 'conflict'){throw 'Late conflict did not cancel the entire batch'}
  Assert-SampleUnchanged $before
  $plan=New-SamplePlan rename @{items=@(@{path="$folder/first.txt";name='moved.txt'})}
  Set-Content -LiteralPath "$dir/first.txt" -Value 'modified after proposal' -NoNewline -Encoding utf8NoBOM
  $before=Get-SampleTree
  $result=Approve-SamplePlan $plan failed
  if($result.items[0].state -ne 'changed'){throw 'Modified source not reported'}
  Assert-SampleUnchanged $before
  Write-Output 'PASS: conflict during review cancels earlier items, changed source is preserved'
  if($ReviewBrowser){
    $decline=New-SamplePlan rename @{items=@(@{path="$folder/first.txt";name='rejected.txt'})}
    $accept=New-SamplePlan rename @{items=@(@{path="$folder/second.txt";name='approved.txt'})}
    # Pass the isolated session through stdin only, never command arguments.
    $inputData=@{base=$base;token=$login.token;decline=$decline.task_id;accept=$accept.task_id;folder=$folder}
    $inputData | ConvertTo-Json -Compress | node "$PSScriptRoot/mcp-review-browser.cjs"
    if($LASTEXITCODE -ne 0){throw 'Review page did not complete both decisions'}
    $null=Wait-SampleTask $decline rejected
    $null=Wait-SampleTask $accept succeeded
    Assert-SampleFile 'first.txt' 'modified after proposal'
    Assert-SampleFile 'approved.txt' 'second'
    Assert-SampleFile 'docs/inbox/second.txt' 'keep'
    if((Test-Path "$dir/rejected.txt") -or (Test-Path "$dir/second.txt")){throw 'Unexpected files after browser decisions'}
    Write-Output 'PASS: browser decisions agree with task status and actual files'
  }
  $before=Get-SampleTree
  $plan=New-SamplePlan text @{path="$folder/no-write.md";text='must not be written'}
  Set-SampleRole 32768
  $result=Approve-SamplePlan $plan failed
  if($result.items[0].state -ne 'unavailable'){throw 'Execution did not recheck write permission'}
  Assert-SampleUnchanged $before
  Set-SampleRole $reviewPermission
  Write-Output 'PASS: owner-only approval and role permission recheck at execution'
  $plan=New-SamplePlan text @{path="$folder/cancelled.md";text='not authorized'}
  $null=Invoke-AlistDemoApi PUT "$keyRoute/state?revision=0" @{paused=$true;policy_version=1}
  $null=Invoke-AlistDemoApi PUT "$keyRoute/state?revision=1" @{paused=$false;policy_version=1}
  $null=Invoke-AlistDemoApi POST (Get-SampleApprovalRoute $plan) $null 409
  Assert-SampleUnchanged $before
  Write-Output 'PASS: pause and resume invalidates pending approval'
}finally{
  try{if($reviewKey){$null=Invoke-AlistDemoApi DELETE $keyRoute}}finally{Set-SampleRole 32768}
}
