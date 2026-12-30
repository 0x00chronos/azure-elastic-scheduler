package azurevm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v7"
)

var scaleOperationID = regexp.MustCompile(`^[0-9a-f]{32}$`)
var scaleUniqueID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// PlanScale performs only reads. In contrast to the display-only pool status,
// any incomplete, conflicting or ambiguous inventory aborts the entire plan.
func (s *Service) PlanScale(ctx context.Context, c config.Config, material config.Material) (ScalePlan, error) {
	empty := ScalePlan{}
	if err := s.target(c); err != nil {
		return empty, err
	}
	if err := c.ValidateScalePool(); err != nil {
		return empty, err
	}
	started := time.Now()
	s.progress(ctx, slog.LevelInfo, "scale-plan", c, "", "inventory_requested", slog.Int("desired_count", c.PoolCount()))
	pageNumber := 0
	plan := ScalePlan{Version: 1, Cloud: c.Azure.Cloud, SubscriptionID: c.Azure.SubscriptionID, ResourceGroup: c.Azure.ResourceGroup, Pool: c.PoolName(), DesiredCount: c.PoolCount(), Keep: []VMIdentity{}, Create: []string{}, Delete: []DeleteTarget{}, Warnings: []string{
		"IRREVERSIBLE DATA LOSS: selected VM OS/data disks and NICs will be permanently deleted; no backup or workload drain is performed.",
		"Deletion selects highest numeric slots first; concurrent batches may complete out of order. Existing retained slots are never resized or automatically started.",
		"This read-only plan is not a transaction or lock. Apply rechecks immutable IDs and attachments but Azure DELETE has no conditional If-Match guarantee.",
		"An external single-writer window is required: exclude competing schedulers and portal changes until completion. Local locks do not coordinate other hosts.",
		"Any uncertain deletion or partial cleanup stops later batches after in-flight operations settle. Preserve the manifest/recovery record and inspect exact resources manually before new mutations.",
	}}
	pager := s.vms.NewListPager(c.Azure.ResourceGroup, nil)
	listed := map[string]*armcompute.VirtualMachine{}
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return empty, safeError("scale inventory incomplete", err)
		}
		pageNumber++
		s.progress(ctx, slog.LevelDebug, "scale-plan", c, "", "inventory_page", slog.Int("page", pageNumber), slog.Int("records", len(page.Value)))
		for _, vm := range page.Value {
			if vm == nil {
				return empty, errors.New("scale inventory contains a missing VM record")
			}
			name, id := stringValue(vm.Name), stringValue(vm.ID)
			if name == "" || strings.ContainsAny(name, "/\\?#%") || !strings.EqualFold(id, scaleResourceID(c, "Microsoft.Compute", "virtualMachines", name)) {
				return empty, errors.New("scale inventory contains an invalid or out-of-scope VM record")
			}
			ownerTags, tagsErr := normalizedScaleTags(vm.Tags)
			if tagsErr != nil {
				return empty, errors.New("scale inventory has duplicate case-variant ownership tag keys")
			}
			_, canonical := scaleSlot(c.PoolName(), name)
			_, caseInsensitiveCollision := scaleSlot(c.PoolName(), strings.ToLower(name))
			poolClaim := stringValue(ownerTags["aes-pool"]) == c.PoolName()
			clusterClaim := c.ClusterName != "" && stringValue(ownerTags["aes-cluster"]) == c.ClusterName && stringValue(ownerTags["aes-role"]) == c.ClusterRole
			unclassifiedToolPrefix := stringValue(ownerTags["aes-managed-by"]) == "azure-elastic-scheduler" && stringValue(ownerTags["aes-pool"]) == "" && strings.HasPrefix(strings.ToLower(name), c.PoolName()+"-")
			if !caseInsensitiveCollision && !poolClaim && !unclassifiedToolPrefix && !clusterClaim {
				continue
			}
			if tagsErr != nil || !canonical || !poolOwned(ownerTags, c.PoolName()) || !clusterTagsMatch(c, ownerTags) || stringValue(ownerTags["aes-slot"]) != name || stringValue(ownerTags["aes-vm"]) != name || !scaleOperationID.MatchString(stringValue(ownerTags["aes-operation"])) {
				return empty, errors.New("scale inventory contains a noncanonical slot or ownership conflict; no resources were changed")
			}
			key := strings.ToLower(id)
			if prior, ok := listed[key]; ok {
				if stringValue(prior.Name) != name || stringValue(prior.Tags["aes-operation"]) != stringValue(ownerTags["aes-operation"]) || listedVMUniqueID(*prior) != listedVMUniqueID(*vm) {
					return empty, errors.New("scale inventory changed during pagination")
				}
				continue
			}
			snapshot := *vm
			snapshot.Tags = ownerTags
			listed[key] = &snapshot
		}
	}
	names := make([]string, 0, len(listed))
	for _, vm := range listed {
		names = append(names, stringValue(vm.Name))
	}
	sort.Strings(names)
	present := map[int]bool{}
	// Corroborate that no disk/NIC reference is repeated between pool VMs, including
	// retained VMs. Independent managedBy/shared-disk checks remain mandatory.
	referenced := map[string]string{}
	for _, name := range names {
		key := strings.ToLower(scaleResourceID(c, "Microsoft.Compute", "virtualMachines", name))
		prior := listed[key]
		response, err := s.vms.Get(ctx, c.Azure.ResourceGroup, name, nil)
		if err != nil {
			return empty, safeError("read scale VM "+name, err)
		}
		identity, err := scaleVMIdentity(c, response.VirtualMachine)
		if err != nil {
			return empty, err
		}
		if identity.Name != name || !strings.EqualFold(identity.ID, key) || identity.Operation != stringValue(prior.Tags["aes-operation"]) {
			return empty, errors.New("VM ownership changed during scale planning")
		}
		if priorUnique := listedVMUniqueID(*prior); priorUnique != "" && !strings.EqualFold(priorUnique, identity.UniqueID) {
			return empty, errors.New("VM was replaced during scale planning")
		}
		if present[identity.Slot] {
			return empty, errors.New("duplicate canonical slot in scale inventory")
		}
		present[identity.Slot] = true
		s.progress(ctx, slog.LevelDebug, "scale-plan", c, identity.ID, "vm_identity_verified", slog.Int("slot", identity.Slot))
		for _, ref := range scaleVMReferences(response.VirtualMachine) {
			if ref == "" {
				continue
			}
			ref = strings.ToLower(ref)
			if owner, ok := referenced[ref]; ok && owner != identity.ID {
				return empty, errors.New("VM storage or NIC reference is shared across pool members")
			}
			referenced[ref] = identity.ID
		}
		if identity.Slot <= c.PoolCount() {
			plan.Keep = append(plan.Keep, identity)
			continue
		}
		target, err := s.inspectDeletionTarget(ctx, c, response.VirtualMachine)
		if err != nil {
			return empty, err
		}
		s.progress(ctx, slog.LevelDebug, "scale-plan", c, identity.ID, "deletion_assets_verified", slog.Int("disks", len(target.Disks)), slog.Int("nics", len(target.NICs)))
		plan.Delete = append(plan.Delete, target)
	}
	// Explicitly check missing desired names: absence in a paginated snapshot is
	// not enough to adopt a conflicting VM or make a create request.
	for slot := 1; slot <= c.PoolCount(); slot++ {
		if present[slot] {
			continue
		}
		name := c.SlotName(slot)
		_, err := s.vms.Get(ctx, c.Azure.ResourceGroup, name, nil)
		if err == nil {
			return empty, errors.New("desired slot appeared after inventory; generate a new scale plan")
		}
		if !isNotFound(err) {
			return empty, safeError("check missing scale slot "+name, err)
		}
		plan.Create = append(plan.Create, name)
	}
	digestConfig, digestMaterial := c, material
	if len(plan.Create) > 0 {
		if err := c.ValidateScale(); err != nil {
			return empty, err
		}
		if material.SSHPublicKey == "" {
			s.progress(ctx, slog.LevelDebug, "scale-plan", c, "", "create_material_required", slog.Int("create_count", len(plan.Create)))
			return empty, ErrScaleCreateMaterialRequired
		}
		if err := c.ValidateMaterial(material); err != nil {
			return empty, err
		}
		if err := s.checkImage(ctx, c); err != nil {
			return empty, err
		}
		if err := s.checkEphemeralSKU(ctx, c); err != nil {
			return empty, err
		}
		if err := s.checkStaticIP(ctx, c); err != nil {
			return empty, err
		}
	} else {
		count := c.PoolCount()
		digestConfig = config.Config{Version: c.Version, Azure: config.Azure{Cloud: c.Azure.Cloud, SubscriptionID: c.Azure.SubscriptionID, ResourceGroup: c.Azure.ResourceGroup}, Pool: &config.Pool{Name: c.PoolName(), Count: &count}, VM: config.VM{Name: c.PoolName()}, ClusterName: c.ClusterName, ClusterRole: c.ClusterRole}
		digestMaterial = config.Material{}
	}
	spec, err := ConfigSpecDigest(digestConfig, digestMaterial)
	if err != nil {
		return empty, err
	}
	plan.SpecDigest = spec
	plan.ObservedCount = len(plan.Keep) + len(plan.Delete)
	sort.Slice(plan.Keep, func(i, j int) bool { return plan.Keep[i].Slot < plan.Keep[j].Slot })
	sort.Slice(plan.Delete, func(i, j int) bool { return plan.Delete[i].VM.Slot > plan.Delete[j].VM.Slot })
	if err := plan.Seal(); err != nil {
		return empty, err
	}
	s.progress(ctx, slog.LevelInfo, "scale-plan", c, "", "plan_ready", slog.Int("keep_count", len(plan.Keep)), slog.Int("create_count", len(plan.Create)), slog.Int("delete_count", len(plan.Delete)), slog.String("plan_sha256", plan.Digest), slog.Int64("duration_ms", time.Since(started).Milliseconds()))
	return plan, nil
}

func scaleSlot(pool, name string) (int, bool) {
	if !strings.HasPrefix(name, pool+"-") {
		return 0, false
	}
	raw := strings.TrimPrefix(name, pool+"-")
	if len(raw) != 3 {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > config.MaxPoolCount || name != fmt.Sprintf("%s-%03d", pool, n) {
		return 0, false
	}
	return n, true
}
func scaleResourceID(c config.Config, provider, kind, name string) string {
	return fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/%s/%s/%s", c.Azure.SubscriptionID, c.Azure.ResourceGroup, provider, kind, name)
}
func listedVMUniqueID(vm armcompute.VirtualMachine) string {
	if vm.Properties == nil {
		return ""
	}
	return stringValue(vm.Properties.VMID)
}
func scaleVMIdentity(c config.Config, vm armcompute.VirtualMachine) (VMIdentity, error) {
	ownerTags, tagsErr := normalizedScaleTags(vm.Tags)
	result := VMIdentity{Name: stringValue(vm.Name), ID: stringValue(vm.ID), UniqueID: listedVMUniqueID(vm), Operation: stringValue(ownerTags["aes-operation"]), Cluster: c.ClusterName, Role: c.ClusterRole}
	slot, canonical := scaleSlot(c.PoolName(), result.Name)
	result.Slot = slot
	if tagsErr != nil || !canonical || !strings.EqualFold(result.ID, scaleResourceID(c, "Microsoft.Compute", "virtualMachines", result.Name)) || !scaleUniqueID.MatchString(result.UniqueID) || !scaleOperationID.MatchString(result.Operation) || !poolOwned(ownerTags, c.PoolName()) || !clusterTagsMatch(c, ownerTags) || stringValue(ownerTags["aes-slot"]) != result.Name || stringValue(ownerTags["aes-vm"]) != result.Name {
		return VMIdentity{}, errors.New("scale VM identity is incomplete, replaced, noncanonical or not exclusively owned by this pool")
	}
	return result, nil
}
func scaleVMReferences(vm armcompute.VirtualMachine) []string {
	var refs []string
	if vm.Properties == nil {
		return refs
	}
	if p := vm.Properties.StorageProfile; p != nil {
		if p.OSDisk != nil && p.OSDisk.ManagedDisk != nil {
			refs = append(refs, stringValue(p.OSDisk.ManagedDisk.ID))
		}
		for _, d := range p.DataDisks {
			if d != nil && d.ManagedDisk != nil {
				refs = append(refs, stringValue(d.ManagedDisk.ID))
			}
		}
	}
	if n := vm.Properties.NetworkProfile; n != nil {
		for _, nic := range n.NetworkInterfaces {
			if nic != nil {
				refs = append(refs, stringValue(nic.ID))
			}
		}
	}
	return refs
}
func (s *Service) diskClient() (*armcompute.DisksClient, error) {
	return armcompute.NewDisksClient(s.subscription, s.cred, s.options)
}

// confirmEphemeralReferenceAbsent distinguishes a logical Local OS disk reference
// from a real independent disk. Permission failures, unrelated 404s and ambiguous
// transport failures are not evidence of absence. The reference is never deleted.
func (s *Service) confirmEphemeralReferenceAbsent(ctx context.Context, c config.Config, diskName string) error {
	disks, err := s.diskClient()
	if err != nil {
		return errors.New("construct ephemeral OS disk reference reader failed")
	}
	_, err = disks.Get(ctx, c.Azure.ResourceGroup, diskName, nil)
	if err == nil {
		return errors.New("ephemeral OS disk reference resolves to an independent managed disk; refusing cleanup")
	}
	var response *azcore.ResponseError
	if errors.As(err, &response) && response.StatusCode == http.StatusNotFound && (strings.EqualFold(response.ErrorCode, "ResourceNotFound") || strings.EqualFold(response.ErrorCode, "DiskNotFound")) {
		return nil
	}
	return safeError("verify ephemeral OS disk reference is absent; cleanup refused", err)
}

// inspectDeletionTarget derives a manifest solely from the VM's actual references,
// then corroborates ownership on each referenced resource. Names alone never prove
// ownership: auto-created managed disks do not inherit the VM's tags.
func (s *Service) inspectDeletionTarget(ctx context.Context, c config.Config, vm armcompute.VirtualMachine) (DeleteTarget, error) {
	identity, err := scaleVMIdentity(c, vm)
	if err != nil {
		return DeleteTarget{}, err
	}
	target := DeleteTarget{VM: identity, Disks: []AssetIdentity{}, NICs: []AssetIdentity{}}
	if vm.Properties == nil || vm.Properties.StorageProfile == nil || vm.Properties.NetworkProfile == nil {
		return DeleteTarget{}, errors.New("VM storage/network references are incomplete; cannot safely plan cleanup")
	}
	if vm.Properties.VirtualMachineScaleSet != nil {
		return DeleteTarget{}, errors.New("VM scale-set association is outside the supported cleanup scope")
	}
	state := stringValue(vm.Properties.ProvisioningState)
	if state != "Succeeded" && state != "Failed" {
		return DeleteTarget{}, errors.New("VM provisioning is transitioning or unknown; cleanup planning refused")
	}
	storage, network := vm.Properties.StorageProfile, vm.Properties.NetworkProfile
	osdisk := storage.OSDisk
	if osdisk == nil || osdisk.OSType == nil || *osdisk.OSType != armcompute.OperatingSystemTypesLinux || osdisk.CreateOption == nil || *osdisk.CreateOption != armcompute.DiskCreateOptionTypesFromImage || osdisk.Vhd != nil {
		return DeleteTarget{}, errors.New("cleanup requires a Linux OS disk created from image; ambiguous storage is refused")
	}
	refs := []AssetIdentity{}
	if osdisk.DiffDiskSettings != nil {
		// Read actual Azure metadata, never infer ephemeral storage from YAML.
		// Some Azure VM GET responses include a logical managedDisk.id even
		// when no independently addressable disk exists. Do not assume its absence:
		// require the exact owned reference and a definitive disk-specific 404.
		diff := osdisk.DiffDiskSettings
		if diff.Option == nil || *diff.Option != armcompute.DiffDiskOptionsLocal ||
			(osdisk.DeleteOption != nil && *osdisk.DeleteOption != armcompute.DiskDeleteOptionTypesDelete) ||
			stringValue(osdisk.Name) != resourceName(identity.Name, "os", identity.Operation) {
			return DeleteTarget{}, errors.New("ambiguous ephemeral OS disk reference; refusing cleanup")
		}
		target.EphemeralOSDisk = true
		if osdisk.ManagedDisk != nil && stringValue(osdisk.ManagedDisk.ID) != "" {
			expectedName := resourceName(identity.Name, "os", identity.Operation)
			expectedID := scaleResourceID(c, "Microsoft.Compute", "disks", expectedName)
			if !strings.EqualFold(stringValue(osdisk.ManagedDisk.ID), expectedID) || osdisk.Caching == nil || *osdisk.Caching != armcompute.CachingTypesReadOnly || osdisk.DeleteOption == nil || *osdisk.DeleteOption != armcompute.DiskDeleteOptionTypesDelete {
				return DeleteTarget{}, errors.New("ambiguous ephemeral OS disk reference; refusing cleanup")
			}
			if err := s.confirmEphemeralReferenceAbsent(ctx, c, expectedName); err != nil {
				return DeleteTarget{}, err
			}
			target.EphemeralOSDiskReference = expectedID
		}
	} else {
		if osdisk.ManagedDisk == nil || osdisk.DeleteOption == nil || *osdisk.DeleteOption != armcompute.DiskDeleteOptionTypesDetach {
			return DeleteTarget{}, errors.New("managed OS disk cleanup requires explicit Detach")
		}
		refs = append(refs, AssetIdentity{Kind: "os", Name: stringValue(osdisk.Name), ID: stringValue(osdisk.ManagedDisk.ID)})
	}
	dataStart := len(refs)
	luns := map[int32]bool{}
	for _, disk := range storage.DataDisks {
		if disk == nil || disk.Lun == nil || *disk.Lun < 0 || *disk.Lun > 63 || luns[*disk.Lun] || disk.ManagedDisk == nil || disk.CreateOption == nil || *disk.CreateOption != armcompute.DiskCreateOptionTypesEmpty || disk.DeleteOption == nil || *disk.DeleteOption != armcompute.DiskDeleteOptionTypesDetach || disk.Vhd != nil || disk.DetachOption != nil || (disk.ToBeDetached != nil && *disk.ToBeDetached) {
			return DeleteTarget{}, errors.New("cleanup refuses incomplete, shared, transitioning, unmanaged or non-Detach data disk references")
		}
		luns[*disk.Lun] = true
		refs = append(refs, AssetIdentity{Kind: fmt.Sprintf("data-%d", *disk.Lun), Name: stringValue(disk.Name), ID: stringValue(disk.ManagedDisk.ID)})
	}
	sort.Slice(refs[dataStart:], func(i, j int) bool { return refs[dataStart+i].Kind < refs[dataStart+j].Kind })
	disks, err := s.diskClient()
	if err != nil {
		return DeleteTarget{}, errors.New("construct disk client failed")
	}
	seen := map[string]bool{}
	for _, asset := range refs {
		expectedName := resourceName(identity.Name, asset.Kind, identity.Operation)
		if asset.Name != expectedName || !strings.EqualFold(asset.ID, scaleResourceID(c, "Microsoft.Compute", "disks", expectedName)) || seen[strings.ToLower(asset.ID)] {
			return DeleteTarget{}, errors.New("disk reference does not match the exclusively owned operation manifest")
		}
		seen[strings.ToLower(asset.ID)] = true
		disk, err := disks.Get(ctx, c.Azure.ResourceGroup, asset.Name, nil)
		if err != nil {
			return DeleteTarget{}, safeError("inspect owned disk", err)
		}
		if disk.Properties != nil {
			asset.UniqueID = stringValue(disk.Properties.UniqueID)
		}
		if err := validateDiskAsset(disk.Disk, target, asset, true); err != nil {
			return DeleteTarget{}, err
		}
		target.Disks = append(target.Disks, asset)
	}
	if len(network.NetworkInterfaces) != 1 || len(network.NetworkInterfaceConfigurations) != 0 {
		return DeleteTarget{}, errors.New("cleanup requires exactly the single explicitly attached NIC created by this tool")
	}
	ref := network.NetworkInterfaces[0]
	if ref == nil || ref.Properties == nil || ref.Properties.DeleteOption == nil || *ref.Properties.DeleteOption != armcompute.DeleteOptionsDetach {
		return DeleteTarget{}, errors.New("NIC must have explicit Detach deletion behavior")
	}
	name := resourceName(identity.Name, "nic", identity.Operation)
	asset := AssetIdentity{Kind: "nic", Name: name, ID: stringValue(ref.ID)}
	if !strings.EqualFold(asset.ID, scaleResourceID(c, "Microsoft.Network", "networkInterfaces", name)) {
		return DeleteTarget{}, errors.New("NIC reference is not the exclusively owned operation resource")
	}
	nic, err := s.nics.Get(ctx, c.Azure.ResourceGroup, name, nil)
	if err != nil {
		return DeleteTarget{}, safeError("inspect owned NIC", err)
	}
	if nic.Properties != nil {
		asset.UniqueID = stringValue(nic.Properties.ResourceGUID)
	}
	if err := validateNICAsset(nic.Interface, target, asset, true); err != nil {
		return DeleteTarget{}, err
	}
	target.NICs = append(target.NICs, asset)
	return target, nil
}

func assetExpectedID(target DeleteTarget, provider, kind, name string) string {
	// target.VM.ID was validated against the configured subscription and RG before
	// use. Keep the same scope while selecting a different resource provider/type.
	prefix := strings.SplitN(target.VM.ID, "/providers/", 2)
	if len(prefix) != 2 { // Azure may return a different casing of ARM segment names.
		i := strings.Index(strings.ToLower(target.VM.ID), "/providers/")
		if i < 0 {
			return ""
		}
		return target.VM.ID[:i] + "/providers/" + provider + "/" + kind + "/" + name
	}
	return prefix[0] + "/providers/" + provider + "/" + kind + "/" + name
}
func validAssetIdentity(target DeleteTarget, asset AssetIdentity, provider, resourceType string) bool {
	if !scaleOperationID.MatchString(target.VM.Operation) || !scaleUniqueID.MatchString(target.VM.UniqueID) || !scaleUniqueID.MatchString(asset.UniqueID) {
		return false
	}
	name := resourceName(target.VM.Name, asset.Kind, target.VM.Operation)
	return asset.Name == name && strings.EqualFold(asset.ID, assetExpectedID(target, provider, resourceType, name))
}
func reservedAssetTagsMatch(tags map[string]*string, target DeleteTarget, require bool) bool {
	normalized, err := normalizedScaleTags(tags)
	if err != nil {
		return false
	}
	tags = normalized
	pool := strings.TrimSuffix(target.VM.Name, fmt.Sprintf("-%03d", target.VM.Slot))
	want := map[string]string{"aes-managed-by": "azure-elastic-scheduler", "aes-pool": pool, "aes-slot": target.VM.Name, "aes-vm": target.VM.Name, "aes-operation": target.VM.Operation}
	if target.VM.Cluster != "" {
		want["aes-cluster"] = target.VM.Cluster
		want["aes-role"] = target.VM.Role
	} else if _, ok := tags["aes-cluster"]; ok {
		return false
	} else if _, ok := tags["aes-role"]; ok {
		return false
	}
	for key, expected := range want {
		value, present := tags[key]
		if require && (!present || value == nil) {
			return false
		}
		if present && stringValue(value) != expected {
			return false
		}
	}
	return true
}

func validateDiskAsset(disk armcompute.Disk, target DeleteTarget, asset AssetIdentity, attached bool) error {
	if !validDiskKind(asset.Kind) {
		return errors.New("unexpected disk kind in cleanup manifest")
	}
	if !validAssetIdentity(target, asset, "Microsoft.Compute", "disks") || disk.Properties == nil || !strings.EqualFold(stringValue(disk.ID), asset.ID) || stringValue(disk.Name) != asset.Name || !strings.EqualFold(stringValue(disk.Properties.UniqueID), asset.UniqueID) {
		return errors.New("disk identity changed or cannot be proven; cleanup stopped")
	}
	properties := disk.Properties
	if (properties.MaxShares != nil && *properties.MaxShares != 1) || len(disk.ManagedByExtended) != 0 || len(properties.ShareInfo) != 0 {
		return errors.New("shared disk metadata detected; cleanup refused")
	}
	if !reservedAssetTagsMatch(disk.Tags, target, false) {
		return errors.New("disk ownership tags conflict with the reviewed operation")
	}
	if stringValue(properties.ProvisioningState) != "Succeeded" || properties.PropertyUpdatesInProgress != nil {
		return errors.New("disk provisioning/update is not stable; cleanup refused")
	}
	if properties.DiskState == nil {
		return errors.New("disk attachment state is missing; cleanup refused")
	}
	if attached {
		if !strings.EqualFold(stringValue(disk.ManagedBy), target.VM.ID) || (*properties.DiskState != armcompute.DiskStateAttached && *properties.DiskState != armcompute.DiskStateReserved) {
			return errors.New("disk is not exclusively attached to the target VM in a stable state")
		}
	} else if stringValue(disk.ManagedBy) != "" || *properties.DiskState != armcompute.DiskStateUnattached {
		return errors.New("disk is attached, exporting or in an unknown state; deletion refused")
	}
	return nil
}
func validateNICAsset(nic armnetwork.Interface, target DeleteTarget, asset AssetIdentity, attached bool) error {
	if asset.Kind != "nic" || !validAssetIdentity(target, asset, "Microsoft.Network", "networkInterfaces") || nic.Properties == nil || !strings.EqualFold(stringValue(nic.ID), asset.ID) || stringValue(nic.Name) != asset.Name || !strings.EqualFold(stringValue(nic.Properties.ResourceGUID), asset.UniqueID) {
		return errors.New("NIC identity changed or cannot be proven; cleanup stopped")
	}
	properties := nic.Properties
	if !reservedAssetTagsMatch(nic.Tags, target, true) {
		return errors.New("NIC ownership tags conflict with the reviewed operation")
	}
	if properties.ProvisioningState == nil || *properties.ProvisioningState != armnetwork.ProvisioningStateSucceeded {
		return errors.New("NIC provisioning is not stable; cleanup refused")
	}
	if attached {
		if properties.VirtualMachine == nil || !strings.EqualFold(stringValue(properties.VirtualMachine.ID), target.VM.ID) {
			return errors.New("NIC is not attached exclusively to the target VM")
		}
	} else if properties.VirtualMachine != nil {
		return errors.New("NIC is attached to a VM; deletion refused")
	}
	if properties.PrivateEndpoint != nil || properties.PrivateLinkService != nil || len(properties.HostedWorkloads) != 0 || len(properties.TapConfigurations) != 0 || properties.NetworkSecurityGroup != nil || properties.DscpConfiguration != nil {
		return errors.New("NIC has extra shared/external associations; cleanup refused")
	}
	if len(properties.IPConfigurations) != 1 {
		return errors.New("NIC IP configuration no longer matches the tool-created private NIC")
	}
	ip := properties.IPConfigurations[0]
	if ip == nil || stringValue(ip.Name) != "ipconfig1" || ip.Properties == nil {
		return errors.New("NIC IP configuration is incomplete")
	}
	p := ip.Properties
	if p.PublicIPAddress != nil || p.GatewayLoadBalancer != nil || len(p.LoadBalancerBackendAddressPools) != 0 || len(p.LoadBalancerInboundNatRules) != 0 || len(p.ApplicationGatewayBackendAddressPools) != 0 || len(p.ApplicationSecurityGroups) != 0 || len(p.VirtualNetworkTaps) != 0 || p.PrivateLinkConnectionProperties != nil {
		return errors.New("NIC has public/shared/external IP associations; cleanup refused")
	}
	if p.Subnet == nil || stringValue(p.Subnet.ID) == "" {
		return errors.New("NIC subnet reference is missing; cleanup refused")
	}
	return nil
}

func validDiskKind(kind string) bool {
	if kind == "os" {
		return true
	}
	if !strings.HasPrefix(kind, "data-") {
		return false
	}
	n, err := strconv.Atoi(strings.TrimPrefix(kind, "data-"))
	return err == nil && n >= 0 && n <= 63 && kind == fmt.Sprintf("data-%d", n)
}

// Azure tag keys are case-insensitive. Reject case-variant duplicates instead of
// allowing an uppercase ownership claim to bypass the checks on canonical keys.
func normalizedScaleTags(tags map[string]*string) (map[string]*string, error) {
	normalized := map[string]*string{}
	for key, value := range tags {
		lower := strings.ToLower(key)
		if !strings.HasPrefix(lower, "aes-") {
			continue
		}
		if _, exists := normalized[lower]; exists {
			return nil, errors.New("duplicate case-variant ownership tag keys")
		}
		normalized[lower] = value
	}
	return normalized, nil
}
