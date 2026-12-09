# Worked example: Aggregate three MCP servers

One `AIGateway` enables `/mcpstuff` and `/mcp/legacy` on
`https://things.example.com:8443`. The default aggregate at `/mcpstuff`
combines `old-things`, `new-things`, and `peruser-things`. A second aggregate
serves `old-things` at `/mcp/legacy`. A header-selected virtual aggregate at
`/mcpstuff` curates a tool and a prompt from `old-things`.

This example is illustrative, not apply-ready. The
[enabled gateway paths](api-v1alpha1.md#capability-configuration) do not
change any backend endpoint. Native policy attachment and the resolved
backend attribute are open, so upstream delegation is described below rather
than shown as runnable policy.

## Configuration

The `things` namespace must contain these Secrets:

| Secret | Contents |
| --- | --- |
| `things-gateway-tls` | TLS certificate and key for `things.example.com`. |
| `old-things-discovery` | `api-key`: key for shared discovery requests. |
| `old-things-calls` | `api-key`: a different key for `tools/call` requests. |
| `new-things-oauth` | `client-id` and `client-secret`: OAuth client credentials for shared discovery. |
| `new-things-exchange` | `client-secret`: OAuth client secret used by the gateway for tool-call token exchange. |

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
    - secretRef: { name: new-things-exchange }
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
    paths: [/mcpstuff, /mcp/legacy]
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
      clientIDRef: { name: new-things-oauth, key: client-id }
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
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCPPublication
metadata:
  name: things
  namespace: things
spec:
  tenantRef: { name: things }
  match:
    path: /mcpstuff
  providers:
    - providerRef: { name: old-things }
      prefix: old_things_
    - providerRef: { name: new-things }
      prefix: new_things_
    - providerRef: { name: peruser-things }
      prefix: peruser_things_
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCPPublication
metadata:
  name: legacy
  namespace: things
spec:
  tenantRef: { name: things }
  match:
    path: /mcp/legacy
  providers:
    - providerRef: { name: old-things }
      prefix: old_things_
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCPPublication
metadata:
  name: legacy-search
  namespace: things
spec:
  tenantRef: { name: things }
  match:
    path: /mcpstuff
    header:
      name: X-Mcp-Virtualserver
      value: things/legacy-search
  providers:
    - providerRef: { name: old-things }
      prefix: old_things_
  catalog:
    tools: [old_things_search]
    prompts: [old_things_search_help]
```

## Shared discovery and client listing

1. When shared discovery needs a fetch, Praxis requests `tools/list` from
   `old-things` with `X-Discovery-Key` from `old-things-discovery`. It does not
   send the tool-call key.
2. For `new-things`, Praxis uses `new-things-oauth` to obtain a discovery token
   from the configured OAuth endpoint. The issuer sets its lifetime. Praxis
   uses this token for discovery, not for tool calls. `peruser-things` has no
   shared discovery credential and makes no shared fetch.
3. On `tools/list`, the gateway authenticates the caller. Praxis combines the
   selected aggregate's shared tools with its per-user results and filters the
   list through policy. If all three return `search`, their public names are
   `old_things_search`, `new_things_search`, and `peruser_things_search`.

On `/mcpstuff`, a headerless request selects `things`.
`X-Mcp-Virtualserver: things/legacy-search` selects the curated aggregate on
that same path. A headerless request on `/mcp/legacy` selects `legacy`.
An unknown `X-Mcp-Virtualserver` value on `/mcpstuff` fails without falling
back. `/mcp/legacy` has no header matcher, so headers do not affect its
selection. Both paths inherit gateway OIDC governance and have their own
unauthenticated OAuth metadata documents.

For `legacy-search`, other tools and prompts remain unavailable for both
listing and invocation, even if the caller would otherwise be authorized.
The allowlists do not affect resources from `old-things`, which remain
subject to resource eligibility and policy. Setting `catalog.tools: []`
would expose no tools; omitting it would expose all discovered tools
permitted by policy. The prompt allowlist follows the same rule.

## Upstream credential rules

Attach native delegation policy to each `MCPPublication`. `things` needs the
three backend rules below; `legacy` and `legacy-search` need only the
`old-things` rule. Match on the trusted resolved backend, not a client-supplied
header. Whether PPE exposes that backend to CEL at each policy decision point,
and the exact attribute to use, still needs verification. These are policy
rules, not fields on `providers` entries.

## Tool calls to `old-things`

1. The client sends `tools/call` for `old_things_search` to `/mcpstuff` with its OIDC bearer token. The gateway authenticates the caller.
2. The gateway resolves `old_things_search` to `search` on `old-things`, then authorizes the resolved call.
3. Only after authorization does the gateway inject `X-Tool-Call-Key` from `old-things-calls` and send the call. It sends neither the caller's OIDC token nor `X-Discovery-Key`.

The call uses **credential substitution**, not per-user token exchange. Every authorized caller uses the same backend API key.

## Tool calls to `new-things`

1. The client sends `tools/call` for `new_things_search` to the same gateway endpoint. The gateway authenticates the caller with OIDC.
2. After resolving and authorizing the call to `new-things`, the gateway sends the caller's access token as the `subject_token` to the [RFC 8693 exchange endpoint](https://www.rfc-editor.org/rfc/rfc8693.html#section-2.1). It uses the configured exchange client and `new-things-exchange` Secret, and requests a token for `https://new-things.example.com/mcp`. The issuer must permit that exchange.
3. The gateway sends `tools/call` for `search` with the exchanged bearer token. It sends neither the original caller token nor the broker's discovery token. If exchange fails, the call fails without fallback. The shared catalog still comes from broker discovery.

## Per-user discovery and calls to `peruser-things`

1. The issuer intentionally issues the caller an access token valid for both the gateway and `peruser-things`. The client presents it at `/mcpstuff`. The gateway validates the token for its own resource and checks that it is also intended for the configured MCP server before forwarding it.
2. On a cache miss or refresh for `tools/list`, the explicit passthrough rule forwards the unchanged token only to `peruser-things`. The server validates it and returns the caller's tools. Praxis caches them by backend and caller credential scope, then adds their prefixed names to the selected aggregate. No shared catalog is used for this provider.
3. For `tools/call` to `peruser_things_search`, the gateway independently authorizes the resolved call before forwarding `search` with that token. The server validates the token for its own resource.

If the token is valid only for the gateway, do not forward it. Omit `peruser-things` from the caller's list and reject calls to it without falling back to a shared credential. The two broker-discovered providers remain available.

Passthrough is an explicit opt-in. Review which components receive the token and which trust boundaries it crosses. [The proposal recommends token exchange](api.md#55-mcp-publication-and-agent-routing-uc6) when the gateway and MCP server should not accept the same credential.

## Tool authorization

This native Praxis policy fragment illustrates call authorization. The
gateway uses its generated JWT authentication configuration and the
[Keycloak claim mapper](https://github.com/praxis-proxy/policy/blob/main/crates/builtins/src/plugins/identity_jwt/presets/keycloak.json)
to populate `subject.roles` from the verified token's `realm_access.roles` claim.

The call flows show the intended order. Praxis may need to classify and
resolve the backend locally first, then authenticate and authorize in one
PPE filter instead of putting separate policy filters around the MCP filter.
Local resolution does not send an upstream request or delegate credentials.

```yaml
routes:
  - tool: old_things_search
    authorization:
      pre_invocation:
        - cel:
            expr: >-
              has(subject.roles) &&
              'things-reader' in subject.roles &&
              'legacy-reader' in subject.roles
  - tool: new_things_search
    authorization:
      pre_invocation:
        - cel:
            expr: "has(subject.roles) && 'things-reader' in subject.roles"
  - tool: peruser_things_search
    authorization:
      pre_invocation:
        - cel:
            expr: "has(subject.roles) && 'things-reader' in subject.roles"
```

These [native APL tool routes](https://github.com/praxis-proxy/praxis/blob/main/docs/filters/http/security/policy.md) assume the classifier presents the public tool name to the policy filter before prefix stripping. A caller with `things-reader` passes the call check for `new_things_search` and `peruser_things_search`. Calling `old_things_search` also requires `legacy-reader`; if the check fails, the gateway does not send the backend API key.

`pre_invocation` checks calls only. The intended list policy also omits tools
that callers cannot invoke. [Praxis #2328](https://github.com/praxis-proxy/ai/issues/2328)
tracks the list-policy hook; this fragment does not implement it.
