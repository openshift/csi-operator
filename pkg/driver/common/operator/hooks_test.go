package operator

import (
	"reflect"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	fakeconfig "github.com/openshift/client-go/config/clientset/versioned/fake"
	"github.com/openshift/csi-operator/pkg/clients"
	"github.com/openshift/csi-operator/pkg/driver/common/operator/test_manifests"
	"github.com/openshift/library-go/pkg/operator/resource/resourceread"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	fakedynamic "k8s.io/client-go/dynamic/fake"
)

func getTestDeployment() *appsv1.Deployment {
	return resourceread.ReadDeploymentV1OrDie(test_manifests.ReadFileOrDie("aws_ebs_controller_hypershift.yaml"))
}

func makeInfrastructure() *configv1.Infrastructure {
	return &configv1.Infrastructure{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster",
		},
		Status: configv1.InfrastructureStatus{
			PlatformStatus: &configv1.PlatformStatus{
				AWS: &configv1.AWSPlatformStatus{},
			},
		},
	}
}

func makeInfraWithCPTopology(mode configv1.TopologyMode) *configv1.Infrastructure {
	infra := makeInfrastructure()
	infra.Status.ControlPlaneTopology = mode
	return infra
}

func Test_WithStandaloneReplicas(t *testing.T) {
	tests := []struct {
		name             string
		infra            *configv1.Infrastructure
		expectedReplicas int32
	}{
		{
			name:             "HighlyAvailableTopologyMode",
			infra:            makeInfraWithCPTopology(configv1.HighlyAvailableTopologyMode),
			expectedReplicas: 2,
		},
		{
			name:             "SingleReplicaTopologyMode",
			infra:            makeInfraWithCPTopology(configv1.SingleReplicaTopologyMode),
			expectedReplicas: 1,
		},
		{
			name:             "ExternalTopologyMode",
			infra:            makeInfraWithCPTopology(configv1.ExternalTopologyMode),
			expectedReplicas: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := clients.GetFakeOperatorCR()
			c := clients.NewFakeClients("test", cr)
			// Inject custom infrastructure
			c.ConfigClientSet.(*fakeconfig.Clientset).Tracker().Add(tt.infra)
			hook, _ := withStandaloneReplicas(c)
			deployment := getTestDeployment()
			// Sync the informers with the client as the last step, withStandaloneReplicas()
			// must create necessary informers before.
			clients.SyncFakeInformers(t, c)

			// Act
			err := hook(&cr.Spec.OperatorSpec, deployment)
			if err != nil {
				t.Fatalf("unexpected hook error: %v", err)
			}
			// Assert
			if *deployment.Spec.Replicas != tt.expectedReplicas {
				t.Errorf("expected %d replicas, got %d", tt.expectedReplicas, *deployment.Spec.Replicas)
			}

		})
	}
}

func getTestHostedControlPlane(assetName string) *unstructured.Unstructured {
	return resourceread.ReadUnstructuredOrDie(test_manifests.ReadFileOrDie(assetName))
}

func Test_WithHyperShiftNodeSelector(t *testing.T) {
	tests := []struct {
		name                 string
		hcp                  *unstructured.Unstructured
		expectedNodeSelector map[string]string
	}{
		{
			name:                 "no selector",
			hcp:                  getTestHostedControlPlane("hcp_no_selector.yaml"),
			expectedNodeSelector: nil,
		},
		{
			name: "selector",
			hcp:  getTestHostedControlPlane("hcp_selector.yaml"),
			expectedNodeSelector: map[string]string{
				"foo": "bar",
				"baz": "",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := clients.GetFakeOperatorCR()
			c := clients.NewFakeClients("clusters-test", cr)
			// Arrange: inject HostedControlPlane to the clients
			c.ControlPlaneDynamicClient.(*fakedynamic.FakeDynamicClient).Tracker().Add(tt.hcp)

			hook, _ := withHyperShiftNodeSelector(c)
			deployment := getTestDeployment()
			// Sync the informers with the client as the last step, withHyperShiftNodeSelector()
			// must create necessary informers before.
			clients.SyncFakeInformers(t, c)

			// Act
			err := hook(&cr.Spec.OperatorSpec, deployment)
			if err != nil {
				t.Fatalf("unexpected hook error: %v", err)
			}
			// Assert
			if !reflect.DeepEqual(deployment.Spec.Template.Spec.NodeSelector, tt.expectedNodeSelector) {
				t.Errorf("expected node selector %+v , got %+v", tt.expectedNodeSelector, deployment.Spec.Template.Spec.NodeSelector)
			}
		})
	}
}

func Test_WithHyperShiftLabels(t *testing.T) {
	tests := []struct {
		name           string
		hcp            *unstructured.Unstructured
		expectedLabels map[string]string
	}{
		{
			name:           "no labels",
			hcp:            getTestHostedControlPlane("hcp_no_labels.yaml"),
			expectedLabels: nil,
		},
		{
			name: "labels",
			hcp:  getTestHostedControlPlane("hcp_labels.yaml"),
			expectedLabels: map[string]string{
				"foo": "bar",
				"baz": "",
			},
		},
		{
			name: "existing labels should not be replaced",
			hcp:  getTestHostedControlPlane("hcp_no_labels.yaml"),
			expectedLabels: map[string]string{
				"app": "aws-ebs-csi-driver-controller",
				"hypershift.openshift.io/hosted-control-plane": "clusters-test",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := clients.GetFakeOperatorCR()
			c := clients.NewFakeClients("clusters-test", cr)
			// Arrange: inject HostedControlPlane to the clients
			c.ControlPlaneDynamicClient.(*fakedynamic.FakeDynamicClient).Tracker().Add(tt.hcp)

			hook, _ := withHyperShiftLabels(c)
			deployment := getTestDeployment()
			// Sync the informers with the client as the last step, withHyperShiftLabels()
			// must create necessary informers before.
			clients.SyncFakeInformers(t, c)

			// Act
			err := hook(&cr.Spec.OperatorSpec, deployment)
			if err != nil {
				t.Fatalf("unexpected hook error: %v", err)
			}
			// Assert
			for key, expectedValue := range tt.expectedLabels {
				value, exist := deployment.Spec.Template.Labels[key]
				if !exist || value != expectedValue {
					t.Errorf("expected labels %s to exist with value %s", key, expectedValue)
				}
			}
		})
	}
}

func Test_WithHyperShiftControlPlaneImages(t *testing.T) {
	tests := []struct {
		name string
		// env. variable name -> value
		env map[string]string
		// Deployment container name -> image name
		expectedContainerImages map[string]string
	}{
		{
			name: "no env",
			env:  nil,
			expectedContainerImages: map[string]string{
				"csi-driver":         "${DRIVER_IMAGE}",
				"csi-liveness-probe": "${LIVENESS_PROBE_IMAGE}",
			},
		},
		{
			name: "env set",
			env: map[string]string{
				"DRIVER_CONTROL_PLANE_IMAGE":          "control_plane_driver_image:1",
				"LIVENESS_PROBE_CONTROL_PLANE_IMAGE":  "control_plane_livenessprobe_image:1",
				"KUBE_RBAC_PROXY_CONTROL_PLANE_IMAGE": "control_plane_kube_rbac_proxy_image:1",
			},
			expectedContainerImages: map[string]string{
				"csi-driver":                  "control_plane_driver_image:1",
				"csi-liveness-probe":          "control_plane_livenessprobe_image:1",
				"kube-rbac-proxy-8201":        "control_plane_kube_rbac_proxy_image:1",
				"provisioner-kube-rbac-proxy": "control_plane_kube_rbac_proxy_image:1",
				"attacher-kube-rbac-proxy":    "control_plane_kube_rbac_proxy_image:1",
				"resizer-kube-rbac-proxy":     "control_plane_kube_rbac_proxy_image:1",
				"snapshotter-kube-rbac-proxy": "control_plane_kube_rbac_proxy_image:1",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := clients.GetFakeOperatorCR()
			c := clients.NewFakeClients("clusters-test", cr)
			hook, _ := withHyperShiftControlPlaneImages(c)
			deployment := getTestDeployment()
			// Arrange: set env vars
			for key, value := range tt.env {
				t.Setenv(key, value)
			}
			clients.SyncFakeInformers(t, c)

			// Act
			err := hook(&cr.Spec.OperatorSpec, deployment)
			if err != nil {
				t.Fatalf("unexpected hook error: %v", err)
			}
			// Assert
			for containerName, expectedImage := range tt.expectedContainerImages {
				found := false
				for _, container := range deployment.Spec.Template.Spec.Containers {
					if container.Name == containerName {
						if container.Image != expectedImage {
							t.Errorf("expected image %s for container %s, got %s", expectedImage, containerName, container.Image)
						}
						found = true
						break
					}
				}
				if !found {
					t.Errorf("container %s not found", containerName)
				}
			}
		})
	}
}

func findEnvVar(name string, envVars []corev1.EnvVar) *corev1.EnvVar {
	for i := range envVars {
		if envVars[i].Name == name {
			return &envVars[i]
		}
	}
	return nil
}

func Test_WithHyperShiftProxy(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		// container name -> env var name -> expected value
		expectedEnvVars map[string]string
		absentEnvVars   []string
	}{
		{
			name: "all proxy env vars are set",
			env: map[string]string{
				"HTTP_PROXY":  "http://proxy.example.com:8080",
				"HTTPS_PROXY": "https://proxy.example.com:8443",
				"NO_PROXY":    "localhost,127.0.0.1",
			},
			expectedEnvVars: map[string]string{
				"HTTP_PROXY":  "http://proxy.example.com:8080",
				"HTTPS_PROXY": "https://proxy.example.com:8443",
				"NO_PROXY":    "localhost,127.0.0.1",
			},
		},
		{
			name: "only HTTP_PROXY is set",
			env: map[string]string{
				"HTTP_PROXY": "http://proxy.example.com:8080",
			},
			expectedEnvVars: map[string]string{
				"HTTP_PROXY": "http://proxy.example.com:8080",
			},
			absentEnvVars: []string{"HTTPS_PROXY", "NO_PROXY"},
		},
		{
			name: "only HTTPS_PROXY is set",
			env: map[string]string{
				"HTTPS_PROXY": "https://proxy.example.com:8443",
			},
			expectedEnvVars: map[string]string{
				"HTTPS_PROXY": "https://proxy.example.com:8443",
			},
			absentEnvVars: []string{"HTTP_PROXY", "NO_PROXY"},
		},
		{
			name:          "no proxy env vars are set",
			env:           nil,
			absentEnvVars: []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := clients.GetFakeOperatorCR()
			c := clients.NewFakeClients("clusters-test", cr)
			hook, _ := withHyperShiftProxy(c)
			deployment := getTestDeployment()
			always := corev1.ContainerRestartPolicyAlways
			deployment.Spec.Template.Spec.InitContainers = []corev1.Container{
				{Name: "native-sidecar", RestartPolicy: &always},
				{Name: "regular-init"},
			}

			t.Setenv("HTTP_PROXY", "")
			t.Setenv("HTTPS_PROXY", "")
			t.Setenv("NO_PROXY", "")
			for key, value := range tt.env {
				t.Setenv(key, value)
			}
			clients.SyncFakeInformers(t, c)

			err := hook(&cr.Spec.OperatorSpec, deployment)
			if err != nil {
				t.Fatalf("unexpected hook error: %v", err)
			}

			podSpec := deployment.Spec.Template.Spec
			// Regular containers and native sidecar init containers must get the proxy env vars.
			containers := append([]corev1.Container{}, podSpec.Containers...)
			containers = append(containers, podSpec.InitContainers[0])
			for _, container := range containers {
				for envName, expectedValue := range tt.expectedEnvVars {
					envVar := findEnvVar(envName, container.Env)
					if envVar == nil {
						t.Errorf("container %s: expected env var %s to be present", container.Name, envName)
					} else if envVar.Value != expectedValue {
						t.Errorf("container %s: expected %s=%s, got %s", container.Name, envName, expectedValue, envVar.Value)
					}
				}

				for _, envName := range tt.absentEnvVars {
					if findEnvVar(envName, container.Env) != nil {
						t.Errorf("container %s: expected env var %s to be absent", container.Name, envName)
					}
				}
			}

			// Regular init containers (no restartPolicy: Always) must not get any proxy env vars.
			regularInit := podSpec.InitContainers[1]
			if len(regularInit.Env) != 0 {
				t.Errorf("init container %s: expected no env vars, got %v", regularInit.Name, regularInit.Env)
			}
		})
	}
}

func Test_WithTokenMinter(t *testing.T) {
	tests := []struct {
		name            string
		hyperShiftImage string
		wantMinter      bool
	}{{
		name:            "HYPERSHIFT_IMAGE set adds a native sidecar token-minter",
		hyperShiftImage: "quay.io/example/hypershift:test",
		wantMinter:      true,
	}, {
		name:            "HYPERSHIFT_IMAGE unset is a no-op",
		hyperShiftImage: "",
		wantMinter:      false,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := clients.GetFakeOperatorCR()
			c := clients.NewFakeClients("clusters-test", cr)
			hook := WithTokenMinter("azure-file-csi-driver-controller-sa")
			deployment := getTestDeployment()
			// The fixture (copied from the post-#663 aws-ebs asset) already contains a
			// token-minter init container; drop it so the test only sees what the hook
			// inserts.
			initContainers := make([]corev1.Container, 0, len(deployment.Spec.Template.Spec.InitContainers))
			for _, c := range deployment.Spec.Template.Spec.InitContainers {
				if c.Name != "token-minter" {
					initContainers = append(initContainers, c)
				}
			}
			deployment.Spec.Template.Spec.InitContainers = initContainers
			numContainers := len(deployment.Spec.Template.Spec.Containers)
			numInitContainers := len(deployment.Spec.Template.Spec.InitContainers)

			t.Setenv("HYPERSHIFT_IMAGE", tt.hyperShiftImage)
			clients.SyncFakeInformers(t, c)

			err := hook(&cr.Spec.OperatorSpec, deployment)
			if err != nil {
				t.Fatalf("unexpected hook error: %v", err)
			}

			podSpec := deployment.Spec.Template.Spec
			if !tt.wantMinter {
				if len(podSpec.Containers) != numContainers || len(podSpec.InitContainers) != numInitContainers {
					t.Errorf("expected no changes to containers/initContainers")
				}
				return
			}

			if len(podSpec.Containers) != numContainers {
				t.Errorf("expected %d containers, got %d", numContainers, len(podSpec.Containers))
			}
			if len(podSpec.InitContainers) != numInitContainers+1 {
				t.Errorf("expected %d init containers, got %d", numInitContainers+1, len(podSpec.InitContainers))
			}

			var minter *corev1.Container
			for i := range podSpec.InitContainers {
				if podSpec.InitContainers[i].Name == "token-minter" {
					minter = &podSpec.InitContainers[i]
				}
			}
			if minter == nil {
				t.Fatalf("token-minter not found in initContainers")
			}
			if minter.RestartPolicy == nil || *minter.RestartPolicy != corev1.ContainerRestartPolicyAlways {
				t.Errorf("expected restartPolicy Always, got %v", minter.RestartPolicy)
			}
			if minter.Image != tt.hyperShiftImage {
				t.Errorf("expected image %s, got %s", tt.hyperShiftImage, minter.Image)
			}
			probe := minter.StartupProbe
			if probe == nil || probe.Exec == nil {
				t.Fatalf("expected exec startup probe")
			}
			wantCmd := []string{"test", "-f", "/var/run/secrets/openshift/serviceaccount/token"}
			if !reflect.DeepEqual(probe.Exec.Command, wantCmd) {
				t.Errorf("expected startup probe command %v, got %v", wantCmd, probe.Exec.Command)
			}
			if probe.PeriodSeconds != 1 || probe.FailureThreshold != 60 {
				t.Errorf("expected startup probe 60x1s, got period %d threshold %d", probe.PeriodSeconds, probe.FailureThreshold)
			}
			for _, container := range podSpec.Containers {
				if container.Name == "token-minter" {
					t.Errorf("token-minter must not be a regular container")
				}
			}
		})
	}
}
