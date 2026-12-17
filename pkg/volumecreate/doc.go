// Package volumecreate creates the AWS infrastructure and Kubernetes test
// inputs used by CSI driver end-to-end tests.
//
// The volume-create command manages two kinds of shared-file test volumes,
// each implemented by one Creator: EFS file systems (efs.go) and S3 Files
// file systems (s3files.go). Every creator follows the same lifecycle:
//
//   - Init connects to the cluster, loads AWS credentials and derives all
//     resource names from the cluster's infrastructure name.
//   - Create provisions the AWS resources, waits for them to become usable
//     and writes the StorageClass and CSI test manifest. The S3 Files
//     creator can run these parts as separate provisioning and integration
//     stages.
//   - Status reports the resources of one volume without modifying them.
//   - Delete removes one volume's resources, refusing while Kubernetes
//     workloads still use them unless forced.
//   - List reports the volumes that exist in the cluster.
//
// # Volumes
//
// A cluster can host several parallel test volumes, identified by the
// optional volume name (the --volume-name flag). The name is a short label
// rather than a full resource name: every per-volume resource name is
// derived from the cluster's infrastructure name plus the label, and the
// StorageClass name from the service prefix plus the label. The unnamed
// default volume keeps the historical unsuffixed names, so existing
// installations keep working. Volumes are independent: each gets its own
// file system, security group, mount targets, StorageClass and test
// manifest.
//
// # Shared and per-volume resources
//
// EFS keeps every resource per volume: the file system (identified by its
// Name tag <infraName>-efs[-<volume>]), its security group and its mount
// targets.
//
// S3 Files volumes all live in one shared bucket, because an S3 bucket can
// back multiple file systems. The bucket, the helper IAM role that the S3
// Files service assumes, its bucket policy and the direct-read policy are
// shared by every volume of the cluster; the file system (identified by its
// Name tag), security group and mount targets are per volume. Shared
// resources are reference counted: deleting a volume removes only that
// volume's resources, and the bucket, helper role and shared policies are
// removed once the cluster's last volume is deleted.
//
// # Idempotency and cleanup
//
// All operations are idempotent and safe to re-run: existing resources are
// reused (and reported) instead of duplicated, and deletions tolerate
// resources that are already gone. Every created AWS resource is tagged
// kubernetes.io/cluster/<infraName>: owned, which scopes both status
// reporting and cleanup to this cluster's test infrastructure.
//
// # Credentials and outputs
//
// AWS credentials are read from the kube-system/aws-creds secret, or from
// the local environment when requested. The generated StorageClass and
// test manifest are written to the files named by the STORAGECLASS_LOCATION
// and MANIFEST_LOCATION environment variables, or logged when unset.
package volumecreate
