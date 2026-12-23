package volumecreate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/smithy-go"
	configclient "github.com/openshift/client-go/config/clientset/versioned"
	"github.com/openshift/csi-operator/assets"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	kubeclient "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
)

const (
	awsCredentialsNamespace = "kube-system"
	awsCredentialsName      = "aws-creds"
	operatorName            = "volume-create"
	operatorNamespace       = "openshift-cluster-csi-drivers"
	storageClassLocation    = "STORAGECLASS_LOCATION"
	manifestLocation        = "MANIFEST_LOCATION"
	efsCSIDriverName        = "efs.csi.aws.com"
	nfsPort                 = 2049
	// ~10 minutes in total, longest gap 1m51s
	backoffWaitInitialDelay  = 5 * time.Second
	backoffWaitBackoffFactor = 1.2
	backoffWaitSteps         = 19
)

// networkInfo describes the AWS network that the cluster's nodes run in.
type networkInfo struct {
	// vpcID is the VPC shared by all cluster nodes.
	vpcID string
	// cidrBlock is the VPC's primary IPv4 CIDR block, used to scope NFS
	// ingress rules of the volumes' security groups.
	cidrBlock string
	// subnetIDs are the sorted, distinct subnets of the cluster's nodes,
	// restricted to singleZone when one was requested.
	subnetIDs []string
	// reservations describe every cluster node, unfiltered by zone, so that
	// callers can collect the IAM instance profiles of all nodes.
	reservations []ec2types.Reservation
}

type genericCreator struct {
	kube      *kubeclient.Clientset
	awsConfig aws.Config
	ec2       *ec2.Client
	iam       *iam.Client
	infraName string
	region    string
}

// Stage selects which part of a volume's creation runs.
type Stage string

const (
	// StageAll provisions the AWS infrastructure and integrates it with the
	// cluster.
	StageAll Stage = "all"
	// StageProvision provisions only the AWS infrastructure.
	StageProvision Stage = "provision"
	// StageIntegrate performs only the cluster integration.
	StageIntegrate Stage = "integrate"
)

// Set validates and stores the stage flag; the empty value selects the
// StageAll default.
func (s *Stage) Set(value string) error {
	switch Stage(value) {
	case "", StageAll, StageProvision, StageIntegrate:
		*s = Stage(value)
		return nil
	}
	return fmt.Errorf("invalid stage %q: use %q, %q or %q", value, StageAll, StageProvision, StageIntegrate)
}

// String returns the stage, reporting the default for the empty value.
func (s Stage) String() string {
	if s == "" {
		return string(StageAll)
	}
	return string(s)
}

// Type names the stage flag's value type.
func (Stage) Type() string { return "stage" }

// Options configures a Creator.
type Options struct {
	// LocalCredentials reads AWS credentials from the local environment
	// instead of the cluster's aws-creds secret.
	LocalCredentials bool
	// VolumeName is a short label selecting the volume to manage;
	// per-volume resource names are derived from the cluster's
	// infrastructure name plus the label, not taken verbatim. The empty
	// label addresses the cluster's default volume, which keeps the
	// historical unsuffixed resource names (see the package documentation
	// for the volume and resource-sharing model).
	VolumeName string
	// SkipPermissions leaves the permission grants and revocations of the
	// node instance roles and the CSI driver identities to whatever manages
	// them out of band, for example ccoctl on STS clusters whose driver
	// roles already carry the required permissions as inline policies. The
	// S3 Files helper role and its bucket policy are not affected: they are
	// still created and deleted by the tool.
	SkipPermissions bool
	// Stage selects how much of a volume's creation the S3 Files creator
	// runs: provisioning only (StageProvision), cluster integration only
	// (StageIntegrate), or both (StageAll, the default).
	Stage Stage
}

// Creator manages the AWS test infrastructure and Kubernetes test artifacts
// of one CSI driver.
//
// Init is called once before any other method, with the options above.
type Creator interface {
	Init(ctx context.Context, kubeConfig *rest.Config, opts Options) error
	Create(ctx context.Context, singleZone string) error
	Delete(ctx context.Context, force bool) error
	List(ctx context.Context) error
	Status(ctx context.Context) error
}

// newGenericCreator collects the cluster information and AWS clients shared by
// the service-specific creators. Network discovery is deferred until needed.
func newGenericCreator(ctx context.Context, kubeConfig *rest.Config, localCredentials bool) (*genericCreator, error) {
	kubeConfig = rest.AddUserAgent(kubeConfig, operatorName)
	kube, err := kubeclient.NewForConfig(kubeConfig)
	if err != nil {
		return nil, fmt.Errorf("create Kubernetes client: %w", err)
	}
	configClient, err := configclient.NewForConfig(kubeConfig)
	if err != nil {
		return nil, fmt.Errorf("create infrastructure client: %w", err)
	}
	infra, err := configClient.ConfigV1().Infrastructures().Get(ctx, "cluster", metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get cluster infrastructure: %w", err)
	}
	if infra.Status.PlatformStatus == nil || infra.Status.PlatformStatus.AWS == nil {
		return nil, fmt.Errorf("cluster is not running on AWS")
	}
	awsConfig, err := loadAWSConfig(ctx, kube, infra.Status.PlatformStatus.AWS.Region, localCredentials)
	if err != nil {
		return nil, err
	}

	infraName := strings.ToLower(infra.Status.InfrastructureName)
	return &genericCreator{
		kube: kube, awsConfig: awsConfig, ec2: ec2.NewFromConfig(awsConfig), iam: iam.NewFromConfig(awsConfig),
		infraName: infraName, region: infra.Status.PlatformStatus.AWS.Region,
	}, nil
}

// listNodes returns the Kubernetes nodes of the cluster.
func (c *genericCreator) listNodes(ctx context.Context) (*corev1.NodeList, error) {
	nodes, err := c.kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list cluster nodes: %w", err)
	}
	return nodes, nil
}

// identityForSecret resolves the IAM principal behind a CSI driver credential
// secret of the operator namespace. Mint-mode secrets carry an access key
// owned by an IAM user; STS secrets carry a credentials file whose role_arn
// names an IAM role.
func (c *genericCreator) identityForSecret(ctx context.Context, name string) (iamIdentity, error) {
	secret, err := c.kube.CoreV1().Secrets(operatorNamespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return iamIdentity{}, fmt.Errorf("get %s: %w", name, err)
	}
	if key, ok := secret.Data["aws_access_key_id"]; ok {
		// GetAccessKeyLastUsed returns the owning user directly. Scanning every
		// IAM user and access key is prohibitively slow in shared CI accounts.
		result, err := c.iam.GetAccessKeyLastUsed(ctx, &iam.GetAccessKeyLastUsedInput{AccessKeyId: aws.String(string(key))})
		if err != nil {
			return iamIdentity{}, fmt.Errorf("get IAM user for access key in secret %s: %w", name, err)
		}
		if result.UserName == nil {
			return iamIdentity{}, fmt.Errorf("no IAM user owns the access key from secret %s", name)
		}
		return iamIdentity{name: aws.ToString(result.UserName)}, nil
	}
	credentials, ok := secret.Data["credentials"]
	if !ok {
		return iamIdentity{}, fmt.Errorf("secret %s has neither aws_access_key_id nor credentials", name)
	}
	arn, err := roleARNFromCredentials(string(credentials))
	if err != nil {
		return iamIdentity{}, fmt.Errorf("secret %s: %w", name, err)
	}
	return iamIdentity{role: true, name: arnResourceName(arn)}, nil
}

// roleARNFromCredentials extracts the role_arn from the credentials file of a
// CCO-generated STS secret.
func roleARNFromCredentials(credentials string) (string, error) {
	for _, line := range strings.Split(credentials, "\n") {
		if key, value, found := strings.Cut(line, "="); found && strings.TrimSpace(key) == "role_arn" {
			return strings.TrimSpace(value), nil
		}
	}
	return "", fmt.Errorf("credentials have no role_arn")
}

// iamIdentity is an IAM principal that receives the S3 Files permissions: an
// IAM user on mint-mode clusters or an IAM role on STS clusters.
type iamIdentity struct {
	role bool
	name string
}

// String describes the identity for log and error messages.
func (id iamIdentity) String() string {
	if id.role {
		return fmt.Sprintf("role %q", id.name)
	}
	return fmt.Sprintf("user %q", id.name)
}

// attachPolicy attaches the managed policy to the identity.
func (id iamIdentity) attachPolicy(ctx context.Context, client *iam.Client, policyARN string) error {
	if id.role {
		_, err := client.AttachRolePolicy(ctx, &iam.AttachRolePolicyInput{RoleName: aws.String(id.name), PolicyArn: aws.String(policyARN)})
		return err
	}
	_, err := client.AttachUserPolicy(ctx, &iam.AttachUserPolicyInput{UserName: aws.String(id.name), PolicyArn: aws.String(policyARN)})
	return err
}

// attachedPolicies returns the ARNs of the managed policies attached to the
// identity.
func (id iamIdentity) attachedPolicies(ctx context.Context, client *iam.Client) (sets.Set[string], error) {
	attached := sets.New[string]()
	if id.role {
		paginator := iam.NewListAttachedRolePoliciesPaginator(client, &iam.ListAttachedRolePoliciesInput{RoleName: aws.String(id.name)})
		for paginator.HasMorePages() {
			result, err := paginator.NextPage(ctx)
			if err != nil {
				return nil, err
			}
			for _, policy := range result.AttachedPolicies {
				attached.Insert(aws.ToString(policy.PolicyArn))
			}
		}
		return attached, nil
	}
	paginator := iam.NewListAttachedUserPoliciesPaginator(client, &iam.ListAttachedUserPoliciesInput{UserName: aws.String(id.name)})
	for paginator.HasMorePages() {
		result, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, policy := range result.AttachedPolicies {
			attached.Insert(aws.ToString(policy.PolicyArn))
		}
	}
	return attached, nil
}

// inlinePolicy returns the identity's inline policy document, or the empty
// string when the identity has no policy of that name.
func (id iamIdentity) inlinePolicy(ctx context.Context, client *iam.Client, policyName string) (string, error) {
	var document *string
	if id.role {
		result, err := client.GetRolePolicy(ctx, &iam.GetRolePolicyInput{RoleName: aws.String(id.name), PolicyName: aws.String(policyName)})
		if err != nil {
			if isNotFound(err) {
				return "", nil
			}
			return "", err
		}
		document = result.PolicyDocument
	} else {
		result, err := client.GetUserPolicy(ctx, &iam.GetUserPolicyInput{UserName: aws.String(id.name), PolicyName: aws.String(policyName)})
		if err != nil {
			if isNotFound(err) {
				return "", nil
			}
			return "", err
		}
		document = result.PolicyDocument
	}
	decoded, err := url.QueryUnescape(aws.ToString(document))
	if err != nil {
		return "", err
	}
	return decoded, nil
}

// putInlinePolicy puts the inline policy on the identity.
func (id iamIdentity) putInlinePolicy(ctx context.Context, client *iam.Client, policyName, document string) error {
	if id.role {
		_, err := client.PutRolePolicy(ctx, &iam.PutRolePolicyInput{RoleName: aws.String(id.name), PolicyName: aws.String(policyName), PolicyDocument: aws.String(document)})
		return err
	}
	_, err := client.PutUserPolicy(ctx, &iam.PutUserPolicyInput{UserName: aws.String(id.name), PolicyName: aws.String(policyName), PolicyDocument: aws.String(document)})
	return err
}

// detachPolicy detaches the managed policy from the identity, tolerating a
// policy that was never attached.
func (id iamIdentity) detachPolicy(ctx context.Context, client *iam.Client, policyARN string) error {
	if id.role {
		_, err := client.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{RoleName: aws.String(id.name), PolicyArn: aws.String(policyARN)})
		return skipNotFound(err)
	}
	_, err := client.DetachUserPolicy(ctx, &iam.DetachUserPolicyInput{UserName: aws.String(id.name), PolicyArn: aws.String(policyARN)})
	return skipNotFound(err)
}

// deleteInlinePolicy removes the inline policy from the identity, tolerating
// a policy that was never put.
func (id iamIdentity) deleteInlinePolicy(ctx context.Context, client *iam.Client, policyName string) error {
	if id.role {
		_, err := client.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{RoleName: aws.String(id.name), PolicyName: aws.String(policyName)})
		return skipNotFound(err)
	}
	_, err := client.DeleteUserPolicy(ctx, &iam.DeleteUserPolicyInput{UserName: aws.String(id.name), PolicyName: aws.String(policyName)})
	return skipNotFound(err)
}

// skipNotFound clears absence errors so an idempotent deletion can return
// its result directly; in conditions write err != nil && !isNotFound(err).
func skipNotFound(err error) error {
	if isNotFound(err) {
		return nil
	}
	return err
}

// volumeMatcher decides whether a PersistentVolume is backed by one of the
// given file systems. Each driver provides its own matcher because volume
// handle formats differ between services.
type volumeMatcher func(pv *corev1.PersistentVolume, fsIDs sets.Set[string]) bool

// checkWorkloads returns sorted references to the PVs and PVCs that use the
// given file systems or storage class.
func checkWorkloads(pvs []corev1.PersistentVolume, pvcs []corev1.PersistentVolumeClaim, fsIDs []string, storageClassName string, usesFileSystem volumeMatcher) []string {
	fsIDSet := sets.New(fsIDs...)
	var workloads []string
	for _, pv := range pvs {
		if usesFileSystem(&pv, fsIDSet) {
			workloads = append(workloads, "PersistentVolume/"+pv.Name)
		}
	}
	for _, pvc := range pvcs {
		if pvc.Spec.StorageClassName != nil && *pvc.Spec.StorageClassName == storageClassName {
			workloads = append(workloads, "PersistentVolumeClaim/"+pvc.Namespace+"/"+pvc.Name)
		}
	}
	slices.Sort(workloads)
	return workloads
}

// listVolumeWorkloads returns the cluster's workloads that use the given file
// systems or storage class.
func (c *genericCreator) listVolumeWorkloads(ctx context.Context, fsIDs []string, storageClassName string, usesFileSystem volumeMatcher) ([]string, error) {
	pvs, err := c.kube.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list persistent volumes: %w", err)
	}
	pvcs, err := c.kube.CoreV1().PersistentVolumeClaims("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list persistent volume claims: %w", err)
	}
	return checkWorkloads(pvs.Items, pvcs.Items, fsIDs, storageClassName, usesFileSystem), nil
}

// ensureNoWorkloads refuses cleanup of the service's volumes while
// Kubernetes workloads still use them.
func (c *genericCreator) ensureNoWorkloads(ctx context.Context, service string, fsIDs []string, storageClassName string, usesFileSystem volumeMatcher) error {
	workloads, err := c.listVolumeWorkloads(ctx, fsIDs, storageClassName, usesFileSystem)
	if err != nil {
		return err
	}
	if len(workloads) == 0 {
		return nil
	}
	return fmt.Errorf("%s: refusing cleanup while workloads exist: %s; delete them first or pass --force", service, strings.Join(workloads, ", "))
}

// statusWorkloads reports the workloads that would prevent cleanup of the
// service's volumes.
func (c *genericCreator) statusWorkloads(ctx context.Context, service string, fsIDs []string, storageClassName string, usesFileSystem volumeMatcher) error {
	workloads, err := c.listVolumeWorkloads(ctx, fsIDs, storageClassName, usesFileSystem)
	if err != nil {
		return err
	}
	if len(workloads) == 0 {
		klog.Infof("%s: Kubernetes PV/PVC workloads: absent", service)
		return nil
	}
	for _, workload := range workloads {
		klog.Infof("%s: Kubernetes workload: %s", service, workload)
	}
	return nil
}

// loadAWSConfig uses the cluster's CI credentials unless local credentials were requested.
func loadAWSConfig(ctx context.Context, kube *kubeclient.Clientset, region string, localCredentials bool) (aws.Config, error) {
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	if err != nil {
		return aws.Config{}, fmt.Errorf("load AWS configuration: %w", err)
	}
	if !localCredentials {
		secret, err := kube.CoreV1().Secrets(awsCredentialsNamespace).Get(ctx, awsCredentialsName, metav1.GetOptions{})
		if err != nil {
			return aws.Config{}, fmt.Errorf("get cluster AWS credentials: %w", err)
		}
		id, ok := secret.Data["aws_access_key_id"]
		if !ok {
			return aws.Config{}, fmt.Errorf("cluster AWS credential does not contain aws_access_key_id")
		}
		key, ok := secret.Data["aws_secret_access_key"]
		if !ok {
			return aws.Config{}, fmt.Errorf("cluster AWS credential does not contain aws_secret_access_key")
		}
		cfg.Credentials = aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(string(id), string(key), ""))
	}
	if _, err := cfg.Credentials.Retrieve(ctx); err != nil {
		return aws.Config{}, fmt.Errorf("retrieve AWS credentials: %w", err)
	}
	return cfg, nil
}

// discoverNetwork describes the AWS network that the given cluster nodes run
// in. Each node's provider ID is resolved to an EC2 instance, and the VPC and
// its primary CIDR block are read from the first instance; all nodes are
// therefore expected to run in the same VPC.
//
// subnetIDs contains the sorted, distinct subnets of the nodes. When
// singleZone is not empty, only subnets of instances in that availability
// zone are included, so that zone-restricted volumes get mount targets only
// where their workloads can run. reservations describes every node
// regardless of zone, so that callers can collect the IAM instance profiles
// of all nodes.
//
// discoverNetwork fails when the cluster has no nodes, when a node has no AWS
// provider ID, when no instances are found for the nodes, when no subnet
// matches singleZone, or when the VPC of the nodes cannot be described.
func discoverNetwork(ctx context.Context, client *ec2.Client, nodes *corev1.NodeList, singleZone string) (*networkInfo, error) {
	if len(nodes.Items) == 0 {
		// An empty instance-ID list makes DescribeInstances describe every
		// instance in scope, which would treat unrelated instances as nodes.
		return nil, fmt.Errorf("cluster has no nodes")
	}
	instances := make([]string, 0, len(nodes.Items))
	for _, node := range nodes.Items {
		parts := strings.Split(node.Spec.ProviderID, "/")
		if len(parts) == 0 || parts[len(parts)-1] == "" {
			return nil, fmt.Errorf("node %q has no AWS provider ID", node.Name)
		}
		instances = append(instances, parts[len(parts)-1])
	}
	request := &ec2.DescribeInstancesInput{InstanceIds: instances}
	var reservations []ec2types.Reservation
	paginator := ec2.NewDescribeInstancesPaginator(client, request)
	for paginator.HasMorePages() {
		result, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("describe node instances: %w", err)
		}
		reservations = append(reservations, result.Reservations...)
	}
	if len(reservations) == 0 || len(reservations[0].Instances) == 0 {
		return nil, fmt.Errorf("no instances found for cluster nodes")
	}
	first := reservations[0].Instances[0]
	subnetSet := sets.New[string]()
	for _, reservation := range reservations {
		for _, instance := range reservation.Instances {
			if singleZone == "" || aws.ToString(instance.Placement.AvailabilityZone) == singleZone {
				subnetSet.Insert(aws.ToString(instance.SubnetId))
			}
		}
	}
	if subnetSet.Len() == 0 {
		return nil, fmt.Errorf("no node subnets found in requested zone %q", singleZone)
	}
	vpcs, err := client.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{VpcIds: []string{aws.ToString(first.VpcId)}})
	if err != nil {
		return nil, fmt.Errorf("describe VPC %s: %w", aws.ToString(first.VpcId), err)
	}
	if len(vpcs.Vpcs) != 1 {
		return nil, fmt.Errorf("VPC %s not found", aws.ToString(first.VpcId))
	}
	return &networkInfo{vpcID: aws.ToString(first.VpcId), cidrBlock: aws.ToString(vpcs.Vpcs[0].CidrBlock), subnetIDs: sets.List(subnetSet), reservations: reservations}, nil
}

// arnResourceName returns the resource name after the final slash in an ARN.
func arnResourceName(arn string) string { return arn[strings.LastIndex(arn, "/")+1:] }

// instanceProfileNames returns the sorted, distinct instance profile names of
// the given instances. Every instance must have an instance profile so that
// its role can be granted mount permissions.
func instanceProfileNames(reservations []ec2types.Reservation) ([]string, error) {
	profiles := sets.New[string]()
	for _, reservation := range reservations {
		for _, instance := range reservation.Instances {
			if instance.IamInstanceProfile == nil {
				return nil, fmt.Errorf("instance %s has no IAM instance profile", aws.ToString(instance.InstanceId))
			}
			profiles.Insert(arnResourceName(aws.ToString(instance.IamInstanceProfile.Arn)))
		}
	}
	return sets.List(profiles), nil
}

// clusterTag returns the ownership tag key for cluster-created resources.
func clusterTag(infraName string) string {
	return fmt.Sprintf(clusterTagFormat, infraName)
}

// volumeSuffix returns the resource-name suffix of a named test volume. The
// default (unnamed) volume keeps the historical unsuffixed names.
func volumeSuffix(volumeName string) string {
	if volumeName == "" {
		return ""
	}
	return "-" + volumeName
}

// volumeLabel returns the volume name for logging; the unnamed default
// volume is reported as "default".
func volumeLabel(volumeName string) string {
	if volumeName == "" {
		return "default"
	}
	return volumeName
}

var volumeNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,18}[a-z0-9])?$`)

// ValidateVolumeName rejects names that cannot suffix the AWS and Kubernetes
// resource names derived from them. The empty name selects the default volume.
func ValidateVolumeName(name string) error {
	if name == "" {
		return nil
	}
	if !volumeNamePattern.MatchString(name) {
		return fmt.Errorf("invalid volume name %q: use 1-20 lowercase letters, digits or hyphens, starting and ending with a letter or digit", name)
	}
	return nil
}

// createTaggedSecurityGroup creates an owned security group. Callers retain
// service-specific reuse and ingress behavior.
func createTaggedSecurityGroup(ctx context.Context, client *ec2.Client, name, description, vpcID, ownerTag string) (string, error) {
	result, err := client.CreateSecurityGroup(ctx, &ec2.CreateSecurityGroupInput{
		GroupName: aws.String(name), Description: aws.String(description), VpcId: aws.String(vpcID),
		TagSpecifications: []ec2types.TagSpecification{{ResourceType: ec2types.ResourceTypeSecurityGroup, Tags: []ec2types.Tag{
			{Key: aws.String("Name"), Value: aws.String(name)},
			{Key: aws.String(ownerTag), Value: aws.String("owned")},
		}}},
	})
	if err != nil {
		return "", err
	}
	return aws.ToString(result.GroupId), nil
}

// hasEC2Tag reports whether an EC2 tag list contains the exact key and value.
func hasEC2Tag(tags []ec2types.Tag, key, value string) bool {
	for _, tag := range tags {
		if aws.ToString(tag.Key) == key && aws.ToString(tag.Value) == value {
			return true
		}
	}
	return false
}

// describeOwnedSecurityGroups returns the security groups with the given name
// and ownership tag.
func describeOwnedSecurityGroups(ctx context.Context, client *ec2.Client, name, ownerTag string) ([]ec2types.SecurityGroup, error) {
	result, err := client.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{Filters: []ec2types.Filter{
		{Name: aws.String("group-name"), Values: []string{name}},
		{Name: aws.String("tag:" + ownerTag), Values: []string{"owned"}},
	}})
	if err != nil {
		return nil, err
	}
	return result.SecurityGroups, nil
}

// deleteOwnedSecurityGroups deletes every security group with the given name
// and ownership tag, tolerating groups that are already gone. Groups without
// the ownership tag are never touched.
func deleteOwnedSecurityGroups(ctx context.Context, client *ec2.Client, name, ownerTag string) error {
	groups, err := describeOwnedSecurityGroups(ctx, client, name, ownerTag)
	if err != nil {
		return err
	}
	for _, group := range groups {
		if _, err := client.DeleteSecurityGroup(ctx, &ec2.DeleteSecurityGroupInput{GroupId: group.GroupId}); err != nil && !isNotFound(err) {
			return err
		}
	}
	return nil
}

// ensureNFSSecurityGroup returns the ID of the tagged security group with the
// given name, creating it if absent, and authorizes NFS ingress from cidr.
// Both steps tolerate resources left behind by an interrupted run. An
// unowned group of the same name is never reused.
func ensureNFSSecurityGroup(ctx context.Context, client *ec2.Client, name, description, vpcID, cidr, ownerTag string) (string, error) {
	groups, err := client.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{Filters: []ec2types.Filter{
		{Name: aws.String("group-name"), Values: []string{name}},
		{Name: aws.String("vpc-id"), Values: []string{vpcID}},
	}})
	if err != nil {
		return "", err
	}
	var groupID string
	switch {
	case len(groups.SecurityGroups) == 0:
		if groupID, err = createTaggedSecurityGroup(ctx, client, name, description, vpcID, ownerTag); err != nil {
			return "", err
		}
	case hasEC2Tag(groups.SecurityGroups[0].Tags, ownerTag, "owned"):
		groupID = aws.ToString(groups.SecurityGroups[0].GroupId)
	default:
		return "", fmt.Errorf("security group %q in VPC %s is not owned by this cluster; refusing to reuse it", name, vpcID)
	}
	_, err = client.AuthorizeSecurityGroupIngress(ctx, &ec2.AuthorizeSecurityGroupIngressInput{
		GroupId:       aws.String(groupID),
		IpPermissions: []ec2types.IpPermission{{IpProtocol: aws.String("tcp"), FromPort: aws.Int32(nfsPort), ToPort: aws.Int32(nfsPort), IpRanges: []ec2types.IpRange{{CidrIp: aws.String(cidr)}}}},
	})
	var apiErr smithy.APIError
	if err != nil && !(errors.As(err, &apiErr) && apiErr.ErrorCode() == "InvalidPermission.Duplicate") {
		return "", err
	}
	return groupID, nil
}

// writeAsset substitutes template values and writes to the configured path, or logs the result.
func writeAsset(asset, location string, replacements map[string]string) error {
	contents, err := assets.ReadFile(asset)
	if err != nil {
		return err
	}
	value := string(contents)
	for from, to := range replacements {
		value = strings.ReplaceAll(value, from, to)
	}
	if path := os.Getenv(location); path != "" {
		return os.WriteFile(path, []byte(value), 0640)
	}
	klog.Infof("No %s specified, generated:\n%s", location, value)
	return nil
}

// boundedName truncates an AWS resource name to the specified length limit.
func boundedName(name string, limit int) string {
	return name[:min(len(name), limit)]
}

func defaultBackoff() wait.Backoff {
	return wait.Backoff{Duration: backoffWaitInitialDelay, Factor: backoffWaitBackoffFactor, Steps: backoffWaitSteps}
}

// pollUntil runs check with the default backoff until it returns true,
// stopping on failure or cancellation, and names what was awaited when the
// timeout expires.
func pollUntil(ctx context.Context, what string, check func(ctx context.Context) (bool, error)) error {
	err := wait.ExponentialBackoffWithContext(ctx, defaultBackoff(), check)
	if errors.Is(err, wait.ErrWaitTimeout) {
		return fmt.Errorf("timed out %s", what)
	}
	return err
}

// isIAMPropagationError retries only explicit role visibility or propagation failures.
// Generic authorization, trust policy and validation failures may be permanent.
func isIAMPropagationError(err error) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) || (apiErr.ErrorCode() != "ValidationException" && apiErr.ErrorCode() != "ResourceNotFoundException") {
		return false
	}
	message := strings.ToLower(apiErr.ErrorMessage())
	return strings.Contains(message, "role") && (strings.Contains(message, "propagat") || strings.Contains(message, "not yet") || strings.Contains(message, "role does not exist") || strings.Contains(message, "role not found"))
}

// isNotFound recognizes the AWS absence errors used by the helper's services.
func isNotFound(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && (apiErr.ErrorCode() == "NoSuchBucket" || apiErr.ErrorCode() == "NoSuchEntity" || apiErr.ErrorCode() == "NotFound" || apiErr.ErrorCode() == "ResourceNotFoundException" || apiErr.ErrorCode() == "InvalidGroup.NotFound" || apiErr.ErrorCode() == "FileSystemNotFound" || apiErr.ErrorCode() == "AccessPointNotFound" || apiErr.ErrorCode() == "MountTargetNotFound")
}

// volumeNameOf extracts the volume label from a resource name of the form
// prefix or prefix-<volume>. It reports false for names of another prefix.
func volumeNameOf(name, prefix string) (string, bool) {
	if name == prefix {
		return "", true
	}
	if volume, found := strings.CutPrefix(name, prefix+"-"); found {
		return volume, true
	}
	return "", false
}

// volumeEntry is one file system of a volume, as reported by List.
type volumeEntry struct {
	label string
	id    string
	state string
}

// logVolumeEntries logs volume file systems sorted by volume label and
// file-system ID, and reports the absence of volumes otherwise.
func logVolumeEntries(logf func(string, ...any), entries []volumeEntry) {
	slices.SortFunc(entries, func(a, b volumeEntry) int {
		return cmp.Or(strings.Compare(a.label, b.label), strings.Compare(a.id, b.id))
	})
	if len(entries) == 0 {
		logf("no volumes found")
		return
	}
	for _, entry := range entries {
		logf("volume %q file system %q: status=%s", volumeLabel(entry.label), entry.id, entry.state)
	}
}
