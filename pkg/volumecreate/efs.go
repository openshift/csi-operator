package volumecreate

import (
	"context"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsefs "github.com/aws/aws-sdk-go-v2/service/efs"
	efstypes "github.com/aws/aws-sdk-go-v2/service/efs/types"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
)

const (
	efsStorageClassName  = "efs-sc"
	efsVolumeNameFormat  = "%s-efs%s"
	efsSecurityGroupName = "%s-sg%s"
)

// efsCreator manages the cluster's EFS test volumes. Every resource is per
// volume; the creator holds only identity, and file systems are discovered
// by name at run time.
type efsCreator struct {
	*genericCreator
	efs        *awsefs.Client
	volumeName string
}

// NewEFSCreator returns a Creator that manages the cluster's AWS EFS test
// volumes. EFS keeps every resource per volume.
func NewEFSCreator() Creator {
	return &efsCreator{}
}

func (c *efsCreator) Init(ctx context.Context, kubeConfig *rest.Config, opts Options) error {
	var err error
	c.genericCreator, err = newGenericCreator(ctx, kubeConfig, opts.LocalCredentials)
	if err != nil {
		return err
	}
	c.volumeName = opts.VolumeName
	c.efs = awsefs.NewFromConfig(c.genericCreator.awsConfig)
	return nil
}

func (c *efsCreator) Create(ctx context.Context, singleZone string) error {
	nodes, err := c.listNodes(ctx)
	if err != nil {
		return err
	}
	network, err := discoverNetwork(ctx, c.ec2, nodes, singleZone)
	if err != nil {
		return err
	}
	c.logf("creating security group %q", c.securityGroupName())
	groupID, err := c.createSecurityGroup(ctx, network.vpcID, network.cidrBlock)
	if err != nil {
		return err
	}
	c.logf("creating file system %q", c.fileSystemName())
	fsID, err := c.createFileSystem(ctx, singleZone)
	if err != nil {
		return err
	}
	c.logf("creating mount targets in %d subnets", len(network.subnetIDs))
	if err := c.createMountTargets(ctx, fsID, groupID, network.subnetIDs); err != nil {
		return err
	}
	if err := c.waitForMountTargets(ctx, fsID); err != nil {
		return err
	}
	c.logf("successfully created file system %q", fsID)

	c.logf("writing StorageClass and test manifest")
	if err := c.writeStorageClassAndManifest(fsID, singleZone); err != nil {
		return err
	}
	return nil
}

// Delete removes this volume's EFS resources after checking for workloads
// unless forced. Every EFS resource is per volume, so no shared-resource
// accounting is needed.
func (c *efsCreator) Delete(ctx context.Context, force bool) error {
	fsIDs, err := c.listFileSystemIDs(ctx)
	if err != nil {
		return err
	}
	if !force {
		if err := c.ensureNoWorkloads(ctx, "EFS", fsIDs, c.storageClassName(), efsPersistentVolumeUsesFileSystem); err != nil {
			return err
		}
	}
	c.logf("deleting %d file system(s) for volume %q", len(fsIDs), volumeLabel(c.volumeName))
	for _, fsID := range fsIDs {
		if err := c.deleteFileSystem(ctx, fsID); err != nil {
			return err
		}
	}
	c.logf("deleting security group %q", c.securityGroupName())
	return deleteOwnedSecurityGroups(ctx, c.ec2, c.securityGroupName(), c.clusterTag())
}

// List reports the volumes that exist in this cluster.
func (c *efsCreator) List(ctx context.Context) error {
	fileSystems, err := c.listOwnedFileSystems(ctx, "")
	if err != nil {
		return err
	}
	entries := make([]volumeEntry, 0, len(fileSystems))
	for _, fs := range fileSystems {
		label, ok := volumeNameOf(aws.ToString(fs.Name), c.infraName+"-efs")
		if !ok {
			continue
		}
		entries = append(entries, volumeEntry{label: label, id: aws.ToString(fs.FileSystemId), state: string(fs.LifeCycleState)})
	}
	logVolumeEntries(c.logf, entries)
	return nil
}

func (c *efsCreator) Status(ctx context.Context) error {
	fileSystems, err := c.listOwnedFileSystems(ctx, c.fileSystemName())
	if err != nil {
		return err
	}
	if len(fileSystems) == 0 {
		c.logf("file systems for volume %q: absent", volumeLabel(c.volumeName))
	}
	fsIDs := make([]string, 0, len(fileSystems))
	for _, fs := range fileSystems {
		id := aws.ToString(fs.FileSystemId)
		fsIDs = append(fsIDs, id)
		c.logf("file system %q: status=%s", id, fs.LifeCycleState)
		targets, err := c.efs.DescribeMountTargets(ctx, &awsefs.DescribeMountTargetsInput{FileSystemId: fs.FileSystemId})
		if err != nil {
			return fmt.Errorf("describe mount targets for EFS file system %s: %w", id, err)
		}
		if len(targets.MountTargets) == 0 {
			c.logf("file system %q mount targets: absent", id)
		}
		for _, target := range targets.MountTargets {
			c.logf("mount target %q: file-system=%q subnet=%q vpc=%q status=%s", aws.ToString(target.MountTargetId), id, aws.ToString(target.SubnetId), aws.ToString(target.VpcId), target.LifeCycleState)
		}
	}
	name := c.securityGroupName()
	groups, err := describeOwnedSecurityGroups(ctx, c.ec2, name, c.clusterTag())
	if err != nil {
		return fmt.Errorf("describe EFS security group %s: %w", name, err)
	}
	if len(groups) == 0 {
		c.logf("security group %q: absent", name)
	}
	for _, group := range groups {
		c.logf("security group %q: present (id=%q vpc=%q)", name, aws.ToString(group.GroupId), aws.ToString(group.VpcId))
	}
	return c.statusWorkloads(ctx, "EFS", fsIDs, c.storageClassName(), efsPersistentVolumeUsesFileSystem)
}

// fileSystemName returns the EFS file-system name of this volume.
func (c *efsCreator) fileSystemName() string {
	return fmt.Sprintf(efsVolumeNameFormat, c.infraName, volumeSuffix(c.volumeName))
}

// securityGroupName returns the security-group name of this volume.
func (c *efsCreator) securityGroupName() string {
	return fmt.Sprintf(efsSecurityGroupName, c.infraName, volumeSuffix(c.volumeName))
}

// storageClassName returns the StorageClass name of this volume.
func (c *efsCreator) storageClassName() string {
	return efsStorageClassName + volumeSuffix(c.volumeName)
}

func (c *efsCreator) clusterTag() string {
	return clusterTag(c.infraName)
}

// logf logs with a prefix identifying the service.
func (c *efsCreator) logf(format string, args ...any) {
	klog.InfofDepth(1, "EFS: "+format, args...)
}

// createSecurityGroup ensures a tagged security group with NFS ingress from
// the cluster network exists, reusing one left behind by an interrupted run.
func (c *efsCreator) createSecurityGroup(ctx context.Context, vpc, cidr string) (string, error) {
	return ensureNFSSecurityGroup(ctx, c.ec2, c.securityGroupName(), "for testing efs driver", vpc, cidr, c.clusterTag())
}

func (c *efsCreator) createFileSystem(ctx context.Context, singleZone string) (string, error) {
	existing, err := c.listOwnedFileSystems(ctx, c.fileSystemName())
	if err != nil {
		return "", err
	}
	if len(existing) > 0 {
		id := aws.ToString(existing[0].FileSystemId)
		if err := checkTopology(existing[0], singleZone); err != nil {
			return "", err
		}
		c.logf("reusing existing file system %q", id)
		if err := c.waitForFileSystem(ctx, id); err != nil {
			return id, err
		}
		return id, nil
	}
	input := &awsefs.CreateFileSystemInput{Encrypted: aws.Bool(true), PerformanceMode: efstypes.PerformanceModeGeneralPurpose, Tags: []efstypes.Tag{
		{Key: aws.String("Name"), Value: aws.String(c.fileSystemName())},
		{Key: aws.String(c.clusterTag()), Value: aws.String("owned")},
	}}
	if singleZone != "" {
		input.AvailabilityZoneName = aws.String(singleZone)
	}
	result, err := c.efs.CreateFileSystem(ctx, input)
	if err != nil {
		return "", fmt.Errorf("error creating filesystem: %w", err)
	}
	id := aws.ToString(result.FileSystemId)
	if err := c.waitForFileSystem(ctx, id); err != nil {
		return id, err
	}
	return id, nil
}

func (c *efsCreator) createMountTargets(ctx context.Context, fsID, groupID string, subnets []string) error {
	result, err := c.efs.DescribeMountTargets(ctx, &awsefs.DescribeMountTargetsInput{FileSystemId: aws.String(fsID)})
	if err != nil {
		return fmt.Errorf("error describing mount targets: %w", err)
	}
	seen := sets.New[string]()
	var deleting []string
	for _, target := range result.MountTargets {
		// A target that is being deleted does not serve its subnet; counting
		// it would skip creation and still report success.
		if target.LifeCycleState == efstypes.LifeCycleStateDeleting {
			deleting = append(deleting, aws.ToString(target.MountTargetId))
			continue
		}
		if target.LifeCycleState == efstypes.LifeCycleStateDeleted {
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
		if _, err := c.efs.CreateMountTarget(ctx, &awsefs.CreateMountTargetInput{FileSystemId: aws.String(fsID), SecurityGroups: []string{groupID}, SubnetId: aws.String(subnet)}); err != nil {
			return fmt.Errorf("error creating mount target: %w", err)
		}
	}
	return nil
}

func (c *efsCreator) waitForFileSystem(ctx context.Context, id string) error {
	c.logf("waiting for file system %q to become available", id)
	return pollUntil(ctx, "waiting for EFS filesystem "+id+" to become available", func(ctx context.Context) (bool, error) {
		result, err := c.efs.DescribeFileSystems(ctx, &awsefs.DescribeFileSystemsInput{FileSystemId: aws.String(id)})
		if err != nil {
			return false, err
		}
		return len(result.FileSystems) > 0 && result.FileSystems[0].LifeCycleState == efstypes.LifeCycleStateAvailable, nil
	})
}

func (c *efsCreator) waitForMountTargets(ctx context.Context, fsID string) error {
	c.logf("waiting for mount targets of file system %q to become available", fsID)
	return pollUntil(ctx, "waiting for EFS mount targets of "+fsID, func(ctx context.Context) (bool, error) {
		result, err := c.efs.DescribeMountTargets(ctx, &awsefs.DescribeMountTargetsInput{FileSystemId: aws.String(fsID)})
		if err != nil {
			return false, err
		}
		if len(result.MountTargets) == 0 {
			return false, fmt.Errorf("no mount targets found associated with %s filesystem", fsID)
		}
		for _, target := range result.MountTargets {
			if target.LifeCycleState != efstypes.LifeCycleStateAvailable {
				return false, nil
			}
		}
		return true, nil
	})
}

// listOwnedFileSystems lists the cluster's owned EFS file systems, optionally
// only those with the given Name tag. An empty name matches every volume's
// file systems.
func (c *efsCreator) listOwnedFileSystems(ctx context.Context, name string) ([]efstypes.FileSystemDescription, error) {
	var systems []efstypes.FileSystemDescription
	paginator := awsefs.NewDescribeFileSystemsPaginator(c.efs, &awsefs.DescribeFileSystemsInput{})
	for paginator.HasMorePages() {
		result, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("describe EFS file systems: %w", err)
		}
		for _, fs := range result.FileSystems {
			if fs.LifeCycleState == efstypes.LifeCycleStateDeleted {
				continue
			}
			if (name == "" || aws.ToString(fs.Name) == name) && hasEFSTag(fs.Tags, c.clusterTag(), "owned") {
				systems = append(systems, fs)
			}
		}
	}
	return systems, nil
}

// listFileSystemIDs returns the IDs of this volume's file systems.
func (c *efsCreator) listFileSystemIDs(ctx context.Context) ([]string, error) {
	fileSystems, err := c.listOwnedFileSystems(ctx, c.fileSystemName())
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(fileSystems))
	for _, fileSystem := range fileSystems {
		ids = append(ids, aws.ToString(fileSystem.FileSystemId))
	}
	return ids, nil
}

func (c *efsCreator) writeStorageClassAndManifest(fsID, singleZone string) error {
	storageClassAsset := "overlays/aws-efs/testing/sc.yaml"
	if singleZone != "" {
		storageClassAsset = "overlays/aws-efs/testing/sc-single-zone.yaml"
	}
	if err := writeAsset(storageClassAsset, storageClassLocation, map[string]string{"${storageclassname}": c.storageClassName(), "${filesystemid}": fsID, "${zone}": singleZone}); err != nil {
		return err
	}
	return writeAsset("overlays/aws-efs/testing/manifest.yaml", manifestLocation, map[string]string{"${storageclassname}": c.storageClassName()})
}

// deleteFileSystem removes access points and mount targets before deleting
// the file system and waiting for it to disappear.
func (c *efsCreator) deleteFileSystem(ctx context.Context, fsID string) error {
	// EFS accepts file-system deletion only once its access points and mount
	// targets are gone.
	points, err := c.listAccessPoints(ctx, fsID)
	if err != nil {
		return err
	}
	for _, point := range points {
		if _, err := c.efs.DeleteAccessPoint(ctx, &awsefs.DeleteAccessPointInput{AccessPointId: point.AccessPointId}); err != nil && !isNotFound(err) {
			return err
		}
	}
	targets, err := c.listMountTargets(ctx, fsID)
	if err != nil {
		return err
	}
	for _, target := range targets {
		if _, err := c.efs.DeleteMountTarget(ctx, &awsefs.DeleteMountTargetInput{MountTargetId: target.MountTargetId}); err != nil && !isNotFound(err) {
			return err
		}
	}
	// Mount-target network interfaces are asynchronously deleted. Waiting here
	// prevents a transient dependency violation from failing file-system cleanup.
	if err := c.waitForMountTargetsDeleted(ctx, fsID); err != nil {
		return err
	}
	if _, err := c.efs.DeleteFileSystem(ctx, &awsefs.DeleteFileSystemInput{FileSystemId: aws.String(fsID)}); err != nil && !isNotFound(err) {
		return err
	}
	c.logf("waiting for file system %q to be deleted", fsID)
	return pollUntil(ctx, "waiting for EFS file system "+fsID+" to be deleted", func(ctx context.Context) (bool, error) {
		_, err := c.efs.DescribeFileSystems(ctx, &awsefs.DescribeFileSystemsInput{FileSystemId: aws.String(fsID)})
		if isNotFound(err) {
			return true, nil
		}
		if err != nil {
			return false, fmt.Errorf("describe EFS file system %s during deletion: %w", fsID, err)
		}
		return false, nil
	})
}

// waitForMountTargetsDeleted waits until the given mount targets are deleted,
// or all of the file system's targets when none are given. A target counts
// as deleted once it is gone from the listing or reports the deleted state.
func (c *efsCreator) waitForMountTargetsDeleted(ctx context.Context, fsID string, ids ...string) error {
	tracked := sets.New(ids...)
	c.logf("waiting for mount targets of file system %q to be deleted", fsID)
	return pollUntil(ctx, "waiting for mount targets of EFS file system "+fsID+" to be deleted", func(ctx context.Context) (bool, error) {
		targets, err := c.listMountTargets(ctx, fsID)
		if err != nil {
			return false, err
		}
		for _, target := range targets {
			if tracked.Len() > 0 && !tracked.Has(aws.ToString(target.MountTargetId)) {
				// Not one of the targets whose deletion we are waiting for.
				continue
			}
			if target.LifeCycleState != efstypes.LifeCycleStateDeleted {
				return false, nil
			}
		}
		return true, nil
	})
}

// listAccessPoints lists every page of access points of a file system.
func (c *efsCreator) listAccessPoints(ctx context.Context, fsID string) ([]efstypes.AccessPointDescription, error) {
	var points []efstypes.AccessPointDescription
	paginator := awsefs.NewDescribeAccessPointsPaginator(c.efs, &awsefs.DescribeAccessPointsInput{FileSystemId: aws.String(fsID)})
	for paginator.HasMorePages() {
		result, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		points = append(points, result.AccessPoints...)
	}
	return points, nil
}

// listMountTargets lists every page of mount targets of a file system.
func (c *efsCreator) listMountTargets(ctx context.Context, fsID string) ([]efstypes.MountTargetDescription, error) {
	var targets []efstypes.MountTargetDescription
	paginator := awsefs.NewDescribeMountTargetsPaginator(c.efs, &awsefs.DescribeMountTargetsInput{FileSystemId: aws.String(fsID)})
	for paginator.HasMorePages() {
		result, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		targets = append(targets, result.MountTargets...)
	}
	return targets, nil
}

// checkTopology fails when an existing file system cannot serve the requested
// topology: a One Zone file system accepts mount targets only in its own zone,
// so reusing it for another zone, or for all zones, would fail later.
func checkTopology(fs efstypes.FileSystemDescription, singleZone string) error {
	existing := aws.ToString(fs.AvailabilityZoneName)
	if existing == singleZone {
		return nil
	}
	describe := func(zone string) string {
		if zone == "" {
			return "regional"
		}
		return "one zone " + zone
	}
	return fmt.Errorf("existing file system %q is %s, but %s was requested; delete the volume or use matching --single-zone", aws.ToString(fs.FileSystemId), describe(existing), describe(singleZone))
}

func hasEFSTag(tags []efstypes.Tag, key, value string) bool {
	for _, tag := range tags {
		if aws.ToString(tag.Key) == key && aws.ToString(tag.Value) == value {
			return true
		}
	}
	return false
}

// efsPersistentVolumeUsesFileSystem matches PVs served by the EFS CSI driver
// whose volume handle addresses one of the given file systems. EFS handles
// are the file-system ID, optionally followed by "::" and an access-point ID;
// matching the leading segment keeps S3 Files handles (which start with
// "s3files:") from matching.
func efsPersistentVolumeUsesFileSystem(pv *corev1.PersistentVolume, fsIDs sets.Set[string]) bool {
	if pv.Spec.CSI == nil || pv.Spec.CSI.Driver != efsCSIDriverName {
		return false
	}
	handle, _, _ := strings.Cut(pv.Spec.CSI.VolumeHandle, ":")
	return fsIDs.Has(handle)
}
