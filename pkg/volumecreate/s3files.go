package volumecreate

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3files"
	s3filestypes "github.com/aws/aws-sdk-go-v2/service/s3files/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
)

const (
	s3filesStorageClassName = "s3files-sc"
	clusterTagFormat        = "kubernetes.io/cluster/%s"
)

// s3FilesCreator manages one volume's S3 Files resources on top of the
// cluster's shared s3FilesInfra.
type s3FilesCreator struct {
	*s3FilesInfra
	volumeName string
	stage      Stage
}

// NewS3FilesCreator returns a Creator that manages the cluster's AWS S3 Files
// test volumes. All volumes share one bucket, helper IAM role and policies;
// see the package documentation.
func NewS3FilesCreator() Creator {
	return &s3FilesCreator{}
}

func (c *s3FilesCreator) Init(ctx context.Context, kubeConfig *rest.Config, opts Options) error {
	base, err := newGenericCreator(ctx, kubeConfig, opts.LocalCredentials)
	if err != nil {
		return err
	}
	c.s3FilesInfra = &s3FilesInfra{
		genericCreator:  base,
		s3:              s3.NewFromConfig(base.awsConfig),
		s3files:         s3files.NewFromConfig(base.awsConfig),
		sts:             sts.NewFromConfig(base.awsConfig),
		skipPermissions: opts.SkipPermissions,
	}
	c.volumeName = opts.VolumeName
	c.stage = opts.Stage
	return nil
}

// Create runs the requested stage of the volume's creation: provisioning the
// AWS infrastructure, integrating it with the cluster, or both (the
// default).
func (c *s3FilesCreator) Create(ctx context.Context, singleZone string) error {
	switch c.stage {
	case "", StageAll:
		network, err := c.discoverClusterNetwork(ctx, singleZone)
		if err != nil {
			return err
		}
		// Grant permissions before provisioning: the grants depend only on
		// names and cluster state, and a credentials failure should abort
		// before anything is provisioned.
		if err := c.grantClusterAccess(ctx, network); err != nil {
			return err
		}
		fsID, err := c.provision(ctx, network)
		if err != nil {
			return err
		}
		return c.writeManifests(fsID)
	case StageProvision:
		network, err := c.discoverClusterNetwork(ctx, singleZone)
		if err != nil {
			return err
		}
		_, err = c.provision(ctx, network)
		return err
	case StageIntegrate:
		return c.integrate(ctx)
	default:
		return fmt.Errorf("invalid stage %q", c.stage)
	}
}

// discoverClusterNetwork discovers the network of the cluster's nodes, with
// the subnets restricted to singleZone when it is not empty.
func (c *s3FilesCreator) discoverClusterNetwork(ctx context.Context, singleZone string) (*networkInfo, error) {
	nodes, err := c.listNodes(ctx)
	if err != nil {
		return nil, err
	}
	return discoverNetwork(ctx, c.ec2, nodes, singleZone)
}

// integrate connects an already provisioned volume with the cluster: it
// grants the node and driver identities their permissions and writes the
// StorageClass and test manifest. It creates no AWS resources, and the zone
// selection of the provisioning stage does not apply to it.
func (c *s3FilesCreator) integrate(ctx context.Context) error {
	fsID, err := c.existingFileSystemID(ctx)
	if err != nil {
		return err
	}
	if err := c.verifyProvisioned(ctx, fsID); err != nil {
		return err
	}
	// Instance roles are needed only for grants, so nodes are not even
	// discovered when permissions are managed out of band.
	var network *networkInfo
	if !c.skipPermissions {
		if network, err = c.discoverClusterNetwork(ctx, ""); err != nil {
			return err
		}
	}
	if err := c.grantClusterAccess(ctx, network); err != nil {
		return err
	}
	return c.writeManifests(fsID)
}

// grantClusterAccess grants the cluster's node and driver identities access
// to the volume. It performs no IAM calls at all when permissions are
// managed out of band, so credentials without iam:GetInstanceProfile suffice
// on that path.
func (c *s3FilesCreator) grantClusterAccess(ctx context.Context, network *networkInfo) error {
	if c.skipPermissions {
		c.logf("skipping permission grants; permissions are managed out of band")
		return nil
	}
	instanceRoles, err := c.listInstanceRoles(ctx, network.reservations)
	if err != nil {
		return err
	}
	c.logf("granting permissions to node roles and CSI driver identities")
	return c.grantPermissions(ctx, instanceRoles)
}

// provision creates the volume's AWS infrastructure: the shared bucket and
// helper role, the file system, its security group and mount targets. It
// returns the file-system ID.
func (c *s3FilesCreator) provision(ctx context.Context, network *networkInfo) (string, error) {
	roleARN, err := c.ensure(ctx)
	if err != nil {
		return "", err
	}
	c.logf("creating file system for volume %q in bucket %q", volumeLabel(c.volumeName), c.bucketName())
	fsID, err := c.createFileSystem(ctx, roleARN)
	if err != nil {
		return "", err
	}
	c.logf("creating security group %q", c.securityGroupName())
	groupID, err := c.createSecurityGroup(ctx, network.vpcID, network.cidrBlock)
	if err != nil {
		return "", err
	}
	c.logf("creating mount targets in %d subnets", len(network.subnetIDs))
	if err := c.createMountTargets(ctx, fsID, groupID, network.subnetIDs); err != nil {
		return "", err
	}
	c.logf("provisioned file system %q for volume %q in bucket %q", fsID, volumeLabel(c.volumeName), c.bucketName())
	return fsID, nil
}

// existingFileSystemID returns the ID of this volume's file system from a
// previous provisioning run.
func (c *s3FilesCreator) existingFileSystemID(ctx context.Context) (string, error) {
	ids, err := c.listFileSystemIDs(ctx)
	if err != nil {
		return "", err
	}
	if len(ids) == 0 {
		return "", fmt.Errorf("no S3 Files file system exists for volume %q; provision it with --stage provision first", volumeLabel(c.volumeName))
	}
	return ids[0], nil
}

// verifyProvisioned fails unless the file system and all of its mount
// targets are available, so that integration never publishes a StorageClass
// for a volume that cannot be mounted, for example after an interrupted
// provisioning run.
func (c *s3FilesCreator) verifyProvisioned(ctx context.Context, fsID string) error {
	fileSystem, err := c.s3files.GetFileSystem(ctx, &s3files.GetFileSystemInput{FileSystemId: aws.String(fsID)})
	if err != nil {
		return fmt.Errorf("get S3 Files file system %s: %w", fsID, err)
	}
	if fileSystem.Status != s3filestypes.LifeCycleStateAvailable {
		return fmt.Errorf("file system %q of volume %q is %s, not available; rerun with --stage provision", fsID, volumeLabel(c.volumeName), fileSystem.Status)
	}
	targets, err := c.listMountTargets(ctx, fsID)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		return fmt.Errorf("file system %q of volume %q has no mount targets; rerun with --stage provision", fsID, volumeLabel(c.volumeName))
	}
	for _, target := range targets {
		if target.Status != s3filestypes.LifeCycleStateAvailable {
			return fmt.Errorf("mount target %q of file system %q is %s, not available; rerun with --stage provision", aws.ToString(target.MountTargetId), fsID, target.Status)
		}
	}
	return nil
}

// writeManifests writes the StorageClass and CSI test manifest of the
// volume.
func (c *s3FilesCreator) writeManifests(fsID string) error {
	c.logf("writing StorageClass and test manifest")
	if err := c.writeStorageClassAndManifest(fsID); err != nil {
		return err
	}
	c.logf("integrated file system %q of volume %q with the cluster", fsID, volumeLabel(c.volumeName))
	return nil
}

// Delete removes this volume's test infrastructure after checking for
// workloads unless forced. The bucket, service role and shared policies back
// every volume and are removed only when this was the cluster's last volume.
func (c *s3FilesCreator) Delete(ctx context.Context, force bool) error {
	fsIDs, err := c.listFileSystemIDs(ctx)
	if err != nil {
		return err
	}
	if !force {
		if err := c.ensureNoWorkloads(ctx, "S3 Files", fsIDs, c.storageClassName(), s3filesPersistentVolumeUsesFileSystem); err != nil {
			return err
		}
	}
	c.logf("deleting %d file system(s) for volume %q", len(fsIDs), volumeLabel(c.volumeName))
	// Access points and mount targets must be removed before AWS accepts a
	// file-system deletion. Delete the file system before its security group,
	// because its managed network interfaces retain the group while deleting.
	for _, fsID := range fsIDs {
		if err := c.deleteFileSystem(ctx, fsID); err != nil {
			return err
		}
	}
	c.logf("deleting security group %q", c.securityGroupName())
	if err := deleteOwnedSecurityGroups(ctx, c.ec2, c.securityGroupName(), clusterTag(c.infraName)); err != nil {
		return err
	}
	// The bucket is emptied only when no file system at all uses it, whether
	// it belongs to another volume or was not created by this tool.
	inUse, err := c.bucketInUse(ctx)
	if err != nil {
		return err
	}
	if inUse {
		c.logf("keeping shared resources of bucket %q: file systems still use it", c.bucketName())
		return nil
	}
	return c.destroy(ctx)
}

// List reports the volumes that exist in this cluster.
func (c *s3FilesCreator) List(ctx context.Context) error {
	fileSystems, err := c.listOwnedFileSystems(ctx, "")
	if err != nil {
		return err
	}
	entries := make([]volumeEntry, 0, len(fileSystems))
	for _, fileSystem := range fileSystems {
		label, ok := volumeNameOf(fileSystem.name, c.infraName+"-s3files")
		if !ok {
			continue
		}
		entries = append(entries, volumeEntry{label: label, id: aws.ToString(fileSystem.description.FileSystemId), state: string(fileSystem.description.Status)})
	}
	logVolumeEntries(c.logf, entries)
	return nil
}

// Status reports only resources whose deterministic name and ownership tag
// identify them as belonging to this cluster's test environment.
func (c *s3FilesCreator) Status(ctx context.Context) error {
	c.logf("status for cluster infrastructure %q, volume %q", c.infraName, volumeLabel(c.volumeName))

	if err := c.status(ctx); err != nil {
		return err
	}
	fileSystems, err := c.listOwnedFileSystems(ctx, c.fileSystemName())
	if err != nil {
		return err
	}
	if len(fileSystems) == 0 {
		c.logf("file systems for bucket %q: absent", c.bucketName())
	}
	fsIDs := make([]string, 0, len(fileSystems))
	for _, fileSystem := range fileSystems {
		id := aws.ToString(fileSystem.description.FileSystemId)
		fsIDs = append(fsIDs, id)
		c.logf("file system %q: status=%s", id, fileSystem.description.Status)
		if err := c.statusFileSystemEndpoints(ctx, id); err != nil {
			return err
		}
	}
	if err := c.statusSecurityGroups(ctx); err != nil {
		return err
	}
	return c.statusWorkloads(ctx, "S3 Files", fsIDs, c.storageClassName(), s3filesPersistentVolumeUsesFileSystem)
}

// securityGroupName returns the security-group name of this volume.
func (c *s3FilesCreator) securityGroupName() string {
	return boundedName(c.infraName+"-s3files-sg"+volumeSuffix(c.volumeName), 255)
}

// fileSystemName returns the Name tag identifying this volume's file systems.
func (c *s3FilesCreator) fileSystemName() string {
	return boundedName(c.infraName+"-s3files"+volumeSuffix(c.volumeName), 256)
}

// storageClassName returns the StorageClass name of this volume.
func (c *s3FilesCreator) storageClassName() string {
	return s3filesStorageClassName + volumeSuffix(c.volumeName)
}

// volumePrefix returns the bucket key prefix that scopes this volume's file
// system. The default volume's prefix cannot collide with a named volume's,
// because volume names contain no underscores.
func (c *s3FilesCreator) volumePrefix() string {
	if c.volumeName == "" {
		return "volumes/_default/"
	}
	return "volumes/" + c.volumeName + "/"
}

// createFileSystem reuses an owned file system or creates one with bounded IAM propagation retries.
func (c *s3FilesCreator) createFileSystem(ctx context.Context, roleARN string) (string, error) {
	ids, err := c.listFileSystemIDs(ctx)
	if err != nil {
		return "", err
	}
	if len(ids) > 0 {
		c.logf("reusing existing file system %q", ids[0])
		return ids[0], c.waitForFileSystem(ctx, ids[0], s3filestypes.LifeCycleStateAvailable)
	}
	// Reusing an existing file system makes retries safe while preserving
	// cleanup's scoped lookup. A new file system is limited to this volume's
	// key prefix because every volume of the cluster shares the bucket;
	// without it, the same path in two volumes would be one S3 object.
	// Existing file systems keep the scope they were created with.
	input := &s3files.CreateFileSystemInput{
		Bucket: aws.String(bucketARN(c.bucketName())), Prefix: aws.String(c.volumePrefix()), RoleArn: aws.String(roleARN), ClientToken: aws.String(c.infraName + "-s3files" + volumeSuffix(c.volumeName)), AcceptBucketWarning: aws.Bool(true),
		Tags: []s3filestypes.Tag{{Key: aws.String("Name"), Value: aws.String(c.fileSystemName())}, {Key: aws.String(fmt.Sprintf(clusterTagFormat, c.infraName)), Value: aws.String("owned")}},
	}
	var result *s3files.CreateFileSystemOutput
	var createErr error
	// IAM policy propagation can lag role creation, so retry with exponential
	// backoff before giving up on the file system.
	backoff := wait.Backoff{Duration: 2 * time.Second, Factor: 2, Cap: 30 * time.Second, Steps: 6}
	err = wait.ExponentialBackoffWithContext(ctx, backoff, func(ctx context.Context) (bool, error) {
		result, createErr = c.s3files.CreateFileSystem(ctx, input)
		if createErr == nil {
			return true, nil
		}
		if !isIAMPropagationError(createErr) {
			return false, fmt.Errorf("create S3 Files file system: %w", createErr)
		}
		c.logf("IAM role propagation delayed file system creation, retrying")
		return false, nil
	})
	if errors.Is(err, wait.ErrWaitTimeout) {
		return "", fmt.Errorf("create S3 Files file system: %w", createErr)
	}
	if err != nil {
		return "", err
	}
	return aws.ToString(result.FileSystemId), c.waitForFileSystem(ctx, aws.ToString(result.FileSystemId), s3filestypes.LifeCycleStateAvailable)
}

// listFileSystemIDs returns the IDs of this volume's file systems.
func (c *s3FilesCreator) listFileSystemIDs(ctx context.Context) ([]string, error) {
	fileSystems, err := c.listOwnedFileSystems(ctx, c.fileSystemName())
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(fileSystems))
	for _, fileSystem := range fileSystems {
		ids = append(ids, aws.ToString(fileSystem.description.FileSystemId))
	}
	return ids, nil
}

// waitForFileSystem waits for the requested state, stopping on failure, cancellation or timeout.
func (c *s3FilesCreator) waitForFileSystem(ctx context.Context, id string, want s3filestypes.LifeCycleState) error {
	c.logf("waiting for file system %q to become %s", id, want)
	return pollUntil(ctx, fmt.Sprintf("waiting for S3 Files file system %s to become %s", id, want), func(ctx context.Context) (bool, error) {
		result, err := c.s3files.GetFileSystem(ctx, &s3files.GetFileSystemInput{FileSystemId: aws.String(id)})
		if err != nil {
			return false, fmt.Errorf("get S3 Files file system %s: %w", id, err)
		}
		if result.Status == want {
			return true, nil
		}
		if result.Status == s3filestypes.LifeCycleStateError {
			return false, fmt.Errorf("S3 Files file system %s failed: %s", id, aws.ToString(result.StatusMessage))
		}
		return false, nil
	})
}

// createSecurityGroup ensures a tagged security group exists and repairs missing NFS ingress.
func (c *s3FilesCreator) createSecurityGroup(ctx context.Context, vpc, cidr string) (string, error) {
	return ensureNFSSecurityGroup(ctx, c.ec2, c.securityGroupName(), "S3 Files NFS access for "+c.infraName, vpc, cidr, clusterTag(c.infraName))
}

// createMountTargets creates missing subnet endpoints and waits until all targets are available.
func (c *s3FilesCreator) createMountTargets(ctx context.Context, fsID, groupID string, subnets []string) error {
	existing, err := c.listMountTargets(ctx, fsID)
	if err != nil {
		return err
	}
	seen := sets.New[string]()
	var deleting []string
	for _, target := range existing {
		// A target that is going away does not serve its subnet; counting it
		// would skip creation and leave the volume without an endpoint there.
		if target.Status == s3filestypes.LifeCycleStateDeleting {
			deleting = append(deleting, aws.ToString(target.MountTargetId))
			continue
		}
		if target.Status == s3filestypes.LifeCycleStateDeleted {
			continue
		}
		seen.Insert(aws.ToString(target.SubnetId))
	}
	// A zone holds one mount target, and the slot stays taken while the old
	// target is being deleted. Wait for those deletions to finish before
	// creating the replacements below.
	if len(deleting) > 0 {
		if err := c.waitForMountTargetsDeleted(ctx, fsID, deleting...); err != nil {
			return err
		}
	}
	for _, subnet := range subnets {
		if seen.Has(subnet) {
			c.logf("reusing mount target in subnet %q", subnet)
			continue
		}
		c.logf("creating mount target in subnet %q", subnet)
		if _, err := c.s3files.CreateMountTarget(ctx, &s3files.CreateMountTargetInput{FileSystemId: aws.String(fsID), SubnetId: aws.String(subnet), SecurityGroups: []string{groupID}}); err != nil {
			return err
		}
	}
	// CSI tests can start as soon as this command exits, so wait for every
	// endpoint instead of exposing a StorageClass with still-creating targets.
	return c.waitForMountTargets(ctx, fsID, len(subnets))
}

// waitForMountTargets waits for the expected number of available endpoints.
func (c *s3FilesCreator) waitForMountTargets(ctx context.Context, fsID string, count int) error {
	c.logf("waiting for %d mount targets of file system %q to become available", count, fsID)
	return pollUntil(ctx, "waiting for mount targets of S3 Files file system "+fsID, func(ctx context.Context) (bool, error) {
		result, err := c.listMountTargets(ctx, fsID)
		if err != nil {
			return false, err
		}
		if len(result) < count {
			return false, nil
		}
		for _, target := range result {
			if target.Status == s3filestypes.LifeCycleStateError {
				return false, fmt.Errorf("S3 Files mount target failed: %s", aws.ToString(target.StatusMessage))
			}
			if target.Status != s3filestypes.LifeCycleStateAvailable {
				return false, nil
			}
		}
		return true, nil
	})
}

// writeStorageClassAndManifest writes the generated StorageClass and CSI test
// manifest.
func (c *s3FilesCreator) writeStorageClassAndManifest(fsID string) error {
	if err := writeAsset("overlays/aws-s3files/testing/sc.yaml", storageClassLocation, map[string]string{"${storageclassname}": c.storageClassName(), "${filesystemid}": fsID}); err != nil {
		return err
	}
	return writeAsset("overlays/aws-s3files/testing/manifest.yaml", manifestLocation, map[string]string{"${storageclassname}": c.storageClassName()})
}

// deleteFileSystem removes access points and endpoints before deleting and waiting for the file system.
func (c *s3FilesCreator) deleteFileSystem(ctx context.Context, fsID string) error {
	accessPoints, err := c.listAccessPoints(ctx, fsID)
	if err != nil {
		return err
	}
	for _, point := range accessPoints {
		if _, err := c.s3files.DeleteAccessPoint(ctx, &s3files.DeleteAccessPointInput{AccessPointId: point.AccessPointId}); err != nil && !isNotFound(err) {
			return err
		}
	}
	targets, err := c.listMountTargets(ctx, fsID)
	if err != nil {
		return err
	}
	for _, target := range targets {
		if _, err := c.s3files.DeleteMountTarget(ctx, &s3files.DeleteMountTargetInput{MountTargetId: target.MountTargetId}); err != nil && !isNotFound(err) {
			return err
		}
	}
	// Mount-target network interfaces are asynchronously deleted. Waiting here
	// prevents a transient dependency violation from failing file-system cleanup.
	if err := c.waitForMountTargetsDeleted(ctx, fsID); err != nil {
		return err
	}
	if _, err := c.s3files.DeleteFileSystem(ctx, &s3files.DeleteFileSystemInput{FileSystemId: aws.String(fsID), ForceDelete: aws.Bool(true)}); err != nil && !isNotFound(err) {
		return err
	}
	c.logf("waiting for file system %q to be deleted", fsID)
	return pollUntil(ctx, "waiting for S3 Files file system "+fsID+" to be deleted", func(ctx context.Context) (bool, error) {
		result, err := c.s3files.GetFileSystem(ctx, &s3files.GetFileSystemInput{FileSystemId: aws.String(fsID)})
		if isNotFound(err) || result != nil && result.Status == s3filestypes.LifeCycleStateDeleted {
			return true, nil
		}
		if err != nil {
			return false, fmt.Errorf("get S3 Files file system %s during deletion: %w", fsID, err)
		}
		return false, nil
	})
}

// waitForMountTargetsDeleted waits until the given mount targets are deleted,
// or all of the file system's targets when none are given. A target counts
// as deleted once it is gone from the listing or reports the deleted state,
// which the service can report for a target whose deletion already
// completed. A target in the deleting state does not count: deleting the
// file system, or creating a replacement target in the zone it still
// occupies, would only fail transiently.
func (c *s3FilesCreator) waitForMountTargetsDeleted(ctx context.Context, fsID string, ids ...string) error {
	tracked := sets.New(ids...)
	c.logf("waiting for mount targets of file system %q to be deleted", fsID)
	return pollUntil(ctx, "waiting for mount targets of S3 Files file system "+fsID+" to be deleted", func(ctx context.Context) (bool, error) {
		targets, err := c.listMountTargets(ctx, fsID)
		if err != nil {
			return false, err
		}
		for _, target := range targets {
			if tracked.Len() > 0 && !tracked.Has(aws.ToString(target.MountTargetId)) {
				// Not one of the targets whose deletion we are waiting for.
				continue
			}
			if target.Status != s3filestypes.LifeCycleStateDeleted {
				return false, nil
			}
		}
		return true, nil
	})
}

// statusFileSystemEndpoints reports mount targets and access points for a file system.
func (c *s3FilesCreator) statusFileSystemEndpoints(ctx context.Context, fsID string) error {
	targets, err := c.listMountTargets(ctx, fsID)
	if err != nil {
		return fmt.Errorf("list mount targets for S3 Files file system %s: %w", fsID, err)
	}
	if len(targets) == 0 {
		c.logf("file system %q mount targets: absent", fsID)
	}
	for _, target := range targets {
		c.logf("mount target %q: file-system=%q subnet=%q vpc=%q status=%s", aws.ToString(target.MountTargetId), fsID, aws.ToString(target.SubnetId), aws.ToString(target.VpcId), target.Status)
	}
	points, err := c.listAccessPoints(ctx, fsID)
	if err != nil {
		return fmt.Errorf("list access points for S3 Files file system %s: %w", fsID, err)
	}
	if len(points) == 0 {
		c.logf("file system %q access points: absent", fsID)
	}
	for _, point := range points {
		c.logf("access point %q: file-system=%q name=%q status=%s", aws.ToString(point.AccessPointId), fsID, aws.ToString(point.Name), point.Status)
	}
	return nil
}

// statusSecurityGroups reports security groups carrying this cluster's ownership tag.
func (c *s3FilesCreator) statusSecurityGroups(ctx context.Context) error {
	groups, err := describeOwnedSecurityGroups(ctx, c.ec2, c.securityGroupName(), clusterTag(c.infraName))
	if err != nil {
		return fmt.Errorf("describe S3 Files security group %s: %w", c.securityGroupName(), err)
	}
	if len(groups) == 0 {
		c.logf("security group %q: absent", c.securityGroupName())
	}
	for _, group := range groups {
		c.logf("security group %q: present (id=%q vpc=%q)", c.securityGroupName(), aws.ToString(group.GroupId), aws.ToString(group.VpcId))
	}
	return nil
}

// listMountTargets lists every page of mount targets for a file system.
func (c *s3FilesCreator) listMountTargets(ctx context.Context, fsID string) ([]s3filestypes.ListMountTargetsDescription, error) {
	var targets []s3filestypes.ListMountTargetsDescription
	paginator := s3files.NewListMountTargetsPaginator(c.s3files, &s3files.ListMountTargetsInput{FileSystemId: aws.String(fsID)})
	for paginator.HasMorePages() {
		result, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		targets = append(targets, result.MountTargets...)
	}
	return targets, nil
}

// listAccessPoints lists every page of access points for a file system.
func (c *s3FilesCreator) listAccessPoints(ctx context.Context, fsID string) ([]s3filestypes.ListAccessPointsDescription, error) {
	var points []s3filestypes.ListAccessPointsDescription
	paginator := s3files.NewListAccessPointsPaginator(c.s3files, &s3files.ListAccessPointsInput{FileSystemId: aws.String(fsID)})
	for paginator.HasMorePages() {
		result, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		points = append(points, result.AccessPoints...)
	}
	return points, nil
}

// s3filesPersistentVolumeUsesFileSystem matches PVs backed by this cluster's
// S3 Files file systems. S3 Files volumes are served by the EFS CSI driver,
// and their volume handles carry an s3files: prefix followed by the
// file-system ID.
func s3filesPersistentVolumeUsesFileSystem(pv *corev1.PersistentVolume, fsIDs sets.Set[string]) bool {
	if pv.Spec.CSI == nil || pv.Spec.CSI.Driver != efsCSIDriverName {
		return false
	}
	for fsID := range fsIDs {
		if strings.Contains(pv.Spec.CSI.VolumeHandle, "s3files:"+fsID) {
			return true
		}
	}
	return false
}
