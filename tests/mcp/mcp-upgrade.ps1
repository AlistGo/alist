#requires -Version 7.2
# Run from the repository root. Creates two isolated loopback servers in succession.
param(
  [string]$From,
  [string]$To = './alist.exe',
  [string]$Dist = 'public/dist',
  [switch]$ClientChecks,
  [switch]$ReviewChecks,
  [switch]$ReviewBrowser
)
$ErrorActionPreference = 'Stop'
if($ReviewBrowser){$ReviewChecks=$true}
if(!$From){$From=$To}
$binary = (Resolve-Path -LiteralPath $From).Path
$testDir = New-Item -ItemType Directory -Path (Join-Path ([IO.Path]::GetTempPath()) ('upgrade-smoke-'+[guid]::NewGuid().ToString('N')))
$cfg=[pscustomobject]@{
  force=$true
  site_url=''
  database=@{type='sqlite3'; db_file=(Join-Path $testDir.FullName 'test.db')}
  scheme=@{address='127.0.0.1';http_port=0}
  mcp=@{enable=$true;site_endpoint=$true;port=-1}
}
$listener=[Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback,0)
$listener.Start()
$port=$listener.LocalEndpoint.Port
$listener.Stop()
$cfg.scheme.http_port=$port
$cfg.site_url="http://127.0.0.1:$port"
$cfg | ConvertTo-Json -Depth 6 | Set-Content -LiteralPath "$testDir/config.json" -Encoding utf8NoBOM
$secret=[Guid]::NewGuid().ToString("N")
$null=& $binary admin set $secret --data $testDir.FullName 2>&1
if($LASTEXITCODE -ne 0){throw 'isolated init failed'}
$p=Start-Process -FilePath $binary -ArgumentList @('server','--data',('"'+$testDir.FullName+'"')) -WorkingDirectory $testDir.FullName -WindowStyle Hidden -RedirectStandardOutput "$testDir/stdout.log" -RedirectStandardError "$testDir/stderr.log" -PassThru
try{
for ($i=0;$i -lt 18;$i++){
  Start-Sleep -Milliseconds 540
  if($p.HasExited){throw "New instance failed before listening"}
  try{$page=Invoke-WebRequest "http://127.0.0.1:$port/@manage/mcp" -NoProxy -TimeoutSec 2;break}catch{}
}
$ErrorActionPreference='Stop'
$base="http://127.0.0.1:$port"
$headers=@{}
function Invoke-AlistDemoApi($method,$route,$obj,$expectedCode=200) {
  $body=$null
  if($null -ne $obj){$body=ConvertTo-Json -InputObject $obj -Depth 9 -Compress}
  $answer=Invoke-RestMethod -Method $method -Uri "$base/api/$route" -NoProxy -MaximumRedirection 0 -Body $body -Headers $headers -ContentType 'application/json; charset=utf-8' -TimeoutSec 15
  if($answer.code -ne $expectedCode){throw "API $route returned code $($answer.code), expected $expectedCode"}
  return $answer.data
}
$session=Invoke-AlistDemoApi POST 'auth/login' @{username='admin';password=$secret}
$headers.Authorization=$session.token
$cap=Invoke-AlistDemoApi GET 'me/mcp-keys/capabilities'
$mount=New-Item -ItemType Directory -Path "$testDir/empty"
if($ClientChecks){
  foreach($folder in 'project','project2','archive'){
    $null=New-Item -ItemType Directory -Path "$mount/$folder"
  }
  Set-Content -LiteralPath "$mount/project/report.txt" -Value '星河周报：完成 17 项，待办 3 项。' -NoNewline -Encoding utf8NoBOM
  Set-Content -LiteralPath "$mount/project/note.txt" -Value 'note' -NoNewline -Encoding utf8NoBOM
  Set-Content -LiteralPath "$mount/project2/report-hidden.txt" -Value '星河周报：hidden-sample' -NoNewline -Encoding utf8NoBOM
  Set-Content -LiteralPath "$mount/archive/report-old.txt" -Value 'old' -NoNewline -Encoding utf8NoBOM
}
$null=Invoke-AlistDemoApi POST 'admin/storage/create' @{driver='Local';mount_path='/Local';addition=(@{root_folder_path=$mount.FullName}|ConvertTo-Json -Compress)}
$roles=(Invoke-AlistDemoApi GET 'admin/role/list?page=1&per_page=50').content
$users=(Invoke-AlistDemoApi GET 'admin/user/list?page=1&per_page=100').content
$name='mcp-demo'
$roleName='mcp-demo-readonly'
if($users.username -contains $name -or $roles.name -contains $roleName){throw 'Name already used'}
$dirs=Invoke-AlistDemoApi GET 'me/mcp-keys/directories'
$root=($dirs | Where-Object { $_.selectable -and $_.path -match '^/[^/]+$' } | Select-Object -First 1).path
if(!$root){throw 'No mount'}
$null=Invoke-AlistDemoApi POST 'admin/role/create' @{name=$roleName;permission_scopes=@(@{path=$root;permission=32768});default=$false}
$r=(Invoke-AlistDemoApi GET 'admin/role/list?page=1&per_page=50').content | Where-Object name -eq $roleName
if($r.id -le 3 -or $r.permission_scopes.Count -ne 1 -or $r.permission_scopes[0].permission -ne 32768 -or $r.permission_scopes[0].path -ne $root){throw 'Role scope mismatch'}
$pass=[Convert]::ToHexString([Security.Cryptography.RandomNumberGenerator]::GetBytes(24))
$null=Invoke-AlistDemoApi POST 'admin/user/create' @{username=$name;password=$pass;role=@([int]$r.id);base_path='/';permission=0}
$u=(Invoke-AlistDemoApi GET 'admin/user/list?page=1&per_page=100').content | Where-Object username -eq $name
if(!$u.id -or $u.role.Count -ne 1 -or $u.role[0] -ne $r.id){throw 'User scope mismatch'}
Write-Output "Demo user created id=$($u.id) role=$($r.id)"
$headers=@{}
$login=Invoke-AlistDemoApi POST 'auth/login' @{username=$name;password=$pass}
$headers.Authorization=$login.token
$expiry=[datetime]::UtcNow.AddHours(1).ToString('o')
$key=Invoke-AlistDemoApi POST 'me/mcp-keys/scoped' @{label='UI 演示 · 只读浏览';roots=@($root);operations=@('browse');policy_version=1;expires_at=$expiry}
if(!$key.key){throw 'Missing key'}
Write-Output "Browse key created expires $expiry"
Stop-Process -InputObject $p -ErrorAction Stop
if(!$p.WaitForExit(5000)){throw 'old test instance still running'}
$binary=(Resolve-Path -LiteralPath $To).Path
$cfg=Get-Content "$testDir/config.json" -Raw|ConvertFrom-Json
$cfg.mcp | Add-Member -Force NoteProperty oauth_client_id 'alist-test'
$cfg.mcp | Add-Member -Force NoteProperty oauth_redirect 'http://127.0.0.1:4101/callback'
$cfg | ConvertTo-Json -Depth 12 | Set-Content -LiteralPath "$testDir/config.json" -Encoding utf8NoBOM
$p=Start-Process -FilePath $binary -ArgumentList @('server','--data',('"'+$testDir.FullName+'"')) -WorkingDirectory $testDir.FullName -WindowStyle Hidden -RedirectStandardOutput "$testDir/new-out.log" -RedirectStandardError "$testDir/new-err.log" -PassThru
$page=$null
for ($i=0;$i -lt 18;$i++){
  Start-Sleep -Milliseconds 540
  if($p.HasExited){throw "New instance failed before listening"}
  try{$page=Invoke-WebRequest "http://127.0.0.1:$port/@manage/mcp" -NoProxy -TimeoutSec 2;break}catch{}
}
$asset=[regex]::Match($page.Content,'index-[a-z0-9]+\.js').Value
$expected=[regex]::Match((Get-Content -LiteralPath (Join-Path $Dist 'index.html') -Raw),'index-[a-z0-9]+\.js').Value
if(!$expected -or $asset -ne $expected){throw "Wrong embedded build: $asset"}
$headers=@{}
$login=Invoke-AlistDemoApi POST 'auth/login' @{username=$name;password=$pass}
$headers.Authorization=$login.token
$keys=Invoke-AlistDemoApi GET 'me/mcp-keys'
if($keys.id -notcontains $key.metadata.id){throw 'missing old key'}
$h=@{Authorization="Bearer $($key.key)";Accept='application/json, text/event-stream'}
function Invoke-AlistDemoRpc($id,$method,$parameters,$expectedStatus=200){
  $json=@{jsonrpc='2.0';id=$id;method=$method;params=$parameters}|ConvertTo-Json -Depth 7 -Compress
  $res=Invoke-WebRequest -Method Post -Uri "$base/mcp" -ContentType 'application/json' -NoProxy -MaximumRedirection 0 -Headers $h -Body $json -TimeoutSec 18 -SkipHttpErrorCheck
  if($res.StatusCode -ne $expectedStatus){throw "MCP $method HTTP $($res.StatusCode), expected $expectedStatus"}
  return $res
}
function Test-AlistDiscovery($authMode) {
  $prompts=((Invoke-AlistDemoRpc 3 'prompts/list' @{}).Content | ConvertFrom-Json).result.prompts
  $expectedPrompts=@{alist_search='fs_search';alist_organize='AList approval'}
  $id=3
  foreach($name in $expectedPrompts.Keys){
    if($prompts.name -cnotcontains $name){throw "Missing prompt $name"}
    $id++
    $messages=((Invoke-AlistDemoRpc $id 'prompts/get' @{name=$name;arguments=@{}}).Content | ConvertFrom-Json).result.messages
    if($messages.Count -ne 1 -or $messages[0].role -ne 'user' -or $messages[0].content.type -ne 'text' -or
       $messages[0].content.text -notmatch $expectedPrompts[$name]){throw "Unexpected prompt body for $name"}
  }
  $uri='alist://connection'
  $resources=((Invoke-AlistDemoRpc 6 'resources/list' @{}).Content | ConvertFrom-Json).result.resources
  if($resources.uri -cnotcontains $uri){throw 'Missing connection resource'}
  $contents=((Invoke-AlistDemoRpc 7 'resources/read' @{uri=$uri}).Content | ConvertFrom-Json).result.contents
  if($contents.Count -ne 1 -or $contents[0].uri -cne $uri -or $contents[0].mimeType -ne 'application/json'){
    throw 'Unexpected connection resource format'
  }
  $scope=$contents[0].text | ConvertFrom-Json
  if($scope.mode -ne 'limited' -or $scope.roots.Count -ne 1 -or $scope.roots[0] -cne $root -or
     $scope.operations.Count -ne 1 -or $scope.operations[0] -ne 'browse' -or $scope.partial -ne $false){
    throw 'Connection resource does not match the original browse-only scope'
  }
  Write-Output "PASS: $authMode prompt discovery, both prompt bodies and limited connection resource"
}
$init=Invoke-AlistDemoRpc 1 'initialize' @{protocolVersion='2025-03-26';capabilities=@{};clientInfo=@{name='AList UI Demo';version='1.0'}}
if($init.Headers['Mcp-Session-Id']){$h.'Mcp-Session-Id'=$init.Headers['Mcp-Session-Id'][0]}
$call=Invoke-AlistDemoRpc 2 'tools/call' @{name='fs_list';arguments=@{path='/';page=1;per_page=1}}
if($call.Content -notmatch 'Local'){throw 'original key could not list files'}
Write-Output 'PASS: restart or upgrade on an isolated SQLite database, original user, mount, key and list operation'
Test-AlistDiscovery 'Bearer'
$meta=Invoke-RestMethod "$base/.well-known/oauth-authorization-server" -NoProxy -TimeoutSec 4
if($meta.issuer -ne $base){throw 'OAuth issuer mismatch'}
$v=[Guid]::NewGuid().ToString('N')+[Guid]::NewGuid().ToString('N')
$challenge=[Convert]::ToBase64String([Security.Cryptography.SHA256]::HashData([Text.Encoding]::ASCII.GetBytes($v))).TrimEnd('=').Replace('/','_').Replace('+','-')
$authorize="$base/oauth/authorize?response_type=code&client_id=alist-test&redirect_uri=http%3A%2F%2F127.0.0.1%3A4101%2Fcallback&resource=$base/mcp&code_challenge_method=S256&code_challenge=$challenge&state=demo"
$result=Invoke-WebRequest $authorize -NoProxy -MaximumRedirection 0 -SkipHttpErrorCheck -ErrorAction SilentlyContinue
$handle=([uri]$result.Headers.Location[0]).Query.Substring(1).Split('=')[1]
if(!$handle){throw 'no handle'}
$info=Invoke-AlistDemoApi POST 'me/mcp-keys/consent' @{request=$handle;decision='inspect'}
if($info.client -ne 'alist-test'){throw 'not registered test client'}
$consent=Invoke-AlistDemoApi POST 'me/mcp-keys/consent' @{request=$handle;decision='allow';key_id=$key.metadata.id;revision=0}
$code=[regex]::Match($consent.location,'[?&]code=([a-zA-Z0-9]+)').Groups[1].Value
if(!$code){throw 'no authorization code'}
$body=@{grant_type='authorization_code';client_id='alist-test';redirect_uri='http://127.0.0.1:4101/callback';resource="$base/mcp";code=$code;code_verifier=$v}
$oauth=Invoke-RestMethod -Method POST -Uri "$base/oauth/token" -NoProxy -ContentType 'application/x-www-form-urlencoded' -Body $body
$h.Authorization="Bearer $($oauth.access_token)"
$null=$h.Remove('Mcp-Session-Id')
$init=Invoke-AlistDemoRpc 1 'initialize' @{protocolVersion='2025-03-26';capabilities=@{};clientInfo=@{name='AList UI Demo';version='1.0'}}
if($init.Headers['Mcp-Session-Id']){$h.'Mcp-Session-Id'=$init.Headers['Mcp-Session-Id'][0]}
$call=Invoke-AlistDemoRpc 2 'tools/call' @{name='fs_list';arguments=@{path='/';page=1;per_page=1}}
if($call.Content -notmatch 'Local'){throw 'OAuth list failed'}
Write-Output 'PASS: OAuth discovery, authorization, consent, PKCE token, MCP initialize and fs_list'
Test-AlistDiscovery 'OAuth'
if($ClientChecks -or $ReviewChecks){ . "$PSScriptRoot/mcp-sample-client.ps1" }
if($ClientChecks){ & "$PSScriptRoot/mcp-client-checks.ps1" }
if($ReviewChecks){ & "$PSScriptRoot/mcp-review-checks.ps1" }
}finally{if(!$p.HasExited){Stop-Process -InputObject $p -ErrorAction Stop; $p.WaitForExit(5000)}}
