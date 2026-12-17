package aigateway

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	gatewayapi "github.com/praxis-proxy/gateway-controller/api/aigateway/v1alpha1"
	coreapi "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// These inputs belong to the offline prototype, not the Kubernetes API.
type mcpPrototypeInput struct {
	Tenant    gatewayapi.Tenant    `json:"tenant"`
	Gateway   gatewayapi.AIGateway `json:"gateway"`
	Providers []struct {
		Name     string `json:"name"`
		Endpoint string `json:"endpoint"`
	} `json:"providers"`
	Publication struct {
		Governance prototypeGovernance `json:"governance"`
		Providers  []struct {
			ProviderRef     string   `json:"providerRef"`
			Prefix          string   `json:"prefix"`
			FixtureCallKey  string   `json:"fixtureCallKey"`
			AllowedSubjects []string `json:"allowedSubjects"`
		} `json:"providers"`
	} `json:"publication"`
}

type prototypeGovernance struct {
	Audiences []string `json:"audiences"`
}

type prototypeObject = map[string]any

func renderMCPPrototype(input *mcpPrototypeInput, image string) (*coreapi.Proxy, *coreapi.Policy, error) {
	gw := &input.Gateway
	if gw.Spec.MCP == nil || gw.Spec.Inference != nil || gw.Spec.TenantRef.Name != input.Tenant.Name || gw.Namespace != input.Tenant.Namespace {
		return nil, nil, fmt.Errorf("prototype requires an MCP-only gateway and its same-namespace tenant")
	}
	if !slices.ContainsFunc(input.Tenant.Spec.AuthorizedIdentities, func(identity gatewayapi.AuthorizedIdentity) bool { return identity.Type == "OIDC" }) {
		return nil, nil, fmt.Errorf("tenant must authorize OIDC")
	}
	if gw.Spec.Governance == nil || len(gw.Spec.Governance.Authentication) != 1 || gw.Spec.Governance.Authentication[0].Type != "OIDC" {
		return nil, nil, fmt.Errorf("prototype requires one gateway OIDC configuration")
	}
	identity := gw.Spec.Governance.Authentication[0]
	audiences := identity.Audiences
	if len(input.Publication.Governance.Audiences) != 0 {
		audiences = input.Publication.Governance.Audiences
	}
	plugins := []prototypeObject{{
		"name": "gateway-oidc", "kind": "identity/jwt", "hooks": []string{"identity.resolve"}, "on_error": "fail",
		"config": prototypeObject{
			"role": "user", "credential": prototypeObject{"kind": "header", "name": "Authorization"}, "claim_mapper": "keycloak",
			"trusted_issuers": []prototypeObject{{
				"issuer": identity.IssuerURL, "audiences": audiences, "algorithms": []string{"RS256"},
				"decoding_key": prototypeObject{"kind": "pem_file", "path": "/etc/praxis/fixture/jwt.pem"},
			}},
		},
	}}
	policy := &coreapi.Policy{ObjectMeta: metav1.ObjectMeta{Name: gw.Name + "-mcp", Namespace: gw.Namespace}}
	policy.Spec.Filter = &coreapi.PolicyFilterConfig{
		AuthenticateAtHead: new(coreapi.PolicyAuthenticateAtHeadRequired),
	}
	endpoints := make(map[string]*url.URL, len(input.Providers))
	for _, provider := range input.Providers {
		endpoint, err := url.Parse(provider.Endpoint)
		if err != nil || endpoint.Scheme != "http" || endpoint.Port() == "" || endpoint.Path == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
			return nil, nil, fmt.Errorf("provider %q requires a fixture HTTP endpoint with explicit port and path", provider.Name)
		}
		if _, exists := endpoints[provider.Name]; exists {
			return nil, nil, fmt.Errorf("duplicate provider %q", provider.Name)
		}
		endpoints[provider.Name] = endpoint
	}
	var servers, upstreams, credentials []prototypeObject
	var clusters []coreapi.UpstreamCluster
	var authorizedCalls []string
	for _, mapping := range input.Publication.Providers {
		endpoint, ok := endpoints[mapping.ProviderRef]
		if !ok {
			return nil, nil, fmt.Errorf("provider %q not registered", mapping.ProviderRef)
		}
		servers = append(servers, prototypeObject{"name": mapping.ProviderRef, "cluster": mapping.ProviderRef, "path": endpoint.EscapedPath(), "tool_prefix": mapping.Prefix,
			"discover": true})
		clusters = append(clusters, coreapi.UpstreamCluster{Name: mapping.ProviderRef, Endpoints: []string{endpoint.Host}})
		upstreams = append(upstreams, prototypeObject{"name": mapping.ProviderRef})
		if !strings.HasSuffix(mapping.FixtureCallKey, "-fixture") {
			return nil, nil, fmt.Errorf("provider %q requires a fixture bearer credential", mapping.ProviderRef)
		}
		// Credential injection replaces the caller's Authorization header.
		// These public sentinels are only for the offline fixture.
		credentials = append(credentials, prototypeObject{
			"name": mapping.ProviderRef, "header": "Authorization", "header_prefix": "Bearer ",
			"value": mapping.FixtureCallKey,
		})
		for _, subject := range mapping.AllowedSubjects {
			authorizedCalls = append(authorizedCalls, fmt.Sprintf("(subject.id == %q && mcp.tool.server_id == %q)", subject, mapping.ProviderRef))
		}
	}
	entries := []coreapi.FilterEntry{
		prototypeFilter("mcp-broker", "mcp", prototypeObject{
			"path": "/mcp", "protocol_profile": "stateless", "require_policy": true, "servers": servers,
		}),
		{Name: "mcp-policy", Ref: &coreapi.FilterReference{Group: coreapi.Group, Kind: coreapi.PolicyKind, Name: policy.Name}, FailureMode: new(defaultFailureMode)},
		prototypeFilter("mcp-upstreams", "load_balancer", prototypeObject{"clusters": upstreams}),
		prototypeFilter("mcp-upstream-credentials", "credential_injection", prototypeObject{"clusters": credentials}),
	}
	authorizedCallExpression := "false"
	if len(authorizedCalls) != 0 {
		authorizedCallExpression = "(" + strings.Join(authorizedCalls, " || ") + ")"
	}
	authorization := fmt.Sprintf(
		`custom.mcp.method == "tools/list" ||
(custom.mcp.method == "tools/call" && has(subject.id) &&
 has(mcp.tool.server_id) && %s)`,
		authorizedCallExpression,
	)
	document, err := yaml.Marshal(prototypeObject{
		"plugins": plugins,
		"global": prototypeObject{
			"authentication": []string{"gateway-oidc"},
			"pdp":            []prototypeObject{{"kind": "cel"}},
			"authorization": prototypeObject{
				"pre_invocation": []prototypeObject{{
					"cel": prototypeObject{"expr": authorization},
				}},
			},
		},
	})
	if err != nil {
		return nil, nil, err
	}
	policy.Spec.Document = string(document)
	proxy := renderProxy(gw, image)
	proxy.Spec.Clusters = clusters
	// Both offline smoke-test backends run in the isolated container's network.
	proxy.Spec.InsecureOptions = &coreapi.InsecureOptions{AllowPrivateEndpoints: new(true)}
	for i := range proxy.Spec.FilterChains {
		chain := &proxy.Spec.FilterChains[i]
		if chain.Name == mcpChainName {
			// Praxis applies chain conditions to the filters and rejects
			// conditional security filters. Start with an MCP-only listener.
			chain.Conditions = nil
			chain.Filters = entries
		}
	}
	return proxy, policy, nil
}

func prototypeFilter(name, kind string, config prototypeObject) coreapi.FilterEntry {
	entry := coreapi.FilterEntry{Name: name, FailureMode: new(defaultFailureMode), InlineFilter: &coreapi.InlineFilter{Type: kind}}
	if config != nil {
		// Only built-in JSON types are used in the native filter configs above.
		data, err := json.Marshal(config)
		if err != nil {
			panic(err)
		}
		entry.InlineFilter.Config = &runtime.RawExtension{Raw: data}
	}
	return entry
}
