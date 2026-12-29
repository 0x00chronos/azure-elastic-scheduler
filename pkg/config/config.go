// Package config reads and validates the explicit lifecycle provider configuration.
package config

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/netip"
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
	Logging Logging           `yaml:"logging,omitempty" json:"-"`
	Pool    *Pool             `yaml:"pool,omitempty"`
	Azure   Azure             `yaml:"azure"`
	Auth    Auth              `yaml:"auth"`
	VM      VM                `yaml:"vm"`
	Network Network           `yaml:"network"`
	Tags    map[string]string `yaml:"tags,omitempty"`
	// Only the v2 cluster compiler sets these reserved ownership fields.
	ClusterName string `yaml:"-" json:",omitempty"`
	ClusterRole string `yaml:"-" json:",omitempty"`
	baseDir     string
}

// Pool is opt-in. A nil pool preserves legacy single-VM behavior.
type Pool struct {
	Name  string `yaml:"name,omitempty"`
	Count *int   `yaml:"count,omitempty"`
}

// Logging controls diagnostics only; it is excluded from scale creation-spec hashes.
type Logging struct {
	Level  string `yaml:"level,omitempty"`
	Format string `yaml:"format,omitempty"`
}

func (l Logging) Validate() error {
	switch l.Level {
	case "", "debug", "info", "warn", "error":
	default:
		return errors.New("logging.level must be debug, info, warn or error")
	}
	switch l.Format {
	case "", "text", "json":
	default:
		return errors.New("logging.format must be text or json")
	}
	return nil
}
func (l Logging) Defaults() Logging {
	if l.Level == "" {
		l.Level = "info"
	}
	if l.Format == "" {
		l.Format = "text"
	}
	return l
}

const MaxPoolCount = 100

var poolName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,51}[a-z0-9]$|^[a-z]$`)

func (c Config) PoolName() string {
	if c.Pool != nil && c.Pool.Name != "" {
		return c.Pool.Name
	}
	return c.VM.Name
}
func (c Config) PoolCount() int {
	if c.Pool != nil && c.Pool.Count != nil {
		return *c.Pool.Count
	}
	return 1
}
func (c Config) ValidatePool() error {
	if c.Pool == nil {
		return errors.New("pool configuration is required")
	}
	if !poolName.MatchString(c.PoolName()) {
		return errors.New("pool.name must be 1-53 lowercase letters/digits/hyphens, start with a letter and end with a letter/digit")
	}
	if c.PoolCount() < 1 || c.PoolCount() > MaxPoolCount {
		return fmt.Errorf("pool.count must be 1-%d", MaxPoolCount)
	}
	return nil
}
func (c Config) SlotName(slot int) string { return fmt.Sprintf("%s-%03d", c.PoolName(), slot) }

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
	Name             string          `yaml:"name"`
	Size             string          `yaml:"size"`
	AdminUsername    string          `yaml:"admin_username"`
	SSHPublicKeyFile string          `yaml:"ssh_public_key_file"`
	ImageID          string          `yaml:"image_id,omitempty"`
	ImageReference   *ImageReference `yaml:"image_reference,omitempty" json:",omitempty"`
	OSDisk           Disk            `yaml:"os_disk"`
	DataDisks        []DataDisk      `yaml:"data_disks,omitempty"`
	CustomDataFile   string          `yaml:"custom_data_file,omitempty"`
	// Initialization sources are create-only. Never serialize inline script text
	// or its file path to plans or creation-spec JSON.
	InitScriptFile string  `yaml:"init_script_file,omitempty" json:"-"`
	InitScript     *string `yaml:"init_script,omitempty" json:"-"`
}

// ImageReference selects a generalized Linux platform/Marketplace image by URN parts.
// A nil reference preserves the original managed/gallery image configuration and digest.
type ImageReference struct {
	Publisher string `yaml:"publisher" json:"publisher"`
	Offer     string `yaml:"offer" json:"offer"`
	SKU       string `yaml:"sku" json:"sku"`
	Version   string `yaml:"version" json:"version"`
}

var imageComponent = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
var platformVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

func (r ImageReference) Validate() error {
	if !imageComponent.MatchString(r.Publisher) || !imageComponent.MatchString(r.Offer) || !imageComponent.MatchString(r.SKU) {
		return errors.New("vm.image_reference requires valid publisher, offer and sku")
	}
	if r.Version != "latest" && !platformVersion.MatchString(r.Version) {
		return errors.New("vm.image_reference.version must be latest or an explicit numeric x.y.z version")
	}
	return nil
}

// InitializationConfigured reports whether a YAML initialization source was selected.
func (vm VM) InitializationConfigured() bool {
	return vm.CustomDataFile != "" || vm.InitScriptFile != "" || vm.InitScript != nil
}

func (vm VM) validateInitialization() error {
	sources := 0
	if vm.CustomDataFile != "" {
		sources++
	}
	if vm.InitScriptFile != "" {
		sources++
	}
	if vm.InitScript != nil {
		sources++
	}
	if sources > 1 {
		return errors.New("vm.custom_data_file, vm.init_script_file and vm.init_script are mutually exclusive")
	}
	if vm.InitScript != nil {
		return validateRawCustomData([]byte(*vm.InitScript))
	}
	return nil
}

type Disk struct {
	SizeGiB   int32  `yaml:"size_gib"`
	SKU       string `yaml:"sku"`
	Ephemeral bool   `yaml:"ephemeral,omitempty" json:",omitempty"`
	Placement string `yaml:"placement,omitempty" json:",omitempty"`
}
type DataDisk struct {
	LUN     int32  `yaml:"lun"`
	SizeGiB int32  `yaml:"size_gib"`
	SKU     string `yaml:"sku"`
}
type Network struct {
	SubnetID  string `yaml:"subnet_id"`
	PrivateIP string `yaml:"private_ip,omitempty" json:",omitempty"`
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
	// yaml.v3 otherwise permits lossy float-to-int coercion (for example 1.5 -> 1).
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return c, errors.New("decode config: invalid YAML (values suppressed)")
	}
	budget := 10000
	if err := validateNumericNodes(&document, "", 0, &budget); err != nil {
		return c, err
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
	if err := c.Logging.Validate(); err != nil {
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
	if err := c.Logging.Validate(); err != nil {
		return err
	}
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
	if c.ClusterName != "" || c.ClusterRole != "" {
		if !clusterName.MatchString(c.ClusterName) || (c.ClusterRole != "master" && c.ClusterRole != "workers") || c.Pool == nil || c.PoolName() != c.ClusterName+"-"+c.ClusterRole {
			return errors.New("invalid reserved cluster role identity")
		}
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
	if err := c.VM.validateInitialization(); err != nil {
		return err
	}
	if c.VM.ImageReference != nil {
		if c.VM.ImageID != "" {
			return errors.New("vm.image_id and vm.image_reference are mutually exclusive")
		}
		if err := c.VM.ImageReference.Validate(); err != nil {
			return err
		}
	} else if !imageID.MatchString(c.VM.ImageID) {
		return errors.New("specify vm.image_id (managed image or explicit gallery image version ARM ID) or vm.image_reference")
	}
	if !subnetID.MatchString(c.Network.SubnetID) {
		return errors.New("network.subnet_id must be a subnet ARM ID")
	}
	if !strings.EqualFold(strings.Split(c.Network.SubnetID, "/")[2], c.Azure.SubscriptionID) {
		return errors.New("subnet must belong to azure.subscription_id")
	}
	if c.Network.PrivateIP != "" {
		ip, err := netip.ParseAddr(c.Network.PrivateIP)
		if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() {
			return errors.New("network.private_ip must be a valid unicast IPv4 address")
		}
		if c.Pool != nil && c.PoolCount() > 1 {
			return errors.New("one static private IP cannot be shared by multiple pool VMs")
		}
	}
	if err := c.VM.OSDisk.validateOS(); err != nil {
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
	maxTags := 47
	if c.Pool != nil {
		if err := c.ValidatePool(); err != nil {
			return err
		}
		maxTags = 45
		if c.ClusterName != "" {
			maxTags = 43
		}
	}
	if len(c.Tags) > maxTags {
		return fmt.Errorf("at most %d user tags are supported in this mode", maxTags)
	}
	return nil
}
func (d Disk) validateOS() error {
	if !d.Ephemeral && d.Placement != "" {
		return errors.New("placement requires ephemeral: true")
	}
	if d.Ephemeral {
		if d.SizeGiB < 1 || d.SizeGiB > 2048 {
			return errors.New("ephemeral size_gib must be 1-2048 and fit the selected VM local storage")
		}
		switch d.Placement {
		case "", "CacheDisk", "ResourceDisk", "NvmeDisk":
		default:
			return errors.New("ephemeral placement must be CacheDisk, ResourceDisk, NvmeDisk or omitted (Azure default)")
		}
		if d.SKU == "" {
			return nil
		}
	}
	return diskValid(d.SizeGiB, d.SKU, true)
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
	if err := c.VM.validateInitialization(); err != nil {
		return m, err
	}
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
	if !c.VM.InitializationConfigured() {
		return m, nil
	}
	var data []byte
	if c.VM.InitScript != nil {
		data = []byte(*c.VM.InitScript)
	} else {
		path := c.VM.CustomDataFile
		if c.VM.InitScriptFile != "" {
			path = c.VM.InitScriptFile
		}
		data, err = readBounded(c.ResolvePath(path), MaxCustomDataBytes)
		if err != nil {
			return m, fmt.Errorf("read custom data: %w", err)
		}
	}
	if err := validateRawCustomData(data); err != nil {
		return m, err
	}
	m.CustomDataBase64 = base64.StdEncoding.EncodeToString(data)
	return m, nil
}

func validateRawCustomData(data []byte) error {
	if len(data) == 0 {
		return errors.New("custom data must not be empty")
	}
	if len(data) > MaxCustomDataBytes {
		return errors.New("custom data exceeds 65535 raw bytes")
	}
	if !bytes.HasPrefix(data, []byte("#cloud-config")) && !bytes.HasPrefix(data, []byte("#!")) {
		return errors.New("custom data must start with #cloud-config or a script shebang; supply raw text, not base64")
	}
	return nil
}

// ValidateMaterial checks the creation payload supplied by a Go provider caller.
// A configured inline script must match the material exactly. File content is
// intentionally read once by ReadMaterial, not reopened at each VM creation.
func (c Config) ValidateMaterial(m Material) error {
	if err := m.Validate(); err != nil {
		return err
	}
	if c.VM.InitializationConfigured() && m.CustomDataBase64 == "" {
		return errors.New("configured custom data material is missing")
	}
	if c.VM.InitScript != nil && m.CustomDataBase64 != base64.StdEncoding.EncodeToString([]byte(*c.VM.InitScript)) {
		return errors.New("inline initialization script does not match custom data material")
	}
	return nil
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

// Validate integer schema fields before yaml.v3 can truncate floats to int.
// Follow aliases/merge mappings with a depth bound without losing schema paths.
func validateNumericNodes(node *yaml.Node, path string, depth int, budget *int) error {
	*budget = *budget - 1
	if *budget < 0 {
		return errors.New("YAML validation work limit exceeded (alias expansion or excessive nodes)")
	}
	if depth > 100 {
		return errors.New("YAML nesting exceeds validation limit")
	}
	if node.Kind == yaml.DocumentNode {
		for _, child := range node.Content {
			if err := validateNumericNodes(child, path, depth+1, budget); err != nil {
				return err
			}
		}
		return nil
	}
	if node.Kind == yaml.AliasNode {
		return validateNumericNodes(node.Alias, path, depth+1, budget)
	}
	switch path {
	case "vm.os_disk.ephemeral", "master.vm.os_disk.ephemeral", "workers.vm.os_disk.ephemeral":
		if node.Tag != "!!bool" {
			return fmt.Errorf("%s must be a YAML boolean", path)
		}
	case "version", "pool.count", "vm.os_disk.size_gib", "vm.data_disks[].size_gib", "vm.data_disks[].lun", "workers.count", "master.vm.os_disk.size_gib", "master.vm.data_disks[].size_gib", "master.vm.data_disks[].lun", "workers.vm.os_disk.size_gib", "workers.vm.data_disks[].size_gib", "workers.vm.data_disks[].lun":
		if node.Tag != "!!int" {
			return fmt.Errorf("%s must be an integer, not a float/string/null", path)
		}
	}
	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i].Value
			next := key
			if path != "" {
				next = path + "." + key
			}
			if key == "<<" {
				next = path
			}
			if err := validateNumericNodes(node.Content[i+1], next, depth+1, budget); err != nil {
				return err
			}
		}
	}
	if node.Kind == yaml.SequenceNode {
		next := path
		if path == "vm.data_disks" || path == "master.vm.data_disks" || path == "workers.vm.data_disks" {
			next += "[]"
		}
		for _, child := range node.Content {
			if err := validateNumericNodes(child, next, depth+1, budget); err != nil {
				return err
			}
		}
	}
	return nil
}

// ValidateScale permits desired zero only in the explicit scale workflow.
// All creation inputs remain required because a pool can contain missing slots.
func (c Config) ValidateScale() error {
	if err := c.ValidateScalePool(); err != nil {
		return err
	}
	p := *c.Pool
	n := 1
	p.Count = &n
	c.Pool = &p
	return c.ValidateCreate()
}
func (c Config) ValidateScalePool() error {
	if c.Pool == nil {
		return errors.New("pool configuration is required")
	}
	if c.PoolCount() < 0 || c.PoolCount() > MaxPoolCount {
		return fmt.Errorf("scale count must be 0-%d", MaxPoolCount)
	}
	p := *c.Pool
	n := 1
	p.Count = &n
	c.Pool = &p
	return c.ValidatePool()
}
