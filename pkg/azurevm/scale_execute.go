package azurevm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"time"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v7"
)

// ExecuteScale consumes a reviewed manifest. It is deliberately not resumable.
// A partial or unknown outcome requires manual reconciliation with the retained
// manifest before any new mutation. ARM has no conditional-delete API; callers
// must hold an external single-writer window, not merely this acknowledgement.
func (s *Service) ExecuteScale(ctx context.Context, c config.Config, m config.Material, plan ScalePlan, options ScaleApplyOptions) (ScaleResult, error) {
	result := ScaleResult{PlanDigest: plan.Digest, Pool: plan.Pool, Steps: []ScaleStep{}}
	if err := plan.ValidateDigest(); err != nil {
		return result, err
	}
	if err := plan.validateApproval(options); err != nil {
		return result, err
	}
	if err := c.ValidateScalePool(); err != nil {
		return result, err
	}
	fresh, err := s.PlanScale(ctx, c, m)
	if err != nil {
		return result, err
	}
	if err := sameManifest(plan, fresh); err != nil {
		return result, err
	}
	succeeded := false
	finish := s.operation(ctx, "scale-apply", c, "")
	defer func() { finish(succeeded) }()
	s.progress(ctx, slog.LevelInfo, "scale-apply", c, "", "manifest_rechecked", slog.String("plan_sha256", plan.Digest), slog.Int("delete_count", len(plan.Delete)), slog.Int("create_count", len(plan.Create)))
	for _, target := range plan.Delete {
		result.Steps = append(result.Steps, ScaleStep{Action: "delete_vm", ResourceID: target.VM.ID, State: "not_attempted"})
		for _, asset := range target.Disks {
			result.Steps = append(result.Steps, ScaleStep{Action: "delete_disk", ResourceID: asset.ID, State: "not_attempted"})
		}
		for _, asset := range target.NICs {
			result.Steps = append(result.Steps, ScaleStep{Action: "delete_nic", ResourceID: asset.ID, State: "not_attempted"})
		}
	}
	for _, name := range plan.Create {
		target := c
		target.VM.Name = name
		result.Steps = append(result.Steps, ScaleStep{Action: "create_vm", ResourceID: vmID(target), State: "not_attempted"})
	}
	record := func() error {
		if err := options.Record(result); err != nil {
			return errors.New("persisting recovery state failed; execution stopped")
		}
		return nil
	}
	if err := record(); err != nil {
		return result, err
	}
	// Disable SDK automatic retry for DELETEs. A transport failure can mean the
	// server already accepted deletion; never replay it against a replacement.
	deletionOptions := arm.ClientOptions{}
	if s.options != nil {
		deletionOptions = *s.options
	}
	deletionOptions.Retry.MaxRetries = -1
	deleteVMs, err := armcompute.NewVirtualMachinesClient(s.subscription, s.cred, &deletionOptions)
	if err != nil {
		return result, errors.New("construct deletion client failed")
	}
	deleteDisks, err := armcompute.NewDisksClient(s.subscription, s.cred, &deletionOptions)
	if err != nil {
		return result, errors.New("construct disk deletion client failed")
	}
	deleteNICs, err := armnetwork.NewInterfacesClient(s.subscription, s.cred, &deletionOptions)
	if err != nil {
		return result, errors.New("construct NIC deletion client failed")
	}
	readDisks, err := s.diskClient()
	if err != nil {
		return result, errors.New("construct disk reader failed")
	}
	index := 0
	fail := func(err error) (ScaleResult, error) {
		result.Complete = false
		if index < len(result.Steps) {
			result.Steps[index].State = "failed_or_uncertain"
			result.Steps[index].Error = err.Error()
		}
		resource, action := "", "finalize"
		if index < len(result.Steps) {
			resource, action = result.Steps[index].ResourceID, result.Steps[index].Action
		}
		s.progress(ctx, slog.LevelWarn, "scale-apply", c, resource, "step_stopped", slog.String("action", action), slog.Bool("reconciliation_required", true))
		result.Recovery = "STOP: retain this manifest and journal. Inspect exact resource IDs, immutable IDs, attachments and Azure Activity Log. No automatic retry/resume; do not clear recovery state or start a new mutation until a human has reconciled every requested operation."
		if recordErr := record(); recordErr != nil {
			err = errors.Join(err, recordErr)
		}
		return result, err
	}
	var stepStarted time.Time
	request := func() error {
		result.MutationStarted = true
		result.Steps[index].State = "requested"
		if err := record(); err != nil {
			return err
		}
		stepStarted = time.Now()
		s.progress(ctx, slog.LevelInfo, "scale-apply", c, result.Steps[index].ResourceID, "step_requested", slog.String("action", result.Steps[index].Action))
		return nil
	}
	complete := func() error {
		result.Steps[index].State = "completed"
		if err := record(); err != nil {
			return err
		}
		s.progress(ctx, slog.LevelInfo, "scale-apply", c, result.Steps[index].ResourceID, "step_completed", slog.String("action", result.Steps[index].Action), slog.Int64("duration_ms", time.Since(stepStarted).Milliseconds()))
		index++
		return nil
	}
	for _, target := range plan.Delete {
		// Re-prove every linked asset immediately before removing this VM. This is
		// change detection, not an atomic ARM compare-and-delete precondition.
		vm, err := s.vms.Get(ctx, c.Azure.ResourceGroup, target.VM.Name, nil)
		if err != nil {
			return fail(safeError("recheck VM before deletion", err))
		}
		inspected, err := s.inspectDeletionTarget(ctx, c, vm.VirtualMachine)
		if err != nil {
			return fail(err)
		}
		if !reflect.DeepEqual(inspected, target) {
			return fail(errors.New("VM identity, ownership or attached assets changed since planning; refusing deletion"))
		}
		if err := request(); err != nil {
			return fail(err)
		}
		poller, err := deleteVMs.BeginDelete(ctx, c.Azure.ResourceGroup, target.VM.Name, nil)
		if err != nil {
			return fail(safeError("delete VM (outcome may be uncertain)", err))
		}
		if _, err = poller.PollUntilDone(ctx, nil); err != nil {
			return fail(safeError("wait for VM deletion (outcome may be uncertain)", err))
		}
		_, err = s.vms.Get(ctx, c.Azure.ResourceGroup, target.VM.Name, nil)
		if !isNotFound(err) {
			if err != nil {
				return fail(safeError("verify VM absence after deletion", err))
			}
			return fail(errors.New("VM still exists or was replaced after deletion; refusing asset cleanup"))
		}
		if target.EphemeralOSDiskReference != "" {
			// Its absence was checked immediately before VM DELETE; verify again, but
			// never delete this logical reference, even if an unexpected resource appears.
			if err := s.confirmEphemeralReferenceAbsent(ctx, c, resourceName(target.VM.Name, "os", target.VM.Operation)); err != nil {
				return fail(err)
			}
		}
		if err := complete(); err != nil {
			return fail(err)
		}
		for _, asset := range target.Disks {
			disk, err := readDisks.Get(ctx, c.Azure.ResourceGroup, asset.Name, nil)
			if err != nil {
				return fail(safeError("read detached disk before deletion", err))
			}
			if err := validateDiskAsset(disk.Disk, target, asset, false); err != nil {
				return fail(err)
			}
			if err := request(); err != nil {
				return fail(err)
			}
			poller, err := deleteDisks.BeginDelete(ctx, c.Azure.ResourceGroup, asset.Name, nil)
			if err != nil {
				return fail(safeError("delete disk (outcome may be uncertain)", err))
			}
			if _, err = poller.PollUntilDone(ctx, nil); err != nil {
				return fail(safeError("wait for disk deletion (outcome may be uncertain)", err))
			}
			_, err = readDisks.Get(ctx, c.Azure.ResourceGroup, asset.Name, nil)
			if !isNotFound(err) {
				if err != nil {
					return fail(safeError("verify disk absence", err))
				}
				return fail(errors.New("disk still exists or was replaced after deletion; stopping"))
			}
			if err := complete(); err != nil {
				return fail(err)
			}
		}
		for _, asset := range target.NICs {
			nic, err := s.nics.Get(ctx, c.Azure.ResourceGroup, asset.Name, nil)
			if err != nil {
				return fail(safeError("read detached NIC before deletion", err))
			}
			if err := validateNICAsset(nic.Interface, target, asset, false); err != nil {
				return fail(err)
			}
			if err := request(); err != nil {
				return fail(err)
			}
			poller, err := deleteNICs.BeginDelete(ctx, c.Azure.ResourceGroup, asset.Name, nil)
			if err != nil {
				return fail(safeError("delete NIC (outcome may be uncertain)", err))
			}
			if _, err = poller.PollUntilDone(ctx, nil); err != nil {
				return fail(safeError("wait for NIC deletion (outcome may be uncertain)", err))
			}
			_, err = s.nics.Get(ctx, c.Azure.ResourceGroup, asset.Name, nil)
			if !isNotFound(err) {
				if err != nil {
					return fail(safeError("verify NIC absence", err))
				}
				return fail(errors.New("NIC still exists or was replaced after deletion; stopping"))
			}
			if err := complete(); err != nil {
				return fail(err)
			}
		}
	}
	for _, name := range plan.Create {
		target := c
		pool := *c.Pool
		pool.Name = c.PoolName()
		target.Pool = &pool
		target.VM.Name = name
		if err := request(); err != nil {
			return fail(err)
		}
		created, err := s.createVMWithRecorder(ctx, target, m, func(progress CreateResult) error {
			snapshot := progress
			result.Steps[index].Create = &snapshot
			return record()
		})
		result.Steps[index].Create = &created
		if err != nil {
			return fail(err)
		}
		if err := complete(); err != nil {
			return fail(err)
		}
	}
	result.Complete = true
	result.Recovery = ""
	if err := record(); err != nil {
		return fail(fmt.Errorf("operations returned success but final recovery record could not be persisted; verify manually"))
	}
	succeeded = true
	return result, nil
}
