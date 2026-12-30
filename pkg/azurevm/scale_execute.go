package azurevm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sync"
	"time"

	"github.com/0x00chronos/azure-elastic-scheduler/internal/batch"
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
	limit := options.Parallelism
	if limit == 0 {
		limit = 1
	}
	if limit < 1 || limit > batch.Max {
		return result, errors.New("parallelism must be between 1 and 20")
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
	deleteOffsets := make([]int, len(plan.Delete))
	for i, target := range plan.Delete {
		deleteOffsets[i] = len(result.Steps)
		result.Steps = append(result.Steps, ScaleStep{Action: "delete_vm", ResourceID: target.VM.ID, State: "not_attempted"})
		for _, asset := range target.Disks {
			result.Steps = append(result.Steps, ScaleStep{Action: "delete_disk", ResourceID: asset.ID, State: "not_attempted"})
		}
		for _, asset := range target.NICs {
			result.Steps = append(result.Steps, ScaleStep{Action: "delete_nic", ResourceID: asset.ID, State: "not_attempted"})
		}
	}
	createOffset := len(result.Steps)
	for _, name := range plan.Create {
		target := c
		target.VM.Name = name
		result.Steps = append(result.Steps, ScaleStep{Action: "create_vm", ResourceID: vmID(target), State: "not_attempted"})
	}
	// Every state transition and durable journal write is serialized. Never
	// authorize a new request after a recorder failure, even from another worker.
	var mu sync.Mutex
	recorderFailed := false
	record := func() error {
		snapshot := result
		snapshot.Steps = append(make([]ScaleStep, 0, len(result.Steps)), result.Steps...)
		if err := options.Record(snapshot); err != nil {
			recorderFailed = true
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
	const recovery = "STOP: retain this manifest and journal. Inspect exact resource IDs, immutable IDs, attachments and Azure Activity Log. No automatic retry/resume; do not clear recovery state or start a new mutation until a human has reconciled every requested operation."
	fail := func(index int, err error) error {
		mu.Lock()
		defer mu.Unlock()
		result.Complete = false
		result.Recovery = recovery
		if index < len(result.Steps) {
			result.Steps[index].State = "failed_or_uncertain"
			result.Steps[index].Error = err.Error()
			step := result.Steps[index]
			s.progress(ctx, slog.LevelWarn, "scale-apply", c, step.ResourceID, "step_stopped", slog.String("action", step.Action), slog.Bool("reconciliation_required", true))
		}
		if recordErr := record(); recordErr != nil {
			err = errors.Join(err, recordErr)
		}
		return err
	}
	request := func(index int) error {
		mu.Lock()
		defer mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		if recorderFailed {
			return errors.New("recovery recorder failed; no further mutation permitted")
		}
		result.MutationStarted = true
		result.Steps[index].State = "requested"
		if err := record(); err != nil {
			return err
		}
		step := result.Steps[index]
		s.progress(ctx, slog.LevelInfo, "scale-apply", c, step.ResourceID, "step_requested", slog.String("action", step.Action))
		return nil
	}
	complete := func(index int, started time.Time) error {
		mu.Lock()
		defer mu.Unlock()
		result.Steps[index].State = "completed"
		if err := record(); err != nil {
			return err
		}
		step := result.Steps[index]
		s.progress(ctx, slog.LevelInfo, "scale-apply", c, step.ResourceID, "step_completed", slog.String("action", step.Action), slog.Int64("duration_ms", time.Since(started).Milliseconds()))
		return nil
	}
	deleteOne := func(i int) error {
		target := plan.Delete[i]
		index := deleteOffsets[i]
		var stepStarted time.Time
		// Re-prove every linked asset immediately before removing this VM. This is
		// change detection, not an atomic ARM compare-and-delete precondition.
		vm, err := s.vms.Get(ctx, c.Azure.ResourceGroup, target.VM.Name, nil)
		if err != nil {
			return fail(index, safeError("recheck VM before deletion", err))
		}
		inspected, err := s.inspectDeletionTarget(ctx, c, vm.VirtualMachine)
		if err != nil {
			return fail(index, err)
		}
		if !reflect.DeepEqual(inspected, target) {
			return fail(index, errors.New("VM identity, ownership or attached assets changed since planning; refusing deletion"))
		}
		stepStarted = time.Now()
		if err := request(index); err != nil {
			return fail(index, err)
		}
		poller, err := deleteVMs.BeginDelete(ctx, c.Azure.ResourceGroup, target.VM.Name, nil)
		if err != nil {
			return fail(index, safeError("delete VM (outcome may be uncertain)", err))
		}
		if _, err = poller.PollUntilDone(ctx, nil); err != nil {
			return fail(index, safeError("wait for VM deletion (outcome may be uncertain)", err))
		}
		_, err = s.vms.Get(ctx, c.Azure.ResourceGroup, target.VM.Name, nil)
		if !isNotFound(err) {
			if err != nil {
				return fail(index, safeError("verify VM absence after deletion", err))
			}
			return fail(index, errors.New("VM still exists or was replaced after deletion; refusing asset cleanup"))
		}
		if target.EphemeralOSDiskReference != "" {
			// Its absence was checked immediately before VM DELETE; verify again, but
			// never delete this logical reference, even if an unexpected resource appears.
			if err := s.confirmEphemeralReferenceAbsent(ctx, c, resourceName(target.VM.Name, "os", target.VM.Operation)); err != nil {
				return fail(index, err)
			}
		}
		if err := complete(index, stepStarted); err != nil {
			return fail(index, err)
		}
		index++
		for _, asset := range target.Disks {
			disk, err := readDisks.Get(ctx, c.Azure.ResourceGroup, asset.Name, nil)
			if err != nil {
				return fail(index, safeError("read detached disk before deletion", err))
			}
			if err := validateDiskAsset(disk.Disk, target, asset, false); err != nil {
				return fail(index, err)
			}
			stepStarted = time.Now()
			if err := request(index); err != nil {
				return fail(index, err)
			}
			poller, err := deleteDisks.BeginDelete(ctx, c.Azure.ResourceGroup, asset.Name, nil)
			if err != nil {
				return fail(index, safeError("delete disk (outcome may be uncertain)", err))
			}
			if _, err = poller.PollUntilDone(ctx, nil); err != nil {
				return fail(index, safeError("wait for disk deletion (outcome may be uncertain)", err))
			}
			_, err = readDisks.Get(ctx, c.Azure.ResourceGroup, asset.Name, nil)
			if !isNotFound(err) {
				if err != nil {
					return fail(index, safeError("verify disk absence", err))
				}
				return fail(index, errors.New("disk still exists or was replaced after deletion; stopping"))
			}
			if err := complete(index, stepStarted); err != nil {
				return fail(index, err)
			}
			index++
		}
		for _, asset := range target.NICs {
			nic, err := s.nics.Get(ctx, c.Azure.ResourceGroup, asset.Name, nil)
			if err != nil {
				return fail(index, safeError("read detached NIC before deletion", err))
			}
			if err := validateNICAsset(nic.Interface, target, asset, false); err != nil {
				return fail(index, err)
			}
			stepStarted = time.Now()
			if err := request(index); err != nil {
				return fail(index, err)
			}
			poller, err := deleteNICs.BeginDelete(ctx, c.Azure.ResourceGroup, asset.Name, nil)
			if err != nil {
				return fail(index, safeError("delete NIC (outcome may be uncertain)", err))
			}
			if _, err = poller.PollUntilDone(ctx, nil); err != nil {
				return fail(index, safeError("wait for NIC deletion (outcome may be uncertain)", err))
			}
			_, err = s.nics.Get(ctx, c.Azure.ResourceGroup, asset.Name, nil)
			if !isNotFound(err) {
				if err != nil {
					return fail(index, safeError("verify NIC absence", err))
				}
				return fail(index, errors.New("NIC still exists or was replaced after deletion; stopping"))
			}
			if err := complete(index, stepStarted); err != nil {
				return fail(index, err)
			}
			index++
		}
		return nil
	}
	if err := batch.Run(ctx, len(plan.Delete), limit, deleteOne); err != nil {
		if result.MutationStarted && result.Recovery == "" {
			result.Recovery = recovery
			if e := record(); e != nil {
				err = errors.Join(err, e)
			}
		}
		return result, err
	}
	createOne := func(i int) error {
		index := createOffset + i
		target := c
		pool := *c.Pool
		pool.Name = c.PoolName()
		target.Pool = &pool
		target.VM.Name = plan.Create[i]
		started := time.Now()
		if err := request(index); err != nil {
			return fail(index, err)
		}
		created, err := s.createVMWithRecorder(ctx, target, m, func(progress CreateResult) error {
			mu.Lock()
			defer mu.Unlock()
			if recorderFailed {
				return errors.New("recovery recorder failed; no further mutation permitted")
			}
			snapshot := progress
			result.Steps[index].Create = &snapshot
			return record()
		})
		mu.Lock()
		result.Steps[index].Create = &created
		mu.Unlock()
		if err != nil {
			return fail(index, err)
		}
		if err := complete(index, started); err != nil {
			return fail(index, err)
		}
		return nil
	}
	if err := batch.Run(ctx, len(plan.Create), limit, createOne); err != nil {
		if result.MutationStarted && result.Recovery == "" {
			result.Recovery = recovery
			if e := record(); e != nil {
				err = errors.Join(err, e)
			}
		}
		return result, err
	}
	result.Complete = true
	result.Recovery = ""
	if err := record(); err != nil {
		err := fail(len(result.Steps), fmt.Errorf("operations returned success but final recovery record could not be persisted; verify manually"))
		return result, err
	}
	succeeded = true
	return result, nil
}
