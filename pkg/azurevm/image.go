package azurevm

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
)

// checkImage rejects specialized/Windows images and images carrying data disks.
// A data disk image needs an explicit FromImage mapping; v1 supports empty data
// disks only and must not accidentally inherit unconfigured disks.
func (s *Service) checkImage(ctx context.Context, c config.Config) error {
	if c.VM.ImageReference != nil {
		_, err := s.resolvePlatformImage(ctx, c)
		return err
	}
	parts := strings.Split(c.VM.ImageID, "/") // ValidateCreate has checked the complete shape.
	subscription, rg := parts[2], parts[4]
	if strings.EqualFold(parts[7], "images") {
		client, err := armcompute.NewImagesClient(subscription, s.cred, s.options)
		if err != nil {
			return errors.New("construct image client failed")
		}
		image, err := client.Get(ctx, rg, parts[8], nil)
		if err != nil {
			return safeError("read managed image", err)
		}
		if image.Properties == nil || image.Properties.StorageProfile == nil || image.Properties.StorageProfile.OSDisk == nil {
			return errors.New("image OS metadata is missing")
		}
		storage := image.Properties.StorageProfile
		if len(storage.DataDisks) > 0 {
			return errors.New("images containing data disks are not supported in v1")
		}
		if image.Location == nil || !strings.EqualFold(*image.Location, c.Azure.Location) {
			return errors.New("managed image location must equal azure.location")
		}
		return validateImageOS(storage.OSDisk.OSType, storage.OSDisk.OSState, storage.OSDisk.DiskSizeGB, c.VM.OSDisk.SizeGiB)
	}
	defs, err := armcompute.NewGalleryImagesClient(subscription, s.cred, s.options)
	if err != nil {
		return errors.New("construct gallery client failed")
	}
	definition, err := defs.Get(ctx, rg, parts[8], parts[10], nil)
	if err != nil {
		return safeError("read gallery image definition", err)
	}
	if definition.Properties == nil {
		return errors.New("gallery image definition metadata is missing")
	}
	if definition.Properties.PurchasePlan != nil {
		return errors.New("gallery images requiring a marketplace purchase plan are not supported in v1")
	}
	if err := validateImageOS(definition.Properties.OSType, definition.Properties.OSState, nil, c.VM.OSDisk.SizeGiB); err != nil {
		return err
	}
	versions, err := armcompute.NewGalleryImageVersionsClient(subscription, s.cred, s.options)
	if err != nil {
		return errors.New("construct gallery version client failed")
	}
	version, err := versions.Get(ctx, rg, parts[8], parts[10], parts[12], nil)
	if err != nil {
		return safeError("read gallery image version", err)
	}
	if version.Properties == nil || version.Properties.StorageProfile == nil || version.Properties.StorageProfile.OSDiskImage == nil {
		return errors.New("gallery image version OS metadata is missing")
	}
	storage := version.Properties.StorageProfile
	if len(storage.DataDiskImages) > 0 {
		return errors.New("images containing data disks are not supported in v1")
	}
	if storage.OSDiskImage.SizeInGB != nil && c.VM.OSDisk.SizeGiB < *storage.OSDiskImage.SizeInGB {
		return fmt.Errorf("OS disk size must be at least image size %d GiB", *storage.OSDiskImage.SizeInGB)
	}
	return nil
}
func validateImageOS(osType *armcompute.OperatingSystemTypes, state *armcompute.OperatingSystemStateTypes, min *int32, requested int32) error {
	if osType == nil || *osType != armcompute.OperatingSystemTypesLinux || state == nil || *state != armcompute.OperatingSystemStateTypesGeneralized {
		return errors.New("only generalized Linux images are supported")
	}
	if min != nil && requested < *min {
		return fmt.Errorf("OS disk size must be at least image size %d GiB", *min)
	}
	return nil
}

// resolvePlatformImage reads only image inventory, never accepts Marketplace terms.
// Resolve latest to an explicit version before getting metadata and creating a VM
// so the actual image is the same version that was checked. ARM checks OS disk
// size, VM architecture/generation and other compatibility; this API does not
// expose the source OS disk size or generalized/specialized state for platform images.
func (s *Service) resolvePlatformImage(ctx context.Context, c config.Config) (config.ImageReference, error) {
	r := *c.VM.ImageReference
	client, err := armcompute.NewVirtualMachineImagesClient(s.subscription, s.cred, s.options)
	if err != nil {
		return r, errors.New("construct platform image client failed")
	}
	if r.Version == "latest" {
		list, err := client.List(ctx, c.Azure.Location, r.Publisher, r.Offer, r.SKU, &armcompute.VirtualMachineImagesClientListOptions{Top: to.Ptr(int32(1)), Orderby: to.Ptr("name desc")})
		if err != nil {
			return r, safeError("resolve latest platform image version", err)
		}
		if len(list.VirtualMachineImageResourceArray) == 0 || list.VirtualMachineImageResourceArray[0] == nil {
			return r, errors.New("platform image has no versions in azure.location")
		}
		r.Version = stringValue(list.VirtualMachineImageResourceArray[0].Name)
		if r.Version == "latest" || r.Validate() != nil {
			return r, errors.New("platform image version metadata is missing or invalid")
		}
	}
	image, err := client.Get(ctx, c.Azure.Location, r.Publisher, r.Offer, r.SKU, r.Version, nil)
	if err != nil {
		return r, safeError("read platform image", err)
	}
	if !strings.EqualFold(stringValue(image.Location), c.Azure.Location) || stringValue(image.Name) != r.Version {
		return r, errors.New("platform image region/version metadata does not match the requested image")
	}
	p := image.Properties
	if p == nil || p.OSDiskImage == nil || p.OSDiskImage.OperatingSystem == nil || *p.OSDiskImage.OperatingSystem != armcompute.OperatingSystemTypesLinux {
		return r, errors.New("only Linux platform images with OS metadata are supported")
	}
	if p.Plan != nil {
		return r, errors.New("platform images requiring a marketplace purchase plan are not supported")
	}
	if len(p.DataDiskImages) > 0 {
		return r, errors.New("images containing data disks are not supported")
	}
	return r, nil
}
