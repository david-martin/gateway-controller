# Worked example: Aggregate three MCP servers

One `AIGateway` exposes tools from `old-things`, `new-things`, and `peruser-things` at `https://things.example.com:8443/mcpstuff`. Clients authenticate to the gateway with OIDC. The first two providers use broker discovery. The third returns a tool list for the requesting user and uses [RFC 8693 token exchange](https://www.rfc-editor.org/rfc/rfc8693.html#section-2.1) for both discovery and calls. The `MCP` publications set the public tool names and determine which backend receives each call.

This example is illustrative, not apply-ready. The [v1alpha1 design](api-v1alpha1.md#mcp) currently describes `/mcp`; `mcp.path` and the credential field shapes below show proposed configuration, not finalized API fields. The public path does not change the backends' `/mcp` endpoints.

## Configuration

The `things` namespace must contain these Secrets:

| Secret | Contents |
| --- | --- |
| `things-gateway-tls` | TLS certificate and key for `things.example.com`. |
| `old-things-discovery` | `api-key`: key for background `tools/list` requests. |
| `old-things-calls` | `api-key`: a different key for `tools/call` requests. |
| `new-things-oauth` | `client-secret`: OAuth client secret for discovery. |
| `peruser-things-exchange` | `client-secret`: gateway OAuth client secret for token exchange. |

```yaml
apiVersion: aigateway.praxis.io/v1alpha1
kind: Tenant
metadata:
  name: things
  namespace: things
spec:
  authorizedIdentities:
    - type: OIDC
  authorizedCredentials:
    - secretRef: { name: old-things-discovery }
    - secretRef: { name: old-things-calls }
    - secretRef: { name: new-things-oauth }
    - secretRef: { name: peruser-things-exchange }
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: AIGateway
metadata:
  name: things-gateway
  namespace: things
spec:
  tenantRef: { name: things }
  endpoint:
    port: 8443
    tls:
      certificateRef: { name: things-gateway-tls }
  mcp:
    path: /mcpstuff
  governance:
    authentication:
      - type: OIDC
        issuerURL: https://sso.example.com/realms/things
        audiences: [things-gateway]
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCPProvider
metadata:
  name: old-things
  namespace: things
spec:
  tenantRef: { name: things }
  endpoint: https://old-things.example.com/mcp
  discovery:
    mode: Broker
    authentication:
      type: APIKey
      header: X-Discovery-Key
      secretRef: { name: old-things-discovery, key: api-key }
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCPProvider
metadata:
  name: new-things
  namespace: things
spec:
  tenantRef: { name: things }
  endpoint: https://new-things.example.com/mcp
  discovery:
    mode: Broker
    authentication:
      type: OAuth2ClientCredentials
      tokenURL: https://sso.example.com/realms/things/protocol/openid-connect/token
      clientID: new-things-discovery
      clientSecretRef: { name: new-things-oauth, key: client-secret }
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCPProvider
metadata:
  name: peruser-things
  namespace: things
spec:
  tenantRef: { name: things }
  endpoint: https://peruser-things.example.com/mcp
  discovery:
    mode: PerUser
    tokenExchange:
      type: RFC8693
      tokenURL: https://sso.example.com/realms/things/protocol/openid-connect/token
      clientID: things-gateway-exchange
      clientSecretRef: { name: peruser-things-exchange, key: client-secret }
      resource: https://peruser-things.example.com/mcp
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCP
metadata:
  name: old-things
  namespace: things
spec:
  tenantRef: { name: things }
  providerRef: { name: old-things }
  prefix: old_things_
  upstreamAuthentication:
    type: APIKey
    header: X-Tool-Call-Key
    secretRef: { name: old-things-calls, key: api-key }
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCP
metadata:
  name: new-things
  namespace: things
spec:
  tenantRef: { name: things }
  providerRef: { name: new-things }
  prefix: new_things_
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCP
metadata:
  name: peruser-things
  namespace: things
spec:
  tenantRef: { name: things }
  providerRef: { name: peruser-things }
  prefix: peruser_things_
```

## Background discovery and client listing

1. For `old-things`, the broker reads `old-things-discovery` and sends `tools/list` with `X-Discovery-Key`. It does not use the tool-call key.
2. For `new-things`, the broker sends a client credentials request to the configured token URL using the client ID and Secret. It sends `tools/list` with the resulting bearer token. The issuer sets the token lifetime; if configured to issue a long-lived token, the broker can reuse it and obtain a replacement before it expires.
3. The broker keeps a separate catalog of original tool names for each broker-discovered provider. When a client sends `tools/list` to `/mcpstuff`, the gateway authenticates the caller, combines the published broker catalogs with the caller's `peruser-things` catalog, and applies any configured tool authorization. If all three servers return `search` for that caller, the list includes `old_things_search`, `new_things_search`, and `peruser_things_search`. The broker does not receive the caller's token.

## Tool calls to `old-things`

1. The client sends `tools/call` for `old_things_search` to `/mcpstuff` with its OIDC bearer token. The gateway authenticates the client and applies any configured tool authorization.
2. The gateway selects the `old-things` publication and sends `tools/call` for `search` to the backend. It injects `X-Tool-Call-Key` from `old-things-calls`. It sends neither the caller's OIDC token nor `X-Discovery-Key`.

The call uses **credential substitution**, not per-user token exchange. Every authorized caller uses the same backend API key.

## Tool calls to `new-things`

1. The client sends `tools/call` for `new_things_search` to the same gateway endpoint. The gateway authenticates the client with OIDC and applies any configured tool authorization.
2. The gateway selects the `new-things` publication and sends `tools/call` for `search` to the backend **without a backend credential**. It does not forward the caller's OIDC token or reuse the broker's OAuth token.

This example assumes `new-things` accepts calls without backend authentication. If the server requires a credential for calls, configure one separately on the publication. The discovery grant alone does not authorize tool calls.

## Per-user discovery and calls to `peruser-things`

1. The client presents its gateway access token at `/mcpstuff`. After validating it, the gateway uses its configured OAuth client credentials to authenticate to the exchange endpoint. It submits the gateway access token as `subject_token` with `subject_token_type=urn:ietf:params:oauth:token-type:access_token` and `grant_type=urn:ietf:params:oauth:grant-type:token-exchange`. The `resource` identifies the `peruser-things` backend. The authorization server must be configured to allow this exchange and issue a bearer access token for that backend on behalf of the caller.
2. For `tools/list`, the gateway uses the exchanged token to fetch the caller's tools from `peruser-things`. It does not use a broker catalog for this provider. It prefixes the returned names and includes tools the caller is authorized to use in the aggregate list.
3. For `tools/call` to `peruser_things_search`, the gateway authorizes `search` on the `peruser-things` publication and forwards `search` with an exchanged token for that same caller and backend. The backend never receives the original gateway token.

If exchange fails, omit `peruser-things` from that caller's list and fail calls to it. Do not fall back to anonymous calls, the original token, or a shared credential. The two broker-discovered providers remain available.
