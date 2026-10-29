package azurevm

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
)

// checkImage rejects specialized/Windows images and images carrying data disks.
// A data disk image needs an explicit FromImage mapping; v1 supports empty data
// disks only and must not accidentally inherit unconfigured disks.
func (s *Service) checkImage(ctx context.Context, c config.Config) error {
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
