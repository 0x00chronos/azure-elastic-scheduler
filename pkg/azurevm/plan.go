package azurevm

import "github.com/0x00chronos/azure-elastic-scheduler/pkg/config"

// Plan is intentionally not an ARM payload: no SSH key, script body, secret, or
// environment value is exposed. It is an offline description, not an Azure what-if.
type Plan struct {
	Pool                     string                 `json:"pool,omitempty"`
	DesiredCount             int                    `json:"desired_count,omitempty"`
	VMNames                  []string               `json:"vm_names,omitempty"`
	Mode                     string                 `json:"mode"`
	Cloud                    string                 `json:"cloud"`
	SubscriptionID           string                 `json:"subscription_id"`
	ResourceGroup            string                 `json:"resource_group"`
	Location                 string                 `json:"location"`
	Authentication           string                 `json:"authentication"`
	VMName                   string                 `json:"vm_name,omitempty"`
	VMSize                   string                 `json:"vm_size"`
	ImageID                  string                 `json:"image_id,omitempty"`
	ImageReference           *config.ImageReference `json:"image_reference,omitempty"`
	SubnetID                 string                 `json:"subnet_id"`
	PublicIP                 bool                   `json:"public_ip"`
	PrivateIP                string                 `json:"private_ip,omitempty"`
	OSDisk                   PlannedDisk            `json:"os_disk"`
	DataDisks                []PlannedDisk          `json:"data_disks"`
	InitializationConfigured bool                   `json:"initialization_configured"`
	DiskDeleteOption         string                 `json:"disk_delete_option"`
	Warnings                 []string               `json:"warnings"`
}
type PlannedDisk struct {
	LUN       *int32 `json:"lun,omitempty"`
	SizeGiB   int32  `json:"size_gib"`
	SKU       string `json:"sku,omitempty"`
	Ephemeral bool   `json:"ephemeral,omitempty"`
	Placement string `json:"placement,omitempty"`
}

func BuildPlan(c config.Config) Plan {
	disks := make([]PlannedDisk, 0, len(c.VM.DataDisks))
	for _, d := range c.VM.DataDisks {
		lun := d.LUN
		disks = append(disks, PlannedDisk{LUN: &lun, SizeGiB: d.SizeGiB, SKU: d.SKU})
	}
	plan := Plan{
		Mode: "offline_no_azure_calls", Cloud: c.Azure.Cloud, SubscriptionID: c.Azure.SubscriptionID, ResourceGroup: c.Azure.ResourceGroup, Location: c.Azure.Location,
		Authentication: c.Auth.Type, VMName: c.VM.Name, VMSize: c.VM.Size, ImageID: c.VM.ImageID, ImageReference: c.VM.ImageReference, SubnetID: c.Network.SubnetID, PublicIP: false,
		OSDisk: PlannedDisk{SizeGiB: c.VM.OSDisk.SizeGiB, SKU: c.VM.OSDisk.SKU, Ephemeral: c.VM.OSDisk.Ephemeral, Placement: c.VM.OSDisk.Placement}, DataDisks: disks,
		InitializationConfigured: c.VM.InitializationConfigured(), PrivateIP: c.Network.PrivateIP, DiskDeleteOption: "Detach",
		Warnings: []string{"Offline only: quota, region/SKU/image compatibility, image metadata, subnet access and RBAC are not checked.", "Create allocates billable resources; no public IP is created.", "ARM success does not establish cloud-init or workload readiness.", "Failed or canceled creates retain potentially created resources; inspect ownership before manual cleanup."},
	}
	if r := c.VM.ImageReference; r != nil && r.Version == "latest" {
		plan.Warnings = append(plan.Warnings, "Platform image latest is resolved online for each newly created VM; pin an explicit version for an identical cluster image.")
	}
	if c.VM.OSDisk.Ephemeral {
		plan.Warnings = append(plan.Warnings, "Ephemeral OS disk is local and nonpersistent; VM deletion destroys it. Detach applies only to managed data disks. VM SKU and local capacity are checked online.")
	}
	if c.Pool != nil {
		plan.Pool = c.PoolName()
		plan.DesiredCount = c.PoolCount()
		plan.VMName = ""
		for i := 1; i <= c.PoolCount(); i++ {
			plan.VMNames = append(plan.VMNames, c.SlotName(i))
		}
		plan.Warnings = append(plan.Warnings, "Desired slots only: existing owned VMs are not updated or started; extra pool VMs are never stopped or deleted. Existing resources are not checked offline.")
	}
	return plan
}
