package volumecreate

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3files"
	s3filestypes "github.com/aws/aws-sdk-go-v2/service/s3files/types"
	"github.com/aws/smithy-go"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestServiceTrustPolicyIsScopedToFileSystems(t *testing.T) {
	policy, err := json.Marshal(serviceTrustPolicy("123456789012", "us-east-1"))
	if err != nil {
		t.Fatal(err)
	}
	want := "arn:aws:s3files:us-east-1:123456789012:file-system/*"
	if !strings.Contains(string(policy), want) {
		t.Fatalf("trust policy does not contain %q: %s", want, policy)
	}
}

func TestDirectReadPolicyIsBucketScoped(t *testing.T) {
	policy, err := json.Marshal(directReadPolicy("test-bucket"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(policy), "arn:aws:s3:::test-bucket/*") {
		t.Fatalf("policy is not scoped to test-bucket: %s", policy)
	}
}

func TestBoundedName(t *testing.T) {
	if got := boundedName("abcdef", 4); got != "abcd" {
		t.Fatalf("got %q", got)
	}
}

func TestHasTag(t *testing.T) {
	tags := []s3filestypes.Tag{{Key: aws.String("kubernetes.io/cluster/test"), Value: aws.String("owned")}}
	if !hasTag(tags, "kubernetes.io/cluster/test", "owned") {
		t.Fatal("expected ownership tag to match")
	}
	if hasTag(tags, "kubernetes.io/cluster/test", "shared") {
		t.Fatal("unexpected ownership tag match")
	}
}

func TestCleanupWorkloads(t *testing.T) {
	className := s3filesStorageClassName
	workloads := checkWorkloads(
		[]corev1.PersistentVolume{
			{ObjectMeta: metav1.ObjectMeta{Name: "s3files-pv"}, Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: efsCSIDriverName, VolumeHandle: "s3files:fs-target:/access-point"}}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "other-driver"}, Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "other.csi.example", VolumeHandle: "s3files:fs-target"}}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "other-filesystem"}, Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: efsCSIDriverName, VolumeHandle: "s3files:fs-other"}}}},
		},
		[]corev1.PersistentVolumeClaim{
			{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "s3files-pvc"}, Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: &className}},
			{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "other-pvc"}},
		},
		[]string{"fs-target"},
		s3filesStorageClassName,
		s3filesPersistentVolumeUsesFileSystem,
	)
	want := []string{"PersistentVolume/s3files-pv", "PersistentVolumeClaim/test/s3files-pvc"}
	if len(workloads) != len(want) {
		t.Fatalf("got %v, want %v", workloads, want)
	}
	for i := range want {
		if workloads[i] != want[i] {
			t.Fatalf("got %v, want %v", workloads, want)
		}
	}
}

type reviewHTTPClient func(*http.Request) (*http.Response, error)

func (f reviewHTTPClient) Do(req *http.Request) (*http.Response, error) { return f(req) }

type reviewResponse struct {
	operation string
	status    int
	body      string
	check     func(*http.Request)
}

// reviewConfig provides scripted SDK responses without contacting AWS.
func reviewConfig(t *testing.T, responses ...reviewResponse) aws.Config {
	t.Helper()
	next := 0
	t.Cleanup(func() {
		if next != len(responses) {
			t.Errorf("received %d requests, want %d", next, len(responses))
		}
	})
	return aws.Config{
		Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), RetryMaxAttempts: 1,
		HTTPClient: reviewHTTPClient(func(req *http.Request) (*http.Response, error) {
			if next == len(responses) {
				t.Errorf("unexpected request: %s %s", req.Method, req.URL)
				return nil, fmt.Errorf("unexpected request")
			}
			response := responses[next]
			next++
			operation := req.Method + " " + req.URL.Path
			if strings.Contains(req.Header.Get("Content-Type"), "x-www-form-urlencoded") {
				body, err := io.ReadAll(req.Body)
				if err != nil {
					t.Fatal(err)
				}
				values, err := url.ParseQuery(string(body))
				if err != nil {
					t.Fatal(err)
				}
				operation = values.Get("Action")
				req.Body = io.NopCloser(strings.NewReader(string(body)))
			}
			if operation != response.operation {
				t.Errorf("operation = %q, want %q", operation, response.operation)
			}
			if response.check != nil {
				response.check(req)
			}
			return &http.Response{StatusCode: response.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(response.body)), Request: req}, nil
		}),
	}
}

// TestCreateRoleLookupErrors ensures lookup failures cannot trigger role creation.
func TestCreateRoleLookupErrors(t *testing.T) {
	for _, code := range []string{"AccessDenied", "Throttling"} {
		t.Run(code, func(t *testing.T) {
			cfg := reviewConfig(t, reviewResponse{operation: "GetRole", status: 403, body: "<ErrorResponse><Error><Code>" + code + "</Code><Message>lookup failed</Message></Error></ErrorResponse>"})
			c := &s3FilesCreator{s3FilesInfra: &s3FilesInfra{genericCreator: &genericCreator{region: cfg.Region, infraName: "test", iam: iam.NewFromConfig(cfg)}}}
			_, err := c.createRole(context.Background(), "123456789012")
			if err == nil || !strings.Contains(err.Error(), "get role test-s3files-role") {
				t.Fatalf("expected lookup error, got %v", err)
			}
		})
	}
}

// TestIAMPropagationErrors separates transient role visibility from permanent failures.
func TestIAMPropagationErrors(t *testing.T) {
	for _, test := range []struct {
		code, message string
		want          bool
	}{
		{"ValidationException", "IAM role is still propagating", true},
		{"ResourceNotFoundException", "IAM role not found", true},
		{"ValidationException", "IAM role is not yet available", true},
		{"AccessDeniedException", "Not authorized to pass role", false},
		{"ValidationException", "Role trust policy is invalid", false},
		{"ValidationException", "Unable to assume role", false},
		{"ResourceNotFoundException", "Bucket not found", false},
	} {
		t.Run(test.message, func(t *testing.T) {
			err := fmt.Errorf("wrapped: %w", &smithy.GenericAPIError{Code: test.code, Message: test.message})
			if got := isIAMPropagationError(err); got != test.want {
				t.Fatalf("isIAMPropagationError() = %v, want %v", got, test.want)
			}
		})
	}
}

// TestCreateFileSystemRetry verifies the SDK request is retried only for propagation.
func TestCreateFileSystemRetry(t *testing.T) {
	for _, transient := range []bool{false, true} {
		t.Run(fmt.Sprint(transient), func(t *testing.T) {
			message := "Role trust policy is invalid"
			if transient {
				message = "IAM role is still propagating"
			}
			responses := []reviewResponse{
				{operation: "GET /file-systems", status: 200, body: `{}`},
				{operation: "PUT /file-systems", status: 400, body: `{"__type":"ValidationException","message":"` + message + `"}`},
			}
			if transient {
				responses = append(responses,
					reviewResponse{operation: "PUT /file-systems", status: 201, body: `{"fileSystemId":"fs-test"}`},
					reviewResponse{operation: "GET /file-systems/fs-test", status: 200, body: `{"status":"available"}`})
			}
			cfg := reviewConfig(t, responses...)
			c := &s3FilesCreator{s3FilesInfra: &s3FilesInfra{genericCreator: &genericCreator{infraName: "test"}, s3files: s3files.NewFromConfig(cfg)}}
			id, err := c.createFileSystem(context.Background(), "arn:aws:iam::123456789012:role/test")
			if transient && (err != nil || id != "fs-test") {
				t.Fatalf("createFileSystem() = %q, %v", id, err)
			}
			if !transient && (err == nil || !strings.Contains(err.Error(), message)) {
				t.Fatalf("expected permanent error, got %v", err)
			}
		})
	}
}

// TestDriverIdentities verifies which driver secrets are mandatory: granting
// needs the controller identity, while revoking tolerates driver secrets that
// no longer exist so teardown can finish.
func TestDriverIdentities(t *testing.T) {
	stsSecret := map[string][]byte{"credentials": []byte("[default]\nrole_arn = arn:aws:iam::123456789012:role/controller-role\nweb_identity_token_file = /token\n")}
	for _, test := range []struct {
		name              string
		secrets           map[string]map[string][]byte
		requireController bool
		wantErr           bool
		wantKinds         []string
	}{
		{name: "revoke without any driver secret", secrets: nil, requireController: false, wantKinds: nil},
		{name: "grant without controller secret fails", secrets: nil, requireController: true, wantErr: true},
		{name: "grant with controller only", secrets: map[string]map[string][]byte{"aws-efs-cloud-credentials": stsSecret}, requireController: true, wantKinds: []string{"controller"}},
		{name: "revoke with controller only", secrets: map[string]map[string][]byte{"aws-efs-cloud-credentials": stsSecret}, requireController: false, wantKinds: []string{"controller"}},
		{name: "revoke with node only", secrets: map[string]map[string][]byte{"node-aws-efs-cloud-credentials": stsSecret}, requireController: false, wantKinds: []string{"node"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			infra := &s3FilesInfra{genericCreator: &genericCreator{infraName: "test", kube: secretKubeClient(t, test.secrets), iam: iam.NewFromConfig(reviewConfig(t))}}
			got, err := infra.driverIdentities(context.Background(), test.requireController)
			if (err != nil) != test.wantErr {
				t.Fatalf("driverIdentities() error = %v, want error %v", err, test.wantErr)
			}
			var kinds []string
			for kind := range got {
				kinds = append(kinds, kind)
			}
			slices.Sort(kinds)
			if !slices.Equal(kinds, test.wantKinds) {
				t.Fatalf("driverIdentities() kinds = %v, want %v", kinds, test.wantKinds)
			}
		})
	}
}

// TestWaitForMountTargetsDeletedCountsDeletedAsGone verifies that a mount
// target still listed with a deleted status counts as gone; the scripted
// server fails on any further request, so the wait must finish within its
// first poll. A deleting target, by contrast, must keep the wait polling.
func TestWaitForMountTargetsDeletedCountsDeletedAsGone(t *testing.T) {
	c := &s3FilesCreator{s3FilesInfra: s3FilesInfraWith(t, reviewResponse{
		operation: "GET /mount-targets",
		status:    200,
		body:      `{"mountTargets":[{"mountTargetId":"mt-1","status":"deleted"}]}`,
	})}
	if err := c.waitForMountTargetsDeleted(context.Background(), "fs-1"); err != nil {
		t.Fatalf("waitForMountTargetsDeleted() = %v, want the deleted target counted as gone", err)
	}
}

// TestS3FilesCreateMountTargetsIgnoresGoingAwayTargets verifies that a mount
// target in the deleting or deleted state does not count as serving its
// subnet, while an available one does, and that a target still being deleted
// is awaited before its subnet gets a new one.
func TestS3FilesCreateMountTargetsIgnoresGoingAwayTargets(t *testing.T) {
	for _, test := range []struct {
		name  string
		state string
	}{
		{name: "deleting target is awaited and replaced", state: "deleting"},
		{name: "deleted target is replaced", state: "deleted"},
		{name: "available target is reused", state: "available"},
	} {
		t.Run(test.name, func(t *testing.T) {
			// createMountTargets ends by waiting for one available target.
			available := reviewResponse{operation: "GET /mount-targets", status: 200, body: `{"mountTargets":[{"mountTargetId":"mt-2","subnetId":"subnet-a","status":"available"}]}`}
			responses := []reviewResponse{{operation: "GET /mount-targets", status: 200, body: `{"mountTargets":[{"mountTargetId":"mt-1","subnetId":"subnet-a","status":"` + test.state + `"}]}`}}
			if test.state == "deleting" {
				// The wait for the deleting target must finish within its
				// first poll; the available target beside it is not tracked
				// and must not keep the wait polling.
				responses = append(responses, reviewResponse{operation: "GET /mount-targets", status: 200, body: `{"mountTargets":[{"mountTargetId":"mt-1","subnetId":"subnet-a","status":"deleted"},{"mountTargetId":"mt-3","subnetId":"subnet-b","status":"available"}]}`})
			}
			if test.state != "available" {
				responses = append(responses, reviewResponse{operation: "PUT /mount-targets", status: 200, body: `{"mountTargetId":"mt-2"}`})
			}
			responses = append(responses, available)
			c := &s3FilesCreator{s3FilesInfra: s3FilesInfraWith(t, responses...)}
			if err := c.createMountTargets(context.Background(), "fs-1", "sg-1", []string{"subnet-a"}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestS3FilesDeleteFileSystemToleratesGoneFileSystem verifies that deleting
// a file system that a concurrent run already removed is not an error: the
// delete call's not-found result is skipped and the wait below completes on
// the same response.
func TestS3FilesDeleteFileSystemToleratesGoneFileSystem(t *testing.T) {
	notFound := `{"__type":"ResourceNotFoundException","message":"not found"}`
	c := &s3FilesCreator{s3FilesInfra: s3FilesInfraWith(t,
		reviewResponse{operation: "GET /access-points", status: 200, body: `{"accessPoints":[]}`},
		reviewResponse{operation: "GET /mount-targets", status: 200, body: `{"mountTargets":[]}`},
		reviewResponse{operation: "GET /mount-targets", status: 200, body: `{"mountTargets":[]}`},
		reviewResponse{operation: "DELETE /file-systems/fs-1", status: 404, body: notFound},
		reviewResponse{operation: "GET /file-systems/fs-1", status: 404, body: notFound},
	)}
	if err := c.deleteFileSystem(context.Background(), "fs-1"); err != nil {
		t.Fatalf("deleteFileSystem() = %v, want the gone file system tolerated", err)
	}
}

// TestGrantClusterAccessSkipped verifies that skipPermissions performs no API
// calls at all: the review server fails on any request.
func TestGrantClusterAccessSkipped(t *testing.T) {
	cfg := reviewConfig(t)
	c := &s3FilesCreator{s3FilesInfra: &s3FilesInfra{genericCreator: &genericCreator{infraName: "test", iam: iam.NewFromConfig(cfg)}, skipPermissions: true}}
	if err := c.grantClusterAccess(context.Background(), nil); err != nil {
		t.Fatalf("grantClusterAccess() = %v, want skipped without calls", err)
	}
}

// TestGrantPermissionsSkipsExistingGrants verifies that fully pre-granted
// identities receive no mutation calls: the review server fails on any
// request other than the expected list and get.
func TestGrantPermissionsSkipsExistingGrants(t *testing.T) {
	credentials := "[default]\nrole_arn = arn:aws:iam::123456789012:role/test-role\nweb_identity_token_file = /token\n"
	policy, err := json.Marshal(directReadPolicy("test-s3files"))
	if err != nil {
		t.Fatal(err)
	}
	attached := ""
	for _, arn := range managedPolicies["controller"] {
		attached += "<member><PolicyName>p</PolicyName><PolicyArn>" + arn + "</PolicyArn></member>"
	}
	cfg := reviewConfig(t,
		reviewResponse{operation: "ListAttachedRolePolicies", status: 200, body: "<ListAttachedRolePoliciesResponse><ListAttachedRolePoliciesResult><IsTruncated>false</IsTruncated><AttachedPolicies>" + attached + "</AttachedPolicies></ListAttachedRolePoliciesResult></ListAttachedRolePoliciesResponse>"},
		reviewResponse{operation: "GetRolePolicy", status: 200, body: "<GetRolePolicyResponse><GetRolePolicyResult><PolicyDocument>" + url.QueryEscape(string(policy)) + "</PolicyDocument></GetRolePolicyResult></GetRolePolicyResponse>"},
	)
	kube := secretKubeClient(t, map[string]map[string][]byte{"aws-efs-cloud-credentials": {"credentials": []byte(credentials)}})
	c := &s3FilesCreator{s3FilesInfra: &s3FilesInfra{genericCreator: &genericCreator{infraName: "test", iam: iam.NewFromConfig(cfg), kube: kube}}}
	if err := c.grantPermissions(context.Background(), nil); err != nil {
		t.Fatalf("grantPermissions() = %v, want no error and no mutations", err)
	}
}

const testFileSystemARN = "arn:aws:s3files:us-east-1:123456789012:file-system/fs-1"

// s3FilesInfraWith returns an infra whose S3 Files client is served by the
// scripted responses; it has no kube or EC2 client, so any use of them panics.
func s3FilesInfraWith(t *testing.T, responses ...reviewResponse) *s3FilesInfra {
	t.Helper()
	return &s3FilesInfra{genericCreator: &genericCreator{infraName: "test"}, s3files: s3files.NewFromConfig(reviewConfig(t, responses...))}
}

// TestBucketInUse verifies that every file system that is not deleted keeps
// the shared bucket alive, including file systems this tool does not own.
func TestBucketInUse(t *testing.T) {
	for _, test := range []struct {
		name string
		body string
		want bool
	}{
		{name: "no file systems", body: `{"fileSystems":[]}`, want: false},
		{name: "only deleted", body: `{"fileSystems":[{"fileSystemId":"fs-1","status":"deleted"}]}`, want: false},
		{name: "unowned available", body: `{"fileSystems":[{"fileSystemId":"fs-1","status":"available"}]}`, want: true},
		{name: "deleting", body: `{"fileSystems":[{"fileSystemId":"fs-1","status":"deleting"}]}`, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			infra := s3FilesInfraWith(t, reviewResponse{operation: "GET /file-systems", status: 200, body: test.body})
			got, err := infra.bucketInUse(context.Background())
			if err != nil || got != test.want {
				t.Fatalf("bucketInUse() = %v, %v, want %v", got, err, test.want)
			}
		})
	}
}

// TestListOwnedFileSystemsSkipsDeleted verifies that deleted file systems that
// are still listed are ignored without resolving their tags; the scripted
// server fails on any further request.
func TestListOwnedFileSystemsSkipsDeleted(t *testing.T) {
	infra := s3FilesInfraWith(t, reviewResponse{operation: "GET /file-systems", status: 200, body: `{"fileSystems":[{"fileSystemId":"fs-1","fileSystemArn":"` + testFileSystemARN + `","status":"deleted"}]}`})
	got, err := infra.listOwnedFileSystems(context.Background(), "")
	if err != nil || len(got) != 0 {
		t.Fatalf("listOwnedFileSystems() = %v, %v, want no file systems", got, err)
	}
}

// TestVerifyProvisioned verifies that integration refuses incomplete volumes.
func TestVerifyProvisioned(t *testing.T) {
	available := reviewResponse{operation: "GET /file-systems/fs-1", status: 200, body: `{"status":"available"}`}
	for _, test := range []struct {
		name      string
		responses []reviewResponse
		want      string
	}{
		{name: "file system creating", responses: []reviewResponse{{operation: "GET /file-systems/fs-1", status: 200, body: `{"status":"creating"}`}}, want: "not available"},
		{name: "no mount targets", responses: []reviewResponse{available, {operation: "GET /mount-targets", status: 200, body: `{"mountTargets":[]}`}}, want: "has no mount targets"},
		{name: "mount target creating", responses: []reviewResponse{available, {operation: "GET /mount-targets", status: 200, body: `{"mountTargets":[{"mountTargetId":"mt-1","status":"creating"}]}`}}, want: "not available"},
		{name: "ready", responses: []reviewResponse{available, {operation: "GET /mount-targets", status: 200, body: `{"mountTargets":[{"mountTargetId":"mt-1","status":"available"}]}`}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := &s3FilesCreator{s3FilesInfra: s3FilesInfraWith(t, test.responses...)}
			err := c.verifyProvisioned(context.Background(), "fs-1")
			if test.want == "" && err != nil {
				t.Fatalf("verifyProvisioned() = %v, want ready", err)
			}
			if test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want) || !strings.Contains(err.Error(), "--stage provision")) {
				t.Fatalf("verifyProvisioned() = %v, want error containing %q and the provision hint", err, test.want)
			}
		})
	}
}

// TestIntegrateSkippingPermissionsNeedsNoClusterDiscovery verifies that the
// integrate stage with out-of-band permissions neither discovers nodes nor
// touches EC2 or IAM: the creator has no kube, EC2 or IAM client, so any such
// call would panic. It must only verify the volume and write the manifests.
func TestIntegrateSkippingPermissionsNeedsNoClusterDiscovery(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(storageClassLocation, filepath.Join(dir, "sc.yaml"))
	t.Setenv(manifestLocation, filepath.Join(dir, "manifest.yaml"))
	infra := s3FilesInfraWith(t,
		reviewResponse{operation: "GET /file-systems", status: 200, body: `{"fileSystems":[{"fileSystemId":"fs-1","fileSystemArn":"` + testFileSystemARN + `","status":"available"}]}`},
		reviewResponse{operation: "GET /resource-tags/" + testFileSystemARN, status: 200, body: `{"tags":[{"key":"Name","value":"test-s3files"},{"key":"kubernetes.io/cluster/test","value":"owned"}]}`},
		reviewResponse{operation: "GET /file-systems/fs-1", status: 200, body: `{"status":"available"}`},
		reviewResponse{operation: "GET /mount-targets", status: 200, body: `{"mountTargets":[{"mountTargetId":"mt-1","status":"available"}]}`},
	)
	infra.skipPermissions = true
	c := &s3FilesCreator{s3FilesInfra: infra, stage: StageIntegrate}
	if err := c.Create(context.Background(), "us-east-1a"); err != nil {
		t.Fatalf("Create(integrate, skip permissions) = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sc.yaml")); err != nil {
		t.Fatalf("StorageClass was not written: %v", err)
	}
}

// TestDeleteOwnedSecurityGroups verifies that every owned group is deleted.
func TestDeleteOwnedSecurityGroups(t *testing.T) {
	deleted := "<DeleteSecurityGroupResponse><return>true</return></DeleteSecurityGroupResponse>"
	twoOwned := "<DescribeSecurityGroupsResponse><securityGroupInfo><item><groupId>sg-1</groupId></item><item><groupId>sg-2</groupId></item></securityGroupInfo></DescribeSecurityGroupsResponse>"
	var got []string
	record := func(req *http.Request) { got = append(got, requestForm(t, req).Get("GroupId")) }
	cfg := reviewConfig(t,
		reviewResponse{operation: "DescribeSecurityGroups", status: 200, body: twoOwned},
		reviewResponse{operation: "DeleteSecurityGroup", status: 200, body: deleted, check: record},
		reviewResponse{operation: "DeleteSecurityGroup", status: 200, body: deleted, check: record},
	)
	if err := deleteOwnedSecurityGroups(context.Background(), ec2.NewFromConfig(cfg), "test-sg", "kubernetes.io/cluster/test"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "sg-1" || got[1] != "sg-2" {
		t.Fatalf("deleted groups = %v, want [sg-1 sg-2]", got)
	}
}

// requestForm decodes the form body of an AWS query request, failing the test
// on any decoding error so assertions never run against partial values.
func requestForm(t *testing.T, req *http.Request) url.Values {
	t.Helper()
	body, err := io.ReadAll(req.Body)
	if err != nil {
		t.Errorf("read request body: %v", err)
		return nil
	}
	values, err := url.ParseQuery(string(body))
	if err != nil {
		t.Errorf("parse request body %q: %v", body, err)
		return nil
	}
	return values
}

// TestSecurityGroupIngress verifies tagging, ingress repair and ownership
// handling on repeated creates.
func TestSecurityGroupIngress(t *testing.T) {
	absent := "<DescribeSecurityGroupsResponse><securityGroupInfo/></DescribeSecurityGroupsResponse>"
	owned := "<DescribeSecurityGroupsResponse><securityGroupInfo><item><groupId>sg-test</groupId><tagSet><item><key>kubernetes.io/cluster/test</key><value>owned</value></item></tagSet></item></securityGroupInfo></DescribeSecurityGroupsResponse>"
	unowned := "<DescribeSecurityGroupsResponse><securityGroupInfo><item><groupId>sg-test</groupId></item></securityGroupInfo></DescribeSecurityGroupsResponse>"
	authorize := reviewResponse{operation: "AuthorizeSecurityGroupIngress", status: 400, body: "<Response><Errors><Error><Code>InvalidPermission.Duplicate</Code><Message>exists</Message></Error></Errors></Response>", check: func(req *http.Request) {
		values := requestForm(t, req)
		if values.Get("GroupId") != "sg-test" || values.Get("IpPermissions.1.FromPort") != "2049" || values.Get("IpPermissions.1.IpRanges.1.CidrIp") != "10.0.0.0/16" {
			t.Errorf("incorrect ingress: %v", values)
		}
	}}

	t.Run("created when absent", func(t *testing.T) {
		cfg := reviewConfig(t,
			reviewResponse{operation: "DescribeSecurityGroups", status: 200, body: absent},
			reviewResponse{operation: "CreateSecurityGroup", status: 200, body: "<CreateSecurityGroupResponse><groupId>sg-test</groupId></CreateSecurityGroupResponse>", check: func(req *http.Request) {
				values := requestForm(t, req)
				if values.Get("TagSpecification.1.ResourceType") != "security-group" || values.Get("TagSpecification.1.Tag.1.Key") != "Name" || values.Get("TagSpecification.1.Tag.2.Key") != "kubernetes.io/cluster/test" {
					t.Errorf("missing creation tags: %v", values)
				}
			}},
			authorize,
		)
		c := &s3FilesCreator{s3FilesInfra: &s3FilesInfra{genericCreator: &genericCreator{ec2: ec2.NewFromConfig(cfg), infraName: "test"}}}
		if id, err := c.createSecurityGroup(context.Background(), "vpc-test", "10.0.0.0/16"); err != nil || id != "sg-test" {
			t.Fatalf("createSecurityGroup() = %q, %v", id, err)
		}
	})

	t.Run("reused when owned", func(t *testing.T) {
		cfg := reviewConfig(t,
			reviewResponse{operation: "DescribeSecurityGroups", status: 200, body: owned},
			authorize,
		)
		c := &s3FilesCreator{s3FilesInfra: &s3FilesInfra{genericCreator: &genericCreator{ec2: ec2.NewFromConfig(cfg), infraName: "test"}}}
		if id, err := c.createSecurityGroup(context.Background(), "vpc-test", "10.0.0.0/16"); err != nil || id != "sg-test" {
			t.Fatalf("createSecurityGroup() = %q, %v", id, err)
		}
	})

	t.Run("rejected when unowned", func(t *testing.T) {
		cfg := reviewConfig(t,
			reviewResponse{operation: "DescribeSecurityGroups", status: 200, body: unowned},
		)
		c := &s3FilesCreator{s3FilesInfra: &s3FilesInfra{genericCreator: &genericCreator{ec2: ec2.NewFromConfig(cfg), infraName: "test"}}}
		_, err := c.createSecurityGroup(context.Background(), "vpc-test", "10.0.0.0/16")
		if err == nil || !strings.Contains(err.Error(), "not owned by this cluster") {
			t.Fatalf("expected ownership rejection, got %v", err)
		}
	})
}

// TestDeleteBucketObjectErrors ensures partial deletion failures stop bucket deletion.
func TestDeleteBucketObjectErrors(t *testing.T) {
	cfg := reviewConfig(t,
		reviewResponse{operation: "GET /", status: 200, body: `<ListVersionsResult><Version><Key>locked</Key><VersionId>v1</VersionId></Version></ListVersionsResult>`},
		reviewResponse{operation: "POST /", status: 200, body: `<DeleteResult><Error><Key>locked</Key><VersionId>v1</VersionId><Code>AccessDenied</Code><Message>Object is locked</Message></Error></DeleteResult>`},
	)
	c := &s3FilesCreator{s3FilesInfra: &s3FilesInfra{genericCreator: &genericCreator{infraName: "test"}, s3: s3.NewFromConfig(cfg)}}
	err := c.deleteBucket(context.Background())
	for _, want := range []string{"test-s3files", "locked", "v1", "AccessDenied", "Object is locked"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("expected error containing %q, got %v", want, err)
		}
	}
}
