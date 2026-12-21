package volumecreate

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	awsefs "github.com/aws/aws-sdk-go-v2/service/efs"
	efstypes "github.com/aws/aws-sdk-go-v2/service/efs/types"
	"github.com/aws/aws-sdk-go-v2/service/s3files"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	kubeclient "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestCreatorRequestsPropagateContext(t *testing.T) {
	for _, backend := range []string{"efs", "s3"} {
		t.Run(backend, func(t *testing.T) {
			type contextKey struct{}
			ctx, cancel := context.WithCancel(context.WithValue(context.Background(), contextKey{}, "test"))
			defer cancel()
			cfg := reviewConfig(t)
			requests := 0
			cfg.HTTPClient = reviewHTTPClient(func(req *http.Request) (*http.Response, error) {
				requests++
				if req.Context().Value(contextKey{}) != "test" {
					t.Error("AWS request did not receive the caller's context")
				}
				cancel()
				return nil, req.Context().Err()
			})
			var err error
			if backend == "efs" {
				c := &efsCreator{efs: awsefs.NewFromConfig(cfg)}
				_, err = c.listOwnedFileSystems(ctx, "")
			} else {
				c := &s3FilesCreator{s3FilesInfra: &s3FilesInfra{genericCreator: &genericCreator{}, s3files: s3files.NewFromConfig(cfg)}}
				_, err = c.listOwnedFileSystems(ctx, "")
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("ownedFileSystems() = %v, want context.Canceled", err)
			}
			if requests != 1 {
				t.Fatalf("received %d requests, want 1", requests)
			}
		})
	}
}

func TestEFSStatusWithoutResources(t *testing.T) {
	cfg := reviewConfig(t,
		reviewResponse{operation: "GET /2015-02-01/file-systems", status: 200, body: `{"FileSystems":[]}`},
		reviewResponse{operation: "DescribeSecurityGroups", status: 200, body: `<DescribeSecurityGroupsResponse><securityGroupInfo/></DescribeSecurityGroupsResponse>`},
	)
	c := &efsCreator{
		genericCreator: &genericCreator{infraName: "test", ec2: ec2.NewFromConfig(cfg), kube: emptyKubeClient(t)},
		efs:            awsefs.NewFromConfig(cfg),
	}
	if err := c.Status(context.Background()); err != nil {
		t.Fatalf("status() = %v", err)
	}
}

// emptyKubeClient returns a client whose PV and PVC lists are always empty.
func emptyKubeClient(t *testing.T) *kubeclient.Clientset {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"v1","items":[]}`))
	}))
	t.Cleanup(server.Close)
	client, err := kubeclient.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestWriteStorageClassAndManifestMatchesAssets(t *testing.T) {
	dir := t.TempDir()
	storageClass := filepath.Join(dir, "sc.yaml")
	manifest := filepath.Join(dir, "manifest.yaml")
	t.Setenv(storageClassLocation, storageClass)
	t.Setenv(manifestLocation, manifest)

	c := &efsCreator{}
	if err := c.writeStorageClassAndManifest("fs-1234", "us-east-1a"); err != nil {
		t.Fatal(err)
	}
	gotStorageClass, err := os.ReadFile(storageClass)
	if err != nil {
		t.Fatal(err)
	}
	gotManifest, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	wantStorageClass := `kind: StorageClass
apiVersion: storage.k8s.io/v1
metadata:
  name: efs-sc
provisioner: efs.csi.aws.com
mountOptions:
  - tls
parameters:
  provisioningMode: efs-ap
  fileSystemId: fs-1234
  directoryPerms: "700"
  basePath: "/dynamic_provisioning"
allowedTopologies:
- matchLabelExpressions:
  - key: topology.kubernetes.io/zone
    values:
    - us-east-1a
volumeBindingMode: WaitForFirstConsumer
`
	wantManifest := `StorageClass:
  FromExistingClassName: efs-sc
SnapshotClass:
  FromName: true
DriverInfo:
  Name: efs.csi.aws.com
  SupportedSizeRange:
    Min: 1Gi
    Max: 64Ti
  Capabilities:
    persistence: true
    fsGroup: false
    block: false
    exec: true
    volumeLimits: false
    controllerExpansion: false
    nodeExpansion: false
    snapshotDataSource: false
    RWX: true
    topology: false
    multiplePVsSameID: true
`
	if string(gotStorageClass) != wantStorageClass {
		t.Errorf("StorageClass differs from the EFS test asset:\n%s", gotStorageClass)
	}
	if string(gotManifest) != wantManifest {
		t.Errorf("manifest differs from the EFS test asset:\n%s", gotManifest)
	}
}

func TestHasEFSTag(t *testing.T) {
	tags := []efstypes.Tag{{Key: aws.String("kubernetes.io/cluster/test"), Value: aws.String("owned")}}
	if !hasEFSTag(tags, "kubernetes.io/cluster/test", "owned") {
		t.Fatal("expected ownership tag to match")
	}
	if hasEFSTag(tags, "kubernetes.io/cluster/test", "shared") {
		t.Fatal("unexpected ownership tag match")
	}
}

func TestClusterTag(t *testing.T) {
	if got, want := clusterTag("test-cluster"), "kubernetes.io/cluster/test-cluster"; got != want {
		t.Fatalf("clusterTag() = %q, want %q", got, want)
	}
}

func TestCheckTopology(t *testing.T) {
	regional := efstypes.FileSystemDescription{FileSystemId: aws.String("fs-1")}
	oneZone := efstypes.FileSystemDescription{FileSystemId: aws.String("fs-2"), AvailabilityZoneName: aws.String("us-east-1a")}
	for _, test := range []struct {
		name string
		fs   efstypes.FileSystemDescription
		zone string
		want string
	}{
		{name: "regional for regional", fs: regional},
		{name: "one zone for same zone", fs: oneZone, zone: "us-east-1a"},
		{name: "one zone for all zones", fs: oneZone, want: "one zone us-east-1a, but regional was requested"},
		{name: "one zone for other zone", fs: oneZone, zone: "us-east-1b", want: "one zone us-east-1a, but one zone us-east-1b was requested"},
		{name: "regional for one zone", fs: regional, zone: "us-east-1a", want: "regional, but one zone us-east-1a was requested"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := checkTopology(test.fs, test.zone)
			if test.want == "" && err != nil {
				t.Fatalf("checkTopology() = %v, want reuse", err)
			}
			if test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("checkTopology() = %v, want error containing %q", err, test.want)
			}
		})
	}
}

// TestEFSCreateMountTargetsIgnoresDeletingTargets verifies that a mount target
// that is being deleted does not count as serving its subnet, while an
// available one does, and that a target still being deleted is awaited
// before its subnet gets a new one; the scripted server fails on unexpected
// requests.
func TestEFSCreateMountTargetsIgnoresDeletingTargets(t *testing.T) {
	for _, test := range []struct {
		name  string
		state string
		want  bool
	}{
		{name: "deleting target is awaited and replaced", state: "deleting", want: true},
		{name: "deleted target is replaced", state: "deleted", want: true},
		{name: "available target is reused", state: "available", want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			responses := []reviewResponse{{operation: "GET /2015-02-01/mount-targets", status: 200, body: `{"MountTargets":[{"MountTargetId":"fsmt-1","SubnetId":"subnet-a","FileSystemId":"fs-1","LifeCycleState":"` + test.state + `"}]}`}}
			if test.state == "deleting" {
				// The wait for the deleting target must finish within its
				// first poll; the available target beside it is not tracked
				// and must not keep the wait polling.
				responses = append(responses, reviewResponse{operation: "GET /2015-02-01/mount-targets", status: 200, body: `{"MountTargets":[{"MountTargetId":"fsmt-1","SubnetId":"subnet-a","FileSystemId":"fs-1","LifeCycleState":"deleted"},{"MountTargetId":"fsmt-3","SubnetId":"subnet-b","FileSystemId":"fs-1","LifeCycleState":"available"}]}`})
			}
			if test.want {
				responses = append(responses, reviewResponse{operation: "POST /2015-02-01/mount-targets", status: 200, body: `{"MountTargetId":"fsmt-2"}`})
			}
			c := &efsCreator{genericCreator: &genericCreator{infraName: "test"}, efs: awsefs.NewFromConfig(reviewConfig(t, responses...))}
			if err := c.createMountTargets(context.Background(), "fs-1", "sg-1", []string{"subnet-a"}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestEFSPersistentVolumeUsesFileSystem(t *testing.T) {
	pv := func(driver, handle string) *corev1.PersistentVolume {
		return &corev1.PersistentVolume{Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: driver, VolumeHandle: handle}}}}
	}
	fsIDs := sets.New("fs-target")
	for _, test := range []struct {
		name string
		pv   *corev1.PersistentVolume
		want bool
	}{
		{name: "plain handle", pv: pv(efsCSIDriverName, "fs-target"), want: true},
		{name: "access-point handle", pv: pv(efsCSIDriverName, "fs-target::fsap-1"), want: true},
		{name: "other file system", pv: pv(efsCSIDriverName, "fs-other"), want: false},
		{name: "s3files handle of same file system", pv: pv(efsCSIDriverName, "s3files:fs-target:/ap"), want: false},
		{name: "other driver", pv: pv("other.csi.example", "fs-target"), want: false},
	} {
		if got := efsPersistentVolumeUsesFileSystem(test.pv, fsIDs); got != test.want {
			t.Errorf("%s: efsPersistentVolumeUsesFileSystem() = %v, want %v", test.name, got, test.want)
		}
	}
}
