package config

import (
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"
)

func validCluster() Cluster {
	old := validConfig()
	vm := old.VM
	vm.Name = ""
	return Cluster{Version: 2, Name: "spark-test", Azure: old.Azure, Auth: old.Auth, Network: old.Network, Master: ClusterMaster{PrivateIP: "10.20.1.10", VM: vm}, Workers: ClusterWorkers{Count: 2, VM: vm}}
}
func TestClusterRoleConfig(t *testing.T) {
	c := validCluster()
	if err := c.ValidateCreate(); err != nil {
		t.Fatal(err)
	}
	m, w := c.RoleConfig(true, 1), c.RoleConfig(false, 2)
	if m.PoolName() != "spark-test-master" || m.SlotName(1) != "spark-test-master-001" || m.Network.PrivateIP != "10.20.1.10" || m.ClusterRole != "master" {
		t.Fatal("bad Master role")
	}
	if w.PoolName() != "spark-test-workers" || w.SlotName(2) != "spark-test-workers-002" || w.Network.PrivateIP != "" || w.ClusterRole != "workers" {
		t.Fatal("bad Worker role")
	}
	for _, alter := range []func(*Cluster){func(c *Cluster) { c.Version = 1 }, func(c *Cluster) { c.Name = "../bad" }, func(c *Cluster) { c.Workers.Count = 0 }, func(c *Cluster) { c.Master.PrivateIP = "not-ip" }, func(c *Cluster) { c.Master.PrivateIP = "255.255.255.255" }, func(c *Cluster) { c.Workers.VM.Name = "overridden" }, func(c *Cluster) { c.Network.PrivateIP = "10.1.1.1" }} {
		bad := validCluster()
		alter(&bad)
		if err := bad.ValidateCreate(); err == nil {
			t.Fatal("invalid cluster accepted")
		}
	}
	c.Master.VM = VM{}
	c.Workers.VM = VM{}
	c.Workers.Count = 0
	c.Network.SubnetID = ""
	if err := c.ValidateTarget(); err != nil {
		t.Fatal("target-only config must not require creation materials", err)
	}
}
func TestClusterYAMLStrictAndRelativePaths(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cluster.yaml")
	for _, raw := range []string{"version: 2\nworkers:\n  count: 2.5\n", "version: 2\nmaster:\n  vm:\n    os_disk:\n      size_gib: 2.5\n", "version: 2\nworkers:\n  vm:\n    data_disks:\n      - lun: 1.5\n", "version: 2\nunknown: true\n", "version: 2\nversion: 2\n", "version: 2\n---\nversion: 2\n"} {
		put(t, path, []byte(raw))
		if _, err := LoadCluster(path); err == nil {
			t.Fatal("invalid config should fail")
		}
	}
	put(t, path, []byte("version: 2\nname: spark-test\nmaster:\n  private_ip: 10.20.1.10\n  vm:\n    ssh_public_key_file: id.pub\nworkers:\n  count: 2\n  vm:\n    init_script_file: init.sh\n"))
	c, err := LoadCluster(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.RoleConfig(true, 1).ResolvePath("id.pub") != filepath.Join(dir, "id.pub") || c.RoleConfig(false, 2).ResolvePath("init.sh") != filepath.Join(dir, "init.sh") {
		t.Fatal("role paths not rooted at cluster YAML")
	}
}
func TestRenderWorkerInit(t *testing.T) {
	c := validCluster()
	raw := "#!/bin/sh\necho {{MASTER_IP}} {{MASTER_URL}} $HOME\n"
	c.Workers.VM.InitScript = &raw
	c.baseDir = t.TempDir()
	put(t, filepath.Join(c.baseDir, "id.pub"), publicKey(t))
	w := c.RoleConfig(false, 2)
	m, err := w.ReadMaterial()
	if err != nil {
		t.Fatal(err)
	}
	w2, m2, err := RenderWorkerInit(w, m, "10.20.1.10")
	if err != nil {
		t.Fatal(err)
	}
	want := "#!/bin/sh\necho 10.20.1.10 spark://10.20.1.10:7077 $HOME\n"
	if m2.CustomDataBase64 != base64.StdEncoding.EncodeToString([]byte(want)) || *w2.VM.InitScript != want || *w.VM.InitScript != raw {
		t.Fatal("invalid rendering or input mutation")
	}
	tooLong := "#!/bin/sh\n" + strings.Repeat("{{MASTER_IP}}", 5000)
	c.Workers.VM.InitScript = &tooLong
	w = c.RoleConfig(false, 2)
	m, err = w.ReadMaterial()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = RenderWorkerInit(w, m, "192.168.100.100"); err == nil {
		t.Fatal("expanded script must respect size bound")
	}
}
