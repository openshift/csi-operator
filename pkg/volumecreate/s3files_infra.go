package volumecreate

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/s3files"
	s3filestypes "github.com/aws/aws-sdk-go-v2/service/s3files/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
)

const (
	directReadPolicySuffix  = "-s3files-direct-read"
	serviceBucketPolicyName = "S3FilesBucketAccess"
)

var managedPolicies = map[string][]string{
	// mount.s3files must read /var/run/aws/auth/credentials so pod mounts and
	// controller cleanup mounts use the respective CSI identity, not the EC2
	// instance role. Client permissions therefore belong on the CSI users only.
	// Retain the other instance-role permissions until separately validated;
	// this change only removes the client-policy attachment tested on-cluster.
	"instance": {
		"arn:aws:iam::aws:policy/service-role/AmazonS3FilesCSIDriverPolicy",
	},
	"controller": {
		"arn:aws:iam::aws:policy/AmazonS3FilesClientFullAccess",
		"arn:aws:iam::aws:policy/service-role/AmazonS3FilesCSIDriverPolicy",
		"arn:aws:iam::aws:policy/AmazonS3FilesFullAccess",
	},
	"node": {
		"arn:aws:iam::aws:policy/AmazonS3FilesClientFullAccess",
		"arn:aws:iam::aws:policy/service-role/AmazonS3FilesCSIDriverPolicy",
	},
}

// s3FilesInfra manages the AWS resources shared by every S3 Files volume of
// the cluster: the bucket backing all file systems, the helper IAM role that
// the S3 Files service assumes to access the bucket, and the policies granted
// to node roles and driver users. Volumes are built on top of this layer and
// reference-count it; the shared layer is removed only after the cluster's
// last volume is deleted. Each CLI invocation constructs its own handle; the
// authoritative shared state lives in AWS, kept consistent by idempotent
// operations and ownership tags.
type s3FilesInfra struct {
	*genericCreator
	s3      *s3.Client
	s3files *s3files.Client
	sts     *sts.Client
	// skipPermissions leaves all IAM permission changes to out-of-band
	// management, for example ccoctl on STS clusters.
	skipPermissions bool
}

// logf logs with a prefix identifying the service.
func (i *s3FilesInfra) logf(format string, args ...any) {
	klog.InfofDepth(1, "S3 Files: "+format, args...)
}

// ensure makes the shared bucket and the helper IAM role exist, returning the
// role ARN for file-system creation. The S3 Files service must be able to
// assume the role before any volume's file system can be created.
func (i *s3FilesInfra) ensure(ctx context.Context) (string, error) {
	account, err := i.getAccountID(ctx)
	if err != nil {
		return "", err
	}
	i.logf("creating bucket %q", i.bucketName())
	if err := i.createBucket(ctx); err != nil {
		return "", err
	}
	i.logf("creating helper IAM role %q", i.roleName())
	return i.createRole(ctx, account)
}

// destroy removes the shared permissions, helper role and bucket. The caller
// must ensure that no volume's file system remains, because the bucket backs
// every volume.
func (i *s3FilesInfra) destroy(ctx context.Context) error {
	i.logf("revoking permissions")
	if err := i.revokePermissions(ctx); err != nil {
		return err
	}
	i.logf("deleting helper IAM role %q", i.roleName())
	if err := i.deleteRole(ctx); err != nil {
		return err
	}
	i.logf("deleting bucket %q", i.bucketName())
	return i.deleteBucket(ctx)
}

// status reports the shared bucket and helper role.
func (i *s3FilesInfra) status(ctx context.Context) error {
	if err := i.statusBucket(ctx); err != nil {
		return err
	}
	return i.statusRole(ctx)
}

// bucketName returns the name of the bucket that backs every volume's file
// system; it is shared by all volumes of the cluster.
func (i *s3FilesInfra) bucketName() string {
	return boundedName(i.infraName+"-s3files", 63)
}

// roleName returns the name of the helper IAM role, shared by every volume,
// that the S3 Files service assumes to access the shared bucket.
func (i *s3FilesInfra) roleName() string {
	return boundedName(i.infraName+"-s3files-role", 64)
}

// directReadPolicyName returns the name of the inline policy, shared by every
// volume, that grants direct S3 reads of the shared bucket.
func (i *s3FilesInfra) directReadPolicyName() string {
	return boundedName(i.infraName+directReadPolicySuffix, 128)
}

// getAccountID returns the account of the configured AWS credentials.
func (i *s3FilesInfra) getAccountID(ctx context.Context) (string, error) {
	result, err := i.sts.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return "", fmt.Errorf("get AWS caller identity: %w", err)
	}
	return aws.ToString(result.Account), nil
}

// listInstanceRoles returns the sorted, distinct IAM roles of the given
// instances. Control-plane and worker nodes use different instance profiles,
// and both must be granted S3 Files mount permissions.
func (i *s3FilesInfra) listInstanceRoles(ctx context.Context, reservations []ec2types.Reservation) ([]string, error) {
	profileNames, err := instanceProfileNames(reservations)
	if err != nil {
		return nil, err
	}
	roleSet := sets.New[string]()
	for _, profileName := range profileNames {
		profile, err := i.iam.GetInstanceProfile(ctx, &iam.GetInstanceProfileInput{InstanceProfileName: aws.String(profileName)})
		if err != nil {
			return nil, fmt.Errorf("get instance profile %s: %w", profileName, err)
		}
		if len(profile.InstanceProfile.Roles) != 1 {
			return nil, fmt.Errorf("instance profile %s has no role", profileName)
		}
		roleSet.Insert(aws.ToString(profile.InstanceProfile.Roles[0].RoleName))
	}
	return sets.List(roleSet), nil
}

// ownedFileSystem is an owned file system of the shared bucket together with
// its Name tag, which encodes the volume label.
type ownedFileSystem struct {
	description s3filestypes.ListFileSystemsDescription
	name        string
}

// listOwnedFileSystems lists the file systems in the shared bucket carrying
// this cluster's ownership tag, optionally only those with the given Name
// tag. An empty name matches every volume's file systems.
func (i *s3FilesInfra) listOwnedFileSystems(ctx context.Context, name string) ([]ownedFileSystem, error) {
	var fileSystems []ownedFileSystem
	paginator := s3files.NewListFileSystemsPaginator(i.s3files, &s3files.ListFileSystemsInput{Bucket: aws.String(bucketARN(i.bucketName()))})
	for paginator.HasMorePages() {
		result, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list S3 Files file systems: %w", err)
		}
		for _, fs := range result.FileSystems {
			// Deleted file systems can still be listed for a while; they are
			// gone as far as ownership and cleanup decisions are concerned.
			if fs.Status == s3filestypes.LifeCycleStateDeleted {
				continue
			}
			fsName, owned, err := i.ownedFileSystemName(ctx, aws.ToString(fs.FileSystemArn), name)
			if err != nil {
				return nil, err
			}
			if owned {
				fileSystems = append(fileSystems, ownedFileSystem{description: fs, name: fsName})
			}
		}
	}
	return fileSystems, nil
}

// bucketInUse reports whether any file system still uses the shared bucket,
// regardless of who created it. File systems that are already deleted do not
// count. Unlike the ownership-filtered listing, this decides whether the
// bucket may be emptied, so it must not overlook file systems the tool did
// not create.
func (i *s3FilesInfra) bucketInUse(ctx context.Context) (bool, error) {
	paginator := s3files.NewListFileSystemsPaginator(i.s3files, &s3files.ListFileSystemsInput{Bucket: aws.String(bucketARN(i.bucketName()))})
	for paginator.HasMorePages() {
		result, err := paginator.NextPage(ctx)
		if err != nil {
			return false, fmt.Errorf("list S3 Files file systems: %w", err)
		}
		for _, fs := range result.FileSystems {
			if fs.Status != s3filestypes.LifeCycleStateDeleted {
				return true, nil
			}
		}
	}
	return false, nil
}

// ownedFileSystemName checks all tag pages for this cluster's ownership tag
// and returns the file system's Name tag. An empty name matches any name.
func (i *s3FilesInfra) ownedFileSystemName(ctx context.Context, arn, name string) (string, bool, error) {
	var tags []s3filestypes.Tag
	paginator := s3files.NewListTagsForResourcePaginator(i.s3files, &s3files.ListTagsForResourceInput{ResourceId: aws.String(arn)})
	for paginator.HasMorePages() {
		result, err := paginator.NextPage(ctx)
		if err != nil {
			return "", false, fmt.Errorf("list tags for S3 Files file system %s: %w", arn, err)
		}
		tags = append(tags, result.Tags...)
	}
	if !hasTag(tags, fmt.Sprintf(clusterTagFormat, i.infraName), "owned") {
		return "", false, nil
	}
	fsName := tagValue(tags, "Name")
	if name != "" && fsName != name {
		return "", false, nil
	}
	return fsName, true, nil
}

// createBucket ensures the test bucket exists with versioning enabled.
func (i *s3FilesInfra) createBucket(ctx context.Context) error {
	// Versioning is a mandatory S3 Files prerequisite, including when a prior
	// interrupted run left the deterministic test bucket behind.
	if _, err := i.s3.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(i.bucketName())}); err != nil {
		input := &s3.CreateBucketInput{Bucket: aws.String(i.bucketName())}
		if i.region != "us-east-1" {
			input.CreateBucketConfiguration = &s3types.CreateBucketConfiguration{LocationConstraint: s3types.BucketLocationConstraint(i.region)}
		}
		if _, err := i.s3.CreateBucket(ctx, input); err != nil {
			return fmt.Errorf("create bucket %s: %w", i.bucketName(), err)
		}
		// Tag the bucket as owned, like the other resources the tool creates.
		// Tagging replaces the whole tag set, so it must not run on a reused
		// bucket that may carry someone else's tags.
		if _, err := i.s3.PutBucketTagging(ctx, &s3.PutBucketTaggingInput{Bucket: aws.String(i.bucketName()), Tagging: &s3types.Tagging{TagSet: []s3types.Tag{{Key: aws.String(fmt.Sprintf(clusterTagFormat, i.infraName)), Value: aws.String("owned")}}}}); err != nil {
			return fmt.Errorf("tag bucket %s: %w", i.bucketName(), err)
		}
	} else {
		i.logf("reusing existing bucket %q", i.bucketName())
	}
	_, err := i.s3.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(i.bucketName()), VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled}})
	return err
}

// createRole ensures the service role and its bucket policy exist, returning its ARN.
func (i *s3FilesInfra) createRole(ctx context.Context, account string) (string, error) {
	trust, err := json.Marshal(serviceTrustPolicy(account, i.region))
	if err != nil {
		return "", err
	}
	roleResult, err := i.iam.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(i.roleName())})
	var roleARN string
	if isNotFound(err) {
		createdRole, err := i.iam.CreateRole(ctx, &iam.CreateRoleInput{RoleName: aws.String(i.roleName()), AssumeRolePolicyDocument: aws.String(string(trust))})
		if err != nil {
			return "", fmt.Errorf("create role %s: %w", i.roleName(), err)
		}
		roleARN = aws.ToString(createdRole.Role.Arn)
	} else if err != nil {
		return "", fmt.Errorf("get role %s: %w", i.roleName(), err)
	} else {
		roleARN = aws.ToString(roleResult.Role.Arn)
	}
	policy, err := json.Marshal(serviceBucketPolicy(i.bucketName(), account, i.region))
	if err != nil {
		return "", err
	}
	if _, err := i.iam.PutRolePolicy(ctx, &iam.PutRolePolicyInput{RoleName: aws.String(i.roleName()), PolicyName: aws.String(serviceBucketPolicyName), PolicyDocument: aws.String(string(policy))}); err != nil {
		return "", err
	}
	return roleARN, nil
}

// grantPermissions grants the node instance roles and the CSI driver
// identities the required mount and bucket permissions. Driver identities
// are resolved from the EFS driver's credential secrets: IAM users on
// mint-mode clusters, IAM roles on STS clusters. The node secret is optional;
// STS clusters project it only when NODE_ROLEARN is configured, and its
// permissions are skipped when it is absent. Grants already in place are
// left untouched, so policies pre-granted out of band keep working on
// accounts whose credentials cannot attach policies.
func (i *s3FilesInfra) grantPermissions(ctx context.Context, instanceRoles []string) error {
	// The managed S3 Files policies authorize the mount protocol and CSI access
	// point operations. Direct S3 reads are a separate AWS requirement for
	// efficient large-object reads, so scope an inline policy to this test bucket.
	policy, err := json.Marshal(directReadPolicy(i.bucketName()))
	if err != nil {
		return err
	}
	identities, err := i.driverIdentities(ctx, true)
	if err != nil {
		return err
	}
	for _, role := range instanceRoles {
		if err := i.grantIdentity(ctx, iamIdentity{role: true, name: role}, managedPolicies["instance"], string(policy)); err != nil {
			return err
		}
	}
	for kind, identity := range identities {
		if err := i.grantIdentity(ctx, identity, managedPolicies[kind], string(policy)); err != nil {
			return err
		}
	}
	return nil
}

// grantIdentity attaches the managed policies and puts the inline direct-read
// policy on the identity, skipping every grant that is already in place.
func (i *s3FilesInfra) grantIdentity(ctx context.Context, identity iamIdentity, managed []string, inlineDocument string) error {
	attached, err := identity.attachedPolicies(ctx, i.iam)
	if err != nil {
		return fmt.Errorf("list attached policies of %s: %w", identity, err)
	}
	for _, arn := range managed {
		if attached.Has(arn) {
			continue
		}
		if err := identity.attachPolicy(ctx, i.iam, arn); err != nil {
			return fmt.Errorf("attach %s to %s failed (the configured AWS credentials may be denied iam:AttachRolePolicy; an account administrator can pre-grant the policy): %w", arn, identity, err)
		}
	}
	existing, err := identity.inlinePolicy(ctx, i.iam, i.directReadPolicyName())
	if err != nil {
		return fmt.Errorf("get policy %s of %s: %w", i.directReadPolicyName(), identity, err)
	}
	if samePolicyDocument(existing, inlineDocument) {
		return nil
	}
	if err := identity.putInlinePolicy(ctx, i.iam, i.directReadPolicyName(), inlineDocument); err != nil {
		return fmt.Errorf("put policy %s on %s: %w", i.directReadPolicyName(), identity, err)
	}
	return nil
}

// driverIdentities resolves the CSI driver identities that receive S3 Files
// permissions, keyed by their managedPolicies kind. The node identity is
// optional: STS clusters project its secret only when NODE_ROLEARN is
// configured. The controller identity is required when granting, but not
// when revoking: once the driver's secret is gone, there is nothing left to
// revoke through the tool, and teardown must still be able to finish.
func (i *s3FilesInfra) driverIdentities(ctx context.Context, requireController bool) (map[string]iamIdentity, error) {
	identities := map[string]iamIdentity{}
	if requireController {
		controller, err := i.identityForSecret(ctx, "aws-efs-cloud-credentials")
		if err != nil {
			return nil, err
		}
		identities["controller"] = controller
	} else {
		controller, found, err := i.optionalIdentity(ctx, "aws-efs-cloud-credentials")
		if err != nil {
			return nil, err
		}
		if found {
			identities["controller"] = controller
		}
	}
	node, found, err := i.optionalIdentity(ctx, "node-aws-efs-cloud-credentials")
	if err != nil {
		return nil, err
	}
	if found {
		identities["node"] = node
	}
	return identities, nil
}

// optionalIdentity resolves an identity from a credential secret, reporting
// an absent secret as found=false instead of an error.
func (i *s3FilesInfra) optionalIdentity(ctx context.Context, name string) (iamIdentity, bool, error) {
	identity, err := i.identityForSecret(ctx, name)
	if apierrors.IsNotFound(err) {
		i.logf("credential secret %q absent; skipping its permissions", name)
		return iamIdentity{}, false, nil
	}
	if err != nil {
		return iamIdentity{}, false, err
	}
	return identity, true, nil
}

// revokePermissions removes the helper's managed and inline policy grants from node roles and driver users.
func (i *s3FilesInfra) revokePermissions(ctx context.Context) error {
	if i.skipPermissions {
		i.logf("skipping permission revocation; permissions are managed out of band")
		return nil
	}
	nodes, err := i.listNodes(ctx)
	if err != nil {
		return err
	}
	network, err := discoverNetwork(ctx, i.ec2, nodes, "")
	if err != nil {
		return err
	}
	instanceRoles, err := i.listInstanceRoles(ctx, network.reservations)
	if err != nil {
		return err
	}
	// A driver whose credential secret is gone has nothing left to revoke
	// through this tool, so teardown must not fail on it.
	identities, err := i.driverIdentities(ctx, false)
	if err != nil {
		return err
	}
	// Cleanup must be idempotent: a role or user may never have received a
	// policy, for example when a previous create run failed part way through.
	for _, role := range instanceRoles {
		identity := iamIdentity{role: true, name: role}
		for _, arn := range managedPolicies["instance"] {
			if err := identity.detachPolicy(ctx, i.iam, arn); err != nil {
				return fmt.Errorf("detach %s from %s: %w", arn, identity, err)
			}
		}
		if err := identity.deleteInlinePolicy(ctx, i.iam, i.directReadPolicyName()); err != nil {
			return fmt.Errorf("delete policy %s from %s: %w", i.directReadPolicyName(), identity, err)
		}
	}
	for kind, identity := range identities {
		for _, arn := range managedPolicies[kind] {
			if err := identity.detachPolicy(ctx, i.iam, arn); err != nil {
				return fmt.Errorf("detach %s from %s: %w", arn, identity, err)
			}
		}
		if err := identity.deleteInlinePolicy(ctx, i.iam, i.directReadPolicyName()); err != nil {
			return fmt.Errorf("delete policy %s from %s: %w", i.directReadPolicyName(), identity, err)
		}
	}
	return nil
}

// deleteRole removes the service role and its inline policy if the role exists.
func (i *s3FilesInfra) deleteRole(ctx context.Context) error {
	if _, err := i.iam.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(i.roleName())}); err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("get role %s: %w", i.roleName(), err)
	}
	if _, err := i.iam.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{RoleName: aws.String(i.roleName()), PolicyName: aws.String(serviceBucketPolicyName)}); err != nil && !isNotFound(err) {
		return err
	}
	_, err := i.iam.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: aws.String(i.roleName())})
	return err
}

// deleteBucket removes all object versions and delete markers before deleting the test bucket.
func (i *s3FilesInfra) deleteBucket(ctx context.Context) error {
	// A versioned bucket cannot be removed until both object versions and delete
	// markers are removed. S3 limits DeleteObjects requests to 1,000 entries.
	var objects []s3types.ObjectIdentifier
	paginator := s3.NewListObjectVersionsPaginator(i.s3, &s3.ListObjectVersionsInput{Bucket: aws.String(i.bucketName())})
	for paginator.HasMorePages() {
		versions, err := paginator.NextPage(ctx)
		if isNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, version := range versions.Versions {
			objects = append(objects, s3types.ObjectIdentifier{Key: version.Key, VersionId: version.VersionId})
		}
		for _, marker := range versions.DeleteMarkers {
			objects = append(objects, s3types.ObjectIdentifier{Key: marker.Key, VersionId: marker.VersionId})
		}
	}
	for len(objects) > 0 {
		count := len(objects)
		if count > 1000 {
			count = 1000
		}
		out, err := i.s3.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String(i.bucketName()), Delete: &s3types.Delete{Objects: objects[:count], Quiet: aws.Bool(true)}})
		if err != nil {
			return fmt.Errorf("delete objects in bucket %s: %w", i.bucketName(), err)
		}
		if len(out.Errors) > 0 {
			failure := out.Errors[0]
			return fmt.Errorf("delete %d objects in bucket %s failed; first failure: key=%q version=%q code=%s message=%s", len(out.Errors), i.bucketName(), aws.ToString(failure.Key), aws.ToString(failure.VersionId), aws.ToString(failure.Code), aws.ToString(failure.Message))
		}
		objects = objects[count:]
	}
	_, err := i.s3.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(i.bucketName())})
	return err
}

// statusBucket reports bucket presence and versioning without modifying it.
func (i *s3FilesInfra) statusBucket(ctx context.Context) error {
	if _, err := i.s3.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(i.bucketName())}); err != nil {
		if isNotFound(err) {
			i.logf("bucket %q: absent", i.bucketName())
			return nil
		}
		return fmt.Errorf("check S3 bucket %s: %w", i.bucketName(), err)
	}
	versioning, err := i.s3.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String(i.bucketName())})
	if err != nil {
		return fmt.Errorf("get S3 bucket versioning for %s: %w", i.bucketName(), err)
	}
	status := string(versioning.Status)
	if status == "" {
		status = "unconfigured"
	}
	i.logf("bucket %q: present, versioning=%s", i.bucketName(), status)
	return nil
}

// statusRole reports the helper role and its inline bucket policy.
func (i *s3FilesInfra) statusRole(ctx context.Context) error {
	role, err := i.iam.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(i.roleName())})
	if isNotFound(err) {
		i.logf("helper IAM role %q: absent; inline policy %q: absent", i.roleName(), serviceBucketPolicyName)
		return nil
	}
	if err != nil {
		return fmt.Errorf("get S3 Files helper IAM role %s: %w", i.roleName(), err)
	}
	i.logf("helper IAM role %q: present (%q)", i.roleName(), aws.ToString(role.Role.Arn))
	if _, err := i.iam.GetRolePolicy(ctx, &iam.GetRolePolicyInput{RoleName: aws.String(i.roleName()), PolicyName: aws.String(serviceBucketPolicyName)}); err != nil {
		if isNotFound(err) {
			i.logf("helper IAM role inline policy %q: absent", serviceBucketPolicyName)
			return nil
		}
		return fmt.Errorf("get S3 Files helper IAM role inline policy %s: %w", serviceBucketPolicyName, err)
	}
	i.logf("helper IAM role inline policy %q: present", serviceBucketPolicyName)
	return nil
}

// hasTag reports whether a tag list contains the exact key and value.
func hasTag(tags []s3filestypes.Tag, key, value string) bool {
	for _, tag := range tags {
		if aws.ToString(tag.Key) == key && aws.ToString(tag.Value) == value {
			return true
		}
	}
	return false
}

// tagValue returns the value of the tag with the exact key, or the empty
// string when the key is absent.
func tagValue(tags []s3filestypes.Tag, key string) string {
	for _, tag := range tags {
		if aws.ToString(tag.Key) == key {
			return aws.ToString(tag.Value)
		}
	}
	return ""
}

// bucketARN returns the ARN addressing the S3 bucket itself.
func bucketARN(bucket string) string { return "arn:aws:s3:::" + bucket }

// bucketObjectsARN returns the ARN addressing the objects inside the S3 bucket.
func bucketObjectsARN(bucket string) string { return bucketARN(bucket) + "/*" }

// resourceAccountCondition restricts a statement to resources owned by the account.
func resourceAccountCondition(account string) map[string]map[string]any {
	return map[string]map[string]any{"StringEquals": {"aws:ResourceAccount": account}}
}

// iamPolicyDocument is a minimal IAM policy document used for role trust and
// inline role policies.
type iamPolicyDocument struct {
	Version   string         `json:"Version"`
	Statement []iamStatement `json:"Statement"`
}

// iamStatement is a single statement of an IAM policy document.
type iamStatement struct {
	Sid       string                    `json:"Sid,omitempty"`
	Effect    string                    `json:"Effect"`
	Principal map[string]string         `json:"Principal,omitempty"`
	Actions   []string                  `json:"Action"`
	Resource  string                    `json:"Resource,omitempty"`
	Condition map[string]map[string]any `json:"Condition,omitempty"`
}

// serviceTrustPolicy allows S3 Files to assume the role only for file systems in this account and region.
func serviceTrustPolicy(account, region string) iamPolicyDocument {
	return iamPolicyDocument{
		Version: "2012-10-17",
		Statement: []iamStatement{{
			Sid:       "AllowS3FilesAssumeRole",
			Effect:    "Allow",
			Principal: map[string]string{"Service": "elasticfilesystem.amazonaws.com"},
			Actions:   []string{"sts:AssumeRole"},
			Condition: map[string]map[string]any{
				"StringEquals": {"aws:SourceAccount": account},
				"ArnLike":      {"aws:SourceArn": fmt.Sprintf("arn:aws:s3files:%s:%s:file-system/*", region, account)},
			},
		}},
	}
}

// serviceBucketPolicy grants the service access to the test bucket and required KMS and EventBridge operations.
func serviceBucketPolicy(bucket, account, region string) iamPolicyDocument {
	return iamPolicyDocument{
		Version: "2012-10-17",
		Statement: []iamStatement{
			{
				Sid:       "S3BucketPermissions",
				Effect:    "Allow",
				Actions:   []string{"s3:ListBucket", "s3:ListBucketVersions"},
				Resource:  bucketARN(bucket),
				Condition: resourceAccountCondition(account),
			},
			{
				Sid:       "S3ObjectPermissions",
				Effect:    "Allow",
				Actions:   []string{"s3:AbortMultipartUpload", "s3:DeleteObject*", "s3:GetObject*", "s3:List*", "s3:PutObject*"},
				Resource:  bucketObjectsARN(bucket),
				Condition: resourceAccountCondition(account),
			},
			{
				Sid:      "UseKmsKeyWithS3Files",
				Effect:   "Allow",
				Actions:  []string{"kms:GenerateDataKey", "kms:Encrypt", "kms:Decrypt", "kms:ReEncryptFrom", "kms:ReEncryptTo"},
				Resource: fmt.Sprintf("arn:aws:kms:%s:%s:*", region, account),
				Condition: map[string]map[string]any{
					"StringLike": {
						"kms:ViaService":                   "s3." + region + ".amazonaws.com",
						"kms:EncryptionContext:aws:s3:arn": []string{bucketARN(bucket), bucketObjectsARN(bucket)},
					},
				},
			},
			{
				Sid:      "EventBridgeManage",
				Effect:   "Allow",
				Actions:  []string{"events:DeleteRule", "events:DisableRule", "events:EnableRule", "events:PutRule", "events:PutTargets", "events:RemoveTargets"},
				Resource: "arn:aws:events:*:*:rule/DO-NOT-DELETE-S3-Files*",
				Condition: map[string]map[string]any{
					"StringEquals": {"events:ManagedBy": "elasticfilesystem.amazonaws.com"},
				},
			},
			{
				Sid:      "EventBridgeRead",
				Effect:   "Allow",
				Actions:  []string{"events:DescribeRule", "events:ListRuleNamesByTarget", "events:ListRules", "events:ListTargetsByRule"},
				Resource: "arn:aws:events:*:*:rule/*",
			},
		},
	}
}

// directReadPolicy grants bucket listing and object reads scoped to the test bucket.
func directReadPolicy(bucket string) iamPolicyDocument {
	return iamPolicyDocument{
		Version: "2012-10-17",
		Statement: []iamStatement{
			{
				Sid:      "S3ObjectReadAccess",
				Effect:   "Allow",
				Actions:  []string{"s3:GetObject", "s3:GetObjectVersion"},
				Resource: bucketObjectsARN(bucket),
			},
			{
				Sid:      "S3BucketListAccess",
				Effect:   "Allow",
				Actions:  []string{"s3:ListBucket"},
				Resource: bucketARN(bucket),
			},
		},
	}
}

// samePolicyDocument reports whether two IAM policy documents are equal,
// ignoring formatting differences.
func samePolicyDocument(a, b string) bool {
	if a == b {
		return true
	}
	var da, db any
	if err := json.Unmarshal([]byte(a), &da); err != nil {
		return false
	}
	if err := json.Unmarshal([]byte(b), &db); err != nil {
		return false
	}
	return reflect.DeepEqual(da, db)
}
