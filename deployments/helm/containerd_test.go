package helm

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"
)

// helm template --kube-version strips build metadata, including the distro
// suffix. A discovery server exercises the version returned by a real cluster.
func helmDiscoveryArgs(t *testing.T, version string) []string {
	t.Helper()
	groups := []string{"apps", "rbac.authorization.k8s.io"}
	apiGroups := make([]map[string]any, 0, len(groups))
	for _, group := range groups {
		v := map[string]string{"groupVersion": group + "/v1", "version": "v1"}
		apiGroups = append(apiGroups, map[string]any{"name": group, "versions": []any{v}, "preferredVersion": v})
	}
	resource := func(name, kind string, namespaced bool) map[string]any {
		return map[string]any{"name": name, "kind": kind, "namespaced": namespaced, "verbs": []string{"get", "list", "create"}}
	}
	responses := map[string]any{
		"/version":                           map[string]string{"major": "1", "minor": "33", "gitVersion": version},
		"/api":                               map[string]any{"kind": "APIVersions", "versions": []string{"v1"}},
		"/apis":                              map[string]any{"kind": "APIGroupList", "groups": apiGroups},
		"/api/v1":                            map[string]any{"kind": "APIResourceList", "groupVersion": "v1", "resources": []any{resource("serviceaccounts", "ServiceAccount", true), resource("services", "Service", true), resource("secrets", "Secret", true), resource("resourcequotas", "ResourceQuota", true)}},
		"/apis/apps/v1":                      map[string]any{"kind": "APIResourceList", "groupVersion": "apps/v1", "resources": []any{resource("daemonsets", "DaemonSet", true)}},
		"/apis/rbac.authorization.k8s.io/v1": map[string]any{"kind": "APIResourceList", "groupVersion": "rbac.authorization.k8s.io/v1", "resources": []any{resource("clusterroles", "ClusterRole", false), resource("clusterrolebindings", "ClusterRoleBinding", false)}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		response, ok := responses[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			response = map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": "NotFound", "code": 404}
		}
		_ = json.NewEncoder(w).Encode(response)
	}))
	t.Cleanup(server.Close)
	kubeconfig := filepath.Join(t.TempDir(), "config")
	config := "apiVersion: v1\nkind: Config\nclusters:\n- name: test\n  cluster:\n    server: " + server.URL + "\ncontexts:\n- name: test\n  context:\n    cluster: test\ncurrent-context: test\n"
	require.NoError(t, os.WriteFile(kubeconfig, []byte(config), 0600))
	return []string{"--validate", "--disable-openapi-validation", "--kubeconfig", kubeconfig}
}

func TestContainerdChart(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	for _, tt := range []struct {
		name                                  string
		kubeVersion                           string
		values                                []string
		socketDir, configDir, active, service string
	}{
		{name: "legacy defaults", socketDir: "/run/containerd", configDir: "/etc/containerd", active: "nsenter --target 1 --mount -- systemctl is-active containerd"},
		{name: "legacy empty override", values: []string{"gpud.containerdServiceActiveCommands="}, socketDir: "/run/containerd", configDir: "/etc/containerd"},
		{name: "rke2", values: []string{"gpud.containerd.endpoint=unix:///run/k3s/containerd/containerd.sock", "gpud.containerd.configPath=/var/lib/rancher/rke2/agent/etc/containerd/config.toml", "gpud.containerd.serviceName=rke2-agent"}, socketDir: "/run/k3s/containerd", configDir: "/var/lib/rancher/rke2/agent/etc/containerd", service: "rke2-agent"},
		{name: "custom active override", values: []string{"gpud.containerd.serviceName=rke2-server", "gpud.containerdServiceActiveCommands=custom-health-check"}, socketDir: "/run/containerd", configDir: "/etc/containerd", active: "custom-health-check", service: "rke2-server"},
		{name: "eks server keeps legacy defaults", kubeVersion: "v1.33.4-eks-abc", socketDir: "/run/containerd", configDir: "/etc/containerd", active: "nsenter --target 1 --mount -- systemctl is-active containerd"},
		{name: "rke2 server auto-detected", kubeVersion: "v1.36.3+rke2r1", socketDir: "/run/k3s/containerd", configDir: "/var/lib/rancher/rke2/agent/etc/containerd", service: "rke2-agent,rke2-server"},
		{name: "k3s server auto-detected", kubeVersion: "v1.33.1+k3s1", socketDir: "/run/k3s/containerd", configDir: "/var/lib/rancher/k3s/agent/etc/containerd", service: "k3s-agent,k3s"},
		{name: "rke2 auto-detected with active override", kubeVersion: "v1.36.3+rke2r1", values: []string{"gpud.containerdServiceActiveCommands=custom-health-check"}, socketDir: "/run/k3s/containerd", configDir: "/var/lib/rancher/rke2/agent/etc/containerd", active: "custom-health-check", service: "rke2-agent,rke2-server"},
		{name: "explicit value disables rke2 detection", kubeVersion: "v1.36.3+rke2r1", values: []string{"gpud.containerd.endpoint=unix:///run/containerd/containerd.sock"}, socketDir: "/run/containerd", configDir: "/etc/containerd", service: "containerd"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			args := []string{"template", "gpud", "gpud", "--show-only", "templates/daemonset.yaml"}
			if tt.kubeVersion != "" {
				args = append(args, helmDiscoveryArgs(t, tt.kubeVersion)...)
			}
			for _, value := range tt.values {
				args = append(args, "--set-string", value)
			}
			out, err := exec.Command("helm", args...).Output()
			require.NoError(t, err)
			var ds appsv1.DaemonSet
			require.NoError(t, yaml.Unmarshal(out, &ds))
			pod := ds.Spec.Template.Spec
			volumes := map[string]string{}
			for _, v := range pod.Volumes {
				if v.HostPath != nil {
					volumes[v.Name] = v.HostPath.Path
				}
			}
			require.Equal(t, tt.socketDir, volumes["host-run-containerd"])
			require.Equal(t, tt.configDir, volumes["host-etc-containerd"])
			container := pod.Containers[0]
			for _, mount := range container.VolumeMounts {
				if mount.Name == "host-run-containerd" {
					require.Equal(t, tt.socketDir, mount.MountPath)
					require.Empty(t, mount.SubPath)
				}
				if mount.Name == "host-etc-containerd" {
					require.Equal(t, tt.configDir, mount.MountPath)
					require.True(t, mount.ReadOnly)
				}
			}
			env := map[string]string{}
			for _, e := range container.Env {
				env[e.Name] = e.Value
			}
			require.Equal(t, tt.active, env["GPUD_CONTAINERD_SERVICE_ACTIVE_COMMANDS"])
			require.Equal(t, tt.service, env["GPUD_CONTAINERD_SERVICE_NAME"])
			if tt.service == "" {
				require.NotContains(t, container.Command[2], "--containerd-endpoint=")
			} else {
				require.Equal(t, "nsenter --target 1 --mount -- systemctl", env["GPUD_CONTAINERD_SYSTEMCTL_COMMANDS"])
				require.Contains(t, container.Command[2], `--containerd-endpoint="$GPUD_CONTAINERD_ENDPOINT"`)
				require.Contains(t, container.Command[2], `--containerd-config-path="$GPUD_CONTAINERD_CONFIG_PATH"`)
				require.Contains(t, container.Command[2], `--containerd-service-name="$GPUD_CONTAINERD_SERVICE_NAME"`)
				require.Contains(t, container.Command[2], `--containerd-systemctl-commands="$GPUD_CONTAINERD_SYSTEMCTL_COMMANDS"`)
			}
		})
	}
}

func TestRegionChart(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}

	t.Run("default omits GPUD_REGION", func(t *testing.T) {
		out, err := exec.Command("helm", "template", "gpud", "gpud", "--show-only", "templates/daemonset.yaml").Output()
		require.NoError(t, err)
		var ds appsv1.DaemonSet
		require.NoError(t, yaml.Unmarshal(out, &ds))
		container := ds.Spec.Template.Spec.Containers[0]
		for _, e := range container.Env {
			require.NotEqual(t, "GPUD_REGION", e.Name)
		}
	})

	t.Run("gpud.region sets GPUD_REGION and passes --region", func(t *testing.T) {
		out, err := exec.Command("helm", "template", "gpud", "gpud", "--show-only", "templates/daemonset.yaml", "--set-string", "gpud.region=eu-north-1").Output()
		require.NoError(t, err)
		var ds appsv1.DaemonSet
		require.NoError(t, yaml.Unmarshal(out, &ds))
		container := ds.Spec.Template.Spec.Containers[0]
		env := map[string]string{}
		for _, e := range container.Env {
			env[e.Name] = e.Value
		}
		require.Equal(t, "eu-north-1", env["GPUD_REGION"])
		require.Contains(t, container.Command[2], `--region="$GPUD_REGION"`)
	})
}
