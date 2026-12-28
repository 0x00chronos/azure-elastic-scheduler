package azurevm

import (
	"context"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v7"
)

func TestStaticPrivateIPAndRoleTags(t *testing.T) {
	c := poolConfig(1)
	c.Pool.Name = "demo-master"
	c.VM.Name = "demo-master-001"
	c.ClusterName = "demo"
	c.ClusterRole = "master"
	c.Network.PrivateIP = "10.20.1.10"
	if err := c.ValidateCreate(); err != nil {
		t.Fatal(err)
	}
	nic := BuildNIC(c, "operation")
	props := nic.Properties.IPConfigurations[0].Properties
	if *props.PrivateIPAllocationMethod != armnetwork.IPAllocationMethodStatic || *props.PrivateIPAddress != "10.20.1.10" || props.PublicIPAddress != nil {
		t.Fatal("wrong static NIC payload")
	}
	if *nic.Tags["aes-cluster"] != "demo" || *nic.Tags["aes-role"] != "master" {
		t.Fatal("missing separate role ownership")
	}
	c.Pool.Count = to.Ptr(2)
	if err := c.ValidateCreate(); err == nil {
		t.Fatal("shared static IP accepted")
	}
	c.Network.PrivateIP = ""
	p := BuildNIC(c, "operation").Properties.IPConfigurations[0].Properties
	if *p.PrivateIPAllocationMethod != armnetwork.IPAllocationMethodDynamic || p.PrivateIPAddress != nil {
		t.Fatal("dynamic allocation regressed")
	}
}
func TestClusterRoleRejectsLegacyAndCrossRoleResources(t *testing.T) {
	c := poolConfig(1)
	c.Pool.Name = "demo-master"
	c.VM.Name = "demo-master-001"
	c.ClusterName = "demo"
	c.ClusterRole = "master"
	legacy := c
	legacy.ClusterName = ""
	legacy.ClusterRole = ""
	vm := BuildVM(c, testMaterial(t), "/nic", "0123456789abcdef0123456789abcdef")
	vm.ID = to.Ptr(vmID(c))
	vm.Name = to.Ptr(c.VM.Name)
	vm.Properties.VMID = to.Ptr("10000000-0000-0000-0000-000000000001")
	if _, err := scaleVMIdentity(c, vm); err != nil {
		t.Fatal(err)
	}
	if _, err := scaleVMIdentity(legacy, vm); err == nil {
		t.Fatal("legacy pool adopted v2 cluster asset")
	}
	vm.Tags["aes-role"] = to.Ptr("workers")
	if _, err := scaleVMIdentity(c, vm); err == nil {
		t.Fatal("cross-role identity accepted")
	}
	vm.Tags = tags(legacy, "0123456789abcdef0123456789abcdef")
	if _, err := scaleVMIdentity(c, vm); err == nil {
		t.Fatal("cluster adopted legacy asset")
	}
}
func TestPoolMemberPrivateIP(t *testing.T) {
	// Reuse the real SDK mocked pool fixture; add the allocated address to its NIC.
	w := newScaleWorld(t, 1)
	c := poolConfig(1)
	nic := w.asset(1, "nic")
	cfg := objectProps(nic)["ipConfigurations"].([]any)[0].(map[string]any)
	objectProps(cfg)["privateIPAddress"] = "10.20.1.10"
	ip, err := w.service.PoolMemberIPv4(context.Background(), c, "workers-001")
	if err != nil || ip != "10.20.1.10" {
		t.Fatalf("got %s %v", ip, err)
	}
	objectProps(nic)["virtualMachine"] = map[string]any{"id": "/foreign/vm"}
	if _, err = w.service.PoolMemberIPv4(context.Background(), c, "workers-001"); err == nil {
		t.Fatal("wrong attachment was accepted")
	}
	if len(w.mutations()) != 0 {
		t.Fatal("address lookup mutated Azure")
	}
}

func TestStaticAddressPreflight(t *testing.T) {
	c := testConfig()
	c.Network.PrivateIP = "10.20.1.10"
	subnet := restStep{method: "GET", path: "/subnets/workers", code: 200, body: jsonBody(map[string]any{"id": c.Network.SubnetID, "properties": map[string]any{"addressPrefix": "10.20.1.0/24"}})}
	for _, available := range []bool{true, false} {
		s, records := mockedService(t, []restStep{subnet, {method: "GET", path: "/CheckIPAddressAvailability", code: 200, body: jsonBody(map[string]any{"available": available})}})
		err := s.checkStaticIP(context.Background(), c)
		if (err == nil) != available {
			t.Fatalf("availability %t got %v", available, err)
		}
		assertNoDelete(t, *records)
	}
	c.Network.PrivateIP = "10.20.2.10"
	s, records := mockedService(t, []restStep{subnet})
	if err := s.checkStaticIP(context.Background(), c); err == nil || len(*records) != 1 {
		t.Fatal("out-of-subnet static IP accepted")
	}
}
