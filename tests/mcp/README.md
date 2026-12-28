# MCP integration tests

Run from the repository root. The Go tests need CGO and a C compiler.

```sh
go test -count=1 ./server/mcp ./server ./cmd ./internal/op
go test -count=1 -run 'Test(CreateExclusive|RelocateAt|ConditionalCreate|DropboxConditionalUpload|OneDriveExclusive|BaiduExclusive|AliyunExclusive|ContentVerification)' ./drivers/local ./drivers/azure_blob ./drivers/dropbox ./drivers/s3 ./drivers/internal/exclusive ./drivers/aliyundrive_open ./drivers/yunpan360
```

For the Windows smoke test, build the companion web PR and place its production assets under `public/dist` before building the server. Use PowerShell 7.2 or newer. The default run restarts the same binary. To test an upgrade, supply `-From` with an earlier binary that already supports limited keys. Use `-To` to override the candidate binary and `-Dist` to specify its exact embedded web build.

```powershell
$env:CGO_ENABLED = '1'
go build -o alist.exe .
& ./tests/mcp/mcp-upgrade.ps1 -ClientChecks -ReviewChecks
```

The harness starts isolated loopback servers in sequence. It creates its own temporary SQLite database, local mount, test accounts and synthetic files. It stops the test server on exit. Temporary data and logs remain in the system temporary directory for diagnosis. Do not publish them.

- The default suite verifies access after restart, discovery, prompts, the connection resource and delegated consent.
- `-ClientChecks` adds folder restrictions, search, reading, analysis, rotation, pause, expiry and revocation.
- `-ReviewChecks` adds approval, rejection, concurrent decisions, name collisions, changed sources and permission changes. It needs a Windows environment that supports handle-relative file renames.
- `-ReviewBrowser` includes the review suite and checks the task center using headless Edge. Make `playwright-core` resolvable by Node, for example with `NODE_PATH` pointing at a test tools directory containing the package. Requests outside the test origin are blocked.

```powershell
& ./tests/mcp/mcp-upgrade.ps1 -ClientChecks -ReviewBrowser
```
