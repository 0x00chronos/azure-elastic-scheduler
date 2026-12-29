// Package azurevm is a reusable lifecycle provider for a future elastic scheduler.
// It intentionally contains no scheduling policy, queue, or autoscaler.
package azurevm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v7"
)

// Provider is the lifecycle seam a scheduler can consume. Callers own their context
// deadlines and explicit authorization/confirmation policy.
type Provider interface {
	Create(context.Context, config.Config, config.Material) (CreateResult, error)
	Start(context.Context, config.Config) error
	Stop(context.Context, config.Config, bool) error
	Status(context.Context, config.Config) (Status, error)
}

// CreateResult is a recovery record, also returned on partial failure. IDs are
// potential resources, not proof they exist. Verify operation tags before cleanup.
type CreateResult struct {
	OperationID string `json:"operation_id"`
	VMID        string `json:"vm_id"`
	NICID       string `json:"nic_id,omitempty"`
	Stage       string `json:"stage"`
	InitStatus  string `json:"initialization_status"`
	Recovery    string `json:"recovery,omitempty"`
}
type Status struct {
	VMID              string `json:"vm_id"`
	ProvisioningState string `json:"provisioning_state"`
	PowerState        string `json:"power_state"`
	InitStatus        string `json:"initialization_status"`
}
type Service struct {
	logger       *slog.Logger
	subscription string
	cred         azcore.TokenCredential
	options      *arm.ClientOptions
	vms          *armcompute.VirtualMachinesClient
	nics         *armnetwork.InterfacesClient
}

var _ Provider = (*Service)(nil)

func New(subscription string, credential azcore.TokenCredential, options *arm.ClientOptions, serviceOptions ...ServiceOption) (*Service, error) {
	vms, err := armcompute.NewVirtualMachinesClient(subscription, credential, options)
	if err != nil {
		return nil, err
	}
	nics, err := armnetwork.NewInterfacesClient(subscription, credential, options)
	if err != nil {
		return nil, err
	}
	service := &Service{subscription: subscription, cred: credential, options: options, vms: vms, nics: nics, logger: discardLogger()}
	for _, option := range serviceOptions {
		if option != nil {
			option(service)
		}
	}
	return service, nil
}
func (s *Service) target(c config.Config) error {
	if err := c.ValidateTarget(); err != nil {
		return err
	}
	if !strings.EqualFold(s.subscription, c.Azure.SubscriptionID) {
		return errors.New("service subscription differs from configuration")
	}
	return nil
}
func vmID(c config.Config) string {
	return fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Compute/virtualMachines/%s", c.Azure.SubscriptionID, c.Azure.ResourceGroup, c.VM.Name)
}

func (s *Service) Create(ctx context.Context, c config.Config, material config.Material) (CreateResult, error) {
	if c.Pool != nil {
		return CreateResult{}, errors.New("pool config requires CreatePool, not single-VM Create")
	}
	return s.createVM(ctx, c, material)
}
func (s *Service) createVM(ctx context.Context, c config.Config, material config.Material) (CreateResult, error) {
	return s.createVMWithRecorder(ctx, c, material, nil)
}
func (s *Service) createVMWithRecorder(ctx context.Context, c config.Config, material config.Material, record func(CreateResult) error) (CreateResult, error) {
	result := CreateResult{VMID: vmID(c), Stage: "preflight", InitStatus: "not_verified"}
	if err := s.target(c); err != nil {
		return result, err
	}
	if err := c.ValidateCreate(); err != nil {
		return result, err
	}
	if err := c.ValidateMaterial(material); err != nil {
		return result, err
	}
	succeeded := false
	finish := s.operation(ctx, "create", c, result.VMID)
	defer func() { finish(succeeded) }()
	s.progress(ctx, slog.LevelDebug, "create", c, result.VMID, "preflight")
	_, err := s.vms.Get(ctx, c.Azure.ResourceGroup, c.VM.Name, nil)
	if err == nil {
		return result, errors.New("VM already exists; create never updates or adopts an existing VM")
	}
	if !isNotFound(err) {
		return result, safeError("check VM existence", err)
	}
	if c.VM.ImageReference != nil {
		resolved, err := s.resolvePlatformImage(ctx, c)
		if err != nil {
			return result, err
		}
		c.VM.ImageReference = &resolved // local copy; the caller's declared config/digest stays unchanged.
	} else if err := s.checkImage(ctx, c); err != nil {
		return result, err
	}
	if err := s.checkEphemeralSKU(ctx, c); err != nil {
		return result, err
	}
	if err := s.checkStaticIP(ctx, c); err != nil {
		return result, err
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return result, errors.New("generate secure operation ID failed")
	}
	result.OperationID = hex.EncodeToString(id)
	nicName := resourceName(c.VM.Name, "nic", result.OperationID)
	result.NICID = fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/networkInterfaces/%s", c.Azure.SubscriptionID, c.Azure.ResourceGroup, nicName)
	result.Recovery = "No automatic cleanup. Verify VM/NIC aes-operation tags. Disks do not inherit tags: verify exact operation-suffixed names, IDs and attachments before any manual cleanup."
	// Network API has no create-only precondition. A 128-bit random name plus an
	// existence check avoids normal collisions; never use a user-supplied shared NIC.
	_, err = s.nics.Get(ctx, c.Azure.ResourceGroup, nicName, nil)
	if err == nil {
		return result, errors.New("generated NIC name already exists; refusing to update it")
	}
	if !isNotFound(err) {
		return result, safeError("check NIC existence", err)
	}
	result.Stage = "nic_create_requested"
	if record != nil {
		if err := record(result); err != nil {
			return result, errors.New("persist create recovery IDs before NIC mutation failed; stopped")
		}
	}
	s.progress(ctx, slog.LevelInfo, "create", c, result.NICID, "nic_create_requested", slog.String("operation_id", result.OperationID))
	nicStarted := time.Now()
	nicPoller, err := s.nics.BeginCreateOrUpdate(ctx, c.Azure.ResourceGroup, nicName, BuildNIC(c, result.OperationID), nil)
	if err != nil {
		return result, safeError("create NIC (outcome may be uncertain)", err)
	}
	nicResult, err := nicPoller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{})
	if err != nil {
		return result, safeError("wait for NIC (resource may exist)", err)
	}
	if nicResult.ID == nil || !strings.EqualFold(*nicResult.ID, result.NICID) {
		return result, errors.New("NIC response ID mismatch; no VM was requested")
	}
	s.progress(ctx, slog.LevelInfo, "create", c, result.NICID, "nic_created", slog.String("operation_id", result.OperationID), slog.Int64("duration_ms", time.Since(nicStarted).Milliseconds()))
	result.Stage = "nic_created_vm_create_requested"
	if record != nil {
		if err := record(result); err != nil {
			return result, errors.New("persist create recovery IDs before VM mutation failed; NIC retained")
		}
	}
	s.progress(ctx, slog.LevelInfo, "create", c, result.VMID, "vm_create_requested", slog.String("operation_id", result.OperationID))
	vmStarted := time.Now()
	vmPoller, err := s.vms.BeginCreateOrUpdate(ctx, c.Azure.ResourceGroup, c.VM.Name, BuildVM(c, material, result.NICID, result.OperationID), &armcompute.VirtualMachinesClientBeginCreateOrUpdateOptions{IfNoneMatch: to.Ptr("*")})
	if err != nil {
		return result, safeError("create VM (NIC retained; VM outcome may be uncertain)", err)
	}
	_, err = vmPoller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{})
	if err != nil {
		return result, safeError("wait for VM (NIC and possible VM/disks retained)", err)
	}
	s.progress(ctx, slog.LevelInfo, "create", c, result.VMID, "vm_created", slog.String("operation_id", result.OperationID), slog.Int64("duration_ms", time.Since(vmStarted).Milliseconds()))
	result.Stage = "arm_succeeded"
	result.Recovery = ""
	succeeded = true
	return result, nil
}

func (s *Service) Start(ctx context.Context, c config.Config) error {
	if c.Pool != nil {
		return errors.New("start is single-VM only; use a target config without pool and an exact VM name")
	}
	if err := s.target(c); err != nil {
		return err
	}
	succeeded := false
	finish := s.operation(ctx, "start", c, vmID(c))
	defer func() { finish(succeeded) }()
	s.progress(ctx, slog.LevelInfo, "start", c, vmID(c), "start_requested")
	poller, err := s.vms.BeginStart(ctx, c.Azure.ResourceGroup, c.VM.Name, nil)
	if err != nil {
		return safeError("start VM", err)
	}
	_, err = poller.PollUntilDone(ctx, nil)
	succeeded = err == nil
	return safeError("wait for VM start", err)
}

// Stop deallocates by default. powerOff=true deliberately keeps the allocation
// and may continue compute billing.
func (s *Service) Stop(ctx context.Context, c config.Config, powerOff bool) error {
	if c.Pool != nil {
		return errors.New("stop is single-VM only; use a target config without pool and an exact VM name")
	}
	if err := s.target(c); err != nil {
		return err
	}
	succeeded := false
	finish := s.operation(ctx, "stop", c, vmID(c))
	defer func() { finish(succeeded) }()
	if powerOff {
		s.progress(ctx, slog.LevelWarn, "stop", c, vmID(c), "poweroff_requested", slog.Bool("allocation_retained", true))
		poller, err := s.vms.BeginPowerOff(ctx, c.Azure.ResourceGroup, c.VM.Name, nil)
		if err != nil {
			return safeError("power off VM", err)
		}
		_, err = poller.PollUntilDone(ctx, nil)
		succeeded = err == nil
		return safeError("wait for VM power off", err)
	}
	s.progress(ctx, slog.LevelInfo, "stop", c, vmID(c), "deallocate_requested")
	poller, err := s.vms.BeginDeallocate(ctx, c.Azure.ResourceGroup, c.VM.Name, nil)
	if err != nil {
		return safeError("deallocate VM", err)
	}
	_, err = poller.PollUntilDone(ctx, nil)
	succeeded = err == nil
	return safeError("wait for VM deallocation", err)
}
func (s *Service) Status(ctx context.Context, c config.Config) (Status, error) {
	if c.Pool != nil {
		return Status{}, errors.New("pool config requires PoolStatus, not single-VM Status")
	}
	result := Status{VMID: vmID(c), PowerState: "unknown", ProvisioningState: "unknown", InitStatus: "not_verified"}
	if err := s.target(c); err != nil {
		return result, err
	}
	started := time.Now()
	s.progress(ctx, slog.LevelDebug, "status", c, vmID(c), "read_requested")
	response, err := s.vms.Get(ctx, c.Azure.ResourceGroup, c.VM.Name, &armcompute.VirtualMachinesClientGetOptions{Expand: to.Ptr(armcompute.InstanceViewTypesInstanceView)})
	if err != nil {
		return result, safeError("get VM status", err)
	}
	if p := response.Properties; p != nil {
		if p.ProvisioningState != nil {
			result.ProvisioningState = *p.ProvisioningState
		}
		if p.InstanceView != nil {
			for _, st := range p.InstanceView.Statuses {
				if st != nil && st.Code != nil && strings.HasPrefix(*st.Code, "PowerState/") {
					result.PowerState = strings.TrimPrefix(*st.Code, "PowerState/")
				}
			}
		}
	}
	s.progress(ctx, slog.LevelDebug, "status", c, vmID(c), "read_completed", slog.Int64("duration_ms", time.Since(started).Milliseconds()))
	return result, nil
}

func isNotFound(err error) bool {
	var response *azcore.ResponseError
	return errors.As(err, &response) && response.StatusCode == http.StatusNotFound
}

// Never return raw SDK response/error bodies: they can contain custom data,
// account metadata, command output, or authentication details.
func safeError(action string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%s: %w; query status before retrying", action, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w; operation may still be running; query status before retrying", action, context.DeadlineExceeded)
	}
	var response *azcore.ResponseError
	if errors.As(err, &response) {
		return fmt.Errorf("%s: Azure HTTP %d, code %s", action, response.StatusCode, cleanCode(response.ErrorCode))
	}
	return fmt.Errorf("%s: authentication/transport/SDK failure (details suppressed); verify identity, cloud, RBAC and connectivity", action)
}
func cleanCode(s string) string {
	if s == "" {
		return "unknown"
	}
	if len(s) > 100 {
		return "unknown"
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '.') {
			return "unknown"
		}
	}
	return s
}
