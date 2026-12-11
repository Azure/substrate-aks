//go:build integration

package installer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Azure/substrate-aks/deploy"
)

func TestPinnedUpstreamMonitoringContract(t *testing.T) {
	root := pinnedContractRoot(t)
	dest := copyContractManifests(t, root)
	c, i := testConfig(t), testInfrastructure()
	c.Monitoring.Enabled = true
	i.Monitoring = testMonitoring(c)
	plugin, err := pluginComponents(pinnedPluginRoot(t), c, i)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adaptSource(dest, c, plugin); err != nil {
		t.Fatal(err)
	}
	rendered, err := exec.Command("kubectl", "kustomize", "--load-restrictor=LoadRestrictionsNone",
		filepath.Join(dest, "manifests/ate-install/base")).CombinedOutput()
	if err != nil {
		t.Fatalf("enabled monitoring broke the upstream base: %v\n%s", err, rendered)
	}
	settings, err := child(manifestObject(t, rendered, "ConfigMap", "ate-otel-config"), "data")
	if err != nil {
		t.Fatal(err)
	}
	if settings["OTEL_METRICS_EXPORTER"] != "otlp" || settings["ATE_WORKER_OTEL_METRICS_EXPORTER"] != "otlp" ||
		settings["OTEL_SDK_DISABLED"] != "false" || strings.Contains(string(rendered), "gke-managed-otel") {
		t.Fatalf("upstream did not receive Azure metrics settings: %v", settings)
	}
	for _, key := range []string{"OTEL_TRACES_EXPORTER", "OTEL_LOGS_EXPORTER", "ATE_WORKER_OTEL_TRACES_EXPORTER", "ATE_WORKER_OTEL_LOGS_EXPORTER"} {
		if settings[key] != "none" {
			t.Fatalf("monitoring enabled SDK %s: %v", key, settings)
		}
	}
	assertMetricsOnlyOTLPEndpoint(t, settings)
	upstreamRouter, err := os.ReadFile(filepath.Join(root, "manifests/ate-install/atenet-router.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	routerContainer := func(data []byte) object {
		t.Helper()
		pod, err := nested(manifestObject(t, data, "Deployment", "atenet-router"), "spec", "template", "spec")
		if err != nil {
			t.Fatal(err)
		}
		container, err := named(pod["containers"], "atenet-router")
		if err != nil {
			t.Fatal(err)
		}
		return container
	}
	// Without a generic endpoint the router leaves Envoy's trace collector unset.
	atenetRouter := routerContainer(rendered)
	if got, want := atenetRouter["args"], routerContainer(upstreamRouter)["args"]; want == nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("router args = %v; want the upstream args %v", got, want)
	}
	if env, err := named(atenetRouter["env"], "OTEL_EXPORTER_OTLP_ENDPOINT"); err == nil {
		t.Fatalf("router sets its own generic OTLP endpoint: %v", env)
	}
	if encoded, err := json.Marshal(atenetRouter["envFrom"]); err != nil || !strings.Contains(string(encoded), `"name":"ate-otel-config"`) {
		t.Fatalf("router no longer reads the shared telemetry configuration: %s, %v", encoded, err)
	}
	monitoring, err := deploy.Monitoring()
	if err != nil {
		t.Fatal(err)
	}
	collectorPolicy, err := child(manifestObject(t, monitoring, "NetworkPolicy", "substrate-aks-otel"), "spec")
	if err != nil {
		t.Fatal(err)
	}
	otlpSources := map[string]bool{}
	policyRules, _ := collectorPolicy["ingress"].([]any)
	for _, raw := range policyRules {
		rule, _ := raw.(map[string]any)
		if encoded, err := json.Marshal(rule["ports"]); err != nil || !strings.Contains(string(encoded), `"port":"otlp-grpc"`) {
			continue
		}
		peers, _ := rule["from"].([]any)
		for _, peer := range peers {
			selector, _ := peer.(map[string]any)["podSelector"].(map[string]any)
			expressions, _ := selector["matchExpressions"].([]any)
			for _, expression := range expressions {
				if expression, ok := expression.(map[string]any); ok && expression["key"] == "app" && expression["operator"] == "In" {
					values, _ := expression["values"].([]any)
					for _, value := range values {
						otlpSources[fmt.Sprint(value)] = true
					}
				}
			}
		}
	}
	// ate-setup applies the egress gateway on its own, outside the base.
	egress, err := os.ReadFile(filepath.Join(dest, "manifests/ate-install/atenet-egress.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, workload := range []struct {
		manifest   []byte
		kind, name string
	}{
		{rendered, "Deployment", "ate-api-server"}, {rendered, "Deployment", "ate-controller"},
		{rendered, "DaemonSet", "atelet"}, {rendered, "Deployment", "atenet-router"},
		{egress, "Deployment", "atenet-egress"},
	} {
		template, err := nested(manifestObject(t, workload.manifest, workload.kind, workload.name), "spec", "template")
		if err != nil {
			t.Fatal(err)
		}
		pod, err := child(template, "spec")
		if err != nil {
			t.Fatal(err)
		}
		labels, err := nested(template, "metadata", "labels")
		if err != nil {
			t.Fatal(err)
		}
		containers, ok := pod["containers"].([]any)
		if !ok {
			t.Fatalf("%s containers missing", workload.name)
		}
		configured := false
		for _, raw := range containers {
			container, ok := raw.(map[string]any)
			if !ok {
				t.Fatal("invalid container")
			}
			encoded, err := json.Marshal(container["envFrom"])
			if err != nil {
				t.Fatal(err)
			}
			configured = configured || strings.Contains(string(encoded), `"name":"ate-otel-config"`)
		}
		if !configured {
			t.Fatalf("%s no longer consumes the shared telemetry configuration", workload.name)
		}
		if !otlpSources[fmt.Sprint(labels["app"])] {
			t.Fatalf("collector NetworkPolicy drops OTLP from %s (app=%v)", workload.name, labels["app"])
		}
	}
	router, err := nested(manifestObject(t, rendered, "Deployment", "atenet-router"), "spec", "template", "spec")
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(router)
	if err != nil || !strings.Contains(string(encoded), `"name":"envoy-metrics"`) {
		t.Fatalf("upstream no longer exposes the Envoy metrics port: %v", err)
	}
	// Upstream's observability policy admits any source on the ports it
	// names, which would bypass the collector's ama-metrics-only rule.
	upstreamOpen := map[string]bool{}
	observability, err := child(manifestObject(t, rendered, "NetworkPolicy", "ate-system-observability"), "spec")
	if err != nil {
		t.Fatal(err)
	}
	rules, _ := observability["ingress"].([]any)
	for _, raw := range rules {
		rule, _ := raw.(map[string]any)
		ports, _ := rule["ports"].([]any)
		for _, port := range ports {
			if port, ok := port.(map[string]any); ok {
				upstreamOpen[fmt.Sprint(port["port"])] = true
			}
		}
	}
	if !upstreamOpen["metrics"] {
		t.Fatalf("upstream observability policy changed: %v", upstreamOpen)
	}
	collector, err := child(manifestObject(t, monitoring, "PodMonitor", "substrate-aks-otel"), "spec")
	if err != nil {
		t.Fatal(err)
	}
	endpoints, _ := collector["podMetricsEndpoints"].([]any)
	if len(endpoints) == 0 {
		t.Fatal("collector PodMonitor has no scrape endpoints")
	}
	for _, raw := range endpoints {
		endpoint, _ := raw.(map[string]any)
		if port := fmt.Sprint(endpoint["port"]); upstreamOpen[port] {
			t.Fatalf("collector scrape port %q is open to any source under upstream's observability policy", port)
		}
	}
	monitor := manifestObject(t, monitoring, "PodMonitor", "substrate-aks-envoy")
	spec, err := child(monitor, "spec")
	if err != nil {
		t.Fatal(err)
	}
	if monitor["apiVersion"] != "azmonitoring.coreos.com/v1" {
		t.Fatal("upstream Envoy is not scraped through Azure's managed API")
	}
	selector, err := child(spec, "selector")
	if err != nil {
		t.Fatal(err)
	}
	labels, err := child(selector, "matchLabels")
	if err != nil || labels["app"] != "atenet-router" {
		t.Fatalf("Envoy monitor no longer matches the upstream router: %v", err)
	}
}

type predictedResource struct {
	Type       string
	Tags       map[string]string
	Properties map[string]any
}

// snapshotResources evaluates an infra template locally, without Azure
// access, and returns the resources it predicts. Parameter values are Bicep
// literals.
func snapshotResources(t *testing.T, template string, params map[string]string) []predictedResource {
	t.Helper()
	dir := t.TempDir()
	path, err := filepath.Abs(filepath.Join("../../infra", template))
	if err != nil {
		t.Fatal(err)
	}
	// Bicep accepts only relative template references.
	using, err := filepath.Rel(dir, path)
	if err != nil {
		t.Fatal(err)
	}
	var file strings.Builder
	fmt.Fprintf(&file, "using '%s'\n", filepath.ToSlash(using))
	for name, value := range params {
		fmt.Fprintf(&file, "param %s = %s\n", name, value)
	}
	name := strings.TrimSuffix(template, ".bicep")
	paramFile := filepath.Join(dir, name+".bicepparam")
	if err := os.WriteFile(paramFile, []byte(file.String()), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"bicep", "snapshot", "--file", paramFile, "--only-show-errors",
		"--subscription-id", "22222222-2222-4222-8222-222222222222",
		"--location", "eastus2", "--tenant-id", "66666666-6666-4666-8666-666666666666"}
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(source), "targetScope = 'subscription'") {
		args = append(args, "--resource-group", "substrate-test")
	}
	command := exec.CommandContext(t.Context(), "az", args...)
	if output, err := command.CombinedOutput(); err != nil {
		if exec.CommandContext(t.Context(), "az", "bicep", "snapshot", "--help").Run() != nil {
			t.Fatalf("contract tests need az bicep snapshot, which requires Bicep CLI 0.41.2 or later; "+
				"run az bicep upgrade, and update the Azure CLI if the command is still missing: %v\n%s", err, output)
		}
		t.Fatalf("evaluating %s: %v\n%s", template, err, output)
	}
	data, err := os.ReadFile(filepath.Join(dir, name+".snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	var snapshot struct{ PredictedResources []predictedResource }
	if err := json.Unmarshal(data, &snapshot); err != nil {
		t.Fatal(err)
	}
	return snapshot.PredictedResources
}

func TestManagedBicepMonitoringContract(t *testing.T) {
	root := func(overrides ...string) map[string]string {
		params := map[string]string{
			"location": "'eastus2'", "installationId": "'11111111-1111-4111-8111-111111111111'",
			"clusterName": "'substrate-test'", "kubernetesVersion": "'1.37'", "workerVmSize": "'Standard_D4s_v6'",
			"workerCount": "1", "apiAuthorizedCidrs": "[]", "assetPublisherObjectId": "'33333333-3333-4333-8333-333333333333'",
			"registryName": "'substratetest'",
		}
		for i := 0; i+1 < len(overrides); i += 2 {
			params[overrides[i]] = overrides[i+1]
		}
		return params
	}
	// Direct callers of the leaf module may omit the principal type.
	leaf := map[string]string{
		"location": "'eastus2'", "installationId": "'11111111-1111-4111-8111-111111111111'",
		"clusterName": "'substrate-test'", "grafanaAdminObjectId": "'33333333-3333-4333-8333-333333333333'",
	}
	const grafanaAdminRole = "22926164-76b3-42b3-bc55-97df8dab3e41"
	for _, tc := range []struct {
		name          string
		template      string
		params        map[string]string
		monitoring    bool
		principalType string
	}{
		{"monitoring=false", "resources.bicep", root("monitoringEnabled", "false"), false, ""},
		{"monitoring=true", "resources.bicep", root("monitoringEnabled", "true"), true, ""},
		{"type=User", "resources.bicep", root("monitoringEnabled", "true", "assetPublisherPrincipalType", "'User'"), true, "User"},
		{"type=ServicePrincipal", "resources.bicep",
			root("monitoringEnabled", "true", "assetPublisherPrincipalType", "'ServicePrincipal'"), true, "ServicePrincipal"},
		{"type=Group", "resources.bicep", root("monitoringEnabled", "true", "assetPublisherPrincipalType", "'Group'"), true, "Group"},
		{"leaf", "monitoring.bicep", leaf, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var clusters, admins []predictedResource
			for _, resource := range snapshotResources(t, tc.template, tc.params) {
				role, _ := resource.Properties["roleDefinitionId"].(string)
				switch {
				case resource.Type == "Microsoft.ContainerService/managedClusters":
					clusters = append(clusters, resource)
				case resource.Type == "Microsoft.Authorization/roleAssignments" && strings.HasSuffix(role, "/"+grafanaAdminRole):
					admins = append(admins, resource)
				}
			}
			if tc.template == "resources.bicep" {
				if len(clusters) != 1 {
					t.Fatalf("predicted %d AKS clusters; want 1", len(clusters))
				}
				profile, sent := clusters[0].Properties["azureMonitorProfile"]
				if !tc.monitoring && sent {
					t.Fatalf("disabled monitoring sent an Azure Monitor profile that could turn off existing metrics: %v", profile)
				}
				if tc.monitoring && !reflect.DeepEqual(profile, map[string]any{"metrics": map[string]any{"enabled": true}}) {
					t.Fatalf("enabled monitoring did not turn on managed Prometheus: %v", profile)
				}
			}
			if !tc.monitoring {
				if len(admins) != 0 {
					t.Fatalf("disabled monitoring predicted Grafana Admin assignments: %v", admins)
				}
				return
			}
			if len(admins) != 1 {
				t.Fatalf("predicted %d Grafana Admin assignments; want 1", len(admins))
			}
			properties := admins[0].Properties
			got, sent := properties["principalType"]
			if properties["principalId"] != "33333333-3333-4333-8333-333333333333" ||
				(tc.principalType == "" && sent) || (tc.principalType != "" && got != tc.principalType) {
				t.Fatalf("Grafana Admin does not follow the asset publisher identity and type %q: %v", tc.principalType, properties)
			}
		})
	}
}

func TestManagedBicepVaultMonitoringRetry(t *testing.T) {
	for _, monitoring := range []MonitoringConfig{{}, {Enabled: true, Location: "westus3"}} {
		t.Run(fmt.Sprint("monitoring=", monitoring.Enabled), func(t *testing.T) {
			c, _ := managedTestConfig(t, DatabaseFlexible)
			c.Monitoring = monitoring
			// The install stops after the vault deployment rewrites the group's tags.
			interrupted := errors.New("vault access wait interrupted")
			var input []byte
			runner := databaseRunnerFunc(func(_ context.Context, command Command) ([]byte, error) {
				if strings.Contains(strings.Join(command.Args, " "), "database-vault.bicep") {
					input = command.Input
					return []byte("{}"), nil
				}
				return nil, interrupted
			})
			if err := (App{Config: c, Runner: runner}).provisionDatabaseVault(t.Context(), "../../infra"); !errors.Is(err, interrupted) {
				t.Fatalf("vault step was not interrupted after its deployment: %v", err)
			}
			var document struct {
				Parameters map[string]struct{ Value any }
			}
			if err := json.Unmarshal(input, &document); err != nil {
				t.Fatal(err)
			}
			params := map[string]string{}
			for name, parameter := range document.Parameters {
				if text, ok := parameter.Value.(string); ok {
					params[name] = "'" + text + "'"
				} else {
					params[name] = fmt.Sprint(parameter.Value)
				}
			}
			var tags map[string]string
			for _, resource := range snapshotResources(t, "database-vault.bicep", params) {
				if resource.Type == "Microsoft.Resources/resourceGroups" {
					tags = resource.Tags
				}
			}
			if tags == nil {
				t.Fatal("vault deployment no longer tags the resource group")
			}
			group, err := json.Marshal(object{"location": c.Azure.Location, "tags": tags})
			if err != nil {
				t.Fatal(err)
			}
			retry := script(t, reply{contains: "group exists", output: "true"}, reply{contains: "group show", output: string(group)})
			if err := (App{Config: c, Runner: retry}).ownedGroup(t.Context(), false); err != nil {
				t.Fatalf("rerun with the same config refused after an interrupted vault step: %v (tags %v)", err, tags)
			}
		})
	}
}

// promtool evaluates dashboard queries with the real PromQL engine.
const promtoolImage = "prom/prometheus:v3.5.0@sha256:63805ebb8d2b3920190daf1cb14a60871b16fd38bed42b857a3182bc621f4996"

func TestMonitoringWorkerInventoryContract(t *testing.T) {
	queries := map[string]string{}
	for _, dashboard := range (App{Config: testConfig(t)}).monitoringDashboards(testInfrastructure()) {
		for _, panel := range dashboard["panels"].([]object) {
			if title := panel["title"].(string); title == "Workers by state" || title == "Worker readiness gap" {
				queries[title] = panel["targets"].([]object)[0]["expr"].(string)
			}
		}
	}
	if len(queries) != 2 {
		t.Fatalf("worker inventory panels are missing: %v", queries)
	}
	// Every ate-api-server replica reports the full inventory, with its own
	// process labels; a rollout briefly adds a third reporter.
	var series strings.Builder
	for _, pod := range []string{"ate-api-server-a", "ate-api-server-b", "ate-api-server-c"} {
		for _, point := range []struct {
			state, class string
			workers      int
		}{{"idle", "gvisor", 3}, {"idle", "unknown", 1}, {"at_capacity", "gvisor", 2}} {
			fmt.Fprintf(&series, "      - series: 'ate_workerpool_workers{service_name=\"ate-api-server\",service_instance_id=%q,pod=%q,"+
				"ate_workerpool_namespace=\"team\",ate_workerpool_name=\"pool\",ate_worker_state=%q,ate_sandbox_class=%q}'\n"+
				"        values: '%dx5'\n", pod+"-id", pod, point.state, point.class, point.workers)
		}
	}
	// Inventory is checked per pool and state, whatever reporter labels the panel keeps.
	byState := "max by (ate_workerpool_namespace, ate_workerpool_name, ate_worker_state) (" + queries["Workers by state"] + ")"
	test := fmt.Sprintf(`tests:
  - interval: 1m
    input_series:
%s    promql_expr_test:
      - expr: %q
        eval_time: 2m
        exp_samples:
          - labels: '{ate_workerpool_namespace="team",ate_workerpool_name="pool",ate_worker_state="idle"}'
            value: 4
          - labels: '{ate_workerpool_namespace="team",ate_workerpool_name="pool",ate_worker_state="at_capacity"}'
            value: 2
`, series.String(), byState)
	// Replicas tally their own caches on their own timers, so under traffic
	// they can disagree; no reporter's states may add up past the 4-worker pool.
	var disagree strings.Builder
	for _, point := range []struct {
		pod, state string
		workers    int
	}{{"ate-api-server-a", "idle", 2}, {"ate-api-server-a", "at_capacity", 2}, {"ate-api-server-b", "idle", 1}, {"ate-api-server-b", "at_capacity", 3}} {
		fmt.Fprintf(&disagree, "      - series: 'ate_workerpool_workers{service_name=\"ate-api-server\",service_instance_id=%q,pod=%q,"+
			"ate_workerpool_namespace=\"team\",ate_workerpool_name=\"pool\",ate_worker_state=%q,ate_sandbox_class=\"gvisor\"}'\n"+
			"        values: '%dx5'\n", point.pod+"-id", point.pod, point.state, point.workers)
	}
	test += fmt.Sprintf(`  - interval: 1m
    input_series:
%s    promql_expr_test:
      - expr: %q
        eval_time: 2m
        exp_samples:
          - labels: '{ate_workerpool_namespace="team",ate_workerpool_name="pool"}'
            value: 4
`, disagree.String(), "max by (ate_workerpool_namespace, ate_workerpool_name) (sum without (ate_worker_state) ("+queries["Workers by state"]+"))")
	// Each ate-controller process reports desired and ready counts for every
	// pool; after a rollout the old process's series persist alongside the new.
	var gap strings.Builder
	for _, pod := range []string{"ate-controller-old", "ate-controller-new"} {
		for _, point := range []struct {
			metric  string
			workers int
		}{{"ate_workerpool_desired_workers", 4}, {"ate_workerpool_ready_workers", 3}} {
			fmt.Fprintf(&gap, "      - series: '%s{service_name=\"atecontroller\",service_instance_id=%q,pod=%q,"+
				"ate_workerpool_namespace=\"team\",ate_workerpool_name=\"pool\"}'\n"+
				"        values: '%dx5'\n", point.metric, pod+"-id", pod, point.workers)
		}
	}
	test += fmt.Sprintf(`  - interval: 1m
    input_series:
%s    promql_expr_test:
      - expr: %q
        eval_time: 2m
        exp_samples:
          - labels: '{ate_workerpool_namespace="team",ate_workerpool_name="pool"}'
            value: 1
`, gap.String(), queries["Worker readiness gap"])
	// A stale old process that last saw every worker ready must not hide the
	// live process's gap.
	gap.Reset()
	for _, point := range []struct {
		pod, metric string
		workers     int
	}{{"ate-controller-old", "ate_workerpool_desired_workers", 4}, {"ate-controller-old", "ate_workerpool_ready_workers", 4},
		{"ate-controller-new", "ate_workerpool_desired_workers", 4}, {"ate-controller-new", "ate_workerpool_ready_workers", 2}} {
		fmt.Fprintf(&gap, "      - series: '%s{service_name=\"atecontroller\",service_instance_id=%q,pod=%q,"+
			"ate_workerpool_namespace=\"team\",ate_workerpool_name=\"pool\"}'\n"+
			"        values: '%dx5'\n", point.metric, point.pod+"-id", point.pod, point.workers)
	}
	test += fmt.Sprintf(`  - interval: 1m
    input_series:
%s    promql_expr_test:
      - expr: %q
        eval_time: 2m
        exp_samples:
          - labels: '{ate_workerpool_namespace="team",ate_workerpool_name="pool"}'
            value: 2
`, gap.String(), queries["Worker readiness gap"])
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "workers.yaml"), []byte(test), 0644); err != nil {
		t.Fatal(err)
	}
	output, err := exec.CommandContext(t.Context(), "docker", "run", "--rm", "--network=none", "--entrypoint=promtool",
		"-v", dir+":/work:ro", promtoolImage, "test", "rules", "/work/workers.yaml").CombinedOutput()
	if err != nil {
		t.Fatalf("worker panels do not count each worker once across overlapping reporters: %v\n%s", err, output)
	}
}
