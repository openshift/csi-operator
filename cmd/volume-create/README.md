# volume-create

`volume-create` is a CLI that provisions the AWS infrastructure and
Kubernetes test inputs needed by CSI driver end-to-end tests. It manages
two kinds of shared-file test volumes:

* **EFS** (`efs`): an encrypted EFS file system, a security group with NFS
  ingress from the cluster network and one mount target per node subnet.
* **S3 Files** (`s3`): a versioned S3 bucket, a helper IAM role assumed by
  the S3 Files service, a file system in that bucket and its mount targets,
  plus the IAM permissions the driver's node and controller credentials
  need to mount it.

Each `create` run writes a StorageClass and a CSI test manifest for the
created volume.

## Building

```shell
make build
./bin/volume-create --help
```

## Commands

| Command | Description |
|---|---|
| `efs create` | Create an EFS test volume and write the StorageClass and test manifest. |
| `efs delete` | Delete this volume's EFS resources. |
| `efs list` | List the EFS volumes of this cluster. |
| `efs status` | Report this volume's EFS resources. |
| `s3 create` | Create S3 Files infrastructure and write the StorageClass and test manifest. |
| `s3 delete` | Delete this volume's S3 Files resources. |
| `s3 list` | List the S3 Files volumes of this cluster. |
| `s3 status` | Report this volume's S3 Files resources. |

### Flags

| Flag | Commands | Description |
|---|---|---|
| `--kubeconfig` | all | Path to the kubeconfig file. Defaults to `KUBECONFIG`, `~/.kube/config` or in-cluster credentials. |
| `--local-aws-creds` | all (persistent) | Use local AWS credentials (env vars or `~/.aws`) instead of the cluster's `kube-system/aws-creds` secret. |
| `--single-zone` | `create` | Restrict the volume to nodes in the given availability zone. |
| `--volume-name` | all | Name of the test volume to manage; see [Volumes](#volumes). |
| `--skip-permissions` | `s3 create`, `s3 delete` | Leave all IAM permission changes to out-of-band management (for example ccoctl on STS clusters). |
| `--stage` | `s3 create` | Select which part of the creation runs; see [Creation stages](#creation-stages). |
| `--force` | `s3 delete` | Delete even while PersistentVolumes or PersistentVolumeClaims still use the volume. |

### Outputs

`create` writes the generated StorageClass and test manifest to the files
named by the `STORAGECLASS_LOCATION` and `MANIFEST_LOCATION` environment
variables. When a variable is unset, the generated file is logged instead.
Parallel volumes must use distinct output paths.

### STS clusters

On STS clusters the `kube-system/aws-creds` secret does not exist, so run
with `--local-aws-creds` and an AWS profile of an account with sufficient
permissions. The EFS driver's credential secrets contain role ARNs there,
and `s3 create` grants the S3 Files policies to those IAM roles instead of
IAM users. The node credential secret is only projected when `NODE_ROLEARN`
is configured; when it is absent, the node permissions are skipped with a
warning. If the account denies `iam:AttachRolePolicy` (for example
installer-restricted QE roles) and the driver role's permissions are managed
out of band — ccoctl already grants the CredentialsRequest permissions as
inline policies — pass `--skip-permissions` to `s3 create` and `s3 delete`
to leave IAM untouched; the driver identities must then already cover
direct S3 reads of the test bucket.

## Creation stages

`s3 create` runs two stages, selected with `--stage`:

* **provision** — the AWS infrastructure: the shared bucket and helper IAM
  role, the volume's file system, its security group and mount targets.
* **integrate** — the cluster integration: granting the node and CSI driver
  identities their permissions, and writing the StorageClass and test
  manifest.

`--stage all` (the default) runs both in one invocation, granting
permissions first so a credentials failure aborts before anything is
provisioned. `--stage integrate` requires an already provisioned volume of
that name. Both stages are idempotent and can be re-run separately, for
example with different credentials or from different jobs. Note that the
provision stage still discovers the VPC and subnets from the cluster's
nodes, so the cluster must exist; access points are created by the CSI
driver during dynamic provisioning, not by this tool.

## Volumes

A cluster can host several parallel test volumes. Pass `--volume-name` to
manage a named volume; without it, the cluster's **default volume** is
addressed, which keeps the historical unsuffixed resource names (existing
setups keep working unchanged).

The value is a short label, not a full resource name: every per-volume
resource name is derived from the cluster's infrastructure name plus the
label, and the StorageClass name from the service prefix plus the label —
see the table below. Volume names must be 1–20 lowercase letters, digits or
hyphens, starting and ending with a letter or digit. Each volume gets its
own file system, security group, mount targets, StorageClass and test
manifest. Run `efs list` or `s3 list` to see the cluster's existing volumes.

| Resource | Default volume | `--volume-name=v2` |
|---|---|---|
| EFS file system (Name tag) | `<infra>-efs` | `<infra>-efs-v2` |
| EFS security group | `<infra>-sg` | `<infra>-sg-v2` |
| S3 Files file system (Name tag) | `<infra>-s3files` | `<infra>-s3files-v2` |
| S3 Files security group | `<infra>-s3files-sg` | `<infra>-s3files-sg-v2` |
| StorageClass | `efs-sc` / `s3files-sc` | `efs-sc-v2` / `s3files-sc-v2` |

### Shared S3 Files infrastructure

An S3 bucket can back multiple file systems, so the S3 Files volumes of a
cluster share one bucket (`<infra>-s3files`), one helper IAM role and their
policies. Only the file system, security group and mount targets are
per volume. Deletion is reference counted: `s3 delete --volume-name=v2`
removes only v2's resources, and the shared bucket, helper role and
policies are removed once the last volume is deleted. Note that deleting
the last volume also empties the bucket.

### Idempotency and cleanup

All operations are idempotent and safe to re-run: `create` reuses existing
resources (and says so) instead of duplicating them, and `delete` tolerates
resources that are already gone. Every created AWS resource is tagged
`kubernetes.io/cluster/<infra>: owned`, which scopes status reporting and
cleanup to this cluster's test infrastructure. Unless `--force` is passed,
`s3 delete` refuses to run while PersistentVolumes or PersistentVolumeClaims
still reference the volume.

## Examples

```shell
# Create the cluster's default S3 Files volume
./bin/volume-create s3 create --kubeconfig $KUBECONFIG

# Create two parallel volumes for concurrent test runs
./bin/volume-create s3 create --volume-name run-a
STORAGECLASS_LOCATION=sc-a.yaml MANIFEST_LOCATION=manifest-a.yaml \
    ./bin/volume-create s3 create --volume-name run-b

# Inspect one volume
./bin/volume-create s3 status --volume-name run-a

# Remove one volume; shared bucket and role survive while others exist
./bin/volume-create s3 delete --volume-name run-a
```

## Implementation

The implementation lives in `pkg/volumecreate`; see its godoc for the
creator lifecycle, the volume model and the resource-sharing rules:

```shell
godoc &
firefox localhost:6060/pkg/github.com/openshift/csi-operator/pkg/volumecreate/
```
