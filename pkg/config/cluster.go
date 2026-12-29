package config

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Cluster is the v2 public configuration. The v1 VM provider remains reusable;
// both role pools share the explicitly selected Azure scope and auth context.
type Cluster struct {
	Version int               `yaml:"version"`
	Name    string            `yaml:"name"`
	Azure   Azure             `yaml:"azure"`
	Auth    Auth              `yaml:"auth"`
	Network Network           `yaml:"network"`
	Logging Logging           `yaml:"logging,omitempty"`
	Tags    map[string]string `yaml:"tags,omitempty"`
	Master  ClusterMaster     `yaml:"master"`
	Workers ClusterWorkers    `yaml:"workers"`
	Spark   *SparkRuntime     `yaml:"spark,omitempty"`
	baseDir string
}
type ClusterMaster struct {
	PrivateIP string `yaml:"private_ip,omitempty"`
	VM        VM     `yaml:"vm"`
}
type ClusterWorkers struct {
	Count int `yaml:"count"`
	VM    VM  `yaml:"vm"`
}

var clusterName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,43}[a-z0-9]$|^[a-z]$`)

func LoadCluster(path string) (Cluster, error) {
	var c Cluster
	data, err := readBounded(path, 1024*1024)
	if err != nil {
		return c, fmt.Errorf("read cluster config: %w", err)
	}
	var doc yaml.Node
	if err = yaml.Unmarshal(data, &doc); err != nil {
		return c, errors.New("invalid cluster YAML (values suppressed)")
	}
	budget := 10000
	if err = validateNumericNodes(&doc, "", 0, &budget); err != nil {
		return c, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err = dec.Decode(&c); err != nil {
		return c, errors.New("invalid cluster YAML, wrong type, duplicate or unknown field (values suppressed)")
	}
	var extra any
	if err = dec.Decode(&extra); err != io.EOF {
		return c, errors.New("cluster YAML must contain exactly one document")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return c, err
	}
	c.baseDir = filepath.Dir(abs)
	if c.Azure.Cloud == "" {
		c.Azure.Cloud = "public"
	}
	if err = c.Logging.Validate(); err != nil {
		return c, err
	}
	return c, nil
}
func (c Cluster) RoleConfig(master bool, count int) Config {
	name := c.Name + "-workers"
	vm := c.Workers.VM
	ip := ""
	if master {
		name = c.Name + "-master"
		vm = c.Master.VM
		ip = c.Master.PrivateIP
	}
	vm.Name = name
	role := "workers"
	if master {
		role = "master"
	}
	return Config{Version: 1, Azure: c.Azure, Auth: c.Auth, Logging: c.Logging, Network: Network{SubnetID: c.Network.SubnetID, PrivateIP: ip}, VM: vm, Pool: &Pool{Name: name, Count: &count}, Tags: c.Tags, ClusterName: c.Name, ClusterRole: role, baseDir: c.baseDir}
}
func (c Cluster) ValidateTarget() error {
	if c.Version != 2 {
		return errors.New("cluster config version must be 2; see examples/cluster.yaml")
	}
	if !clusterName.MatchString(c.Name) {
		return errors.New("name must be 1-45 lowercase letters/digits/hyphens, start with a letter and end with a letter/digit")
	}
	if c.Network.PrivateIP != "" {
		return errors.New("place the optional static IP in master.private_ip, not network.private_ip")
	}
	if c.Master.VM.Name != "" || c.Workers.VM.Name != "" {
		return errors.New("master.vm.name and workers.vm.name are generated from the cluster name; omit them")
	}
	return c.RoleConfig(true, 0).ValidateTarget()
}
func (c Cluster) ValidateCreate() error {
	if err := c.ValidateTarget(); err != nil {
		return err
	}
	if c.Workers.Count < 1 || c.Workers.Count > MaxPoolCount {
		return fmt.Errorf("workers.count must be 1-%d", MaxPoolCount)
	}
	if err := c.RoleConfig(true, 1).ValidateCreate(); err != nil {
		return fmt.Errorf("master config: %w", err)
	}
	if err := c.RoleConfig(false, c.Workers.Count).ValidateCreate(); err != nil {
		return fmt.Errorf("workers config: %w", err)
	}
	return nil
}

// RenderWorkerInit substitutes only two literal placeholders. No template or
// shell evaluation occurs on the scheduler. For offline preflight use a
// same-length-or-longer IPv4 placeholder, and render again from actual NIC IP.
func RenderWorkerInit(c Config, m Material, ip string) (Config, Material, error) {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is4() {
		return c, m, errors.New("Worker initialization requires a numeric Master IPv4 address")
	}
	if m.CustomDataBase64 == "" {
		return c, m, nil
	}
	raw, err := base64.StdEncoding.DecodeString(m.CustomDataBase64)
	if err != nil {
		return c, m, errors.New("invalid worker initialization material")
	}
	val := strings.NewReplacer("{{MASTER_IP}}", ip, "{{MASTER_URL}}", "spark://"+ip+":7077").Replace(string(raw))
	if err := validateRawCustomData([]byte(val)); err != nil {
		return c, m, err
	}
	if c.VM.InitScript != nil {
		c.VM.InitScript = &val
	}
	m.CustomDataBase64 = base64.StdEncoding.EncodeToString([]byte(val))
	if err = c.ValidateMaterial(m); err != nil {
		return c, m, err
	}
	return c, m, nil
}
