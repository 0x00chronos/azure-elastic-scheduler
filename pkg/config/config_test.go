package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func validConfig() Config {
	return Config{Version: 1, Azure: Azure{SubscriptionID: "11111111-1111-4111-8111-111111111111", ResourceGroup: "rg-test", Location: "eastus", Cloud: "public"}, Auth: Auth{Type: "azure_cli"}, VM: VM{Name: "vm-test", Size: "Standard_D2s_v5", AdminUsername: "azureuser", SSHPublicKeyFile: "id.pub", ImageID: "/subscriptions/11111111-1111-4111-8111-111111111111/resourceGroups/rg-images/providers/Microsoft.Compute/images/linux", OSDisk: Disk{SizeGiB: 64, SKU: "Premium_LRS"}}, Network: Network{SubnetID: "/subscriptions/11111111-1111-4111-8111-111111111111/resourceGroups/rg-network/providers/Microsoft.Network/virtualNetworks/vnet/subnets/private"}}
}
func publicKey(t *testing.T) []byte {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return ssh.MarshalAuthorizedKey(key)
}
func put(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadStrict(t *testing.T) {
	for name, input := range map[string]string{
		"unknown":   "version: 1\nunrecognized: true\n",
		"multiple":  "version: 1\n---\nversion: 1\n",
		"duplicate": "version: 1\nversion: 1\n",
		"malformed": "version: [\n",
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "config.yaml")
			put(t, file, []byte(input))
			if _, err := Load(file); err == nil {
				t.Fatal("expected strict parse failure")
			}
		})
	}
}
func TestLoadDefaultCloud(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	put(t, file, []byte("version: 1\nauth:\n  type: azure_cli\n"))
	c, err := Load(file)
	if err != nil {
		t.Fatal(err)
	}
	if c.Azure.Cloud != "public" {
		t.Fatal(c.Azure.Cloud)
	}
	if c.ResolvePath("x") != filepath.Join(filepath.Dir(file), "x") {
		t.Fatal("path not relative to config")
	}
}
func TestValidateCreate(t *testing.T) {
	if err := validConfig().ValidateCreate(); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		change func(*Config)
	}{
		{"version", func(c *Config) { c.Version = 2 }},
		{"subscription", func(c *Config) { c.Azure.SubscriptionID = "x" }},
		{"cloud", func(c *Config) { c.Azure.Cloud = "unknown" }},
		{"resource group", func(c *Config) { c.Azure.ResourceGroup = "rg/escape" }},
		{"name", func(c *Config) { c.VM.Name = "../../vm" }},
		{"size", func(c *Config) { c.VM.Size = "" }},
		{"admin", func(c *Config) { c.VM.AdminUsername = "root" }},
		{"image", func(c *Config) { c.VM.ImageID = "Canonical:Ubuntu:latest" }},
		{"gallery latest", func(c *Config) {
			c.VM.ImageID = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/galleries/g/images/i/versions/latest"
		}},
		{"os zero", func(c *Config) { c.VM.OSDisk.SizeGiB = 0 }},
		{"os negative", func(c *Config) { c.VM.OSDisk.SizeGiB = -1 }},
		{"os limit", func(c *Config) { c.VM.OSDisk.SizeGiB = 4096 }},
		{"sku", func(c *Config) { c.VM.OSDisk.SKU = "UltraSSD_LRS" }},
		{"duplicate lun", func(c *Config) {
			c.VM.DataDisks = []DataDisk{{LUN: 1, SizeGiB: 10, SKU: "Standard_LRS"}, {LUN: 1, SizeGiB: 20, SKU: "Premium_LRS"}}
		}},
		{"lun range", func(c *Config) { c.VM.DataDisks = []DataDisk{{LUN: 64, SizeGiB: 10, SKU: "Standard_LRS"}} }},
		{"data zero", func(c *Config) { c.VM.DataDisks = []DataDisk{{LUN: 0, SizeGiB: 0, SKU: "Standard_LRS"}} }},
		{"subnet", func(c *Config) { c.Network.SubnetID = "/invalid" }},
		{"cross subscription subnet", func(c *Config) {
			c.Network.SubnetID = strings.Replace(c.Network.SubnetID, c.Azure.SubscriptionID, "22222222-2222-4222-8222-222222222222", 1)
		}},
		{"reserved tag", func(c *Config) { c.Tags = map[string]string{"AES-operation": "pretend"} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfig()
			tc.change(&c)
			if err := c.ValidateCreate(); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}
func TestTargetDoesNotRequireCreateFieldsOrFiles(t *testing.T) {
	c := validConfig()
	c.VM = VM{Name: "vm-existing", SSHPublicKeyFile: "/missing", CustomDataFile: "/missing"}
	c.Azure.Location = ""
	c.Network.SubnetID = ""
	if err := c.ValidateTarget(); err != nil {
		t.Fatal(err)
	}
	if err := c.ValidateCreate(); err == nil {
		t.Fatal("expected create failure")
	}
}
func TestAuthValidation(t *testing.T) {
	good := []Auth{{Type: "azure_cli"}, {Type: "managed_identity"}, {Type: "managed_identity", ClientID: "22222222-2222-4222-8222-222222222222"}, {Type: "service_principal", TenantID: "11111111-1111-4111-8111-111111111111", ClientID: "22222222-2222-4222-8222-222222222222", ClientSecretEnv: "UNSET_SECRET_ALLOWED_OFFLINE"}}
	for _, a := range good {
		if err := a.Validate(); err != nil {
			t.Fatalf("%s: %v", a.Type, err)
		}
	}
	bad := []Auth{{Type: "default"}, {Type: "service_principal"}, {Type: "azure_cli", ClientSecretEnv: "SECRET"}, {Type: "managed_identity", TenantID: "11111111-1111-4111-8111-111111111111"}, {Type: "managed_identity", ClientID: "not-uuid"}}
	for _, a := range bad {
		if err := a.Validate(); err == nil {
			t.Fatalf("accepted invalid auth: %+v", a)
		}
	}
}
func TestMaterialRelativeAndEncodedOnce(t *testing.T) {
	dir := t.TempDir()
	c := validConfig()
	c.baseDir = dir
	c.VM.CustomDataFile = "cloud-init.yaml"
	put(t, filepath.Join(dir, "id.pub"), publicKey(t))
	raw := []byte("#cloud-config\npackages: [curl]\n")
	put(t, filepath.Join(dir, c.VM.CustomDataFile), raw)
	m, err := c.ReadMaterial()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := base64.StdEncoding.DecodeString(m.CustomDataBase64)
	if err != nil {
		t.Fatal(err)
	}
	if string(decoded) != string(raw) {
		t.Fatal("custom data not encoded exactly once")
	}
	if !strings.HasPrefix(m.SSHPublicKey, "ssh-ed25519 ") {
		t.Fatal("bad SSH material")
	}
}
func TestCustomDataBoundaries(t *testing.T) {
	c := validConfig()
	c.baseDir = t.TempDir()
	c.VM.CustomDataFile = "init.sh"
	put(t, filepath.Join(c.baseDir, "id.pub"), publicKey(t))
	prefix := "#!/bin/sh\n"
	for _, size := range []int{MaxCustomDataBytes, MaxCustomDataBytes + 1} {
		raw := prefix + strings.Repeat("#", size-len(prefix))
		put(t, filepath.Join(c.baseDir, "init.sh"), []byte(raw))
		_, err := c.ReadMaterial()
		if size == MaxCustomDataBytes && err != nil {
			t.Fatal(err)
		}
		if size > MaxCustomDataBytes && err == nil {
			t.Fatal("oversized data accepted")
		}
	}
	for _, raw := range []string{"", base64.StdEncoding.EncodeToString([]byte(prefix)), "echo no-shebang"} {
		put(t, filepath.Join(c.baseDir, "init.sh"), []byte(raw))
		if _, err := c.ReadMaterial(); err == nil {
			t.Fatal("invalid raw custom data accepted")
		}
	}
}
func TestSSHRejectPrivateMultipleAndOptions(t *testing.T) {
	c := validConfig()
	c.baseDir = t.TempDir()
	key := string(publicKey(t))
	for _, data := range []string{"-----BEGIN OPENSSH PRIVATE KEY-----\nsecret", key + key, "command=\"echo bad\" " + key} {
		put(t, filepath.Join(c.baseDir, "id.pub"), []byte(data))
		if _, err := c.ReadMaterial(); err == nil {
			t.Fatal("invalid key accepted")
		}
	}
}

func TestEphemeralOSDiskValidation(t *testing.T) {
	for _, tc := range []struct {
		d  Disk
		ok bool
	}{
		{Disk{SizeGiB: 64, Ephemeral: true}, true},
		{Disk{SizeGiB: 64, Ephemeral: true, Placement: "CacheDisk"}, true},
		{Disk{SizeGiB: 64, Ephemeral: true, Placement: "ResourceDisk"}, true},
		{Disk{SizeGiB: 64, Ephemeral: true, Placement: "NvmeDisk", SKU: "Premium_LRS"}, true},
		{Disk{SizeGiB: 64, SKU: "Premium_LRS", Placement: "ResourceDisk"}, false},
		{Disk{SizeGiB: 64, Ephemeral: true, Placement: "invalid"}, false},
		{Disk{SizeGiB: 2049, Ephemeral: true}, false},
		{Disk{SizeGiB: 0, Ephemeral: true}, false},
		{Disk{SizeGiB: 64, SKU: "invalid", Ephemeral: true}, false},
		{Disk{SizeGiB: 64}, false},
	} {
		c := validConfig()
		c.VM.OSDisk = tc.d
		if err := c.ValidateCreate(); (err == nil) != tc.ok {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
}

func TestPlatformImageValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		imageID string
		ref     *ImageReference
		valid   bool
	}{
		{"latest", "", &ImageReference{"debian", "debian-13", "13-gen2", "latest"}, true},
		{"explicit", "", &ImageReference{"debian", "debian-13", "13-gen2", "13.0.20261201"}, true},
		{"neither", "", nil, false},
		{"both", validConfig().VM.ImageID, &ImageReference{"debian", "debian-13", "13-gen2", "latest"}, false},
		{"missing offer", "", &ImageReference{"debian", "", "13-gen2", "latest"}, false},
		{"bad publisher", "", &ImageReference{"../debian", "debian-13", "13-gen2", "latest"}, false},
		{"missing version", "", &ImageReference{"debian", "debian-13", "13-gen2", ""}, false},
		{"invalid version", "", &ImageReference{"debian", "debian-13", "13-gen2", "13/latest"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfig()
			c.VM.ImageID, c.VM.ImageReference = tc.imageID, tc.ref
			if err := c.ValidateCreate(); (err == nil) != tc.valid {
				t.Fatalf("got %v, valid=%v", err, tc.valid)
			}
		})
	}
}
