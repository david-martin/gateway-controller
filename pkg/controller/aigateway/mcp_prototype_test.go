package aigateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	coreapi "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	corecontroller "github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
)

const prototypeImage = "praxis-ai-mcp-checkpoint-2:fd11af173840"

func TestMCPPrototypeConfig(t *testing.T) {
	fixture, err := os.ReadFile("testdata/mcp-service-desk.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var input mcpPrototypeInput
	if err := yaml.UnmarshalStrict(fixture, &input); err != nil {
		t.Fatal(err)
	}
	for _, variant := range []struct{ name, audience string }{
		{"default", "it-support-gateway"},
		{"override", "it-support-publication"},
	} {
		t.Run(variant.name, func(t *testing.T) {
			candidate := input
			if variant.name == "default" {
				candidate.Publication.Governance = prototypeGovernance{}
			}
			proxy, policy, err := renderMCPPrototype(&candidate, prototypeImage)
			if err != nil {
				t.Fatal(err)
			}
			config, policyFile, document := publishPrototypeConfig(t, proxy, policy)
			if strings.Count(config, "discover: true") != 2 || strings.Contains(config, "\n      tools:") {
				t.Fatalf("both backends must use discovery without a static catalog:\n%s", config)
			}
			if strings.Count(config, "filter: mcp") != 1 || strings.Count(config, "filter: policy") != 1 ||
				strings.Count(config, "require_policy: true") != 1 {
				t.Fatalf("expected one policy-required MCP broker and one policy:\n%s", config)
			}
			filterOrder := []string{"name: mcp-broker", "filter: policy", "filter: load_balancer", "filter: credential_injection"}
			last := -1
			for _, filter := range filterOrder {
				position := strings.Index(config, filter)
				if position <= last {
					t.Fatalf("expected filter %q after the preceding filter:\n%s", filter, config)
				}
				last = position
			}
			for content, fragments := range map[string][]string{
				config: {
					"protocol_profile: stateless", "require_policy: true", "tool_prefix: knowledge_", "tool_prefix: tickets_",
					"config_path: /etc/praxis/policies/" + policyFile, "authenticate_at_head: required", "filter: credential_injection",
					"header: Authorization", "header_prefix:", "Bearer ",
					"value: knowledge-call-fixture", "value: tickets-call-fixture",
				},
				document: {
					variant.audience, "subject.id", "knowledge-user", "tickets-user", "mcp.tool.server_id",
					`subject.id == "knowledge-user" && mcp.tool.server_id == "knowledge-base"`,
					`subject.id == "tickets-user" && mcp.tool.server_id == "service-desk"`,
					"has(mcp.tool.server_id)", "custom.mcp.method", "tools/list", "tools/call",
				},
			} {
				for _, fragment := range fragments {
					if !strings.Contains(content, fragment) {
						t.Errorf("generated file is missing %q:\n%s", fragment, content)
					}
				}
			}
			if strings.Count(document, "cel:") != 1 || strings.Contains(document, "routes:") ||
				strings.Contains(document, "subject.roles") || strings.Contains(document, "delegator/oauth") {
				t.Fatalf("expected one aggregate CEL rule without per-tool routes or token exchange:\n%s", document)
			}
			if out := os.Getenv("MCP_PROTOTYPE_OUTPUT"); out != "" {
				dir := filepath.Join(out, variant.name)
				if err := os.MkdirAll(filepath.Join(dir, "policies"), 0o755); err != nil {
					t.Fatal(err)
				}
				for path, data := range map[string]string{"config.yaml": config, filepath.Join("policies", policyFile): document} {
					if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
	t.Run("unregistered provider", func(t *testing.T) {
		candidate := input
		candidate.Providers = candidate.Providers[:1]
		if _, _, err := renderMCPPrototype(&candidate, prototypeImage); err == nil {
			t.Fatal("publication references an unregistered provider")
		}
	})
}

func publishPrototypeConfig(t *testing.T, proxy *coreapi.Proxy, policy *coreapi.Policy) (config, policyFile, document string) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, register := range []func(*runtime.Scheme) error{coreapi.AddToScheme, appsv1.AddToScheme, corev1.AddToScheme} {
		if err := register(scheme); err != nil {
			t.Fatal(err)
		}
	}
	proxy.UID = types.UID("service-desk-proxy")
	policy.UID = types.UID("service-desk-policy")
	policy.Status.Conditions = []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted", LastTransitionTime: metav1.Now()}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(proxy, policy).
		WithStatusSubresource(proxy, policy).WithIndex(policy, corecontroller.IndexProgrammedBy, func(client.Object) []string { return nil }).Build()
	r := corecontroller.ProxyReconciler{Client: c, APIReader: c, Scheme: scheme}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(proxy)}); err != nil {
		t.Fatal(err)
	}
	var maps corev1.ConfigMapList
	if err := c.List(t.Context(), &maps, client.InNamespace(proxy.Namespace)); err != nil {
		t.Fatal(err)
	}
	for _, cm := range maps.Items {
		for name, data := range cm.Data {
			if name == "config.yaml" {
				config = data
			} else if strings.HasSuffix(name, ".yaml") {
				policyFile, document = name, data
			}
		}
	}
	if config == "" || document == "" {
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(proxy), proxy); err != nil {
			t.Fatal(err)
		}
		t.Fatalf("missing native or policy config: %v", proxy.Status.Conditions)
	}
	return config, policyFile, document
}
