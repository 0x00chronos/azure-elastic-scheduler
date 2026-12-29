package azurevm

import (
	"fmt"
	"strings"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v7"
)

func tags(c config.Config, operation string) map[string]*string {
	out := make(map[string]*string, len(c.Tags)+3)
	for k, v := range c.Tags {
		out[k] = to.Ptr(v)
	}
	out["aes-managed-by"] = to.Ptr("azure-elastic-scheduler")
	out["aes-operation"] = to.Ptr(operation)
	out["aes-vm"] = to.Ptr(c.VM.Name)
	if c.Pool != nil {
		out["aes-pool"] = to.Ptr(c.PoolName())
		out["aes-slot"] = to.Ptr(c.VM.Name)
	}
	if c.ClusterName != "" {
		out["aes-cluster"] = to.Ptr(c.ClusterName)
		out["aes-role"] = to.Ptr(c.ClusterRole)
	}
	return out
}

// BuildNIC builds a private-only NIC payload; callers validate configuration first.
func BuildNIC(c config.Config, operation string) armnetwork.Interface {
	ip := &armnetwork.InterfaceIPConfigurationPropertiesFormat{
		PrivateIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
		Subnet:                    &armnetwork.Subnet{ID: to.Ptr(c.Network.SubnetID)},
		Primary:                   to.Ptr(true),
	}
	if c.Network.PrivateIP != "" {
		ip.PrivateIPAllocationMethod = to.Ptr(armnetwork.IPAllocationMethodStatic)
		ip.PrivateIPAddress = to.Ptr(c.Network.PrivateIP)
	}
	return armnetwork.Interface{
		Location: to.Ptr(c.Azure.Location), Tags: tags(c, operation),
		Properties: &armnetwork.InterfacePropertiesFormat{
			IPConfigurations: []*armnetwork.InterfaceIPConfiguration{{
				Name:       to.Ptr("ipconfig1"),
				Properties: ip,
			}},
		},
	}
}

// BuildVM never prints its payload: it includes custom data and SSH material.
func BuildVM(c config.Config, material config.Material, nicID, operation string) armcompute.VirtualMachine {
	osProfile := &armcompute.OSProfile{
		ComputerName: to.Ptr(c.VM.Name), AdminUsername: to.Ptr(c.VM.AdminUsername),
		LinuxConfiguration: &armcompute.LinuxConfiguration{
			DisablePasswordAuthentication: to.Ptr(true), ProvisionVMAgent: to.Ptr(true),
			SSH: &armcompute.SSHConfiguration{PublicKeys: []*armcompute.SSHPublicKey{{
				Path: to.Ptr("/home/" + c.VM.AdminUsername + "/.ssh/authorized_keys"), KeyData: to.Ptr(material.SSHPublicKey),
			}}},
		},
	}
	if material.CustomDataBase64 != "" {
		osProfile.CustomData = to.Ptr(material.CustomDataBase64)
	}
	disks := make([]*armcompute.DataDisk, 0, len(c.VM.DataDisks))
	for _, d := range c.VM.DataDisks {
		disks = append(disks, &armcompute.DataDisk{
			Name: to.Ptr(resourceName(c.VM.Name, fmt.Sprintf("data-%d", d.LUN), operation)), Lun: to.Ptr(d.LUN),
			DiskSizeGB: to.Ptr(d.SizeGiB), CreateOption: to.Ptr(armcompute.DiskCreateOptionTypesEmpty),
			ManagedDisk:  &armcompute.ManagedDiskParameters{StorageAccountType: to.Ptr(armcompute.StorageAccountTypes(d.SKU))},
			DeleteOption: to.Ptr(armcompute.DiskDeleteOptionTypesDetach), Caching: to.Ptr(armcompute.CachingTypesNone),
		})
	}
	osDisk := &armcompute.OSDisk{
		Name: to.Ptr(resourceName(c.VM.Name, "os", operation)), OSType: to.Ptr(armcompute.OperatingSystemTypesLinux),
		CreateOption: to.Ptr(armcompute.DiskCreateOptionTypesFromImage), DiskSizeGB: to.Ptr(c.VM.OSDisk.SizeGiB),
		DeleteOption: to.Ptr(armcompute.DiskDeleteOptionTypesDetach), Caching: to.Ptr(armcompute.CachingTypesReadWrite),
	}
	if c.VM.OSDisk.SKU != "" {
		osDisk.ManagedDisk = &armcompute.ManagedDiskParameters{StorageAccountType: to.Ptr(armcompute.StorageAccountTypes(c.VM.OSDisk.SKU))}
	}
	if c.VM.OSDisk.Ephemeral {
		osDisk.DiffDiskSettings = &armcompute.DiffDiskSettings{Option: to.Ptr(armcompute.DiffDiskOptionsLocal)}
		if c.VM.OSDisk.Placement != "" {
			osDisk.DiffDiskSettings.Placement = to.Ptr(armcompute.DiffDiskPlacement(c.VM.OSDisk.Placement))
		}
		osDisk.Caching = to.Ptr(armcompute.CachingTypesReadOnly)
		// An ephemeral OS disk has no independently detachable managed disk.
		// Omit the delete option, as in Azure's ephemeral creation example.
		osDisk.DeleteOption = nil
	}
	image := &armcompute.ImageReference{ID: to.Ptr(c.VM.ImageID)}
	if r := c.VM.ImageReference; r != nil {
		image = &armcompute.ImageReference{Publisher: to.Ptr(r.Publisher), Offer: to.Ptr(r.Offer), SKU: to.Ptr(r.SKU), Version: to.Ptr(r.Version)}
	}
	return armcompute.VirtualMachine{
		Location: to.Ptr(c.Azure.Location), Tags: tags(c, operation),
		Properties: &armcompute.VirtualMachineProperties{
			HardwareProfile: &armcompute.HardwareProfile{VMSize: to.Ptr(armcompute.VirtualMachineSizeTypes(c.VM.Size))},
			StorageProfile: &armcompute.StorageProfile{
				ImageReference: image,
				OSDisk:         osDisk, DataDisks: disks,
			},
			OSProfile:      osProfile,
			NetworkProfile: &armcompute.NetworkProfile{NetworkInterfaces: []*armcompute.NetworkInterfaceReference{{ID: to.Ptr(nicID), Properties: &armcompute.NetworkInterfaceReferenceProperties{Primary: to.Ptr(true), DeleteOption: to.Ptr(armcompute.DeleteOptionsDetach)}}}},
		},
	}
}

// resourceName stays within the 80-character NIC/managed-disk limit while
// retaining the complete random ownership suffix. VM names are validated ASCII.
func resourceName(vm, kind, operation string) string {
	suffix := "-" + kind + "-" + operation
	maxPrefix := 80 - len(suffix)
	if maxPrefix < 1 {
		panic("invalid internal resource suffix")
	}
	if len(vm) > maxPrefix {
		vm = vm[:maxPrefix]
	}
	return strings.TrimRight(vm, "-") + suffix
}
