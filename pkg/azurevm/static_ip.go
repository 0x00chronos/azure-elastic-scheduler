package azurevm

import (
	"context"
	"errors"
	"net/netip"
	"strings"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v7"
)

// checkStaticIP is a read-only diagnostic, not a reservation. Azure's NIC
// creation still atomically decides whether the requested address is available.
func (s *Service) checkStaticIP(ctx context.Context, c config.Config) error {
	if c.Network.PrivateIP == "" {
		return nil
	}
	addr, err := netip.ParseAddr(c.Network.PrivateIP)
	if err != nil || !addr.Is4() || !addr.IsGlobalUnicast() {
		return errors.New("invalid static private IPv4")
	}
	parts := strings.Split(c.Network.SubnetID, "/")
	if len(parts) != 11 || !strings.EqualFold(parts[2], c.Azure.SubscriptionID) {
		return errors.New("invalid static IP subnet scope")
	}
	subnets, err := armnetwork.NewSubnetsClient(s.subscription, s.cred, s.options)
	if err != nil {
		return errors.New("construct subnet reader failed")
	}
	subnet, err := subnets.Get(ctx, parts[4], parts[8], parts[10], nil)
	if err != nil {
		return safeError("read static IP subnet", err)
	}
	if !strings.EqualFold(stringValue(subnet.ID), c.Network.SubnetID) || subnet.Properties == nil {
		return errors.New("cannot verify static IP subnet identity")
	}
	prefixes := append([]*string{}, subnet.Properties.AddressPrefixes...)
	prefixes = append(prefixes, subnet.Properties.AddressPrefix)
	contained := false
	for _, p := range prefixes {
		prefix, e := netip.ParsePrefix(stringValue(p))
		if e == nil && prefix.Contains(addr) {
			contained = true
			break
		}
	}
	if !contained {
		return errors.New("requested static IP is outside the configured subnet")
	}
	vn, err := armnetwork.NewVirtualNetworksClient(s.subscription, s.cred, s.options)
	if err != nil {
		return errors.New("construct virtual-network reader failed")
	}
	available, err := vn.CheckIPAddressAvailability(ctx, parts[4], parts[8], addr.String(), nil)
	if err != nil {
		return safeError("check static private IP availability", err)
	}
	if available.Available == nil || !*available.Available || (available.IsPlatformReserved != nil && *available.IsPlatformReserved) {
		return errors.New("requested static private IP is unavailable or reserved; no fallback to another address")
	}
	return nil
}
