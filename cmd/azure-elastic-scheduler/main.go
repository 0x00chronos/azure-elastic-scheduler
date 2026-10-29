package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/0x00chronos/azure-elastic-scheduler/internal/auth"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/azurevm"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
)

const usage = `Azure elastic compute lifecycle provider (not an autoscaling controller)
Usage: azure-elastic-scheduler <validate|plan|create|scale|start|stop|status> --config FILE [options]
  --count N      plan/create: 1-100; scale planning: 0-100 desired slots
  --pool NAME    plan/create/scale/status: stable pool identity
  --yes          Required for create/start/stop and scale apply
  --poweroff     stop only: power off without deallocation (charges may continue)
  --timeout      Whole Azure operation deadline, default 30m
  --state-dir    Persistent local lock/recovery directory (default XDG_STATE_HOME or ~/.local/state)
Scale (online two-phase workflow):
  --plan-out FILE          Read Azure only and save a NEW reviewed JSON manifest
  --apply-plan FILE        Revalidate and execute the saved manifest
  --confirm-delete SHA256  Required for irreversible deletion; exact plan hash
  --ack-no-drain           Acknowledge no workload drain/backup (deletion only)
  --ack-single-writer      Required for every apply; exclude all competing writers
Legacy plan/validate are offline. stop defaults to deallocation. Scale deletes
highest slots first and their proven-exclusive disks/NICs; it is not reversible.
`

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		_, err := io.WriteString(stdout, usage)
		return err
	}
	command := args[0]
	switch command {
	case "validate", "plan", "create", "scale", "start", "stop", "status":
	default:
		return errors.New("unknown command; use --help")
	}
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", "", "YAML configuration path")
	yes := fs.Bool("yes", false, "confirm mutation")
	poweroff := fs.Bool("poweroff", false, "power off without deallocation (stop only)")
	timeout := fs.Duration("timeout", 30*time.Minute, "whole Azure operation timeout")
	count := fs.Int("count", 0, "desired pool slots")
	poolName := fs.String("pool", "", "pool identity")
	stateDir := fs.String("state-dir", "", "persistent local state directory")
	planOut := fs.String("plan-out", "", "scale only: save read-only online plan")
	applyPlan := fs.String("apply-plan", "", "scale only: execute reviewed plan")
	confirmDelete := fs.String("confirm-delete", "", "exact reviewed plan SHA256 for deletion")
	noDrain := fs.Bool("ack-no-drain", false, "acknowledge absent drain/backup")
	singleWriter := fs.Bool("ack-single-writer", false, "acknowledge exclusive external write window")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	provided := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { provided[f.Name] = true })
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if *file == "" {
		return errors.New("--config is required")
	}
	if *timeout <= 0 {
		return errors.New("--timeout must be positive")
	}
	if *poweroff && command != "stop" {
		return errors.New("--poweroff is only valid for stop")
	}
	if provided["count"] {
		if command != "plan" && command != "create" && command != "scale" {
			return errors.New("--count is only valid for plan/create/scale; status inventories the whole pool")
		}
		min := 1
		if command == "scale" {
			min = 0
		}
		if *count < min || *count > config.MaxPoolCount {
			return fmt.Errorf("--count must be %d-%d for this command", min, config.MaxPoolCount)
		}
	}
	if provided["pool"] {
		if command != "plan" && command != "create" && command != "scale" && command != "status" {
			return errors.New("--pool is only valid for plan/create/scale/status; start/stop remain single-VM operations")
		}
		if *poolName == "" {
			return errors.New("--pool must not be empty")
		}
	}
	for _, name := range []string{"plan-out", "apply-plan", "confirm-delete", "ack-no-drain", "ack-single-writer"} {
		if provided[name] && command != "scale" {
			return fmt.Errorf("--%s is only valid for scale", name)
		}
	}
	isApply := command == "scale" && *applyPlan != ""
	if command == "scale" {
		if (*planOut == "") == (*applyPlan == "") {
			return errors.New("scale requires exactly one of --plan-out or --apply-plan")
		}
		if isApply && provided["count"] {
			return errors.New("scale apply uses the manifest target; --count is forbidden")
		}
		if !isApply && (*yes || *confirmDelete != "" || *noDrain || *singleWriter) {
			return errors.New("scale planning is read-only; approval flags belong to --apply-plan")
		}
	}
	mutation := command == "create" || command == "start" || command == "stop" || isApply
	if mutation && !*yes {
		return errors.New("mutation requires --yes; review the target and appropriate plan first")
	}
	c, err := config.Load(*file)
	if err != nil {
		return err
	}
	if provided["count"] || provided["pool"] {
		if c.Pool == nil {
			c.Pool = &config.Pool{}
		}
		if provided["count"] {
			n := *count
			c.Pool.Count = &n
		}
		if provided["pool"] {
			c.Pool.Name = *poolName
		}
	}
	var reviewed azurevm.ScalePlan
	if isApply {
		reviewed, err = loadScalePlan(*applyPlan)
		if err != nil {
			return err
		}
		if c.Pool == nil {
			if c.VM.Name != reviewed.Pool {
				return errors.New("apply requires the reviewed pool in YAML or --pool")
			}
			c.Pool = &config.Pool{Name: c.VM.Name}
		}
		if c.PoolName() != reviewed.Pool {
			return errors.New("selected pool does not equal reviewed manifest pool")
		}
		n := reviewed.DesiredCount
		c.Pool.Count = &n
		if !*singleWriter {
			return errors.New("scale apply requires --ack-single-writer; the local lock does not prevent external writers")
		}
		if len(reviewed.Delete) > 0 && (*confirmDelete != reviewed.Digest || !*noDrain) {
			return errors.New("irreversible deletion requires --confirm-delete with the exact plan SHA256 and --ack-no-drain")
		}
	}
	if err := c.ValidateTarget(); err != nil {
		return err
	}
	if c.Pool != nil {
		if command == "start" || command == "stop" {
			return errors.New("start/stop are single-VM only; use a config without pool and the exact slot name")
		}
		if command == "scale" || command == "status" {
			err = c.ValidateScalePool()
		} else {
			err = c.ValidatePool()
		}
		if err != nil {
			return err
		}
	} else if command == "scale" {
		return errors.New("scale requires a pool in YAML or --pool/--count")
	}
	var material config.Material
	requiresCreate := command == "validate" || command == "plan" || command == "create" || (isApply && len(reviewed.Create) > 0)
	if requiresCreate {
		if command == "scale" {
			err = c.ValidateScale()
		} else {
			err = c.ValidateCreate()
		}
		if err != nil {
			return err
		}
		material, err = c.ReadMaterial()
		if err != nil {
			return err
		}
	}
	switch command {
	case "validate":
		return writeJSON(stdout, map[string]any{"valid": true, "scope": "offline_configuration_and_local_files", "azure_checked": false})
	case "plan":
		return writeJSON(stdout, azurevm.BuildPlan(c))
	}
	var state operationState
	if mutation || command == "scale" {
		state, err = newOperationState(c, *stateDir)
		if err != nil {
			return err
		}
	}
	if command == "scale" && !isApply {
		if err := state.checkPending(); err != nil {
			return err
		}
	}
	credential, err := auth.New(c.Auth, c.Azure)
	if err != nil {
		return err
	}
	service, err := azurevm.New(c.Azure.SubscriptionID, credential, &arm.ClientOptions{ClientOptions: azcore.ClientOptions{Cloud: auth.Cloud(c.Azure.Cloud)}})
	if err != nil {
		return errors.New("construct Azure clients failed")
	}
	if mutation {
		release, err := state.acquire()
		if err != nil {
			return err
		}
		defer release()
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	switch command {
	case "scale":
		if !isApply {
			plan, planErr := service.PlanScale(ctx, c, material)
			if errors.Is(planErr, azurevm.ErrScaleCreateMaterialRequired) {
				if err := c.ValidateScale(); err != nil {
					return err
				}
				material, err = c.ReadMaterial()
				if err != nil {
					return err
				}
				plan, planErr = service.PlanScale(ctx, c, material)
			}
			if planErr != nil {
				return planErr
			}
			if err := saveExclusiveJSON(*planOut, plan); err != nil {
				return fmt.Errorf("save new scale plan (will not overwrite): %w", err)
			}
			return writeJSON(stdout, plan)
		}
		if err := state.begin(reviewed); err != nil {
			return err
		}
		reported := map[string]string{}
		options := azurevm.ScaleApplyOptions{Yes: *yes, ConfirmDelete: *confirmDelete, AcknowledgeNoDrain: *noDrain, AcknowledgeSingleWriter: *singleWriter, Record: func(result azurevm.ScaleResult) error {
			if err := state.record(reviewed, result); err != nil {
				return err
			}
			for _, step := range result.Steps {
				key := step.Action + ":" + step.ResourceID
				if step.State != "not_attempted" && reported[key] != step.State {
					fmt.Fprintf(stderr, "%s %s: %s\n", step.Action, step.ResourceID, step.State)
					reported[key] = step.State
				}
			}
			return nil
		}}
		result, applyErr := service.ExecuteScale(ctx, c, material, reviewed, options)
		if finishErr := state.finish(result); finishErr != nil {
			applyErr = errors.Join(applyErr, fmt.Errorf("persist/close recovery journal failed: %w", finishErr))
		}
		if !result.Complete && result.MutationStarted {
			fmt.Fprintf(stderr, "Recovery required; retained journal: %s\n", state.pending)
		}
		if err := writeJSON(stdout, result); err != nil {
			return err
		}
		return applyErr
	case "create":
		if c.Pool != nil {
			result, createErr := service.CreatePool(ctx, c, material, func(slot azurevm.PoolSlotResult) { fmt.Fprintf(stderr, "%s: %s\n", slot.Name, slot.Outcome) })
			if err := writeJSON(stdout, result); err != nil {
				return err
			}
			return createErr
		}
		result, createErr := service.Create(ctx, c, material)
		if err := writeJSON(stdout, result); err != nil {
			return err
		}
		return createErr
	case "status":
		if c.Pool != nil {
			result, statusErr := service.PoolStatus(ctx, c)
			if err := writeJSON(stdout, result); err != nil {
				return err
			}
			return statusErr
		}
		result, err := service.Status(ctx, c)
		if err != nil {
			return err
		}
		return writeJSON(stdout, result)
	case "start":
		err = service.Start(ctx, c)
	case "stop":
		err = service.Stop(ctx, c, *poweroff)
	}
	if err != nil {
		return err
	}
	operation := command
	if command == "stop" {
		operation = "deallocate"
		if *poweroff {
			operation = "poweroff"
		}
	}
	return writeJSON(stdout, map[string]string{"operation": operation, "result": "arm_succeeded", "vm": c.VM.Name, "initialization_status": "not_verified"})
}
func writeJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}
