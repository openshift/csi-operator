package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift/csi-operator/pkg/volumecreate"
	"k8s.io/client-go/rest"
)

func TestCommandHelp(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "root",
			args: []string{"--help"},
			want: []string{"volume-create", "efs", "s3", "--local-aws-creds"},
		},
		{
			name: "efs create",
			args: []string{"efs", "create", "--help"},
			want: []string{"--kubeconfig", "--single-zone", "--volume-name", "--local-aws-creds"},
		},
		{
			name: "efs delete",
			args: []string{"efs", "delete", "--help"},
			want: []string{"--kubeconfig", "--force", "--volume-name", "--local-aws-creds"},
		},
		{
			name: "efs list",
			args: []string{"efs", "list", "--help"},
			want: []string{"--kubeconfig", "--local-aws-creds"},
		},
		{
			name: "efs status",
			args: []string{"efs", "status", "--help"},
			want: []string{"--kubeconfig", "--volume-name", "--local-aws-creds"},
		},
		{
			name: "s3 create",
			args: []string{"s3", "create", "--help"},
			want: []string{"--kubeconfig", "--single-zone", "--volume-name", "--skip-permissions", "--stage", "--local-aws-creds"},
		},
		{
			name: "s3 delete",
			args: []string{"s3", "delete", "--help"},
			want: []string{"--kubeconfig", "--force", "--volume-name", "--skip-permissions", "--local-aws-creds"},
		},
		{
			name: "s3 list",
			args: []string{"s3", "list", "--help"},
			want: []string{"--kubeconfig", "--local-aws-creds"},
		},
		{
			name: "s3 status",
			args: []string{"s3", "status", "--help"},
			want: []string{"--kubeconfig", "--volume-name", "--local-aws-creds"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cmd := newCommand()
			output := &bytes.Buffer{}
			cmd.SetOut(output)
			cmd.SetErr(output)
			cmd.SetArgs(test.args)
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			for _, want := range test.want {
				if !strings.Contains(output.String(), want) {
					t.Errorf("help output does not contain %q:\n%s", want, output.String())
				}
			}
			for _, unwanted := range []string{"--config", "--listen", "--namespace", "--terminate-on-files"} {
				if strings.Contains(output.String(), unwanted) {
					t.Errorf("help output contains unsupported flag %q:\n%s", unwanted, output.String())
				}
			}
		})
	}
}

func TestOperationFlagsAreLimitedToTheirCommands(t *testing.T) {
	tests := []struct {
		args []string
	}{
		{args: []string{"s3", "delete", "--single-zone", "us-east-1a"}},
		{args: []string{"s3", "status", "--single-zone", "us-east-1a"}},
		{args: []string{"s3", "status", "--force"}},
		{args: []string{"s3", "create", "--force=false"}},
		{args: []string{"efs", "create", "--force"}},
		{args: []string{"efs", "status", "--force"}},
		{args: []string{"efs", "create", "--config", "config.yaml"}},
		{args: []string{"efs", "create", "--listen", "127.0.0.1:8080"}},
		{args: []string{"efs", "create", "--namespace", "default"}},
		{args: []string{"efs", "create", "--terminate-on-files", "file"}},
		{args: []string{"s3", "list", "--volume-name", "v2"}},
		{args: []string{"s3", "list", "--force"}},
		{args: []string{"efs", "list", "--volume-name", "v2"}},
		{args: []string{"efs", "create", "--skip-permissions"}},
		{args: []string{"efs", "create", "--stage", "provision"}},
		{args: []string{"efs", "status", "--single-zone", "us-east-1a"}},
	}

	for _, test := range tests {
		t.Run(strings.Join(test.args, " "), func(t *testing.T) {
			cmd := newCommand()
			cmd.SetArgs(test.args)
			err := cmd.Execute()
			if err == nil {
				t.Fatalf("%q succeeded with an unsupported flag", test.args)
			}
			if !strings.Contains(err.Error(), "unknown flag") {
				t.Fatalf("%q returned %v, want unknown flag error", test.args, err)
			}
		})
	}
}

type recordingCreator struct {
	config          *rest.Config
	ctx             context.Context
	local           bool
	volumeName      string
	skipPermissions bool
	stage           volumecreate.Stage
	singleZone      string
	force           bool
	operation       string
}

var _ volumecreate.Creator = &recordingCreator{}

func (b *recordingCreator) Init(ctx context.Context, config *rest.Config, opts volumecreate.Options) error {
	b.config = config
	b.ctx = ctx
	b.local = opts.LocalCredentials
	b.volumeName = opts.VolumeName
	b.skipPermissions = opts.SkipPermissions
	b.stage = opts.Stage
	return nil
}

func (b *recordingCreator) Create(ctx context.Context, singleZone string) error {
	b.singleZone = singleZone
	b.operation = "create"
	return ctx.Err()
}

func (b *recordingCreator) Delete(ctx context.Context, force bool) error {
	b.force = force
	b.operation = "delete"
	return ctx.Err()
}

func (b *recordingCreator) List(ctx context.Context) error {
	b.operation = "list"
	return ctx.Err()
}

func (b *recordingCreator) Status(ctx context.Context) error {
	b.operation = "status"
	return ctx.Err()
}

func TestOperationKubeconfigDiscovery(t *testing.T) {
	writeConfig := func(host string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config")
		data := "apiVersion: v1\nkind: Config\nclusters:\n- name: test\n  cluster:\n    server: " + host + "\ncontexts:\n- name: test\n  context:\n    cluster: test\n    user: test\ncurrent-context: test\nusers:\n- name: test\n"
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	envPath := writeConfig("https://environment.invalid")
	explicitPath := writeConfig("https://explicit.invalid")
	t.Setenv("KUBECONFIG", envPath)
	for _, test := range []struct {
		name string
		args []string
		host string
	}{
		{name: "environment", host: "https://environment.invalid"},
		{name: "explicit overrides environment", args: []string{"--kubeconfig", explicitPath}, host: "https://explicit.invalid"},
		{name: "missing explicit file does not fall back", args: []string{"--kubeconfig", filepath.Join(t.TempDir(), "missing")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend := &recordingCreator{}
			local := false
			cmd := newStatusCommand("test", backend, &local)
			cmd.SetArgs(test.args)
			err := cmd.Execute()
			if test.host == "" {
				if err == nil || backend.config != nil {
					t.Fatal("expected missing explicit config to fail without invoking backend")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if backend.config == nil || backend.config.Host != test.host {
				t.Fatalf("backend config = %v, want host %s", backend.config, test.host)
			}
			if backend.operation != "status" {
				t.Fatalf("backend operation = %q, want status", backend.operation)
			}
		})
	}
}

func TestCreateCommandDispatchesSingleZone(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(configPath, []byte("apiVersion: v1\nclusters:\n- cluster:\n    server: https://example.invalid\n  name: test\ncontexts:\n- context:\n    cluster: test\n    user: test\n  name: test\ncurrent-context: test\nkind: Config\nusers:\n- name: test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	backend := &recordingCreator{}
	localCredentials := false
	cmd := newCreateCommand("test", "zone", backend, &localCredentials)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cmd.SetContext(ctx)
	cmd.SetArgs([]string{"--kubeconfig", configPath, "--single-zone", "us-east-1a", "--volume-name", "v2"})
	if err := cmd.Execute(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Execute() = %v, want context.Canceled", err)
	}
	if backend.ctx != ctx || backend.operation != "create" || backend.singleZone != "us-east-1a" || backend.force || backend.local || backend.volumeName != "v2" {
		t.Fatalf("backend received ctx=%v operation=%q zone=%q force=%v local=%v volume=%q", backend.ctx, backend.operation, backend.singleZone, backend.force, backend.local, backend.volumeName)
	}
}

func TestVolumeNameValidation(t *testing.T) {
	backend := &recordingCreator{}
	localCredentials := false
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{name: "uppercase rejected", args: []string{"--volume-name", "Bad"}, want: "invalid volume name"},
		{name: "underscore rejected", args: []string{"--volume-name", "a_b"}, want: "invalid volume name"},
		{name: "leading hyphen rejected", args: []string{"--volume-name", "-bad"}, want: "invalid volume name"},
		{name: "too long rejected", args: []string{"--volume-name", "abcdefghijklmnopqrstuvwxyz"}, want: "invalid volume name"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := newCreateCommand("test", "zone", backend, &localCredentials)
			cmd.SetArgs(test.args)
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Execute() = %v, want error containing %q", err, test.want)
			}
			if backend.operation != "" {
				t.Fatalf("backend was invoked with volume %q despite validation failure", backend.volumeName)
			}
		})
	}
}

func TestCreateCommandDispatchesSkipPermissions(t *testing.T) {
	configPath := writeKubeconfig(t, "https://example.invalid")
	backend := &recordingCreator{}
	localCredentials := false
	cmd := newCreateCommand("test", "zone", backend, &localCredentials, s3CreateFlags)
	cmd.SetArgs([]string{"--kubeconfig", configPath, "--skip-permissions"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if backend.operation != "create" || !backend.skipPermissions {
		t.Fatalf("backend received operation=%q skipPermissions=%v, want create and skipPermissions", backend.operation, backend.skipPermissions)
	}
}

func TestCreateCommandDispatchesStage(t *testing.T) {
	configPath := writeKubeconfig(t, "https://example.invalid")
	for _, stage := range []string{"provision", "integrate", "all"} {
		t.Run(stage, func(t *testing.T) {
			backend := &recordingCreator{}
			localCredentials := false
			cmd := newCreateCommand("test", "zone", backend, &localCredentials, s3CreateFlags)
			cmd.SetArgs([]string{"--kubeconfig", configPath, "--stage", stage})
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			if backend.operation != "create" || backend.stage != volumecreate.Stage(stage) {
				t.Fatalf("backend received operation=%q stage=%q, want create and stage %q", backend.operation, backend.stage, stage)
			}
		})
	}
}

func TestCreateCommandRejectsInvalidStage(t *testing.T) {
	configPath := writeKubeconfig(t, "https://example.invalid")
	backend := &recordingCreator{}
	localCredentials := false
	cmd := newCreateCommand("test", "zone", backend, &localCredentials, s3CreateFlags)
	cmd.SetArgs([]string{"--kubeconfig", configPath, "--stage", "bogus"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "invalid stage") {
		t.Fatalf("Execute() = %v, want invalid stage error", err)
	}
}

func TestDeleteCommandDispatchesForce(t *testing.T) {
	configPath := writeKubeconfig(t, "https://example.invalid")
	backend := &recordingCreator{}
	localCredentials := false
	cmd := newDeleteCommand("test", backend, &localCredentials)
	cmd.SetArgs([]string{"--kubeconfig", configPath, "--force"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if backend.operation != "delete" || backend.singleZone != "" || !backend.force || backend.local {
		t.Fatalf("backend received operation=%q zone=%q force=%v local=%v", backend.operation, backend.singleZone, backend.force, backend.local)
	}
}

func TestStatusCommandForwardsLocalCredentials(t *testing.T) {
	configPath := writeKubeconfig(t, "https://example.invalid")
	backend := &recordingCreator{}
	localCredentials := true
	cmd := newStatusCommand("test", backend, &localCredentials)
	cmd.SetArgs([]string{"--kubeconfig", configPath})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if backend.operation != "status" || backend.singleZone != "" || backend.force || !backend.local {
		t.Fatalf("backend received operation=%q zone=%q force=%v local=%v", backend.operation, backend.singleZone, backend.force, backend.local)
	}
}

func writeKubeconfig(t *testing.T, host string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config")
	data := "apiVersion: v1\nkind: Config\nclusters:\n- name: test\n  cluster:\n    server: " + host + "\ncontexts:\n- name: test\n  context:\n    cluster: test\n    user: test\ncurrent-context: test\nusers:\n- name: test\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
