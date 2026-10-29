// Package config reads and validates the explicit lifecycle provider configuration.
package config

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/crypto/ssh"
	"gopkg.in/yaml.v3"
)

const MaxCustomDataBytes = 65535

type Config struct {
	Version int               `yaml:"version"`
	Azure   Azure             `yaml:"azure"`
	Auth    Auth              `yaml:"auth"`
	VM      VM                `yaml:"vm"`
	Network Network           `yaml:"network"`
	Tags    map[string]string `yaml:"tags,omitempty"`
	baseDir string
}
type Azure struct {
	SubscriptionID string `yaml:"subscription_id"`
	ResourceGroup  string `yaml:"resource_group"`
	Location       string `yaml:"location"`
	Cloud          string `yaml:"cloud"`
}
type Auth struct {
	Type            string `yaml:"type"`
	TenantID        string `yaml:"tenant_id,omitempty"`
	ClientID        string `yaml:"client_id,omitempty"`
	ClientSecretEnv string `yaml:"client_secret_env,omitempty"`
}
type VM struct {
	Name             string     `yaml:"name"`
	Size             string     `yaml:"size"`
	AdminUsername    string     `yaml:"admin_username"`
	SSHPublicKeyFile string     `yaml:"ssh_public_key_file"`
	ImageID          string     `yaml:"image_id"`
	OSDisk           Disk       `yaml:"os_disk"`
	DataDisks        []DataDisk `yaml:"data_disks,omitempty"`
	CustomDataFile   string     `yaml:"custom_data_file,omitempty"`
}
type Disk struct {
	SizeGiB int32  `yaml:"size_gib"`
	SKU     string `yaml:"sku"`
}
type DataDisk struct {
	LUN     int32  `yaml:"lun"`
	SizeGiB int32  `yaml:"size_gib"`
	SKU     string `yaml:"sku"`
}
type Network struct {
	SubnetID string `yaml:"subnet_id"`
}

// Material contains local create-only data, never included in plans or status.
type Material struct {
	SSHPublicKey     string
	CustomDataBase64 string
}

var guid = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
var vmName = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9-]{0,55}[a-zA-Z0-9]$|^[a-zA-Z]$`)
var adminName = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var subnetID = regexp.MustCompile(`(?i)^/subscriptions/[^/]+/resourceGroups/[^/]+/providers/Microsoft.Network/virtualNetworks/[^/]+/subnets/[^/]+$`)
var imageID = regexp.MustCompile(`(?i)^/subscriptions/[^/]+/resourceGroups/[^/]+/providers/Microsoft.Compute/(images/[^/]+|galleries/[^/]+/images/[^/]+/versions/[0-9]+\.[0-9]+\.[0-9]+)$`)
var resourceGroup = regexp.MustCompile(`^[\pL\pN_.()-]{1,90}$`)

func Load(path string) (Config, error) {
	var c Config
	data, err := readBounded(path, 1024*1024)
	if err != nil {
		return c, fmt.Errorf("read config: %w", err)
	}
	if len(data) > 1024*1024 {
		return c, errors.New("config exceeds 1 MiB")
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return c, errors.New("decode config: invalid YAML, wrong field type, duplicate or unknown field (values suppressed)")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return c, errors.New("config must contain exactly one YAML document")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return c, err
	}
	c.baseDir = filepath.Dir(abs)
	if c.Azure.Cloud == "" {
		c.Azure.Cloud = "public"
	}
	return c, nil
}

// ValidateTarget checks only fields used by status/start/stop. It never reads create files.
func (c Config) ValidateTarget() error {
	if c.Version != 1 {
		return errors.New("version must be 1")
	}
	if !guid.MatchString(c.Azure.SubscriptionID) {
		return errors.New("azure.subscription_id must be a UUID")
	}
	if !resourceGroup.MatchString(c.Azure.ResourceGroup) || strings.HasSuffix(c.Azure.ResourceGroup, ".") {
		return errors.New("invalid azure.resource_group")
	}
	if !vmName.MatchString(c.VM.Name) {
		return errors.New("vm.name must be 1-57 letters/digits/hyphens, start with a letter and end with a letter/digit")
	}
	if c.Azure.Cloud != "public" && c.Azure.Cloud != "china" {
		return errors.New("azure.cloud must be public or china")
	}
	return c.Auth.Validate()
}

func (a Auth) Validate() error {
	if a.TenantID != "" && !guid.MatchString(a.TenantID) {
		return errors.New("auth.tenant_id must be a UUID")
	}
	if a.ClientID != "" && !guid.MatchString(a.ClientID) {
		return errors.New("auth.client_id must be a UUID")
	}
	switch a.Type {
	case "service_principal":
		if a.TenantID == "" || a.ClientID == "" || !envName.MatchString(a.ClientSecretEnv) {
			return errors.New("service_principal requires tenant_id, client_id and a valid client_secret_env name")
		}
	case "azure_cli":
		if a.ClientID != "" || a.ClientSecretEnv != "" {
			return errors.New("azure_cli does not accept client_id or client_secret_env")
		}
	case "managed_identity":
		if a.TenantID != "" || a.ClientSecretEnv != "" {
			return errors.New("managed_identity accepts only optional client_id (empty means system-assigned)")
		}
	default:
		return errors.New("auth.type must be service_principal, azure_cli or managed_identity")
	}
	return nil
}

func (c Config) ValidateCreate() error {
	if err := c.ValidateTarget(); err != nil {
		return err
	}
	if strings.TrimSpace(c.Azure.Location) == "" {
		return errors.New("azure.location is required")
	}
	if strings.TrimSpace(c.VM.Size) == "" {
		return errors.New("vm.size is required")
	}
	if !adminName.MatchString(c.VM.AdminUsername) || reservedAdmin(c.VM.AdminUsername) {
		return errors.New("vm.admin_username must be a non-reserved Linux username")
	}
	if c.VM.SSHPublicKeyFile == "" {
		return errors.New("vm.ssh_public_key_file is required")
	}
	if !imageID.MatchString(c.VM.ImageID) {
		return errors.New("vm.image_id must be a managed image or an explicit gallery image version ARM ID")
	}
	if !subnetID.MatchString(c.Network.SubnetID) {
		return errors.New("network.subnet_id must be a subnet ARM ID")
	}
	if !strings.EqualFold(strings.Split(c.Network.SubnetID, "/")[2], c.Azure.SubscriptionID) {
		return errors.New("subnet must belong to azure.subscription_id")
	}
	if err := diskValid(c.VM.OSDisk.SizeGiB, c.VM.OSDisk.SKU, true); err != nil {
		return fmt.Errorf("vm.os_disk: %w", err)
	}
	seen := map[int32]bool{}
	for _, d := range c.VM.DataDisks {
		if d.LUN < 0 || d.LUN > 63 || seen[d.LUN] {
			return errors.New("data disk LUNs must be unique integers from 0 to 63")
		}
		seen[d.LUN] = true
		if err := diskValid(d.SizeGiB, d.SKU, false); err != nil {
			return fmt.Errorf("data disk LUN %d: %w", d.LUN, err)
		}
	}
	for k, v := range c.Tags {
		if strings.HasPrefix(strings.ToLower(k), "aes-") {
			return errors.New("tag prefix aes- is reserved for ownership tracking")
		}
		if len(k) == 0 || len(k) > 128 || len(v) > 256 {
			return errors.New("tag keys must be 1-128 bytes and values at most 256 bytes")
		}
	}
	if len(c.Tags) > 47 {
		return errors.New("at most 47 user tags are supported")
	}
	return nil
}
func diskValid(size int32, sku string, osDisk bool) error {
	max := int32(32767)
	if osDisk {
		max = 4095
	}
	if size < 1 || size > max {
		return fmt.Errorf("size_gib must be 1-%d", max)
	}
	switch sku {
	case "Standard_LRS", "StandardSSD_LRS", "Premium_LRS":
		return nil
	default:
		return errors.New("sku must be Standard_LRS, StandardSSD_LRS or Premium_LRS")
	}
}
func (c Config) ResolvePath(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(c.baseDir, path)
}

func (c Config) ReadMaterial() (Material, error) {
	var m Material
	key, err := readBounded(c.ResolvePath(c.VM.SSHPublicKeyFile), 16*1024)
	if err != nil {
		return m, fmt.Errorf("read SSH public key: %w", err)
	}
	parsed, _, options, rest, err := ssh.ParseAuthorizedKey(key)
	if err != nil || len(bytes.TrimSpace(rest)) != 0 || len(options) != 0 {
		return m, errors.New("SSH key must be exactly one OpenSSH public key without authorized_keys options")
	}
	switch parsed.Type() {
	case ssh.KeyAlgoRSA, ssh.KeyAlgoED25519:
	default:
		return m, errors.New("SSH public key must be RSA or Ed25519")
	}
	m.SSHPublicKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(parsed)))
	if c.VM.CustomDataFile == "" {
		return m, nil
	}
	data, err := readBounded(c.ResolvePath(c.VM.CustomDataFile), MaxCustomDataBytes)
	if err != nil {
		return m, fmt.Errorf("read custom data: %w", err)
	}
	if len(data) == 0 {
		return m, errors.New("custom data file must not be empty")
	}
	if !bytes.HasPrefix(data, []byte("#cloud-config")) && !bytes.HasPrefix(data, []byte("#!")) {
		return m, errors.New("custom data must start with #cloud-config or a script shebang; supply raw text, not base64")
	}
	m.CustomDataBase64 = base64.StdEncoding.EncodeToString(data)
	return m, nil
}
func readBounded(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("must be a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("file exceeds %d raw bytes", max)
	}
	return data, nil
}

// Validate protects callers using the Go provider directly, not only the CLI.
func (m Material) Validate() error {
	key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(m.SSHPublicKey))
	if err != nil || len(options) != 0 || len(bytes.TrimSpace(rest)) != 0 {
		return errors.New("material requires exactly one SSH public key without authorized_keys options")
	}
	if key.Type() != ssh.KeyAlgoRSA && key.Type() != ssh.KeyAlgoED25519 {
		return errors.New("SSH public key must be RSA or Ed25519")
	}
	if len(m.CustomDataBase64) > base64.StdEncoding.EncodedLen(MaxCustomDataBytes) {
		return errors.New("custom data exceeds 65535 raw bytes")
	}
	if m.CustomDataBase64 != "" {
		raw, err := base64.StdEncoding.Strict().DecodeString(m.CustomDataBase64)
		if err != nil || len(raw) > MaxCustomDataBytes {
			return errors.New("custom data must be base64-encoded exactly once and at most 65535 raw bytes")
		}
		if !bytes.HasPrefix(raw, []byte("#cloud-config")) && !bytes.HasPrefix(raw, []byte("#!")) {
			return errors.New("decoded custom data must start with #cloud-config or a script shebang")
		}
	}
	return nil
}

func reservedAdmin(name string) bool {
	switch name {
	case "administrator", "admin", "user", "user1", "test", "user2", "test1", "user3", "admin1", "1", "123", "a", "actuser", "adm", "admin2", "aspnet", "backup", "console", "david", "guest", "john", "owner", "root", "server", "sql", "support", "support_388945a0", "sys", "test2", "test3", "user4", "user5":
		return true
	}
	return false
}
