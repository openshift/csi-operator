package aws_efs

import (
	"context"
	"fmt"
	"os"
	"strings"

	opv1 "github.com/openshift/api/operator/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openshift/csi-operator/assets"
	"github.com/openshift/csi-operator/pkg/clients"
	commongenerator "github.com/openshift/csi-operator/pkg/driver/common/generator"
	"github.com/openshift/csi-operator/pkg/driver/common/operator"
	"github.com/openshift/csi-operator/pkg/generator"
	"github.com/openshift/csi-operator/pkg/operator/config"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/csi/credentialsrequestcontroller"
	"github.com/openshift/library-go/pkg/operator/csi/csidrivercontrollerservicecontroller"
	"github.com/openshift/library-go/pkg/operator/csi/csidrivernodeservicecontroller"
	dc "github.com/openshift/library-go/pkg/operator/deploymentcontroller"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

const (
	cloudCredSecretName           = "aws-efs-cloud-credentials"
	nodeCloudCredSecretName       = "node-aws-efs-cloud-credentials"
	metricsCertSecretName         = "aws-efs-csi-driver-controller-metrics-serving-cert"
	trustedCAConfigMap            = "aws-efs-csi-driver-trusted-ca-bundle"
	stsControllerIAMRoleARNEnvVar = "ROLEARN"
	stsNodeIAMRoleARNEnvVar       = "NODE_ROLEARN"
	cloudTokenPath                = "/var/run/secrets/openshift/serviceaccount/token"

	// Standard AWS web identity environment variables, read by the AWS SDKs
	// and by the efs-utils mount helper.
	awsRoleARNEnvVar              = "AWS_ROLE_ARN"
	awsWebIdentityTokenFileEnvVar = "AWS_WEB_IDENTITY_TOKEN_FILE"

	generatedAssetBase = "overlays/aws-efs/generated"
)

// GetAWSEFSGeneratorConfig returns configuration for generating assets of AWS EFS CSI driver operator.
func GetAWSEFSGeneratorConfig() *generator.CSIDriverGeneratorConfig {
	return &generator.CSIDriverGeneratorConfig{
		AssetPrefix:      "aws-efs-csi-driver",
		AssetShortPrefix: "efs",
		DriverName:       "efs.csi.aws.com",
		StandaloneOnly:   true,
		OutputDir:        generatedAssetBase,

		ControllerConfig: &generator.ControlPlaneConfig{
			DeploymentTemplateAssetName:    "overlays/aws-efs/patches/controller_add_driver.yaml",
			LivenessProbePort:              10302,
			SidecarLocalMetricsPortStart:   commongenerator.AWSEFSLoopbackMetricsPortStart + 1,
			SidecarExposedMetricsPortStart: commongenerator.AWSEFSExposedMetricsPortStart + 1,
			Sidecars: []generator.SidecarConfig{
				commongenerator.DefaultProvisioner.WithExtraArguments(
					"--feature-gates=Topology=true",
					"--extra-create-metadata=true",
					"--timeout=5m",
					"--worker-threads=1",
				),
				commongenerator.DefaultPodNetworkLivenessProbe.WithExtraArguments(
					"--probe-timeout=3s",
				),
			},
			Assets: commongenerator.DefaultControllerAssets.WithAssets(generator.StandaloneOnly,
				"overlays/aws-efs/base/privileged_role.yaml",
				"overlays/aws-efs/base/controller_privileged_binding.yaml",
				"overlays/aws-efs/base/credentials.yaml",
			),
		},

		GuestConfig: &generator.GuestConfig{
			DaemonSetTemplateAssetName:   "overlays/aws-efs/patches/node_add_driver.yaml",
			LivenessProbePort:            10303,
			NodeRegistrarHealthCheckPort: 10305,
			Sidecars: []generator.SidecarConfig{
				commongenerator.DefaultNodeDriverRegistrar,
				commongenerator.DefaultHostNetworkLivenessProbe.WithExtraArguments(
					"--probe-timeout=3s",
				),
			},
			Assets: commongenerator.DefaultNodeAssets.WithAssets(generator.StandaloneOnly,
				"overlays/aws-efs/base/csidriver.yaml",
				"overlays/aws-efs/base/credentials-node.yaml",
			),
			AssetPatches: commongenerator.DefaultGuestAssetPatches.WithPatches(generator.StandaloneOnly,
				// Any role or cluster role bindings should not hardcode service account namespace because this operator is OLM based and can be installed into a custom namespace.
				"main_provisioner_binding.yaml", "overlays/aws-efs/patches/binding_with_namespace_placeholder.yaml",
				"lease_leader_election_binding.yaml", "overlays/aws-efs/patches/binding_with_namespace_placeholder.yaml",
			),
		},
	}
}

// GetAWSEFSOperatorConfig returns runtime configuration of the CSI driver operator.
func GetAWSEFSOperatorConfig() *config.OperatorConfig {
	return &config.OperatorConfig{
		CSIDriverName:                   opv1.AWSEFSCSIDriver,
		UserAgent:                       "aws-efs-csi-driver-operator",
		AssetReader:                     assets.ReadFile,
		AssetDir:                        generatedAssetBase,
		OperatorControllerConfigBuilder: GetAWSEFSOperatorControllerConfig,
		Removable:                       true,
	}
}

// GetAWSEFSOperatorControllerConfig returns second half of runtime configuration of the CSI driver operator,
// after a client connection + cluster flavour are established.
func GetAWSEFSOperatorControllerConfig(ctx context.Context, flavour generator.ClusterFlavour, c *clients.Clients) (*config.OperatorControllerConfig, error) {
	cfg := operator.NewDefaultOperatorControllerConfig(flavour, c, "AWSEFS")
	cfg.AddDeploymentHookBuilders(c, withCABundleDeploymentHook, withFIPSDeploymentHook, withCustomTags, withSTSWebIdentityDeploymentHook)
	cfg.DeploymentWatchedSecretNames = append(cfg.DeploymentWatchedSecretNames, cloudCredSecretName, metricsCertSecretName)
	cfg.DaemonSetWatchedSecretNames = append(cfg.DaemonSetWatchedSecretNames, nodeCloudCredSecretName)
	cfg.AddDaemonSetHookBuilders(c, withCABundleDaemonSetHook, withFIPSDaemonSetHook, withVolumeMetricsDaemonSetHook, withSTSWebIdentityDaemonSetHook)
	cfg.AddCredentialsRequestHook(stsCredentialsRequestHook)

	accessPointsTagController := NewEFSAccessPointTagsController(cfg.GetControllerName("EFSAccessPointTagsController"), c, c.EventRecorder)
	cfg.ExtraControlPlaneControllers = append(cfg.ExtraControlPlaneControllers, accessPointsTagController)
	cfg.DeploymentInformers = append(cfg.DeploymentInformers, c.KubeInformers.InformersFor("").Core().V1().PersistentVolumes().Informer())
	cfg.DeploymentInformers = append(cfg.DeploymentInformers, c.KubeInformers.InformersFor(awsEFSSecretNamespace).Core().V1().Secrets().Informer())

	return cfg, nil
}

// withCABundleDaemonSetHook projects custom CA bundle ConfigMap into the CSI driver container
func withCABundleDaemonSetHook(c *clients.Clients) (csidrivernodeservicecontroller.DaemonSetHookFunc, []factory.Informer) {
	hook := csidrivernodeservicecontroller.WithCABundleDaemonSetHook(
		c.GuestNamespace,
		trustedCAConfigMap,
		c.GetConfigMapInformer(c.GuestNamespace),
	)
	informers := []factory.Informer{
		c.GetConfigMapInformer(c.GuestNamespace).Informer(),
	}
	return hook, informers
}

// withCABundleDeploymentHook projects custom CA bundle ConfigMap into the CSI driver container
func withCABundleDeploymentHook(c *clients.Clients) (dc.DeploymentHookFunc, []factory.Informer) {
	hook := csidrivercontrollerservicecontroller.WithCABundleDeploymentHook(
		c.ControlPlaneNamespace,
		trustedCAConfigMap,
		c.GetControlPlaneConfigMapInformer(c.ControlPlaneNamespace),
	)
	informers := []factory.Informer{
		c.GetControlPlaneConfigMapInformer(c.ControlPlaneNamespace).Informer(),
	}

	return hook, informers
}

func getFIPSEnabled() string {
	content, err := os.ReadFile("/proc/sys/crypto/fips_enabled")
	if err == nil && string(content) == "1\n" {
		return "true"
	}
	return "false"
}

func withFIPSDeploymentHookInternal(fipsEnbaled string) (dc.DeploymentHookFunc, []factory.Informer) {
	hook := func(_ *opv1.OperatorSpec, deployment *appsv1.Deployment) error {
		for i := range deployment.Spec.Template.Spec.Containers {
			container := &deployment.Spec.Template.Spec.Containers[i]
			if container.Name != "csi-driver" {
				continue
			}
			container.Env = append(container.Env, corev1.EnvVar{
				Name:  "FIPS_ENABLED",
				Value: fipsEnbaled,
			})
		}
		return nil
	}
	return hook, []factory.Informer{}
}

func withFIPSDeploymentHook(c *clients.Clients) (dc.DeploymentHookFunc, []factory.Informer) {
	return withFIPSDeploymentHookInternal(getFIPSEnabled())
}

func withFIPSDaemonSetHookInternal(fipsEnbaled string) (csidrivernodeservicecontroller.DaemonSetHookFunc, []factory.Informer) {
	hook := func(_ *opv1.OperatorSpec, daemonSet *appsv1.DaemonSet) error {
		for i := range daemonSet.Spec.Template.Spec.Containers {
			container := &daemonSet.Spec.Template.Spec.Containers[i]
			if container.Name != "csi-driver" {
				continue
			}
			container.Env = append(container.Env, corev1.EnvVar{
				Name:  "FIPS_ENABLED",
				Value: fipsEnbaled,
			})
		}
		return nil
	}
	return hook, []factory.Informer{}
}

func withFIPSDaemonSetHook(c *clients.Clients) (csidrivernodeservicecontroller.DaemonSetHookFunc, []factory.Informer) {
	return withFIPSDaemonSetHookInternal(getFIPSEnabled())
}

func stsCredentialsRequestHook(spec *opv1.OperatorSpec, cr *unstructured.Unstructured) error {
	// This hook is used both for the controller and the node CredentialsRequest.
	// Figure which one it is by checking the CR annotation and check the corresponding env. var.
	annotations := cr.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	arnEnvVar := annotations[credentialsrequestcontroller.EnvVarsAnnotationKey]
	if arnEnvVar == "" {
		// There is no annotation, assume it's the controller.
		arnEnvVar = stsControllerIAMRoleARNEnvVar
	}

	stsRoleARN := os.Getenv(arnEnvVar)
	if stsRoleARN == "" {
		// Not in STS mode
		return nil
	}

	if err := unstructured.SetNestedField(cr.Object, cloudTokenPath, "spec", "cloudTokenPath"); err != nil {
		return err
	}
	if err := unstructured.SetNestedField(cr.Object, stsRoleARN, "spec", "providerSpec", "stsIAMRoleARN"); err != nil {
		return err
	}
	return nil
}

// On STS clusters, the credentials file in the driver's credentials secret has
// a [default] profile with role_arn and web_identity_token_file only. The AWS
// SDK resolves that profile, but the efs-utils mount helper selects a profile
// only when it contains static access keys. Without one, it silently falls
// back to the EC2 instance role. S3 Files mounts are always IAM-authorized, so
// they are then denied, both on the node and in the controller, which mounts
// the file system to delete access point directories.
//
// The standard AWS web identity environment variables, the ones EKS IRSA uses,
// make efs-utils assume the driver's role directly. The role ARN comes from the
// same operator environment variable that stsCredentialsRequestHook copies into
// the CredentialsRequest, so it always matches the role in the secret.

// withSTSWebIdentityDeploymentHook configures web identity credentials for the
// controller when the operator runs in STS mode (ROLEARN is set).
func withSTSWebIdentityDeploymentHook(_ *clients.Clients) (dc.DeploymentHookFunc, []factory.Informer) {
	return withSTSWebIdentityDeploymentHookInternal(os.Getenv(stsControllerIAMRoleARNEnvVar))
}

func withSTSWebIdentityDeploymentHookInternal(roleARN string) (dc.DeploymentHookFunc, []factory.Informer) {
	hook := func(_ *opv1.OperatorSpec, deployment *appsv1.Deployment) error {
		setWebIdentityEnv(deployment.Spec.Template.Spec.Containers, roleARN)
		return nil
	}
	return hook, []factory.Informer{}
}

// withSTSWebIdentityDaemonSetHook configures web identity credentials for the
// node plugin when a node role is configured (NODE_ROLEARN is set).
func withSTSWebIdentityDaemonSetHook(_ *clients.Clients) (csidrivernodeservicecontroller.DaemonSetHookFunc, []factory.Informer) {
	return withSTSWebIdentityDaemonSetHookInternal(os.Getenv(stsNodeIAMRoleARNEnvVar))
}

func withSTSWebIdentityDaemonSetHookInternal(roleARN string) (csidrivernodeservicecontroller.DaemonSetHookFunc, []factory.Informer) {
	hook := func(_ *opv1.OperatorSpec, daemonSet *appsv1.DaemonSet) error {
		setWebIdentityEnv(daemonSet.Spec.Template.Spec.Containers, roleARN)
		return nil
	}
	return hook, []factory.Informer{}
}

// setWebIdentityEnv sets the AWS web identity environment variables on the
// csi-driver container. It does nothing outside STS mode (empty roleARN), so
// clusters with static credentials keep their current behavior.
func setWebIdentityEnv(containers []corev1.Container, roleARN string) {
	if roleARN == "" {
		return
	}
	for i := range containers {
		if containers[i].Name != "csi-driver" {
			continue
		}
		containers[i].Env = setEnvVar(containers[i].Env, awsRoleARNEnvVar, roleARN)
		containers[i].Env = setEnvVar(containers[i].Env, awsWebIdentityTokenFileEnvVar, cloudTokenPath)
	}
}

// setEnvVar replaces the value of an existing environment variable or appends it.
func setEnvVar(env []corev1.EnvVar, name, value string) []corev1.EnvVar {
	for i := range env {
		if env[i].Name == name {
			env[i] = corev1.EnvVar{Name: name, Value: value}
			return env
		}
	}
	return append(env, corev1.EnvVar{Name: name, Value: value})
}

func withVolumeMetricsDaemonSetHook(c *clients.Clients) (csidrivernodeservicecontroller.DaemonSetHookFunc, []factory.Informer) {
	clusterCSIDriverInformer := c.OperatorInformers.Operator().V1().ClusterCSIDrivers()
	hook := func(opSpec *opv1.OperatorSpec, ds *appsv1.DaemonSet) error {
		clusterCSIDriver, err := clusterCSIDriverInformer.Lister().Get(string(opv1.AWSEFSCSIDriver))
		if err != nil {
			return err
		}

		// Short-circuit if metrics are not enabled.
		config := clusterCSIDriver.Spec.DriverConfig.AWS
		if config == nil || config.EFSVolumeMetrics == nil || config.EFSVolumeMetrics.State == opv1.AWSEFSVolumeMetricsDisabled {
			return nil
		}

		containers := ds.Spec.Template.Spec.Containers
		for i := range containers {
			if containers[i].Name != "csi-driver" {
				continue
			}

			// At this point, we know that EFS volume metrics should be enabled, so set the CLI option.
			containers[i].Args = append(containers[i].Args, "--vol-metrics-opt-in=true")

			// Now capture the optional fields.
			if config.EFSVolumeMetrics.RecursiveWalk != nil {
				minutes := config.EFSVolumeMetrics.RecursiveWalk.RefreshPeriodMinutes
				if minutes > 0 {
					containers[i].Args = append(containers[i].Args, fmt.Sprintf("--vol-metrics-refresh-period=%d", minutes))
				}
				goroutines := config.EFSVolumeMetrics.RecursiveWalk.FSRateLimit
				if goroutines > 0 {
					containers[i].Args = append(containers[i].Args, fmt.Sprintf("--vol-metrics-fs-rate-limit=%d", goroutines))
				}
			}
		}
		ds.Spec.Template.Spec.Containers = containers

		return nil
	}
	informers := []factory.Informer{
		clusterCSIDriverInformer.Informer(),
	}
	return hook, informers

}

// withCustomTags add tags from Infrastructure.Status.PlatformStatus.AWS.ResourceTags to the driver command line as
// --tags=<key1>:<value1> <key2>:<value2>,...
func withCustomTags(c *clients.Clients) (dc.DeploymentHookFunc, []factory.Informer) {
	hook := func(spec *opv1.OperatorSpec, deployment *appsv1.Deployment) error {
		infraLister := c.GetInfraInformer().Lister()
		infra, err := infraLister.Get(infrastructureName)
		if err != nil {
			return err
		}
		if infra.Status.PlatformStatus == nil || infra.Status.PlatformStatus.AWS == nil {
			return nil
		}

		userTags := infra.Status.PlatformStatus.AWS.ResourceTags
		if len(userTags) == 0 {
			return nil
		}

		// Create a slice of formatted key:value pairs
		tagPairs := make([]string, 0, len(userTags))
		for _, userTag := range userTags {
			// Skip tags with empty keys or values to avoid invalid formatting
			if userTag.Key == "" || userTag.Value == "" {
				continue
			}
			tagPairs = append(tagPairs, fmt.Sprintf("%s:%s", userTag.Key, userTag.Value))
		}
		tagPairs = append(tagPairs, fmt.Sprintf("kubernetes.io/cluster/%s:owned", infra.Status.InfrastructureName))

		// Join the tag pairs with a space separator
		tags := strings.Join(tagPairs, " ")
		tagsArgument := fmt.Sprintf("--tags=%s", tags)

		for i := range deployment.Spec.Template.Spec.Containers {
			container := &deployment.Spec.Template.Spec.Containers[i]
			if container.Name != "csi-driver" {
				continue
			}

			// Remove any existing --tags argument
			filteredArgs := make([]string, 0, len(container.Args))
			for _, arg := range container.Args {
				if !strings.HasPrefix(arg, "--tags=") {
					filteredArgs = append(filteredArgs, arg)
				}
			}
			container.Args = append(filteredArgs, tagsArgument)
		}
		return nil
	}
	informers := []factory.Informer{
		c.GetInfraInformer().Informer(),
	}
	return hook, informers
}
