package azurevm

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
)

// checkEphemeralSKU performs a read-only preflight before creating any NIC.
// ARM still decides current capacity, image generation and security overhead.
func (s *Service) checkEphemeralSKU(ctx context.Context, c config.Config) error {
	if !c.VM.OSDisk.Ephemeral {
		return nil
	}
	client, err := armcompute.NewResourceSKUsClient(s.subscription, s.cred, s.options)
	if err != nil {
		return errors.New("construct VM SKU client failed")
	}
	pager := client.NewListPager(&armcompute.ResourceSKUsClientListOptions{Filter: to.Ptr("location eq '" + strings.ReplaceAll(c.Azure.Location, "'", "''") + "'")})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return safeError("read ephemeral VM SKU capabilities", err)
		}
		for _, sku := range page.Value {
			if sku == nil || !strings.EqualFold(stringValue(sku.Name), c.VM.Size) || !strings.EqualFold(stringValue(sku.ResourceType), "virtualMachines") {
				continue
			}
			for _, location := range sku.Locations {
				if strings.EqualFold(stringValue(location), c.Azure.Location) {
					return validateEphemeralSKU(c, *sku)
				}
			}
		}
	}
	return fmt.Errorf("VM SKU %s not found in region %s; ephemeral OS disk creation refused", c.VM.Size, c.Azure.Location)
}

func validateEphemeralSKU(c config.Config, sku armcompute.ResourceSKU) error {
	for _, restriction := range sku.Restrictions {
		if restriction != nil && restriction.Type != nil && *restriction.Type == armcompute.ResourceSKURestrictionsTypeLocation {
			for _, region := range restriction.Values {
				if strings.EqualFold(stringValue(region), c.Azure.Location) {
					return errors.New("VM SKU is restricted in the selected region")
				}
			}
		}
	}
	caps := map[string]string{}
	for _, cap := range sku.Capabilities {
		if cap != nil {
			caps[stringValue(cap.Name)] = stringValue(cap.Value)
		}
	}
	if !strings.EqualFold(caps["EphemeralOSDiskSupported"], "true") {
		return fmt.Errorf("VM SKU %s does not advertise EphemeralOSDiskSupported", c.VM.Size)
	}
	// These three capabilities are documented by Microsoft in the ephemeral OS
	// disk FAQ. Treat missing/malformed capacity as unavailable, never fallback
	// to a managed disk. Counts are MiB except CachedDiskBytes.
	capacity := func(name string, bytesPerUnit int64) int64 {
		n, err := strconv.ParseInt(caps[name], 10, 64)
		if err != nil || n < 0 || n > (1<<63-1)/bytesPerUnit {
			return 0
		}
		return n * bytesPerUnit
	}
	need := int64(c.VM.OSDisk.SizeGiB) * 1024 * 1024 * 1024
	local := map[string]int64{
		"CacheDisk":    capacity("CachedDiskBytes", 1),
		"ResourceDisk": capacity("MaxResourceVolumeMB", 1024*1024),
		"NvmeDisk":     capacity("NvmeDiskSizeInMiB", 1024*1024),
	}
	if placement := c.VM.OSDisk.Placement; placement != "" {
		if local[placement] < need {
			return fmt.Errorf("VM SKU %s %s capacity is insufficient for %d GiB ephemeral OS disk", c.VM.Size, placement, c.VM.OSDisk.SizeGiB)
		}
		return nil
	}
	for _, available := range local {
		if available >= need {
			return nil
		}
	}
	return fmt.Errorf("VM SKU %s has no advertised local disk large enough for %d GiB ephemeral OS disk", c.VM.Size, c.VM.OSDisk.SizeGiB)
}
