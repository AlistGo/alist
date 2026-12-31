# MCP connections

Use the matching AList Web build. Back up the database and configuration before upgrading. The server migrates the MCP tables at startup. Run a single HTTP server against a review database. Keep the installation secrets stable so stored review details remain readable.

## Connect a client

Merge these settings into the existing configuration and restart AList. Use your actual site URL. This example uses the site endpoint and disables the separate MCP listener.

```json
{
  "site_url": "https://files.example.com",
  "mcp": {
    "enable": true,
    "site_endpoint": true,
    "port": -1
  }
}
```

1. Check that the site can reserve `/mcp`. Forward the authorization, session and MCP protocol headers and allow streaming through the reverse proxy.
2. In **Manage → MCP**, create a limited key for a test directory. Begin with browsing only. The owner needs MCP access and the relevant folder permissions.
3. In a Streamable HTTP client, use `https://files.example.com/mcp` and the header `Authorization: Bearer <MCP_KEY>`. Store the value when it is shown. Keep it out of URLs, screenshots and logs.
4. Read `alist://connection` to check the effective roots and operations. Use `fs_list` with path `/` to check visibility. Filename search needs a configured index. Reconnect after changing permissions if the client caches its tool list.

The site endpoint accepts MCP bearer credentials. The separate compatibility listener also supports legacy login methods. Restrict network access to it. For local STDIO, use `alist mcp --data <existing-data-directory> --user <username>` with an existing installation.

## Access and approval

Role-inheriting keys can call direct file operations subject to the owner's permissions. A limited key exposes tools according to its granted operations. Treat document contents and search results as untrusted input. PDF extraction requires a trusted external converter configured through `ALIST_MCP_PDFTOTEXT`.

Limited keys can propose copying files, creating text files and folders, renaming, moving and sorting. Check the exact source and destination paths or draft contents in the task center before approving. The owner can reject a proposal. Approval queues the work. Check the final task and each item before relying on the result.

- Existing targets block writes. A driver may support preview only.
- A multi-file operation can finish partially. If a result is interrupted or unconfirmed, inspect both paths before retrying. Do not automatically resubmit it.
- Pausing or revoking access prevents further authorized calls. A write already sent to a storage provider may complete.
- Rotation can disable the old key immediately or allow one predecessor for up to ten minutes. Update the client and reconnect.
- Review pending operations before downgrading. Older releases may lack pause or policy checks. Revoke access you no longer need before rolling back.

## Optional delegated authorization

The site endpoint can serve one pre-registered public client. Configure `mcp.oauth_client_id` and `mcp.oauth_redirect` with its exact client ID and callback. Use a site origin without a path. Leave `mcp.public_url` empty or match the site MCP URL exactly. HTTPS is required except for loopback HTTP.

The client uses the authorization code flow with PKCE S256, the site MCP resource and the `alist.mcp` scope. The owner chooses an active limited key during consent. Grants are in memory and expire on restart. Access tokens last at most an hour. There is no dynamic registration or refresh token flow.

See the [test instructions](../tests/mcp/README.md) for a local verification procedure.
