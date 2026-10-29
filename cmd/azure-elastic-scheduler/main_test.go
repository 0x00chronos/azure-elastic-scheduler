package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

const targetYAML = `version: 1
azure:
  subscription_id: 11111111-1111-4111-8111-111111111111
  resource_group: rg-test
  location: eastus
  cloud: public
auth:
  type: service_principal
  tenant_id: 11111111-1111-4111-8111-111111111111
  client_id: 22222222-2222-4222-8222-222222222222
  client_secret_env: AES_TEST_SECRET
vm:
  name: vm-test
`

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}
func fullFile(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshkey, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "id.pub"), ssh.MarshalAuthorizedKey(sshkey))
	write(t, filepath.Join(dir, "init.yaml"), []byte("#cloud-config\nruncmd:\n  - echo TOP_SECRET_SCRIPT_TEST\n"))
	yaml := targetYAML + `  size: Standard_D2s_v5
  admin_username: azureuser
  ssh_public_key_file: id.pub
  image_id: /subscriptions/11111111-1111-4111-8111-111111111111/resourceGroups/rg-images/providers/Microsoft.Compute/images/linux
  os_disk:
    size_gib: 64
    sku: Premium_LRS
  custom_data_file: init.yaml
network:
  subnet_id: /subscriptions/11111111-1111-4111-8111-111111111111/resourceGroups/rg-net/providers/Microsoft.Network/virtualNetworks/vnet/subnets/private
tags:
  private-value: TOP_SECRET_TAG_TEST
`
	file := filepath.Join(dir, "vm.yaml")
	write(t, file, []byte(yaml))
	return file
}
func TestOfflineCommandsDoNotRequireCredentialsAndDoNotLeak(t *testing.T) {
	t.Setenv("AES_TEST_SECRET", "")
	file := fullFile(t)
	for _, command := range []string{"validate", "plan"} {
		t.Run(command, func(t *testing.T) {
			var out, stderr bytes.Buffer
			err := run(context.Background(), []string{command, "--config", file}, &out, &stderr)
			if err != nil {
				t.Fatal(err)
			}
			var parsed map[string]any
			if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
				t.Fatal(err)
			}
			for _, forbidden := range []string{"TOP_SECRET", "ssh-ed25519", "CustomDataBase64", "AES_TEST_SECRET"} {
				if strings.Contains(out.String(), forbidden) {
					t.Fatalf("output leaked %s", forbidden)
				}
			}
			if command == "plan" && parsed["mode"] != "offline_no_azure_calls" {
				t.Fatal(out.String())
			}
		})
	}
}
func TestMutationRequiresExplicitYesBeforeAnyAccess(t *testing.T) {
	for _, command := range []string{"create", "start", "stop"} {
		var out, stderr bytes.Buffer
		err := run(context.Background(), []string{command, "--config", "/file-must-not-be-opened"}, &out, &stderr)
		if err == nil || !strings.Contains(err.Error(), "--yes") {
			t.Fatalf("%s got %v", command, err)
		}
		if out.Len() != 0 {
			t.Fatal("unexpected mutation output")
		}
	}
}
func TestLifecycleCommandsDoNotReadCreateFiles(t *testing.T) {
	t.Setenv("AES_TEST_SECRET", "")
	file := filepath.Join(t.TempDir(), "target.yaml")
	write(t, file, []byte(targetYAML+"  ssh_public_key_file: /missing/key\n  custom_data_file: /missing/init\n"))
	for _, command := range []string{"start", "stop", "status"} {
		var out, stderr bytes.Buffer
		args := []string{command, "--config", file}
		if command != "status" {
			args = append(args, "--yes")
		}
		err := run(context.Background(), args, &out, &stderr)
		if err == nil || !strings.Contains(err.Error(), "AES_TEST_SECRET") {
			t.Fatalf("expected selected auth validation without create files; got %v", err)
		}
	}
}
func TestArgumentValidation(t *testing.T) {
	cases := [][]string{{"destroy"}, {"plan"}, {"plan", "--config", "x", "--timeout", "0s"}, {"start", "--config", "x", "--yes", "--poweroff"}, {"status", "--config", "x", "extra"}, {"plan", "--config", "x", "--unexpected"}}
	for _, args := range cases {
		var out, stderr bytes.Buffer
		if err := run(context.Background(), args, &out, &stderr); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}
func TestHelp(t *testing.T) {
	var out, stderr bytes.Buffer
	if err := run(context.Background(), []string{"--help"}, &out, &stderr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "deallocation") {
		t.Fatal(out.String())
	}
}
