package volumecreate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	corev1 "k8s.io/api/core/v1"
	kubeclient "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestNewGenericCreatorAWSInfrastructure(t *testing.T) {
	setLocalAWSEnvironment(t)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Method != http.MethodGet || r.URL.Path != "/apis/config.openshift.io/v1/infrastructures/cluster" {
			t.Errorf("unexpected Kubernetes request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"config.openshift.io/v1","kind":"Infrastructure","metadata":{"name":"cluster"},"status":{"infrastructureName":"test-infra","platformStatus":{"type":"AWS","aws":{"region":"us-east-1"}}}}`))
	}))
	defer server.Close()

	creator, err := newGenericCreator(context.Background(), &rest.Config{Host: server.URL}, true)
	if err != nil {
		t.Fatal(err)
	}
	if creator.kube == nil || creator.ec2 == nil {
		t.Fatal("newGenericCreator() did not initialize shared clients")
	}
	if creator.infraName != "test-infra" || creator.region != "us-east-1" {
		t.Fatalf("newGenericCreator() infrastructure = (%q, %q), want (%q, %q)", creator.infraName, creator.region, "test-infra", "us-east-1")
	}
	credentials, err := creator.awsConfig.Credentials.Retrieve(context.Background())
	if err != nil {
		t.Fatalf("retrieve configured AWS credentials: %v", err)
	}
	if credentials.AccessKeyID != "test-access-key" {
		t.Fatalf("AWS access key = %q, want local environment credentials", credentials.AccessKeyID)
	}
	if requests != 1 {
		t.Fatalf("Kubernetes requests = %d, want only the infrastructure request", requests)
	}
}

func TestNewGenericCreatorRejectsNonAWSInfrastructure(t *testing.T) {
	server := infrastructureServer(t, `{"apiVersion":"config.openshift.io/v1","kind":"Infrastructure","metadata":{"name":"cluster"},"status":{"platformStatus":{"type":"Azure"}}}`)
	defer server.Close()

	_, err := newGenericCreator(context.Background(), &rest.Config{Host: server.URL}, true)
	if err == nil || err.Error() != "cluster is not running on AWS" {
		t.Fatalf("newGenericCreator() error = %v, want non-AWS error", err)
	}
}

func TestNewGenericCreatorPropagatesCancellation(t *testing.T) {
	server := infrastructureServer(t, `{"apiVersion":"config.openshift.io/v1","kind":"Infrastructure","metadata":{"name":"cluster"}}`)
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := newGenericCreator(ctx, &rest.Config{Host: server.URL}, true)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("newGenericCreator() error = %v, want context.Canceled", err)
	}
}

func TestLogVolumeEntries(t *testing.T) {
	collect := func(entries []volumeEntry) []string {
		var lines []string
		logVolumeEntries(func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }, entries)
		return lines
	}

	got := collect([]volumeEntry{
		{label: "run-b", id: "fs-3", state: "available"},
		{label: "", id: "fs-1", state: "available"},
		{label: "run-a", id: "fs-2", state: "creating"},
	})
	want := []string{
		`volume "default" file system "fs-1": status=available`,
		`volume "run-a" file system "fs-2": status=creating`,
		`volume "run-b" file system "fs-3": status=available`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("logVolumeEntries() = %q, want %q", got, want)
	}

	if got := collect(nil); !slices.Equal(got, []string{"no volumes found"}) {
		t.Fatalf("logVolumeEntries(nil) = %q, want the empty-list message", got)
	}
}

func TestRoleARNFromCredentials(t *testing.T) {
	credentials := "[default]\nrole_arn = arn:aws:iam::123456789012:role/test-role\nweb_identity_token_file = /var/run/secrets/openshift/serviceaccount/token\n"
	arn, err := roleARNFromCredentials(credentials)
	if err != nil {
		t.Fatal(err)
	}
	if arn != "arn:aws:iam::123456789012:role/test-role" {
		t.Fatalf("roleARNFromCredentials() = %q", arn)
	}
	if _, err := roleARNFromCredentials("[default]\nweb_identity_token_file = /token\n"); err == nil || !strings.Contains(err.Error(), "role_arn") {
		t.Fatalf("expected missing role_arn error, got %v", err)
	}
}

func TestIdentityForSecret(t *testing.T) {
	credentials := "[default]\nrole_arn = arn:aws:iam::123456789012:role/test-role\nweb_identity_token_file = /token\n"

	t.Run("sts role", func(t *testing.T) {
		c := &genericCreator{kube: secretKubeClient(t, map[string]map[string][]byte{"aws-efs-cloud-credentials": {"credentials": []byte(credentials)}}), iam: iam.NewFromConfig(reviewConfig(t))}
		identity, err := c.identityForSecret(context.Background(), "aws-efs-cloud-credentials")
		if err != nil {
			t.Fatal(err)
		}
		if identity.role != true || identity.name != "test-role" {
			t.Fatalf("identityForSecret() = %v, want role %q", identity, "test-role")
		}
	})

	t.Run("mint user", func(t *testing.T) {
		cfg := reviewConfig(t, reviewResponse{operation: "GetAccessKeyLastUsed", status: 200, body: "<GetAccessKeyLastUsedResponse><GetAccessKeyLastUsedResult><UserName>test-user</UserName></GetAccessKeyLastUsedResult></GetAccessKeyLastUsedResponse>"})
		c := &genericCreator{kube: secretKubeClient(t, map[string]map[string][]byte{"aws-efs-cloud-credentials": {"aws_access_key_id": []byte("AKIA-test")}}), iam: iam.NewFromConfig(cfg)}
		identity, err := c.identityForSecret(context.Background(), "aws-efs-cloud-credentials")
		if err != nil {
			t.Fatal(err)
		}
		if identity.role != false || identity.name != "test-user" {
			t.Fatalf("identityForSecret() = %v, want user %q", identity, "test-user")
		}
	})

	t.Run("neither key", func(t *testing.T) {
		c := &genericCreator{kube: secretKubeClient(t, map[string]map[string][]byte{"aws-efs-cloud-credentials": {}}), iam: iam.NewFromConfig(reviewConfig(t))}
		_, err := c.identityForSecret(context.Background(), "aws-efs-cloud-credentials")
		if err == nil || !strings.Contains(err.Error(), "neither aws_access_key_id nor credentials") {
			t.Fatalf("expected neither-key error, got %v", err)
		}
	})
}

// secretKubeClient returns a client serving the given secrets of the
// operator namespace, keyed by secret name.
func secretKubeClient(t *testing.T, secrets map[string]map[string][]byte) *kubeclient.Clientset {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := path.Base(r.URL.Path)
		data, found := secrets[name]
		if !found {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			if _, err := w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)); err != nil {
				t.Errorf("write not found status: %v", err)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(&corev1.Secret{Data: data}); err != nil {
			t.Errorf("encode secret: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	client, err := kubeclient.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestVolumeNameOf(t *testing.T) {
	for _, test := range []struct {
		name   string
		input  string
		prefix string
		want   string
		ok     bool
	}{
		{name: "default volume", input: "cluster-x-s3files", prefix: "cluster-x-s3files", want: "", ok: true},
		{name: "named volume", input: "cluster-x-s3files-v2", prefix: "cluster-x-s3files", want: "v2", ok: true},
		{name: "hyphenated volume", input: "cluster-x-efs-run-a", prefix: "cluster-x-efs", want: "run-a", ok: true},
		{name: "foreign prefix", input: "cluster-y-s3files-v2", prefix: "cluster-x-s3files", want: "", ok: false},
		{name: "prefix of another name", input: "cluster-x-s3files2", prefix: "cluster-x-s3files", want: "", ok: false},
	} {
		got, ok := volumeNameOf(test.input, test.prefix)
		if got != test.want || ok != test.ok {
			t.Errorf("%s: volumeNameOf(%q, %q) = (%q, %v), want (%q, %v)", test.name, test.input, test.prefix, got, ok, test.want, test.ok)
		}
	}
}

func TestDiscoverNetworkRejectsEmptyNodeList(t *testing.T) {
	// The review server fails on any request; the guard must fire first,
	// because an empty instance-ID list would make DescribeInstances describe
	// every instance in scope.
	cfg := reviewConfig(t)
	_, err := discoverNetwork(context.Background(), ec2.NewFromConfig(cfg), &corev1.NodeList{}, "")
	if err == nil || !strings.Contains(err.Error(), "cluster has no nodes") {
		t.Fatalf("discoverNetwork() = %v, want empty node list rejection", err)
	}
}

func TestStageSet(t *testing.T) {
	var stage Stage
	for _, valid := range []string{"", "all", "provision", "integrate"} {
		if err := stage.Set(valid); err != nil {
			t.Errorf("Stage.Set(%q) = %v, want no error", valid, err)
		}
		if got, want := stage.String(), Stage(valid).String(); got != want {
			t.Errorf("Stage.String() = %q, want %q", got, want)
		}
	}
	if err := stage.Set("bogus"); err == nil || !strings.Contains(err.Error(), "invalid stage") {
		t.Fatalf("Stage.Set(bogus) = %v, want invalid stage error", err)
	}
	if got := Stage("").String(); got != "all" {
		t.Fatalf("empty Stage.String() = %q, want the all default", got)
	}
}

func TestInstanceProfileNamesIncludesEveryNodeRole(t *testing.T) {
	instance := func(id, profile string) ec2types.Instance {
		return ec2types.Instance{InstanceId: aws.String(id), IamInstanceProfile: &ec2types.IamInstanceProfile{Arn: aws.String("arn:aws:iam::123456789012:instance-profile/" + profile)}}
	}
	// Control-plane and worker nodes use different instance profiles. Both must
	// be returned regardless of the order in which EC2 lists the instances.
	reservations := []ec2types.Reservation{
		{Instances: []ec2types.Instance{instance("i-master-0", "infra-master-profile"), instance("i-master-1", "infra-master-profile")}},
		{Instances: []ec2types.Instance{instance("i-worker-0", "infra-worker-profile")}},
		{Instances: []ec2types.Instance{instance("i-master-2", "infra-master-profile"), instance("i-worker-1", "infra-worker-profile")}},
	}
	got, err := instanceProfileNames(reservations)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"infra-master-profile", "infra-worker-profile"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("instanceProfileNames() = %v, want %v", got, want)
	}

	reservations = append(reservations, ec2types.Reservation{Instances: []ec2types.Instance{{InstanceId: aws.String("i-no-profile")}}})
	if _, err := instanceProfileNames(reservations); err == nil || !strings.Contains(err.Error(), "i-no-profile") {
		t.Fatalf("expected an error naming the instance without a profile, got %v", err)
	}
}

func infrastructureServer(t *testing.T, infrastructure string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/apis/config.openshift.io/v1/infrastructures/cluster" {
			t.Errorf("unexpected Kubernetes request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(infrastructure))
	}))
}

func setLocalAWSEnvironment(t *testing.T) {
	t.Helper()
	configDir := t.TempDir()
	t.Setenv("AWS_ACCESS_KEY_ID", "test-access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret-key")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(configDir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(configDir, "credentials"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
}
