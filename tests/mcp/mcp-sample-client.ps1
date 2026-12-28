function New-SampleConnection([datetime]$until,[string[]]$folders,[string[]]$operations){
  $body=@{label='Client smoke';roots=$folders;operations=$operations;policy_version=1;expires_at=$until.ToString('o')}
  $created=Invoke-AlistDemoApi POST "$mine/scoped" $body
  if(!$created.key -or !$created.metadata.id){throw 'No sample key'}
  return $created
}
$h=@{Accept='application/json, text/event-stream'}
$initParams=@{protocolVersion='2025-03-26';capabilities=@{};clientInfo=@{name='AList client smoke';version='1'}}
function Connect-SampleClient($credential){
  $h.Authorization="Bearer $credential"
  $h.Remove('Mcp-Session-Id')
  $response=Invoke-AlistDemoRpc 1 initialize $initParams
  if(!$response.Headers['Mcp-Session-Id']){throw 'No session'}
  if(($response.Content | ConvertFrom-Json).result.protocolVersion -ne $initParams.protocolVersion){throw 'Unexpected protocol version'}
  $h.'Mcp-Session-Id'=$response.Headers['Mcp-Session-Id'][0]
  $null=Invoke-AlistDemoRpc $null 'notifications/initialized' @{} 202
}
function Test-BlockedConnection($credential,$sid){
  $h.Authorization="Bearer $credential"
  $h.'Mcp-Session-Id'=$sid
  $null=Invoke-AlistDemoRpc 2 'tools/call' @{name='fs_list';arguments=@{path='/'}} 401
  $h.Remove('Mcp-Session-Id')
  $null=Invoke-AlistDemoRpc 1 initialize $initParams 401
}
function Invoke-SampleTool($tool,$parameters,[switch]$Denied){
  $res=(Invoke-AlistDemoRpc 3 'tools/call' @{name=$tool;arguments=$parameters}).Content | ConvertFrom-Json
  if($res.error -or !$res.result){throw "RPC failure for $tool"}
  if($Denied){
    if(!$res.result.isError){throw "$tool was not denied"}
    return
  }
  if($res.result.isError -or !$res.result.structuredContent){throw "No result for $tool ($($res.result.content[0].text))"}
  return $res.result.structuredContent
}
function Test-SampleTools([string[]]$wanted){
  $actual=((Invoke-AlistDemoRpc 4 'tools/list' @{}).Content | ConvertFrom-Json).result.tools.name
  if(!$actual -or (Compare-Object $wanted $actual -CaseSensitive)){throw 'Unexpected tools'}
}
