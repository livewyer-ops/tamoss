package workload_renderer

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	tamossv1alpha1 "github.com/livewyer-ops/tamoss/operator/api/v1alpha1"
	profiledefaults "github.com/livewyer-ops/tamoss/operator/internal/controller/defaults"
)

func TestSortedEnv(t *testing.T) {
	for _, env := range []map[string]string{nil, {}, {"Z": "last", "A": "first"}} {
		var want []string
		if len(env) != 0 {
			want = []string{"A", "Z"}
		}
		if got := sortedEnv(env); !slices.Equal(got, want) {
			t.Fatalf("sorted environment keys = %v, want %v", got, want)
		}
	}
}

func TestRenderToggles(t *testing.T) {
	cpuTarget := int32(80)
	maxUnavailable := intstr.FromInt(1)
	tests := []struct {
		name    string
		mutate  func(*tamossv1alpha1.Tamoss)
		want    []string
		wantNot []string
	}{
		{
			name: "worker disabled by default",
			want: []string{
				"Deployment/example-api",
				"Deployment/example-console",
				"Deployment/example-ui",
			},
			wantNot: []string{"Deployment/example-worker"},
		},
		{
			name: "worker enabled",
			mutate: func(tamoss *tamossv1alpha1.Tamoss) {
				tamoss.Spec.Worker.Enabled = ptr.To(true)
			},
			want: []string{"Deployment/example-worker"},
		},
		{
			name: "ingress enabled",
			mutate: func(tamoss *tamossv1alpha1.Tamoss) {
				tamoss.Spec.Ingress.Enabled = ptr.To(true)
			},
			want:    []string{"Ingress/example-api", "Ingress/example-ui"},
			wantNot: []string{"HTTPRoute/example-api"},
		},
		{
			name: "httpRoute enabled",
			mutate: func(tamoss *tamossv1alpha1.Tamoss) {
				tamoss.Spec.HTTPRoute.Enabled = true
			},
			want:    []string{"HTTPRoute/example-api", "HTTPRoute/example-ui"},
			wantNot: []string{"Ingress/example-api"},
		},
		{
			name: "networkPolicy enabled",
			mutate: func(tamoss *tamossv1alpha1.Tamoss) {
				tamoss.Spec.Worker.Enabled = ptr.To(true)
				tamoss.Spec.NetworkPolicy.Enabled = ptr.To(true)
			},
			want: []string{
				"NetworkPolicy/example-api",
				"NetworkPolicy/example-console",
				"NetworkPolicy/example-ui",
				"NetworkPolicy/example-worker",
			},
		},
		{
			name: "autoscaling enabled",
			mutate: func(tamoss *tamossv1alpha1.Tamoss) {
				tamoss.Spec.API.Autoscaling.Enabled = true
				tamoss.Spec.API.Autoscaling.TargetCPUUtilizationPercentage = &cpuTarget
				tamoss.Spec.UI.Autoscaling.Enabled = true
				tamoss.Spec.UI.Autoscaling.TargetCPUUtilizationPercentage = &cpuTarget
				tamoss.Spec.Console.Autoscaling.Enabled = true
				tamoss.Spec.Console.Autoscaling.TargetCPUUtilizationPercentage = &cpuTarget
			},
			want: []string{"HorizontalPodAutoscaler/example-api", "HorizontalPodAutoscaler/example-ui", "HorizontalPodAutoscaler/example-console"},
		},
		{
			name: "pdb enabled",
			mutate: func(tamoss *tamossv1alpha1.Tamoss) {
				tamoss.Spec.Worker.Enabled = ptr.To(true)
				tamoss.Spec.API.PDB.Enabled = ptr.To(true)
				tamoss.Spec.API.PDB.MaxUnavailable = &maxUnavailable
				tamoss.Spec.UI.PDB.Enabled = ptr.To(true)
				tamoss.Spec.UI.PDB.MaxUnavailable = &maxUnavailable
				tamoss.Spec.Worker.PDB.Enabled = ptr.To(true)
				tamoss.Spec.Worker.PDB.MaxUnavailable = &maxUnavailable
				tamoss.Spec.Console.PDB.Enabled = ptr.To(true)
				tamoss.Spec.Console.PDB.MaxUnavailable = &maxUnavailable
			},
			want: []string{
				"PodDisruptionBudget/example-api",
				"PodDisruptionBudget/example-console",
				"PodDisruptionBudget/example-ui",
				"PodDisruptionBudget/example-worker",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tamoss := rendererFixture()
			if tt.mutate != nil {
				tt.mutate(tamoss)
			}
			objects := Render(tamoss)
			for _, id := range tt.want {
				if !hasObject(objects, id) {
					t.Fatalf("expected rendered object %s in %v", id, renderedIDs(objects))
				}
			}
			for _, id := range tt.wantNot {
				if hasObject(objects, id) {
					t.Fatalf("did not expect rendered object %s in %v", id, renderedIDs(objects))
				}
			}
		})
	}
}

func TestRenderOrdersServicesBeforeDependentDeployments(t *testing.T) {
	objects := Render(rendererFixture())

	apiService := objectIndex(t, objects, "Service/example-api", func(obj client.Object) bool {
		_, ok := obj.(*corev1.Service)
		return ok && obj.GetName() == "example-api"
	})
	apiDeployment := objectIndex(t, objects, "Deployment/example-api", func(obj client.Object) bool {
		_, ok := obj.(*appsv1.Deployment)
		return ok && obj.GetName() == "example-api"
	})
	uiDeployment := objectIndex(t, objects, "Deployment/example-ui", func(obj client.Object) bool {
		_, ok := obj.(*appsv1.Deployment)
		return ok && obj.GetName() == "example-ui"
	})
	if apiService > apiDeployment || apiService > uiDeployment {
		t.Fatalf("expected API Service to render before dependent Deployments, got service=%d apiDeployment=%d uiDeployment=%d", apiService, apiDeployment, uiDeployment)
	}
}

func TestRenderExposesAPIInternalMetricsService(t *testing.T) {
	tamoss := rendererFixture()

	objects := Render(tamoss)

	apiService := serviceByName(t, objects, "example-api")
	if len(apiService.Annotations) != 0 {
		t.Fatalf("API Service should not expose metrics scrape annotations, got %#v", apiService.Annotations)
	}
	metricsService := serviceByName(t, objects, "example-api-metrics")
	if metricsService.Spec.Type != corev1.ServiceTypeClusterIP {
		t.Fatalf("metrics Service should be ClusterIP, got %q", metricsService.Spec.Type)
	}
	if metricsService.Annotations[metricsPathAnnotation] != "/metrics" ||
		metricsService.Annotations[metricsPortAnnotation] != "9090" ||
		metricsService.Annotations[prometheusScrapeAnnotation] != "true" ||
		metricsService.Annotations[prometheusPathAnnotation] != "/metrics" ||
		metricsService.Annotations[prometheusPortAnnotation] != "9090" {
		t.Fatalf("expected metrics Service scrape annotations, got %#v", metricsService.Annotations)
	}
	if metricsService.Spec.Selector["app.kubernetes.io/component"] != "api" {
		t.Fatalf("metrics Service should select API pods, got %#v", metricsService.Spec.Selector)
	}
	if len(metricsService.Spec.Ports) != 1 ||
		metricsService.Spec.Ports[0].Name != metricsPortName ||
		metricsService.Spec.Ports[0].Port != 9090 ||
		metricsService.Spec.Ports[0].TargetPort.StrVal != metricsPortName {
		t.Fatalf("unexpected metrics Service ports: %#v", metricsService.Spec.Ports)
	}
	uiService := serviceByName(t, objects, "example-ui")
	if len(uiService.Annotations) != 0 {
		t.Fatalf("UI Service should not expose metrics scrape annotations, got %#v", uiService.Annotations)
	}
}

func TestRenderKeepsMetricsServiceSeparateFromConfiguredAPIServicePort(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.Service.API.Ports = []corev1.ServicePort{{
		Name:       "http",
		Port:       9000,
		TargetPort: intstr.FromString("http"),
		Protocol:   corev1.ProtocolTCP,
	}}

	objects := Render(tamoss)

	apiService := serviceByName(t, objects, "example-api")
	if len(apiService.Annotations) != 0 {
		t.Fatalf("API Service should not expose metrics scrape annotations, got %#v", apiService.Annotations)
	}
	metricsService := serviceByName(t, objects, "example-api-metrics")
	if metricsService.Annotations[metricsPortAnnotation] != "9090" ||
		metricsService.Annotations[prometheusPortAnnotation] != "9090" {
		t.Fatalf("expected metrics Service port 9090, got %#v", metricsService.Annotations)
	}
}

func TestRenderUsesExplicitDevelopmentTagWhenImageTagOmitted(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.API.Image.Tag = ""
	tamoss.Spec.UI.Image.Tag = ""

	objects := Render(tamoss)

	api := deploymentByName(t, objects, "example-api")
	if got := api.Spec.Template.Spec.Containers[0].Image; got != "livewyer/tamoss-api:dev" {
		t.Fatalf("expected API image to use explicit development tag, got %q", got)
	}
	ui := deploymentByName(t, objects, "example-ui")
	if got := ui.Spec.Template.Spec.Containers[0].Image; got != "livewyer/tamoss-ui:dev" {
		t.Fatalf("expected UI image to use explicit development tag, got %q", got)
	}
}

func objectIndex(t *testing.T, objects []client.Object, id string, match func(client.Object) bool) int {
	t.Helper()
	for i, obj := range objects {
		if match(obj) {
			return i
		}
	}
	t.Fatalf("expected object %s in %v", id, renderedIDs(objects))
	return -1
}

func TestRenderAdvancedExtraResources(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.Advanced.ExtraResources = []apiextensionsv1.JSON{{
		Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"example-extra"},"data":{"mode":"advanced"}}`),
	}}

	objects := Render(tamoss)

	extra := unstructuredByName(t, objects, "ConfigMap", "example-extra")
	if extra.GetNamespace() != tamoss.Namespace {
		t.Fatalf("expected advanced extra resource namespace %q, got %q", tamoss.Namespace, extra.GetNamespace())
	}
	if got, _, _ := unstructured.NestedString(extra.Object, "data", "mode"); got != "advanced" {
		t.Fatalf("expected advanced extra resource data, got %q", got)
	}
}

func TestRenderUsesServicePortForAPIContainer(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.API.Env = map[string]string{
		"TAMOSS_METRICS_BIND_ADDRESS": "127.0.0.1",
		"TAMOSS_METRICS_PORT":         "0",
	}
	tamoss.Spec.Service.API.Ports = []corev1.ServicePort{{
		Name:       "http",
		Port:       9000,
		TargetPort: intstr.FromString("http"),
		Protocol:   corev1.ProtocolTCP,
	}}

	objects := Render(tamoss)
	for _, obj := range objects {
		deployment, ok := obj.(*appsv1.Deployment)
		if !ok || deployment.Name != "example-api" {
			continue
		}
		container := deployment.Spec.Template.Spec.Containers[0]
		if got := container.Ports[0].ContainerPort; got != 9000 {
			t.Fatalf("expected API container port 9000, got %d", got)
		}
		if len(container.Ports) != 2 ||
			container.Ports[1].Name != metricsPortName ||
			container.Ports[1].ContainerPort != apiMetricsPort {
			t.Fatalf("expected API metrics container port, got %#v", container.Ports)
		}
		if envValue(container.Env, "TAMOSS_METRICS_PORT") != "9090" {
			t.Fatalf("expected API metrics port env, got %#v", container.Env)
		}
		if envValue(container.Env, "TAMOSS_METRICS_BIND_ADDRESS") != "0.0.0.0" {
			t.Fatalf("expected API metrics bind address env, got %#v", container.Env)
		}
		if envCount(container.Env, "TAMOSS_METRICS_PORT") != 1 ||
			envCount(container.Env, "TAMOSS_METRICS_BIND_ADDRESS") != 1 {
			t.Fatalf("expected operator-managed API metrics env once, got %#v", container.Env)
		}
		return
	}
	t.Fatalf("expected API deployment in %v", renderedIDs(objects))
}

func TestRenderExposesWorkerMetricsPort(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.Worker.Enabled = ptr.To(true)
	tamoss.Spec.Worker.Env = map[string]string{
		"TAMOSS_METRICS_BIND_ADDRESS": "127.0.0.1",
		"TAMOSS_METRICS_PORT":         "0",
	}

	objects := Render(tamoss)
	for _, obj := range objects {
		deployment, ok := obj.(*appsv1.Deployment)
		if !ok || deployment.Name != "example-worker" {
			continue
		}
		container := deployment.Spec.Template.Spec.Containers[0]
		if len(container.Ports) != 1 ||
			container.Ports[0].Name != metricsPortName ||
			container.Ports[0].ContainerPort != apiMetricsPort {
			t.Fatalf("expected worker metrics container port, got %#v", container.Ports)
		}
		if envValue(container.Env, "TAMOSS_METRICS_PORT") != "9090" {
			t.Fatalf("expected worker metrics port env, got %#v", container.Env)
		}
		if envValue(container.Env, "TAMOSS_METRICS_BIND_ADDRESS") != "0.0.0.0" {
			t.Fatalf("expected worker metrics bind address env, got %#v", container.Env)
		}
		if envCount(container.Env, "TAMOSS_METRICS_PORT") != 1 ||
			envCount(container.Env, "TAMOSS_METRICS_BIND_ADDRESS") != 1 {
			t.Fatalf("expected operator-managed worker metrics env once, got %#v", container.Env)
		}
		return
	}
	t.Fatalf("expected worker deployment in %v", renderedIDs(objects))
}

func TestRenderAPICORSAllowedOrigins(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.Worker.Enabled = ptr.To(true)
	tamoss.Spec.API.CORS.AllowedOrigins = []string{
		"https://player.example.com",
		" https://app.example.com ",
	}
	tamoss.Spec.API.CORS.AllowedOriginRegexes = []string{
		" ^https://[a-z0-9-]+\\.example-pages\\.com$ ",
	}

	objects := Render(tamoss)
	api := deploymentByName(t, objects, "example-api")
	if got := envValue(api.Spec.Template.Spec.Containers[0].Env, "TAMOSS_CORS_ALLOWED_ORIGINS"); got != "https://player.example.com,https://app.example.com" {
		t.Fatalf("expected API CORS origins env, got %q", got)
	}
	if got := envValue(api.Spec.Template.Spec.Containers[0].Env, "TAMOSS_CORS_ALLOWED_ORIGIN_REGEXES"); got != "^https://[a-z0-9-]+\\.example-pages\\.com$" {
		t.Fatalf("expected API CORS origin regex env, got %q", got)
	}

	for _, name := range []string{"example-ui", "example-worker", "example-console"} {
		deployment := deploymentByName(t, objects, name)
		if hasEnv(deployment.Spec.Template.Spec.Containers[0].Env, "TAMOSS_CORS_ALLOWED_ORIGINS") {
			t.Fatalf("%s should not receive API CORS origins env", name)
		}
		if hasEnv(deployment.Spec.Template.Spec.Containers[0].Env, "TAMOSS_CORS_ALLOWED_ORIGIN_REGEXES") {
			t.Fatalf("%s should not receive API CORS origin regex env", name)
		}
	}
}

func TestRenderMultiServerSecurityDefaults(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.Profile = tamossv1alpha1.TamossProfileMultiServer
	profiledefaults.Apply(tamoss, profiledefaults.DevelopmentImages)

	objects := Render(tamoss)
	for _, name := range []string{"example-api", "example-ui", "example-worker", "example-console"} {
		deployment := deploymentByName(t, objects, name)
		podSecurityContext := deployment.Spec.Template.Spec.SecurityContext
		if podSecurityContext == nil || podSecurityContext.RunAsNonRoot == nil || !*podSecurityContext.RunAsNonRoot {
			t.Fatalf("expected %s pod runAsNonRoot, got %#v", name, podSecurityContext)
		}
		if podSecurityContext.SeccompProfile == nil || podSecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
			t.Fatalf("expected %s runtime default seccomp, got %#v", name, podSecurityContext)
		}
		container := deployment.Spec.Template.Spec.Containers[0]
		if container.SecurityContext == nil ||
			container.SecurityContext.AllowPrivilegeEscalation == nil ||
			*container.SecurityContext.AllowPrivilegeEscalation ||
			container.SecurityContext.Capabilities == nil ||
			len(container.SecurityContext.Capabilities.Drop) != 1 ||
			container.SecurityContext.Capabilities.Drop[0] != "ALL" {
			t.Fatalf("expected %s restricted container security context, got %#v", name, container.SecurityContext)
		}
		if len(container.Resources.Requests) == 0 {
			t.Fatalf("expected %s resource requests", name)
		}
		if !hasObject(objects, "PodDisruptionBudget/"+name) {
			t.Fatalf("expected PDB for %s in %v", name, renderedIDs(objects))
		}
		policy := networkPolicyByName(t, objects, name)
		if len(policy.Spec.PolicyTypes) != 2 {
			t.Fatalf("expected ingress and egress policy types for %s, got %#v", name, policy.Spec.PolicyTypes)
		}
	}
}

func TestRenderHTTPRouteDefaultsToComponentBackend(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.HTTPRoute.Enabled = true
	tamoss.Spec.HTTPRoute.ParentRefs = []tamossv1alpha1.HTTPRouteParentRef{{
		Name:        "public-gateway",
		Namespace:   "platform",
		SectionName: "https",
	}}
	tamoss.Spec.HTTPRoute.API.Hostnames = []string{"api.example.com"}

	objects := Render(tamoss)
	route := httpRouteByName(t, objects, "example-api")
	if len(route.Spec.Hostnames) != 1 || string(route.Spec.Hostnames[0]) != "api.example.com" {
		t.Fatalf("expected API HTTPRoute hostname, got %#v", route.Spec.Hostnames)
	}
	parentRefs := route.Spec.ParentRefs
	if len(parentRefs) != 1 {
		t.Fatalf("expected API HTTPRoute parentRefs, got %#v", parentRefs)
	}
	parentRef := parentRefs[0]
	if string(parentRef.Name) != "public-gateway" || parentRef.Namespace == nil || string(*parentRef.Namespace) != "platform" ||
		parentRef.SectionName == nil || string(*parentRef.SectionName) != "https" {
		t.Fatalf("expected configured parentRef, got %#v", parentRef)
	}
	if len(route.Spec.Rules) == 0 || len(route.Spec.Rules[0].BackendRefs) == 0 ||
		string(route.Spec.Rules[0].BackendRefs[0].Name) != "example-api" {
		t.Fatalf("expected default API backendRef on route: %#v", route.Spec.Rules)
	}
}

func TestValidateHTTPRouteFiltersReportsUnsupportedCombinations(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.HTTPRoute.Enabled = true
	tamoss.Spec.HTTPRoute.API.Filters = []apiextensionsv1.JSON{
		{Raw: []byte(`{"type":"RequestRedirect","requestRedirect":{"scheme":"https"}}`)},
		{Raw: []byte(`{"type":"URLRewrite","urlRewrite":{"hostname":"api.internal.example.com"}}`)},
	}

	invalid := ValidateHTTPRouteFilters(tamoss)
	if len(invalid) == 0 {
		t.Fatal("expected incompatible RequestRedirect and URLRewrite filters to be reported")
	}
}

func TestRenderUsesDedicatedWorkloadServiceAccount(t *testing.T) {
	tamoss := rendererFixture()
	objects := Render(tamoss)

	var serviceAccount *corev1.ServiceAccount
	var apiDeployment *appsv1.Deployment
	for _, obj := range objects {
		if obj.GetName() == "example-workload" {
			serviceAccount, _ = obj.(*corev1.ServiceAccount)
		}
		if deployment, ok := obj.(*appsv1.Deployment); ok && deployment.GetName() == "example-api" {
			apiDeployment = deployment
		}
	}
	if serviceAccount == nil {
		t.Fatalf("expected dedicated workload ServiceAccount in %v", renderedIDs(objects))
	}
	if serviceAccount.AutomountServiceAccountToken == nil || *serviceAccount.AutomountServiceAccountToken {
		t.Fatalf("expected automountServiceAccountToken=false, got %#v", serviceAccount.AutomountServiceAccountToken)
	}
	if apiDeployment == nil || apiDeployment.Spec.Template.Spec.ServiceAccountName != "example-workload" {
		t.Fatalf("expected API deployment to use example-workload ServiceAccount")
	}
}

func TestRenderConsoleUsesIsolatedReadOnlyIdentity(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.Service.Type = corev1.ServiceTypeLoadBalancer
	tamoss.Spec.Service.Console.Ports = []corev1.ServicePort{{
		Name:       "http",
		Port:       8181,
		TargetPort: intstr.FromInt32(9999),
		Protocol:   corev1.ProtocolUDP,
		NodePort:   32000,
	}}
	tamoss.Spec.UI.Env = map[string]string{consoleUpstreamEnv: "http://untrusted.invalid"}
	profiledefaults.Apply(tamoss, profiledefaults.DevelopmentImages)
	objects := Render(tamoss)

	console := deploymentByName(t, objects, "example-console")
	if console.Spec.Template.Spec.ServiceAccountName != "example-console" ||
		console.Spec.Template.Spec.ServiceAccountName == serviceAccountName(tamoss) {
		t.Fatalf("Console must use its isolated ServiceAccount, got %q", console.Spec.Template.Spec.ServiceAccountName)
	}
	if console.Spec.Template.Spec.AutomountServiceAccountToken == nil || !*console.Spec.Template.Spec.AutomountServiceAccountToken {
		t.Fatalf("Console must mount its scoped Kubernetes token")
	}
	container := console.Spec.Template.Spec.Containers[0]
	if container.Image != "livewyer/tamoss-console-api:1.0.0" || len(container.Ports) != 1 || container.Ports[0].ContainerPort != 8080 {
		t.Fatalf("unexpected Console image or port: %#v", container)
	}
	if envValue(container.Env, consoleInstanceEnv) != "example" || envValue(container.Env, consoleBindEnv) != ":8080" {
		t.Fatalf("unexpected Console scope env: %#v", container.Env)
	}
	if len(container.EnvFrom) != 0 {
		t.Fatalf("default Console must not consume Secrets via envFrom: %#v", container.EnvFrom)
	}
	if container.ReadinessProbe == nil || container.ReadinessProbe.HTTPGet == nil || container.ReadinessProbe.HTTPGet.Path != "/ui-api/v1/readyz" ||
		container.LivenessProbe == nil || container.LivenessProbe.HTTPGet == nil || container.LivenessProbe.HTTPGet.Path != "/ui-api/v1/healthz" {
		t.Fatalf("unexpected Console probes: readiness=%#v liveness=%#v", container.ReadinessProbe, container.LivenessProbe)
	}
	if container.SecurityContext == nil || container.SecurityContext.ReadOnlyRootFilesystem == nil || !*container.SecurityContext.ReadOnlyRootFilesystem ||
		container.SecurityContext.AllowPrivilegeEscalation == nil || *container.SecurityContext.AllowPrivilegeEscalation {
		t.Fatalf("unexpected Console security context: %#v", container.SecurityContext)
	}

	service := serviceByName(t, objects, "example-console")
	if service.Spec.Type != corev1.ServiceTypeClusterIP || service.Spec.Selector["app.kubernetes.io/component"] != "console" {
		t.Fatalf("Console Service must remain an internal ClusterIP: %#v", service.Spec)
	}
	if len(service.Spec.Ports) != 1 || service.Spec.Ports[0].Port != 8181 || service.Spec.Ports[0].TargetPort.StrVal != "http" ||
		service.Spec.Ports[0].Protocol != corev1.ProtocolTCP || service.Spec.Ports[0].NodePort != 0 {
		t.Fatalf("custom Console Service port must target the Console HTTP container port: %#v", service.Spec.Ports)
	}
	ui := deploymentByName(t, objects, "example-ui")
	uiEnv := ui.Spec.Template.Spec.Containers[0].Env
	if got := envValue(uiEnv, consoleUpstreamEnv); got != "http://example-console:8181" || envCount(uiEnv, consoleUpstreamEnv) != 1 {
		t.Fatalf("expected one operator-owned Console upstream, got %#v", uiEnv)
	}

	var account *corev1.ServiceAccount
	var role *rbacv1.Role
	var binding *rbacv1.RoleBinding
	for _, object := range objects {
		switch object := object.(type) {
		case *corev1.ServiceAccount:
			if object.Name == "example-console" {
				account = object
			}
		case *rbacv1.Role:
			if object.Name == "example-console" {
				role = object
			}
		case *rbacv1.RoleBinding:
			if object.Name == "example-console" {
				binding = object
			}
		}
	}
	if account == nil || account.AutomountServiceAccountToken == nil || !*account.AutomountServiceAccountToken {
		t.Fatalf("expected token-mounting Console ServiceAccount")
	}
	if role == nil || binding == nil || binding.RoleRef.Name != "example-console" ||
		len(binding.Subjects) != 1 || binding.Subjects[0].Name != "example-console" {
		t.Fatalf("unexpected Console RoleBinding: role=%#v binding=%#v", role, binding)
	}
	for _, expected := range []struct {
		group    string
		resource string
		verbs    []string
	}{
		{group: "tamoss.livewyer.io", resource: "tamosses", verbs: []string{"get", "list", "watch"}},
		{group: "tamoss.livewyer.io", resource: "storagebackends", verbs: []string{"get", "list", "watch"}},
		{group: "tamoss.livewyer.io", resource: "ingestruns", verbs: []string{"get", "list"}},
		{group: "tamoss.livewyer.io", resource: "ingestruns", verbs: []string{"patch"}},
		{group: "apps", resource: "deployments", verbs: []string{"get", "list", "watch"}},
		{group: "apps", resource: "replicasets", verbs: []string{"get", "list", "watch"}},
	} {
		found := false
		for _, rule := range role.Rules {
			if slices.Contains(rule.APIGroups, expected.group) &&
				slices.Contains(rule.Resources, expected.resource) &&
				slices.Equal(rule.Verbs, expected.verbs) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("Console Role is missing read access to %s/%s: %#v", expected.group, expected.resource, role.Rules)
		}
	}
	for _, rule := range role.Rules {
		for _, resource := range rule.Resources {
			if resource == "secrets" || resource == "pods/log" || resource == "pods/exec" || resource == "services/proxy" {
				t.Fatalf("Console Role exposes forbidden resource %q", resource)
			}
			if resource == "tamosses" && (len(rule.ResourceNames) != 1 || rule.ResourceNames[0] != "example") {
				t.Fatalf("Console Tamoss access is not instance-scoped: %#v", rule)
			}
		}
		for _, verb := range rule.Verbs {
			if verb == "get" || verb == "list" || verb == "watch" {
				continue
			}
			if verb != "patch" || len(rule.APIGroups) != 1 || rule.APIGroups[0] != "tamoss.livewyer.io" ||
				len(rule.Resources) != 1 || rule.Resources[0] != "ingestruns" {
				t.Fatalf("Console Role contains unexpected mutation %q in %#v", verb, rule)
			}
		}
	}
}

func TestRenderConsoleCanBeDisabled(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.Console.Enabled = ptr.To(false)
	objects := Render(tamoss)
	for _, id := range []string{
		"Deployment/example-console",
		"Service/example-console",
		"ServiceAccount/example-console",
		"Role/example-console",
		"RoleBinding/example-console",
	} {
		if hasObject(objects, id) {
			t.Fatalf("did not expect disabled Console object %s in %v", id, renderedIDs(objects))
		}
	}
}

func TestRenderConsoleIsOmittedByDefault(t *testing.T) {
	t.Parallel()
	tamoss := rendererFixture()
	tamoss.Spec.Console = tamossv1alpha1.ConsoleComponentSpec{}
	profiledefaults.Apply(tamoss, profiledefaults.DevelopmentImages)
	objects := Render(tamoss)
	if hasObject(objects, "Deployment/example-console") || hasObject(objects, "Role/example-console") {
		t.Fatalf("did not expect opt-in Console resources in %v", renderedIDs(objects))
	}
}

func TestRenderCNPGRuntimeSecrets(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.Worker.Enabled = ptr.To(true)
	tamoss.Spec.Backends.DB = tamossv1alpha1.DBBackendSpec{
		ProvidedBy: tamossv1alpha1.BackendProvidedByCNPG,
		CNPG:       &tamossv1alpha1.DBCNPGSpec{},
	}

	objects := Render(tamoss)
	for _, name := range []string{"example-api", "example-worker"} {
		deployment := deploymentByName(t, objects, name)
		container := deployment.Spec.Template.Spec.Containers[0]
		if !hasSecretKeyEnv(container.Env, "POSTGRES_USER", "example-db-app", "username") ||
			!hasSecretKeyEnv(container.Env, "POSTGRES_PASSWORD", "example-db-app", "password") {
			t.Fatalf("%s should expose CNPG credentials as POSTGRES_* env vars, got %#v", name, container.Env)
		}
		if !hasEnvFromSecret(container.EnvFrom, "example-db-app") {
			t.Fatalf("%s should read CNPG app secret via envFrom, got %#v", name, container.EnvFrom)
		}
	}

	ui := deploymentByName(t, objects, "example-ui")
	if hasEnvFromSecret(ui.Spec.Template.Spec.Containers[0].EnvFrom, "example-db-app") {
		t.Fatalf("UI should not read CNPG app secret")
	}
}

func TestRenderRustFSOperatorRuntimeSecrets(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.Worker.Enabled = ptr.To(true)
	tamoss.Spec.Backends.S3 = tamossv1alpha1.S3BackendSpec{
		ProvidedBy:     tamossv1alpha1.S3BackendProvidedByRustFSOperator,
		RustFSOperator: &tamossv1alpha1.S3RustFSOperatorSpec{},
	}

	objects := Render(tamoss)
	for _, name := range []string{"example-api", "example-worker"} {
		deployment := deploymentByName(t, objects, name)
		container := deployment.Spec.Template.Spec.Containers[0]
		if !hasEnvFromSecret(container.EnvFrom, "example-s3-creds") {
			t.Fatalf("%s should read RustFS credentials secret via envFrom, got %#v", name, container.EnvFrom)
		}
		if !hasEnv(container.Env, "TAMOSS_S3_ACCESS_KEY") || !hasEnv(container.Env, "TAMOSS_S3_SECRET_KEY") {
			t.Fatalf("%s should keep TAMOSS S3 env aliases for app config, got %#v", name, container.Env)
		}
	}

	ui := deploymentByName(t, objects, "example-ui")
	if hasEnvFromSecret(ui.Spec.Template.Spec.Containers[0].EnvFrom, "example-s3-creds") {
		t.Fatalf("UI should not read RustFS credentials secret")
	}
}

func TestRenderStorageBackendCredentialsRuntimeFileMount(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.Worker.Enabled = ptr.To(true)

	objects := Render(tamoss)
	for _, name := range []string{"example-api", "example-worker"} {
		deployment := deploymentByName(t, objects, name)
		container := deployment.Spec.Template.Spec.Containers[0]
		if envValue(container.Env, "TAMOSS_STORAGE_BACKEND_CREDENTIALS_FILE") != "/run/tamoss/storage-backend-credentials/credentials.json" {
			t.Fatalf("%s should receive runtime credentials file path, got %#v", name, container.Env)
		}
		if !hasVolumeMount(container.VolumeMounts, "storage-backend-credentials", "/run/tamoss/storage-backend-credentials") {
			t.Fatalf("%s should mount runtime credentials secret, got %#v", name, container.VolumeMounts)
		}
		if !hasSecretVolume(deployment.Spec.Template.Spec.Volumes, "storage-backend-credentials", "example-storage-backend-credentials", 0o444) {
			t.Fatalf("%s should use runtime credentials secret volume, got %#v", name, deployment.Spec.Template.Spec.Volumes)
		}
	}

	ui := deploymentByName(t, objects, "example-ui")
	if hasSecretVolume(ui.Spec.Template.Spec.Volumes, "storage-backend-credentials", "example-storage-backend-credentials", 0o444) {
		t.Fatalf("UI should not mount runtime storage backend credentials")
	}
}

func TestRenderAuthentikOAuthCredentialSecret(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.Worker.Enabled = ptr.To(true)
	tamoss.Spec.Auth = tamossv1alpha1.AuthSpec{
		ProvidedBy: tamossv1alpha1.AuthProvidedByAuthentikBlueprints,
		Required:   true,
		AuthentikBlueprints: &tamossv1alpha1.AuthentikBlueprintsSpec{
			PlatformNamespace: "authentik",
			IssuerURL:         "https://auth.example.com",
			InternalURL:       "http://authentik.auth.svc:9000",
			RedirectURIs:      []string{"https://app.example.com/auth/callback"},
		},
	}
	objects := Render(tamoss)
	api := deploymentByName(t, objects, "example-api").Spec.Template.Spec.Containers[0]
	if !hasEnvFromSecret(api.EnvFrom, "example-oauth2-creds") {
		t.Fatalf("API should read Authentik OAuth2 credentials via envFrom, got %#v", api.EnvFrom)
	}
	if envValue(api.Env, "TAMOSS_OAUTH2_ENABLED") != "true" {
		t.Fatalf("API should enable OAuth2, got %#v", api.Env)
	}
	if envValue(api.Env, "TAMOSS_OAUTH2_ISSUER") != "https://auth.example.com/application/o/tamoss-tams-example/" {
		t.Fatalf("API should use public issuer, got %#v", api.Env)
	}
	if envValue(api.Env, "TAMOSS_OAUTH2_JWKS_URI") != "http://authentik.auth.svc:9000/application/o/tamoss-tams-example/jwks/" {
		t.Fatalf("API should use internal JWKS URI, got %#v", api.Env)
	}
	if hasEnv(api.Env, "TAMOSS_OAUTH2_ALLOW_UNSCOPED_FULL_ACCESS") {
		t.Fatalf("API should rely on the OAuth2 default for unscoped access, got %#v", api.Env)
	}
	ui := deploymentByName(t, objects, "example-ui").Spec.Template.Spec.Containers[0]
	if hasEnvFromSecret(ui.EnvFrom, "example-oauth2-creds") || hasEnv(ui.Env, "TAMOSS_OAUTH2_CLIENT_SECRET") {
		t.Fatalf("UI must not receive Authentik OAuth2 credentials, got env=%#v envFrom=%#v", ui.Env, ui.EnvFrom)
	}

	worker := deploymentByName(t, objects, "example-worker")
	if hasEnvFromSecret(worker.Spec.Template.Spec.Containers[0].EnvFrom, "example-oauth2-creds") {
		t.Fatalf("worker should not read Authentik OAuth2 credentials")
	}
}

func TestRenderExternalOAuthCredentialSecret(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.Worker.Enabled = ptr.To(true)
	tamoss.Spec.Auth = tamossv1alpha1.AuthSpec{
		ProvidedBy:                    tamossv1alpha1.AuthProvidedByExternal,
		Required:                      true,
		OAuth2AllowUnscopedFullAccess: ptr.To(false),
		External: &tamossv1alpha1.AuthExternalSpec{
			OAuth2: tamossv1alpha1.OAuth2Spec{
				Enabled:    true,
				Issuer:     "https://auth.example.com/application/o/tamoss/",
				JWKSURI:    "https://auth.example.com/application/o/tamoss/jwks/",
				Algorithms: []string{"RS256"},
				ClientCredentialsSecret: tamossv1alpha1.OAuth2ClientCredentialsSecretSpec{
					ExistingSecret: "external-oauth-creds",
				},
			},
		},
	}
	objects := Render(tamoss)
	api := deploymentByName(t, objects, "example-api").Spec.Template.Spec.Containers[0]
	if !hasEnvFromSecret(api.EnvFrom, "external-oauth-creds") {
		t.Fatalf("API should read external OAuth2 credentials via envFrom, got %#v", api.EnvFrom)
	}
	if hasEnvFromSecret(api.EnvFrom, "example-oauth2-creds") {
		t.Fatal("API should not read generated Authentik OAuth2 credentials")
	}
	if envValue(api.Env, "TAMOSS_OAUTH2_ENABLED") != "true" {
		t.Fatalf("API should enable OAuth2, got %#v", api.Env)
	}
	if envValue(api.Env, "TAMOSS_OAUTH2_ALLOW_UNSCOPED_FULL_ACCESS") != "false" {
		t.Fatalf("API should render strict OAuth2 unscoped access, got %#v", api.Env)
	}
	ui := deploymentByName(t, objects, "example-ui").Spec.Template.Spec.Containers[0]
	if hasEnvFromSecret(ui.EnvFrom, "external-oauth-creds") || hasEnv(ui.Env, "TAMOSS_OAUTH2_CLIENT_SECRET") {
		t.Fatalf("UI must not receive external OAuth2 credentials, got env=%#v envFrom=%#v", ui.Env, ui.EnvFrom)
	}

	worker := deploymentByName(t, objects, "example-worker")
	if hasEnvFromSecret(worker.Spec.Template.Spec.Containers[0].EnvFrom, "external-oauth-creds") {
		t.Fatalf("worker should not read external OAuth2 credentials")
	}
}

func TestRenderAuthentikTraefikForwardAuth(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.Ingress.Enabled = ptr.To(true)
	tamoss.Spec.Ingress.ClassName = "traefik"
	tamoss.Spec.Ingress.Annotations = map[string]string{
		"cert-manager.io/cluster-issuer": "tamoss-selfsigned",
	}
	tamoss.Spec.Ingress.TLS = []networkingv1.IngressTLS{{
		SecretName: "tamoss-tls",
		Hosts:      []string{"api.example.com", "app.example.com"},
	}}
	tamoss.Spec.Ingress.API.Host = "api.example.com"
	tamoss.Spec.Ingress.UI.Web.Host = "app.example.com"
	tamoss.Spec.Auth = tamossv1alpha1.AuthSpec{
		ProvidedBy: tamossv1alpha1.AuthProvidedByAuthentikBlueprints,
		Required:   true,
		AuthentikBlueprints: &tamossv1alpha1.AuthentikBlueprintsSpec{
			PlatformNamespace: "auth",
			IssuerURL:         "https://auth.example.com",
			InternalURL:       "http://authentik-server.auth.svc.cluster.local",
		},
	}

	objects := Render(tamoss)
	if !hasObject(objects, "Middleware/example-authentik") ||
		!hasObject(objects, "Service/example-authentik-outpost") ||
		!hasObject(objects, "Ingress/example-authentik-outpost") {
		t.Fatalf("expected Authentik forward-auth resources in %v", renderedIDs(objects))
	}
	middleware := unstructuredByName(t, objects, "Middleware", "example-authentik")
	address, _, _ := unstructured.NestedString(middleware.Object, "spec", "forwardAuth", "address")
	if address != "http://authentik-server.auth.svc.cluster.local/outpost.goauthentik.io/auth/traefik" {
		t.Fatalf("expected Authentik forward-auth address, got %q", address)
	}
	headers, _, _ := unstructured.NestedStringSlice(middleware.Object, "spec", "forwardAuth", "authResponseHeaders")
	if len(headers) == 0 || headers[0] != "X-authentik-username" {
		t.Fatalf("expected Authentik response headers, got %#v", headers)
	}

	uiIngress := ingressByName(t, objects, "example-ui")
	if got := uiIngress.Annotations[traefikMiddlewareAnnotation]; got != "tams-example-authentik@kubernetescrd" {
		t.Fatalf("expected UI ingress Authentik middleware annotation, got %q", got)
	}
	apiIngress := ingressByName(t, objects, "example-api")
	if got := apiIngress.Annotations[traefikMiddlewareAnnotation]; got != "" {
		t.Fatalf("API ingress should not receive Authentik middleware, got %q", got)
	}
	outpostIngress := ingressByName(t, objects, "example-authentik-outpost")
	if got := outpostIngress.Spec.Rules[0].HTTP.Paths[0].Path; got != "/outpost.goauthentik.io/" {
		t.Fatalf("expected Authentik outpost path, got %q", got)
	}
	outpostService := serviceByName(t, objects, "example-authentik-outpost")
	if outpostService.Spec.Type != corev1.ServiceTypeExternalName ||
		outpostService.Spec.ExternalName != "authentik-server.auth.svc.cluster.local" {
		t.Fatalf("unexpected Authentik outpost Service: %#v", outpostService.Spec)
	}
}

func TestRenderTrustedForwardAuthBoundary(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.Ingress.Enabled = ptr.To(true)
	tamoss.Spec.Ingress.ClassName = "traefik"
	tamoss.Spec.Ingress.UI.Web.Host = "app.example.com"
	tamoss.Spec.Auth = tamossv1alpha1.AuthSpec{
		ProvidedBy: tamossv1alpha1.AuthProvidedByAuthentikBlueprints,
		Required:   true,
		AuthentikBlueprints: &tamossv1alpha1.AuthentikBlueprintsSpec{
			InternalURL: "http://authentik-server.auth.svc.cluster.local",
			GroupBindings: []tamossv1alpha1.AuthentikGroupBindingSpec{
				{GroupName: "tamoss-viewers", Permissions: []string{"viewer"}},
				{GroupName: "authentik Admins", Permissions: []string{"operator", "admin", "operator"}},
			},
		},
	}
	tamoss.Spec.API.Env = map[string]string{
		"TAMOSS_AUTH_REQUIRED":                   "false",
		"TAMOSS_TRUST_FORWARD_AUTH_HEADERS":      "false",
		"TAMOSS_FORWARD_AUTH_SHARED_SECRET_FILE": "/tmp/untrusted",
		"TAMOSS_FORWARD_AUTH_GROUP_BINDINGS":     "[]",
	}
	tamoss.Spec.UI.Env = map[string]string{
		"TAMOSS_UI_AUTH_MODE":                            "none",
		"TAMOSS_API_FORWARD_AUTH_SHARED_SECRET_FILE":     "/tmp/untrusted-api",
		"TAMOSS_CONSOLE_FORWARD_AUTH_SHARED_SECRET_FILE": "/tmp/untrusted-console",
		"TAMOSS_API_TOKEN":                               "browser-token",
		"TAMOSS_OAUTH2_CLIENT_SECRET":                    "browser-oauth-secret",
	}
	tamoss.Spec.Console.Env = map[string]string{
		"TAMOSS_CONSOLE_AUTH_MODE":                "development-anonymous",
		"TAMOSS_CONSOLE_FORWARD_AUTH_SECRET_FILE": "/tmp/untrusted",
		"TAMOSS_CONSOLE_GROUP_ROLE_BINDINGS":      "[]",
	}

	objects := Render(tamoss)
	if !hasObject(objects, "Secret/example-forward-auth") {
		t.Fatalf("expected generated forward-auth Secret in %v", renderedIDs(objects))
	}
	wantBindings := `[{"groupName":"authentik Admins","permissions":["admin","operator"]},{"groupName":"tamoss-viewers","permissions":["viewer"]}]`
	wantProofKeys := map[string][]string{
		"api":     {ForwardAuthAPIProofSecretKey},
		"ui":      {ForwardAuthAPIProofSecretKey, ForwardAuthConsoleProofSecretKey},
		"console": {ForwardAuthConsoleProofSecretKey},
	}
	for _, component := range []string{"api", "ui", "console"} {
		deployment := deploymentByName(t, objects, "example-"+component)
		container := deployment.Spec.Template.Spec.Containers[0]
		if !hasVolumeMount(container.VolumeMounts, "forward-auth-proof", "/run/tamoss/forward-auth") {
			t.Fatalf("%s should mount only the forward-auth proof directory, got %#v", component, container.VolumeMounts)
		}
		if !hasSecretVolumeItems(deployment.Spec.Template.Spec.Volumes, "forward-auth-proof", "example-forward-auth", 0o444, wantProofKeys[component]) {
			t.Fatalf("%s should mount only its required proof keys, got %#v", component, deployment.Spec.Template.Spec.Volumes)
		}
	}

	api := deploymentByName(t, objects, "example-api").Spec.Template.Spec.Containers[0]
	if envValue(api.Env, "TAMOSS_TRUST_FORWARD_AUTH_HEADERS") != "true" ||
		envValue(api.Env, "TAMOSS_FORWARD_AUTH_SHARED_SECRET_FILE") != "/run/tamoss/forward-auth/api-proof" ||
		envValue(api.Env, "TAMOSS_FORWARD_AUTH_GROUP_BINDINGS") != wantBindings {
		t.Fatalf("API forward-auth contract is incomplete: %#v", api.Env)
	}
	for _, name := range []string{"TAMOSS_AUTH_REQUIRED", "TAMOSS_TRUST_FORWARD_AUTH_HEADERS", "TAMOSS_FORWARD_AUTH_SHARED_SECRET_FILE", "TAMOSS_FORWARD_AUTH_GROUP_BINDINGS"} {
		if envCount(api.Env, name) != 1 {
			t.Fatalf("API boundary env %s must be operator-owned exactly once: %#v", name, api.Env)
		}
	}

	ui := deploymentByName(t, objects, "example-ui").Spec.Template.Spec.Containers[0]
	if envValue(ui.Env, "TAMOSS_UI_AUTH_MODE") != "authentik" ||
		envValue(ui.Env, "TAMOSS_AUTHENTIK_AUTH_REQUEST_URL") != "http://authentik-server.auth.svc.cluster.local/outpost.goauthentik.io/auth/nginx" ||
		envValue(ui.Env, "TAMOSS_API_FORWARD_AUTH_SHARED_SECRET_FILE") != "/run/tamoss/forward-auth/api-proof" ||
		envValue(ui.Env, "TAMOSS_CONSOLE_FORWARD_AUTH_SHARED_SECRET_FILE") != "/run/tamoss/forward-auth/console-proof" {
		t.Fatalf("UI forward-auth contract is incomplete: %#v", ui.Env)
	}
	if hasEnvFromSecret(ui.EnvFrom, "example-api-token") || hasEnvFromSecret(ui.EnvFrom, "example-oauth2-creds") || hasEnv(ui.Env, "TAMOSS_API_TOKEN") {
		t.Fatalf("UI must not receive shared API or OAuth credentials: env=%#v envFrom=%#v", ui.Env, ui.EnvFrom)
	}
	for _, name := range []string{"TAMOSS_UI_AUTH_MODE", "TAMOSS_API_FORWARD_AUTH_SHARED_SECRET_FILE", "TAMOSS_CONSOLE_FORWARD_AUTH_SHARED_SECRET_FILE"} {
		if envCount(ui.Env, name) != 1 {
			t.Fatalf("UI boundary env %s must be operator-owned exactly once: %#v", name, ui.Env)
		}
	}

	console := deploymentByName(t, objects, "example-console").Spec.Template.Spec.Containers[0]
	if envValue(console.Env, "TAMOSS_CONSOLE_AUTH_MODE") != "forward-auth" ||
		envValue(console.Env, "TAMOSS_CONSOLE_FORWARD_AUTH_SECRET_FILE") != "/run/tamoss/forward-auth/console-proof" ||
		envValue(console.Env, "TAMOSS_CONSOLE_GROUP_ROLE_BINDINGS") != wantBindings {
		t.Fatalf("Console forward-auth contract is incomplete: %#v", console.Env)
	}
	for _, name := range []string{"TAMOSS_CONSOLE_AUTH_MODE", "TAMOSS_CONSOLE_FORWARD_AUTH_SECRET_FILE", "TAMOSS_CONSOLE_GROUP_ROLE_BINDINGS"} {
		if envCount(console.Env, name) != 1 {
			t.Fatalf("Console boundary env %s must be operator-owned exactly once: %#v", name, console.Env)
		}
	}

	withoutConsole := tamoss.DeepCopy()
	withoutConsole.Spec.Console.Enabled = ptr.To(false)
	withoutConsoleObjects := Render(withoutConsole)
	uiWithoutConsole := deploymentByName(t, withoutConsoleObjects, "example-ui").Spec.Template.Spec.Containers[0]
	uiWithoutConsoleDeployment := deploymentByName(t, withoutConsoleObjects, "example-ui")
	if hasEnv(uiWithoutConsole.Env, "TAMOSS_CONSOLE_FORWARD_AUTH_SHARED_SECRET_FILE") ||
		!hasSecretVolumeItems(uiWithoutConsoleDeployment.Spec.Template.Spec.Volumes, "forward-auth-proof", "example-forward-auth", 0o444, []string{ForwardAuthAPIProofSecretKey}) {
		t.Fatalf("UI must not receive the unused Console proof when Console is disabled: env=%#v volumes=%#v", uiWithoutConsole.Env, uiWithoutConsoleDeployment.Spec.Template.Spec.Volumes)
	}
}

func TestRenderInvalidForwardAuthBindingsFailBrowserAccessClosed(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.Ingress.Enabled = ptr.To(true)
	tamoss.Spec.Ingress.ClassName = "traefik"
	tamoss.Spec.Auth = tamossv1alpha1.AuthSpec{
		ProvidedBy: tamossv1alpha1.AuthProvidedByAuthentikBlueprints,
		Required:   true,
		AuthentikBlueprints: &tamossv1alpha1.AuthentikBlueprintsSpec{
			InternalURL: "http://authentik-server.auth.svc.cluster.local",
			GroupBindings: []tamossv1alpha1.AuthentikGroupBindingSpec{
				{GroupName: "tamoss|viewers", Permissions: []string{"viewer"}},
			},
		},
	}

	objects := Render(tamoss)
	if hasObject(objects, "Secret/example-forward-auth") {
		t.Fatalf("invalid bindings must not create a trust proof: %v", renderedIDs(objects))
	}
	api := deploymentByName(t, objects, "example-api").Spec.Template.Spec.Containers[0]
	if envValue(api.Env, "TAMOSS_TRUST_FORWARD_AUTH_HEADERS") != "false" ||
		hasEnv(api.Env, "TAMOSS_FORWARD_AUTH_SHARED_SECRET_FILE") ||
		hasEnv(api.Env, "TAMOSS_FORWARD_AUTH_GROUP_BINDINGS") ||
		hasVolumeMount(api.VolumeMounts, "forward-auth-proof", "/run/tamoss/forward-auth") {
		t.Fatalf("API must preserve direct authentication without trusting invalid forwarded identity: %#v", api)
	}
	ui := deploymentByName(t, objects, "example-ui").Spec.Template.Spec.Containers[0]
	if got := envValue(ui.Env, "TAMOSS_UI_AUTH_MODE"); got != "unavailable" {
		t.Fatalf("invalid bindings should fail browser API access closed, got mode %q", got)
	}
	console := deploymentByName(t, objects, "example-console").Spec.Template.Spec.Containers[0]
	if got := envValue(console.Env, "TAMOSS_CONSOLE_AUTH_MODE"); got != "unavailable" {
		t.Fatalf("invalid bindings should fail Console access closed, got mode %q", got)
	}
}

func TestForwardAuthBindingLimitMatchesRuntime(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.Auth.ProvidedBy = tamossv1alpha1.AuthProvidedByAuthentikBlueprints
	tamoss.Spec.Auth.AuthentikBlueprints = &tamossv1alpha1.AuthentikBlueprintsSpec{}
	for index := 0; index < maxForwardAuthGroupBindings+1; index++ {
		tamoss.Spec.Auth.AuthentikBlueprints.GroupBindings = append(
			tamoss.Spec.Auth.AuthentikBlueprints.GroupBindings,
			tamossv1alpha1.AuthentikGroupBindingSpec{
				GroupName:   fmt.Sprintf("tamoss-viewers-%03d", index),
				Permissions: []string{"viewer"},
			},
		)
	}

	if _, valid := normalizedForwardAuthGroupBindings(tamoss); valid {
		t.Fatalf("more than %d forward-auth groups must fail rendering closed", maxForwardAuthGroupBindings)
	}
}

func TestRenderAnonymousModeDoesNotCreateForwardAuthProof(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.Auth = tamossv1alpha1.AuthSpec{ProvidedBy: tamossv1alpha1.AuthProvidedByNone}

	objects := Render(tamoss)
	if hasObject(objects, "Secret/example-forward-auth") {
		t.Fatalf("anonymous mode must not render a forward-auth Secret: %v", renderedIDs(objects))
	}
	ui := deploymentByName(t, objects, "example-ui").Spec.Template.Spec.Containers[0]
	if envValue(ui.Env, "TAMOSS_UI_AUTH_MODE") != "none" {
		t.Fatalf("expected explicit anonymous UI mode, got %#v", ui.Env)
	}
	console := deploymentByName(t, objects, "example-console").Spec.Template.Spec.Containers[0]
	if envValue(console.Env, "TAMOSS_CONSOLE_AUTH_MODE") != "development-anonymous" {
		t.Fatalf("expected explicit anonymous Console mode, got %#v", console.Env)
	}
}

func TestRenderManagedS3PublicExposure(t *testing.T) {
	tests := []struct {
		name               string
		mutate             func(*tamossv1alpha1.Tamoss)
		corsOriginRegexes  []string
		wantIngress        bool
		wantService        string
		wantMiddleware     bool
		wantMiddlewareAnno bool
		wantTLSSecret      string
		wantOriginRegexes  []string
	}{
		{
			name: "rustfs operator routes to service alias",
			mutate: func(tamoss *tamossv1alpha1.Tamoss) {
				tamoss.Spec.Backends.S3 = tamossv1alpha1.S3BackendSpec{
					ProvidedBy: tamossv1alpha1.S3BackendProvidedByRustFSOperator,
					RustFSOperator: &tamossv1alpha1.S3RustFSOperatorSpec{
						PublicEndpoint: tamossv1alpha1.S3PublicEndpointSpec{URL: "https://s3.example.com"},
					},
				}
			},
			wantIngress:        true,
			wantService:        "example-s3",
			wantMiddleware:     true,
			wantMiddlewareAnno: true,
			wantTLSSecret:      "tamoss-tls",
		},
		{
			name: "configured origin regexes are rendered",
			mutate: func(tamoss *tamossv1alpha1.Tamoss) {
				tamoss.Spec.Backends.S3 = tamossv1alpha1.S3BackendSpec{
					ProvidedBy: tamossv1alpha1.S3BackendProvidedByRustFSOperator,
					RustFSOperator: &tamossv1alpha1.S3RustFSOperatorSpec{
						PublicEndpoint: tamossv1alpha1.S3PublicEndpointSpec{URL: "https://s3.example.com"},
					},
				}
			},
			corsOriginRegexes:  []string{" ", `^https://[a-z0-9-]+\.github\.io$`, `^https://[a-z0-9-]+\.github\.io$`},
			wantIngress:        true,
			wantService:        "example-s3",
			wantMiddleware:     true,
			wantMiddlewareAnno: true,
			wantTLSSecret:      "tamoss-tls",
			wantOriginRegexes:  []string{`^https://[a-z0-9-]+\.github\.io$`},
		},
		{
			name: "explicit public UI origin retains its port",
			mutate: func(tamoss *tamossv1alpha1.Tamoss) {
				tamoss.Spec.PublicEndpoint.UIURL = "https://app.example.com:30443/"
				tamoss.Spec.Backends.S3 = tamossv1alpha1.S3BackendSpec{
					ProvidedBy: tamossv1alpha1.S3BackendProvidedByRustFSOperator,
					RustFSOperator: &tamossv1alpha1.S3RustFSOperatorSpec{
						PublicEndpoint: tamossv1alpha1.S3PublicEndpointSpec{URL: "https://s3.example.com"},
					},
				}
			},
			wantIngress:        true,
			wantService:        "example-s3",
			wantMiddleware:     true,
			wantMiddlewareAnno: true,
			wantTLSSecret:      "tamoss-tls",
		},
		{
			name: "external s3 does not render managed ingress",
			mutate: func(tamoss *tamossv1alpha1.Tamoss) {
				tamoss.Spec.Backends.S3 = tamossv1alpha1.S3BackendSpec{
					ProvidedBy: tamossv1alpha1.S3BackendProvidedByExternal,
					External: &tamossv1alpha1.S3ExternalSpec{
						Endpoint: tamossv1alpha1.S3EndpointSpec{
							Public: tamossv1alpha1.EndpointURLSpec{URL: "https://s3.example.com"},
						},
					},
				}
			},
			wantIngress: false,
		},
		{
			name: "managed s3 without public endpoint does not render ingress",
			mutate: func(tamoss *tamossv1alpha1.Tamoss) {
				tamoss.Spec.Backends.S3 = tamossv1alpha1.S3BackendSpec{
					ProvidedBy:     tamossv1alpha1.S3BackendProvidedByRustFSOperator,
					RustFSOperator: &tamossv1alpha1.S3RustFSOperatorSpec{},
				}
			},
			wantIngress: false,
		},
		{
			name: "non traefik ingress omits traefik middleware",
			mutate: func(tamoss *tamossv1alpha1.Tamoss) {
				tamoss.Spec.Ingress.ClassName = "nginx"
				tamoss.Spec.Backends.S3 = tamossv1alpha1.S3BackendSpec{
					ProvidedBy: tamossv1alpha1.S3BackendProvidedByRustFSOperator,
					RustFSOperator: &tamossv1alpha1.S3RustFSOperatorSpec{
						PublicEndpoint: tamossv1alpha1.S3PublicEndpointSpec{URL: "https://s3.example.com"},
					},
				}
			},
			wantIngress:    true,
			wantService:    "example-s3",
			wantTLSSecret:  "tamoss-tls",
			wantMiddleware: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tamoss := rendererFixture()
			tamoss.Spec.Ingress.Enabled = ptr.To(true)
			tamoss.Spec.Ingress.ClassName = "traefik"
			tamoss.Spec.Ingress.Annotations = map[string]string{
				"cert-manager.io/cluster-issuer": "tamoss-selfsigned",
			}
			tamoss.Spec.Ingress.TLS = []networkingv1.IngressTLS{{
				SecretName: "tamoss-tls",
				Hosts:      []string{"api.example.com", "app.example.com"},
			}}
			tamoss.Spec.Ingress.API.Host = "api.example.com"
			tamoss.Spec.Ingress.UI.Web.Host = "app.example.com"
			tamoss.Spec.API.CORS.AllowedOrigins = []string{"https://player.example.com"}
			tamoss.Spec.API.CORS.AllowedOriginRegexes = tt.corsOriginRegexes
			tt.mutate(tamoss)

			objects := Render(tamoss)
			if tt.wantIngress {
				ingress := ingressByName(t, objects, "example-s3")
				if got := ingress.Spec.Rules[0].Host; got != "s3.example.com" {
					t.Fatalf("expected S3 ingress host s3.example.com, got %q", got)
				}
				paths := ingress.Spec.Rules[0].HTTP.Paths
				if len(paths) != 2 {
					t.Fatalf("expected S3 ingress to expose console and API paths, got %#v", paths)
				}
				consoleBackend := paths[0].Backend.Service
				if paths[0].Path != rustFSConsolePath ||
					consoleBackend == nil ||
					consoleBackend.Name != tt.wantService+"-console" ||
					consoleBackend.Port.Name != rustFSConsoleServicePort {
					t.Fatalf("expected RustFS console path to route to %s-console:%s, got %#v", tt.wantService, rustFSConsoleServicePort, paths[0])
				}
				backend := paths[1].Backend.Service
				if paths[1].Path != "/" {
					t.Fatalf("expected S3 API path /, got %q", paths[1].Path)
				}
				if backend == nil || backend.Name != tt.wantService || backend.Port.Name != "s3" {
					t.Fatalf("expected S3 ingress backend %s:s3, got %#v", tt.wantService, backend)
				}
				if ingress.Spec.IngressClassName == nil || *ingress.Spec.IngressClassName != tamoss.Spec.Ingress.ClassName {
					t.Fatalf("expected inherited ingress class %q, got %#v", tamoss.Spec.Ingress.ClassName, ingress.Spec.IngressClassName)
				}
				if got := ingress.Annotations["cert-manager.io/cluster-issuer"]; got != "tamoss-selfsigned" {
					t.Fatalf("expected inherited cert-manager annotation, got %q", got)
				}
				if tt.wantTLSSecret != "" {
					if len(ingress.Spec.TLS) != 1 || ingress.Spec.TLS[0].SecretName != tt.wantTLSSecret ||
						len(ingress.Spec.TLS[0].Hosts) != 1 || ingress.Spec.TLS[0].Hosts[0] != "s3.example.com" {
						t.Fatalf("unexpected S3 ingress TLS: %#v", ingress.Spec.TLS)
					}
				}
				if tt.wantMiddlewareAnno {
					if got := ingress.Annotations[traefikMiddlewareAnnotation]; got != "tams-example-s3-cors@kubernetescrd" {
						t.Fatalf("expected S3 CORS middleware annotation, got %q", got)
					}
				} else if got := ingress.Annotations[traefikMiddlewareAnnotation]; got != "" {
					t.Fatalf("did not expect S3 CORS middleware annotation, got %q", got)
				}
			} else if hasObject(objects, "Ingress/example-s3") {
				t.Fatalf("did not expect managed S3 ingress in %v", renderedIDs(objects))
			}

			if tt.wantMiddleware {
				middleware := unstructuredByName(t, objects, "Middleware", "example-s3-cors")
				origins, _, _ := unstructured.NestedStringSlice(middleware.Object, "spec", "headers", "accessControlAllowOriginList")
				wantUIOrigin := "https://app.example.com"
				if tamoss.Spec.PublicEndpoint.UIURL != "" {
					wantUIOrigin = strings.TrimSuffix(tamoss.Spec.PublicEndpoint.UIURL, "/")
				}
				wantOrigins := []string{wantUIOrigin}
				if wantUIOrigin != "https://app.example.com" {
					wantOrigins = append(wantOrigins, "https://app.example.com")
				}
				wantOrigins = append(wantOrigins, "https://player.example.com")
				if !slices.Equal(origins, wantOrigins) {
					t.Fatalf("expected S3 CORS origins for UI and browser tools, got %#v", origins)
				}
				methods, _, _ := unstructured.NestedStringSlice(middleware.Object, "spec", "headers", "accessControlAllowMethods")
				if len(methods) != 5 || methods[0] != "GET" || methods[4] != "OPTIONS" {
					t.Fatalf("unexpected CORS methods: %#v", methods)
				}
				headers, _, _ := unstructured.NestedStringSlice(middleware.Object, "spec", "headers", "accessControlAllowHeaders")
				if !slices.Contains(headers, "Range") || !slices.Contains(headers, "X-Requested-With") {
					t.Fatalf("expected video/XHR request headers to be allowed, got %#v", headers)
				}
				expose, _, _ := unstructured.NestedStringSlice(middleware.Object, "spec", "headers", "accessControlExposeHeaders")
				if !slices.Contains(expose, "Content-Range") || !slices.Contains(expose, "Accept-Ranges") {
					t.Fatalf("expected video range response headers to be exposed, got %#v", expose)
				}
				regexes, _, _ := unstructured.NestedStringSlice(middleware.Object, "spec", "headers", "accessControlAllowOriginListRegex")
				if len(tt.wantOriginRegexes) == 0 {
					if len(regexes) > 0 {
						t.Fatalf("did not expect configured origin regexes, got %#v", regexes)
					}
				} else if !slices.Equal(regexes, tt.wantOriginRegexes) {
					t.Fatalf("expected configured origin regexes %#v, got %#v", tt.wantOriginRegexes, regexes)
				}
			} else if hasObject(objects, "Middleware/example-s3-cors") {
				t.Fatalf("did not expect Traefik S3 CORS middleware in %v", renderedIDs(objects))
			}
		})
	}
}

func rendererFixture() *tamossv1alpha1.Tamoss {
	return &tamossv1alpha1.Tamoss{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "example",
			Namespace: "tams",
		},
		Spec: tamossv1alpha1.TamossSpec{
			API: tamossv1alpha1.APIComponentSpec{
				Enabled: ptr.To(true),
				Image: tamossv1alpha1.ImageSpec{
					Repository: "livewyer/tamoss-api",
					Tag:        "1.0.0",
					PullPolicy: corev1.PullIfNotPresent,
				},
				WorkloadCommonSpec: tamossv1alpha1.WorkloadCommonSpec{ReplicaCount: ptr.To[int32](1)},
			},
			Worker: tamossv1alpha1.WorkerComponentSpec{
				WorkloadCommonSpec: tamossv1alpha1.WorkloadCommonSpec{ReplicaCount: ptr.To[int32](1)},
			},
			UI: tamossv1alpha1.UIComponentSpec{
				Enabled: ptr.To(true),
				Image: tamossv1alpha1.ImageSpec{
					Repository: "livewyer/tamoss-ui",
					Tag:        "1.0.0",
					PullPolicy: corev1.PullIfNotPresent,
				},
				WorkloadCommonSpec: tamossv1alpha1.WorkloadCommonSpec{ReplicaCount: ptr.To[int32](1)},
			},
			Console: tamossv1alpha1.ConsoleComponentSpec{
				Enabled: ptr.To(true),
				Image: tamossv1alpha1.ImageSpec{
					Repository: "livewyer/tamoss-console-api",
					Tag:        "1.0.0",
					PullPolicy: corev1.PullIfNotPresent,
				},
				WorkloadCommonSpec: tamossv1alpha1.WorkloadCommonSpec{ReplicaCount: ptr.To[int32](1)},
			},
			Backends: tamossv1alpha1.BackendsSpec{
				DB: tamossv1alpha1.DBBackendSpec{
					ProvidedBy: tamossv1alpha1.BackendProvidedByExternal,
					External: &tamossv1alpha1.DBExternalSpec{
						Host:     "postgresql",
						Port:     "5432",
						Database: "tams",
						Auth: tamossv1alpha1.SecretReferenceSpec{
							ExistingSecret: "tams-postgresql-auth",
							SecretKeys: tamossv1alpha1.SecretKeySpec{
								Username: "username",
								Password: "password",
							},
						},
					},
				},
				S3: tamossv1alpha1.S3BackendSpec{
					ProvidedBy: tamossv1alpha1.S3BackendProvidedByExternal,
					External: &tamossv1alpha1.S3ExternalSpec{
						Endpoint: tamossv1alpha1.S3EndpointSpec{
							Default: tamossv1alpha1.EndpointURLSpec{URL: "http://rustfs-svc:9000"},
						},
						Auth: tamossv1alpha1.SecretReferenceSpec{
							ExistingSecret: "tams-rustfs-auth",
							SecretKeys: tamossv1alpha1.SecretKeySpec{
								AccessKey: "RUSTFS_ACCESS_KEY",
								SecretKey: "RUSTFS_SECRET_KEY",
							},
						},
						Region: "us-east-1",
						Bucket: "tamoss",
					},
				},
			},
			Auth: tamossv1alpha1.AuthSpec{
				ProvidedBy: tamossv1alpha1.AuthProvidedByExternal,
				Required:   true,
				External: &tamossv1alpha1.AuthExternalSpec{
					OAuth2: tamossv1alpha1.OAuth2Spec{
						Algorithms: []string{"RS256"},
					},
				},
			},
			Service: tamossv1alpha1.ServiceSpec{
				Enabled: true,
				Type:    corev1.ServiceTypeClusterIP,
			},
			ServiceAccount: tamossv1alpha1.ServiceAccountSpec{
				Create: true,
			},
			Secrets: tamossv1alpha1.SecretsSpec{
				APIToken: tamossv1alpha1.APITokenSecretSpec{
					Generate: true,
				},
			},
		},
	}
}

func ingressByName(t *testing.T, objects []client.Object, name string) *networkingv1.Ingress {
	t.Helper()
	for _, obj := range objects {
		ingress, ok := obj.(*networkingv1.Ingress)
		if ok && ingress.Name == name {
			return ingress
		}
	}
	t.Fatalf("expected ingress %s in %v", name, renderedIDs(objects))
	return nil
}

func serviceByName(t *testing.T, objects []client.Object, name string) *corev1.Service {
	t.Helper()
	for _, obj := range objects {
		service, ok := obj.(*corev1.Service)
		if ok && service.Name == name {
			return service
		}
	}
	t.Fatalf("expected service %s in %v", name, renderedIDs(objects))
	return nil
}

func networkPolicyByName(t *testing.T, objects []client.Object, name string) *networkingv1.NetworkPolicy {
	t.Helper()
	for _, obj := range objects {
		policy, ok := obj.(*networkingv1.NetworkPolicy)
		if ok && policy.Name == name {
			return policy
		}
	}
	t.Fatalf("expected NetworkPolicy %s in %v", name, renderedIDs(objects))
	return nil
}

func unstructuredByName(t *testing.T, objects []client.Object, kind, name string) *unstructured.Unstructured {
	t.Helper()
	for _, obj := range objects {
		item, ok := obj.(*unstructured.Unstructured)
		if ok && item.GetKind() == kind && item.GetName() == name {
			return item
		}
	}
	t.Fatalf("expected %s %s in %v", kind, name, renderedIDs(objects))
	return nil
}

func httpRouteByName(t *testing.T, objects []client.Object, name string) *gatewayv1.HTTPRoute {
	t.Helper()
	for _, obj := range objects {
		route, ok := obj.(*gatewayv1.HTTPRoute)
		if ok && route.Name == name {
			return route
		}
	}
	t.Fatalf("expected HTTPRoute %s in %v", name, renderedIDs(objects))
	return nil
}

func deploymentByName(t *testing.T, objects []client.Object, name string) *appsv1.Deployment {
	t.Helper()
	for _, obj := range objects {
		deployment, ok := obj.(*appsv1.Deployment)
		if ok && deployment.Name == name {
			return deployment
		}
	}
	t.Fatalf("expected deployment %s in %v", name, renderedIDs(objects))
	return nil
}

func hasEnv(env []corev1.EnvVar, name string) bool {
	for _, item := range env {
		if item.Name == name {
			return true
		}
	}
	return false
}

func envValue(env []corev1.EnvVar, name string) string {
	for _, item := range env {
		if item.Name == name {
			return item.Value
		}
	}
	return ""
}

func envCount(env []corev1.EnvVar, name string) int {
	count := 0
	for _, item := range env {
		if item.Name == name {
			count++
		}
	}
	return count
}

func hasSecretKeyEnv(env []corev1.EnvVar, name, secretName, key string) bool {
	for _, item := range env {
		if item.Name != name || item.ValueFrom == nil || item.ValueFrom.SecretKeyRef == nil {
			continue
		}
		if item.ValueFrom.SecretKeyRef.Name == secretName && item.ValueFrom.SecretKeyRef.Key == key {
			return true
		}
	}
	return false
}

func hasEnvFromSecret(envFrom []corev1.EnvFromSource, name string) bool {
	for _, item := range envFrom {
		if item.SecretRef != nil && item.SecretRef.Name == name {
			return true
		}
	}
	return false
}

func hasVolumeMount(mounts []corev1.VolumeMount, name, mountPath string) bool {
	for _, item := range mounts {
		if item.Name == name && item.MountPath == mountPath && item.ReadOnly {
			return true
		}
	}
	return false
}

func hasSecretVolume(volumes []corev1.Volume, name, secretName string, mode int32) bool {
	for _, item := range volumes {
		if item.Name == name && item.Secret != nil && item.Secret.SecretName == secretName {
			if item.Secret.DefaultMode == nil || *item.Secret.DefaultMode != mode {
				return false
			}
			if len(item.Secret.Items) != 1 || item.Secret.Items[0].Mode == nil || *item.Secret.Items[0].Mode != mode {
				return false
			}
			return true
		}
	}
	return false
}

func hasSecretVolumeItems(volumes []corev1.Volume, name, secretName string, mode int32, keys []string) bool {
	for _, item := range volumes {
		if item.Name != name || item.Secret == nil || item.Secret.SecretName != secretName {
			continue
		}
		if item.Secret.DefaultMode == nil || *item.Secret.DefaultMode != mode || len(item.Secret.Items) != len(keys) {
			return false
		}
		for index, key := range keys {
			projected := item.Secret.Items[index]
			if projected.Key != key || projected.Path != key || projected.Mode == nil || *projected.Mode != mode {
				return false
			}
		}
		return true
	}
	return false
}

func hasObject(objects []client.Object, id string) bool {
	for _, obj := range objects {
		if objectID(obj) == id {
			return true
		}
	}
	return false
}

func renderedIDs(objects []client.Object) []string {
	ids := make([]string, 0, len(objects))
	for _, obj := range objects {
		ids = append(ids, objectID(obj))
	}
	return ids
}

func objectID(obj client.Object) string {
	switch obj := obj.(type) {
	case *appsv1.Deployment:
		return "Deployment/" + obj.GetName()
	case *autoscalingv2.HorizontalPodAutoscaler:
		return "HorizontalPodAutoscaler/" + obj.GetName()
	case *corev1.ConfigMap:
		return "ConfigMap/" + obj.GetName()
	case *corev1.Secret:
		return "Secret/" + obj.GetName()
	case *corev1.Service:
		return "Service/" + obj.GetName()
	case *corev1.ServiceAccount:
		return "ServiceAccount/" + obj.GetName()
	case *networkingv1.Ingress:
		return "Ingress/" + obj.GetName()
	case *networkingv1.NetworkPolicy:
		return "NetworkPolicy/" + obj.GetName()
	case *policyv1.PodDisruptionBudget:
		return "PodDisruptionBudget/" + obj.GetName()
	case *rbacv1.Role:
		return "Role/" + obj.GetName()
	case *rbacv1.RoleBinding:
		return "RoleBinding/" + obj.GetName()
	case *gatewayv1.HTTPRoute:
		return "HTTPRoute/" + obj.GetName()
	case *unstructured.Unstructured:
		return obj.GetKind() + "/" + obj.GetName()
	default:
		return "Unknown/" + obj.GetName()
	}
}

func TestRenderWorkloadEnvCannotOverrideManagedVariables(t *testing.T) {
	managedValues := func(tamoss *tamossv1alpha1.Tamoss) map[string]map[string]corev1.EnvVar {
		containers := map[string]map[string]corev1.EnvVar{}
		for _, object := range Render(tamoss) {
			deployment, ok := object.(*appsv1.Deployment)
			if !ok {
				continue
			}
			for _, container := range deployment.Spec.Template.Spec.Containers {
				seen := map[string]corev1.EnvVar{}
				for _, env := range container.Env {
					if _, duplicate := seen[env.Name]; duplicate {
						t.Fatalf("%s/%s renders %s more than once; Kubernetes keeps the last value", deployment.Name, container.Name, env.Name)
					}
					seen[env.Name] = env
				}
				containers[deployment.Name+"/"+container.Name] = seen
			}
		}
		return containers
	}

	external := rendererFixture()
	external.Spec.Auth.ProvidedBy = tamossv1alpha1.AuthProvidedByExternal
	external.Spec.Auth.Required = true

	forwardAuth := rendererFixture()
	forwardAuth.Spec.Ingress.Enabled = ptr.To(true)
	forwardAuth.Spec.Ingress.ClassName = "traefik"
	forwardAuth.Spec.Ingress.API.Host = "api.example.com"
	forwardAuth.Spec.Ingress.UI.Web.Host = "app.example.com"
	forwardAuth.Spec.Auth = tamossv1alpha1.AuthSpec{
		ProvidedBy: tamossv1alpha1.AuthProvidedByAuthentikBlueprints,
		Required:   true,
		AuthentikBlueprints: &tamossv1alpha1.AuthentikBlueprintsSpec{
			PlatformNamespace: "auth",
			IssuerURL:         "https://auth.example.com",
			InternalURL:       "http://authentik-server.auth.svc.cluster.local",
		},
	}

	for name, tamoss := range map[string]*tamossv1alpha1.Tamoss{"external": external, "forward-auth": forwardAuth} {
		t.Run(name, func(t *testing.T) {
			tamoss.Spec.Worker.Enabled = ptr.To(true)
			tamoss.Spec.Secrets.APIToken.Generate = true
			managed := managedValues(tamoss)
			if _, ok := managed["example-worker/worker"]; !ok {
				t.Fatalf("expected a worker Deployment")
			}
			overrides := map[string]string{
				"TAMOSS_AUTH_REQUIRED": "false",
				"TAMOSS_API_TOKEN":     "user-override",
				"POSTGRES_HOST":        "user-override",
			}
			for _, env := range managed {
				for name := range env {
					overrides[name] = "user-override"
				}
			}
			tamoss.Spec.API.Env = overrides
			tamoss.Spec.Worker.Env = overrides
			tamoss.Spec.UI.Env = overrides
			tamoss.Spec.Console.Env = overrides

			rendered := managedValues(tamoss)
			for container, env := range managed {
				for name, want := range env {
					got := rendered[container][name]
					// An empty operator value is a default the workload env may set,
					// and TAMOSS_WORKER_ID deliberately yields to spec.worker.env.
					if (want.Value == "" && want.ValueFrom == nil) || (container == "example-worker/worker" && name == "TAMOSS_WORKER_ID") {
						if got.Value != "user-override" || got.ValueFrom != nil {
							t.Fatalf("%s: workload env did not set %s: got %#v", container, name, got)
						}
						continue
					}
					if got.Value != want.Value || (got.ValueFrom == nil) != (want.ValueFrom == nil) {
						t.Fatalf("%s: workload env overrode managed %s: got %#v, want %#v", container, name, got, want)
					}
				}
			}
			for _, envFromName := range []string{"example-api/api/TAMOSS_API_TOKEN", "example-api/api/POSTGRES_HOST", "example-worker/worker/POSTGRES_HOST"} {
				container, name := path.Split(envFromName)
				if _, ok := rendered[strings.TrimSuffix(container, "/")][name]; ok {
					t.Fatalf("%s: workload env set %s, which the operator delivers through envFrom", container, name)
				}
			}
			if got := rendered["example-api/api"]["TAMOSS_AUTH_REQUIRED"].Value; got != "true" {
				t.Fatalf("API must keep TAMOSS_AUTH_REQUIRED=true, got %q", got)
			}
			ignored := strings.Join(IgnoredWorkloadEnv(tamoss, Render(tamoss)), ",")
			for _, want := range []string{"api/TAMOSS_AUTH_REQUIRED", "api/TAMOSS_API_TOKEN", "worker/POSTGRES_HOST"} {
				if !strings.Contains(ignored, want) {
					t.Fatalf("IgnoredWorkloadEnv missing %s in %s", want, ignored)
				}
			}
			if strings.Contains(ignored, "worker/TAMOSS_WORKER_ID") {
				t.Fatalf("IgnoredWorkloadEnv reported the overridable TAMOSS_WORKER_ID: %s", ignored)
			}
		})
	}
}

func TestRenderWorkloadEnvCannotSetAnUnsetAPIToken(t *testing.T) {
	tamoss := rendererFixture()
	tamoss.Spec.Secrets.APIToken = tamossv1alpha1.APITokenSecretSpec{}
	tamoss.Spec.API.Env = map[string]string{"TAMOSS_API_TOKEN": "user-override"}
	for _, object := range Render(tamoss) {
		deployment, ok := object.(*appsv1.Deployment)
		if !ok || deployment.Name != tamoss.ResourceName("api") {
			continue
		}
		for _, env := range deployment.Spec.Template.Spec.Containers[0].Env {
			if env.Name == "TAMOSS_API_TOKEN" && env.Value != "" {
				t.Fatalf("workload env set TAMOSS_API_TOKEN to %q; spec.secrets.apiToken owns it", env.Value)
			}
		}
	}
	if ignored := IgnoredWorkloadEnv(tamoss, Render(tamoss)); !slices.Contains(ignored, "api/TAMOSS_API_TOKEN") {
		t.Fatalf("IgnoredWorkloadEnv must report api/TAMOSS_API_TOKEN, got %v", ignored)
	}
}
