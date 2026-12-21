# AWS CSI test volume creator

`volume-create` provisions the AWS infrastructure and the Kubernetes test artifacts (a
StorageClass and a CSI test manifest) that CSI driver end-to-end tests need. It manages two kinds
of shared-file test volumes:

* **EFS** (`efs`): an encrypted EFS file system, a security group with NFS ingress from the
  cluster network and one mount target per node subnet.
* **S3 Files** (`s3`): a versioned S3 bucket, a helper IAM role assumed by the S3 Files service,
  a file system in that bucket with its security group and mount targets, plus the IAM
  permissions the driver's node and controller identities need to mount it.

Build the binary or image with:

```shell
go build -o bin/volume-create ./cmd/volume-create
podman build -f Dockerfile.volume_create -t volume-create:latest .
```

The image includes EFS descriptors at `/usr/share/aws-efs-csi-driver/` and S3 Files descriptors
at `/usr/share/aws-s3files-csi-driver/`. The implementation lives in `pkg/volumecreate`.

## Credentials and the cluster

The command uses AWS credentials from the cluster (`kube-system/aws-creds`) by default. That
secret exists on clusters with mint or passthrough credentials. Use `--local-aws-creds` to use the
normal local AWS credential chain (`AWS_PROFILE`, environment variables, SSO) instead; it is
required on STS clusters, which have no such secret. This changes only the credentials used by the
tool. The region and the infrastructure name that all resource names derive from are always read
from the cluster.

Each operation accepts `--kubeconfig`, which overrides `KUBECONFIG` and the default client-go
configuration discovery. Without it, the command loads `KUBECONFIG` (including merged files) or
`~/.kube/config`, falling back to in-cluster credentials when no configuration is available.

```shell
export KUBECONFIG=/path/to/kubeconfig

# Non-STS cluster: the credentials come from the cluster
./bin/volume-create efs create

# STS cluster: the credentials come from the local AWS chain
AWS_PROFILE=my-profile ./bin/volume-create --local-aws-creds efs create
```

`--local-aws-creds` is a global flag and may be placed before or after the subcommand. The
examples in the rest of this document are written for a non-STS cluster; on an STS cluster, add
`AWS_PROFILE=...` and `--local-aws-creds` to them, as above.

## Commands

| Command | Description |
|---|---|
| `efs create` / `s3 create` | Create a test volume and write the StorageClass and test manifest. |
| `efs delete` / `s3 delete` | Delete the volume's resources. |
| `efs list` / `s3 list` | List the cluster's volumes. |
| `efs status` / `s3 status` | Report the volume's resources. |

| Flag | Commands | Description |
|---|---|---|
| `--kubeconfig` | all | Path to the kubeconfig file. |
| `--local-aws-creds` | all | Use local AWS credentials instead of the cluster's `aws-creds` secret. |
| `--single-zone` | `create` | Restrict the volume to the given availability zone. |
| `--volume-name` | `create`, `delete`, `status` | Label of the test volume to manage; see [Volumes](#volumes). |
| `--stage` | `s3 create` | Which part of the creation runs; see [Creation stages](#creation-stages). |
| `--skip-permissions` | `s3 create`, `s3 delete` | Leave the node and driver permission grants to out-of-band management; see [STS clusters](#sts-clusters). |
| `--force` | `efs delete`, `s3 delete` | Delete even while PersistentVolumes or PersistentVolumeClaims still use the volume. |

`create` writes the StorageClass and the test manifest to the files named by the
`STORAGECLASS_LOCATION` and `MANIFEST_LOCATION` environment variables, and logs them when a
variable is unset. Parallel volumes must use distinct output paths.

```shell
STORAGECLASS_LOCATION=sc.yaml MANIFEST_LOCATION=manifest.yaml ./bin/volume-create s3 create

./bin/volume-create s3 list
./bin/volume-create s3 status
./bin/volume-create s3 delete
```

## Volumes

A cluster can host several parallel test volumes. Pass `--volume-name` to manage a named volume;
without it, the cluster's **default volume** is addressed, which keeps the historical unsuffixed
resource names.

The value is a short label, not a resource name: resource names are derived from the cluster's
infrastructure name plus the label, as shown below. Labels are 1-20 lowercase letters, digits or
hyphens, starting and ending with a letter or digit. Each volume has its own file system,
security group, mount targets, StorageClass and test manifest.

| Resource | Default volume | `--volume-name=v2` |
|---|---|---|
| EFS file system (Name tag) | `<infra>-efs` | `<infra>-efs-v2` |
| EFS security group | `<infra>-sg` | `<infra>-sg-v2` |
| S3 Files file system (Name tag) | `<infra>-s3files` | `<infra>-s3files-v2` |
| S3 Files security group | `<infra>-s3files-sg` | `<infra>-s3files-sg-v2` |
| StorageClass | `efs-sc` / `s3files-sc` | `efs-sc-v2` / `s3files-sc-v2` |

```shell
STORAGECLASS_LOCATION=sc-a.yaml MANIFEST_LOCATION=manifest-a.yaml \
  ./bin/volume-create s3 create --volume-name run-a
STORAGECLASS_LOCATION=sc-b.yaml MANIFEST_LOCATION=manifest-b.yaml \
  ./bin/volume-create s3 create --volume-name run-b

./bin/volume-create s3 list
./bin/volume-create s3 status --volume-name run-a
```

### Shared S3 Files infrastructure

An S3 bucket can back several file systems, so all S3 Files volumes of a cluster share one bucket
(`<infra>-s3files`), one helper IAM role (`<infra>-s3files-role`) and their policies. Only the
file system, security group and mount targets are per volume. Each new file system is scoped to
its own key prefix in the bucket, `volumes/<label>/` (`volumes/_default/` for the default volume),
so the same path in two volumes never refers to the same S3 object. File systems created before
prefixes were introduced keep the scope they were created with.

`s3 delete --volume-name=v2` removes only v2's resources. The shared bucket, helper role and
policies are removed once no file system uses the bucket any more, including file systems that
this tool did not create. Deleting the last volume empties the bucket.

```shell
# run-b still uses the bucket: only run-a's file system, security group and mount targets go
./bin/volume-create s3 delete --volume-name run-a

# the last volume: its resources and the shared bucket, helper role and policies go
./bin/volume-create s3 delete --volume-name run-b
```

## Creation stages

`s3 create` has two stages, selected with `--stage`:

* **provision**: the AWS infrastructure: the shared bucket and helper role, the volume's file
  system, its security group and mount targets. The VPC and subnets are discovered from the
  cluster's nodes, and `--single-zone` selects the subnets that get mount targets.
* **integrate**: the cluster integration: granting the node and driver identities their
  permissions, and writing the StorageClass and test manifest. It creates no AWS resources and
  `--single-zone` does not apply to it. It fails, asking for a provisioning rerun, unless the
  file system and all of its mount targets are available.

`--stage all` (the default) runs both in one invocation. It grants permissions first, so a
credentials failure aborts before anything is provisioned. The stages are idempotent and can be
run separately, for example from different jobs with different credentials. Access points are
created by the CSI driver during dynamic provisioning, not by this tool.

```shell
# Only the bucket, helper role, file system, security group and mount targets
./bin/volume-create s3 create --stage provision

# Later: the permission grants, and the StorageClass and test manifest. Add --skip-permissions
# when the driver roles already carry their permissions (see STS clusters below).
./bin/volume-create s3 create --stage integrate
```

## IAM permissions

S3 Files requires an installed EFS CSI driver whose `mount.s3files` helper authenticates as the
CSI identity. The tool grants these to the identities of the EFS driver's credential secrets
(`aws-efs-cloud-credentials`, `node-aws-efs-cloud-credentials`):

* the controller and node identities: the S3 Files managed policies and an inline policy that
  allows direct reads of the shared bucket (`<infra>-s3files-direct-read`);
* the nodes' instance roles: the S3 Files CSI driver policy and the same inline policy. Client
  permissions are deliberately not granted to instance roles.

Grants that are already in place are left alone, so permissions pre-granted by an administrator
keep working on accounts whose credentials cannot attach policies. On non-STS clusters the
cluster's credentials can manage IAM, so a plain `s3 create` grants everything and `s3 delete`
revokes it.

### STS clusters

On STS clusters `kube-system/aws-creds` does not exist, so use `--local-aws-creds`. The driver's
credential secrets hold role ARNs instead of access keys, and the tool grants to those IAM roles
instead of IAM users. The node secret only exists when `NODE_ROLEARN` is configured; when it is
absent, the node identity is skipped with a log message.

When the profile may attach IAM policies, the tool grants the permissions to the driver's roles
like it does to users on non-STS clusters:

```shell
AWS_PROFILE=my-profile ./bin/volume-create --local-aws-creds s3 create
AWS_PROFILE=my-profile ./bin/volume-create --local-aws-creds s3 delete
```

If the account denies `iam:AttachRolePolicy` (for example installer-restricted roles) and the
driver roles already carry their permissions, for instance as the inline policies ccoctl creates
from the CredentialsRequests, pass `--skip-permissions` to `s3 create` and `s3 delete`. It skips
the grants and revocations for the node instance roles and the driver identities, and makes no
IAM calls for them. The helper role and its bucket policy are still created and deleted by the
tool. The driver identities must then also allow direct reads of the test bucket, which ccoctl
cannot pre-provision because the bucket name is generated per cluster.

```shell
AWS_PROFILE=my-profile ./bin/volume-create --local-aws-creds s3 create --skip-permissions
AWS_PROFILE=my-profile ./bin/volume-create --local-aws-creds s3 delete --skip-permissions
```

## Idempotency and cleanup

Operations are idempotent and safe to rerun: `create` reuses existing resources instead of
duplicating them, and `delete` tolerates resources that are already gone.

Ownership is established differently per resource:

* The file systems and security groups carry the tag `kubernetes.io/cluster/<infra>: owned`.
  Status, list and delete act only on resources with that tag and the volume's name; a security
  group of the same name without the tag is neither reused nor deleted.
* The shared S3 bucket is tagged when the tool creates it; the helper IAM role is not. Both
  are found by their deterministic names, so do not use a cluster whose infrastructure name
  makes them collide with an unrelated bucket or role: the last `s3 delete` empties the bucket
  it finds.

Unless `--force` is passed, `delete` refuses to run while PersistentVolumes or
PersistentVolumeClaims still use the volume. The check is a snapshot, so a volume must not be
provisioned against concurrently with its deletion; likewise do not run `s3 delete` for the last
volume while another `s3 create` for the same cluster is running.
