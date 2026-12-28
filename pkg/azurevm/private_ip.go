package azurevm

import (
	"context"
	"errors"
	"net/netip"
	"strings"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v7"
)

// PoolMemberIPv4 reads the IP from the actual NIC, not guest configuration or
// name-prefix guessing. VM ownership, scope, operation name and attachments are
// checked against the same invariants used for pool lifecycle operations.
func (s *Service) PoolMemberIPv4(ctx context.Context, c config.Config, name string) (string, error) {
	if err := s.target(c); err != nil {
		return "", err
	}
	if err := c.ValidateScalePool(); err != nil {
		return "", err
	}
	if _, ok := scaleSlot(c.PoolName(), name); !ok {
		return "", errors.New("invalid pool member name")
	}
	vm, err := s.vms.Get(ctx, c.Azure.ResourceGroup, name, nil)
	if err != nil {
		return "", safeError("read VM private address", err)
	}
	identity, err := scaleVMIdentity(c, vm.VirtualMachine)
	if err != nil {
		return "", err
	}
	if identity.Name != name || vm.Properties == nil || vm.Properties.NetworkProfile == nil || len(vm.Properties.NetworkProfile.NetworkInterfaces) != 1 {
		return "", errors.New("VM network reference is incomplete or unexpected")
	}
	ref := vm.Properties.NetworkProfile.NetworkInterfaces[0]
	if ref == nil {
		return "", errors.New("VM NIC reference is missing")
	}
	nicName := resourceName(name, "nic", identity.Operation)
	nicID := scaleResourceID(c, "Microsoft.Network", "networkInterfaces", nicName)
	if !strings.EqualFold(stringValue(ref.ID), nicID) {
		return "", errors.New("VM NIC reference is outside its owned operation")
	}
	response, err := s.nics.Get(ctx, c.Azure.ResourceGroup, nicName, nil)
	if err != nil {
		return "", safeError("read owned NIC private address", err)
	}
	nic := response.Interface
	asset := AssetIdentity{Kind: "nic", Name: nicName, ID: nicID}
	if nic.Properties != nil {
		asset.UniqueID = stringValue(nic.Properties.ResourceGUID)
	}
	if err = validateNICAsset(nic, DeleteTarget{VM: identity}, asset, true); err != nil {
		return "", err
	}
	p := nic.Properties.IPConfigurations[0].Properties
	// The configured subnet is not required for status but must match during creation.
	if c.Network.SubnetID != "" && !strings.EqualFold(stringValue(p.Subnet.ID), c.Network.SubnetID) {
		return "", errors.New("NIC subnet differs from configured subnet")
	}
	addr, err := netip.ParseAddr(stringValue(p.PrivateIPAddress))
	if err != nil || !addr.Is4() || !addr.IsGlobalUnicast() {
		return "", errors.New("owned NIC private IPv4 address is unavailable")
	}
	if c.Network.PrivateIP != "" && (addr.String() != c.Network.PrivateIP || p.PrivateIPAllocationMethod == nil || *p.PrivateIPAllocationMethod != armnetwork.IPAllocationMethodStatic) {
		return "", errors.New("owned NIC static IP or allocation method differs from requested Master configuration")
	}
	return addr.String(), nil
}
