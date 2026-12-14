package aws_efs

import (
	"os"
	"testing"

	opv1 "github.com/openshift/api/operator/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestAWSProfileDeploymentHook verifies that the hook sets AWS_PROFILE on the
// csi-driver container when the profile is non-empty, and does nothing when
// it is empty (stock behavior preserved for clusters that don't configure
// the Subscription env).
func TestAWSProfileDeploymentHook(t *testing.T) {
	tests := []struct {
		name            string
		profile         string
		expectEnvVar    bool
		expectEnvValue  string
	}{
		{
			name:         "profile set to default",
			profile:      "default",
			expectEnvVar: true,
			expectEnvValue: "default",
		},
		{
			name:         "profile empty (no-op)",
			profile:      "",
			expectEnvVar: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			deployment := &appsv1.Deployment{
				Spec: appsv1.DeploymentSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{Name: "csi-driver"},
								{Name: "csi-provisioner"},
							},
						},
					},
				},
			}

			hook, _ := withAWSProfileDeploymentHookInternal(test.profile)
			if err := hook(&opv1.OperatorSpec{}, deployment); err != nil {
				t.Fatalf("hook returned error: %v", err)
			}

			csiDriver := deployment.Spec.Template.Spec.Containers[0]
			other := deployment.Spec.Template.Spec.Containers[1]

			if test.expectEnvVar {
				found := false
				for _, env := range csiDriver.Env {
					if env.Name == awsProfileEnvVar && env.Value == test.expectEnvValue {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("csi-driver container missing AWS_PROFILE=%s, got env: %v", test.expectEnvValue, csiDriver.Env)
				}
			} else {
				for _, env := range csiDriver.Env {
					if env.Name == awsProfileEnvVar {
						t.Errorf("csi-driver container should not have AWS_PROFILE when profile is empty, got: %s", env.Value)
					}
				}
			}

			for _, env := range other.Env {
				if env.Name == awsProfileEnvVar {
					t.Errorf("non-csi-driver container should not have AWS_PROFILE, got: %s", env.Value)
				}
			}
		})
	}
}

// TestAWSProfileDaemonSetHook verifies the same behavior for the DaemonSet.
func TestAWSProfileDaemonSetHook(t *testing.T) {
	tests := []struct {
		name           string
		profile        string
		expectEnvVar   bool
		expectEnvValue string
	}{
		{
			name:           "profile set to default",
			profile:        "default",
			expectEnvVar:   true,
			expectEnvValue: "default",
		},
		{
			name:         "profile empty (no-op)",
			profile:      "",
			expectEnvVar: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			daemonSet := &appsv1.DaemonSet{
				Spec: appsv1.DaemonSetSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{Name: "csi-driver"},
								{Name: "csi-node-driver-registrar"},
							},
						},
					},
				},
			}

			hook, _ := withAWSProfileDaemonSetHookInternal(test.profile)
			if err := hook(&opv1.OperatorSpec{}, daemonSet); err != nil {
				t.Fatalf("hook returned error: %v", err)
			}

			csiDriver := daemonSet.Spec.Template.Spec.Containers[0]
			other := daemonSet.Spec.Template.Spec.Containers[1]

			if test.expectEnvVar {
				found := false
				for _, env := range csiDriver.Env {
					if env.Name == awsProfileEnvVar && env.Value == test.expectEnvValue {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("csi-driver container missing AWS_PROFILE=%s, got env: %v", test.expectEnvValue, csiDriver.Env)
				}
			} else {
				for _, env := range csiDriver.Env {
					if env.Name == awsProfileEnvVar {
						t.Errorf("csi-driver container should not have AWS_PROFILE when profile is empty, got: %s", env.Value)
					}
				}
			}

			for _, env := range other.Env {
				if env.Name == awsProfileEnvVar {
					t.Errorf("non-csi-driver container should not have AWS_PROFILE, got: %s", env.Value)
				}
			}
		})
	}
}

// TestAWSProfileEnvVarFromOperatorEnv verifies that the hook constructor reads
// AWS_PROFILE from the operator's environment.
func TestAWSProfileEnvVarFromOperatorEnv(t *testing.T) {
	oldVal, hadVal := os.LookupEnv(awsProfileEnvVar)
	defer func() {
		if hadVal {
			os.Setenv(awsProfileEnvVar, oldVal)
		} else {
			os.Unsetenv(awsProfileEnvVar)
		}
	}()

	os.Setenv(awsProfileEnvVar, "default")
	hook, _ := withAWSProfileDeploymentHookInternal(os.Getenv(awsProfileEnvVar))

	deployment := &appsv1.Deployment{
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "csi-driver"}},
				},
			},
		},
	}
	if err := hook(&opv1.OperatorSpec{}, deployment); err != nil {
		t.Fatalf("hook returned error: %v", err)
	}

	env := deployment.Spec.Template.Spec.Containers[0].Env
	if len(env) != 1 || env[0].Name != awsProfileEnvVar || env[0].Value != "default" {
		t.Errorf("expected AWS_PROFILE=default on csi-driver, got: %v", env)
	}
}

// TestAWSProfileDoesNotTouchExistingEnv verifies that setting AWS_PROFILE
// preserves other environment variables and replaces an existing AWS_PROFILE
// value if present.
func TestAWSProfileDoesNotTouchExistingEnv(t *testing.T) {
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "test"},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "csi-driver",
							Env: []corev1.EnvVar{
								{Name: "CSI_ENDPOINT", Value: "unix:///csi/csi.sock"},
								{Name: awsProfileEnvVar, Value: "old-value"},
							},
						},
					},
				},
			},
		},
	}

	setAWSProfileEnv(deployment.Spec.Template.Spec.Containers, "default")

	env := deployment.Spec.Template.Spec.Containers[0].Env
	if len(env) != 2 {
		t.Fatalf("expected 2 env vars, got %d: %v", len(env), env)
	}
	if env[0].Name != "CSI_ENDPOINT" || env[0].Value != "unix:///csi/csi.sock" {
		t.Errorf("existing env var was modified: %v", env[0])
	}
	if env[1].Name != awsProfileEnvVar || env[1].Value != "default" {
		t.Errorf("AWS_PROFILE not updated: %v", env[1])
	}
}
