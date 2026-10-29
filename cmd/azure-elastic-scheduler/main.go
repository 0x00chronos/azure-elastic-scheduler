package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/0x00chronos/azure-elastic-scheduler/internal/auth"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/azurevm"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azlog "github.com/Azure/azure-sdk-for-go/sdk/azcore/log"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

const usage = `Azure elastic compute lifecycle provider (not an autoscaling controller)
Usage: azure-elastic-scheduler <validate|plan|create|scale|start|stop|status> --config FILE [options]
  --count N      plan/create: 1-100; scale planning: 0-100 desired slots
  --pool NAME    plan/create/scale/status: stable pool identity
  --dry-run      Preview only: no Azure writes, confirmations, locks or recovery files
  --log-level    debug|info|warn|error (CLI overrides YAML; default info)
  --log-format   text|json (stderr only; default text)
  --yes          Required for real create/start/stop and scale apply
  --poweroff     stop only: power off without deallocation (charges may continue)
  --timeout      Whole Azure operation deadline, default 30m
  --state-dir    Persistent local lock/recovery directory (default XDG_STATE_HOME or ~/.local/state)
Scale (online two-phase workflow):
  --plan-out FILE          Read Azure only and save a NEW reviewed JSON manifest
  --apply-plan FILE        Revalidate and execute the saved manifest
  --confirm-delete SHA256  Required for irreversible deletion; exact plan hash
  --ack-no-drain           Acknowledge no workload drain/backup (deletion only)
  --ack-single-writer      Required for every apply; exclude all competing writers
Dry-run create/start/stop are offline. Scale dry-run reads Azure and can omit
--plan-out; --apply-plan --dry-run checks drift without execution. Dry-run on
validate/plan/status is harmless and preserves their original read-only mode.
Legacy plan/validate are offline. stop defaults to deallocation. Scale deletes
highest slots first and their proven-exclusive disks/NICs; it is not reversible.
`

func main() {
	// The SDK can auto-enable raw stderr logging via AZURE_SDK_GO_LOGGING=all.
	// Only the CLI entry point disables it, before any clients or goroutines exist;
	// the reusable provider never changes a caller's global SDK logging policy.
	azlog.SetListener(nil)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		os.Exit(1)
	}
}

// Dependencies are passed explicitly so tests can use real SDK clients with a
// local fake transport; production never uses mutable global client factories.
type lifecycleService interface {
	azurevm.Provider
	azurevm.PoolProvider
	azurevm.ScaleProvider
}
type runDependencies struct {
	newService func(config.Config, *slog.Logger, bool) (lifecycleService, error)
}

func defaultService(c config.Config, logger *slog.Logger, readOnly bool) (lifecycleService, error) {
	credential, err := auth.New(c.Auth, c.Azure)
	if err != nil {
		return nil, err
	}
	opts := &arm.ClientOptions{ClientOptions: azcore.ClientOptions{Cloud: auth.Cloud(c.Azure.Cloud)}}
	if readOnly {
		opts.PerCallPolicies = append(opts.PerCallPolicies, readOnlyARMPolicy{})
	}
	service, err := azurevm.New(c.Azure.SubscriptionID, credential, opts, azurevm.WithLogger(logger))
	if err != nil {
		return nil, errors.New("construct Azure clients failed")
	}
	return service, nil
}

// Defense in depth: a future regression in a read-only provider path must not
// turn an explicit dry-run into an ARM write. OAuth token acquisition is separate.
type readOnlyARMPolicy struct{}

func (readOnlyARMPolicy) Do(req *policy.Request) (*http.Response, error) {
	if req.Raw().Method != http.MethodGet && req.Raw().Method != http.MethodHead {
		return nil, errors.New("dry-run blocked a non-read-only ARM request")
	}
	return req.Next()
}
func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	return runWithDependencies(ctx, args, stdout, stderr, runDependencies{newService: defaultService})
}
func runWithDependencies(ctx context.Context, args []string, stdout, stderr io.Writer, deps runDependencies) (runErr error) {
	started := time.Now()
	logger := newLogger(stderr, bootstrapLogging(args))
	stage := "arguments"
	logSuccess := false
	defer func() {
		if runErr != nil {
			logger.ErrorContext(ctx, "command failed", "stage", stage, "duration", time.Since(started), "error", diagnosticError(runErr, stage))
		} else if logSuccess {
			logger.InfoContext(ctx, "command completed", "stage", "complete", "duration", time.Since(started))
		}
	}()
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		return writeUsage(stdout)
	}
	command := args[0]
	switch command {
	case "validate", "plan", "create", "scale", "start", "stop", "status":
	default:
		return errors.New("unknown command; use --help")
	}
	logger = logger.With("command", command)
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	dryRun := fs.Bool("dry-run", false, "preview only; never mutate Azure or local operation state")
	logLevel := fs.String("log-level", "", "debug|info|warn|error")
	logFormat := fs.String("log-format", "", "text|json")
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
			return writeUsage(stdout)
		}
		return errors.New("invalid command flags; use --help (values suppressed)")
	}
	provided := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { provided[f.Name] = true })
	if provided["log-level"] && *logLevel == "" || provided["log-format"] && *logFormat == "" {
		return errors.New("logging flags must not be empty")
	}
	if err := (config.Logging{Level: *logLevel, Format: *logFormat}).Validate(); err != nil {
		return err
	}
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
		if provided["plan-out"] && *planOut == "" || provided["apply-plan"] && *applyPlan == "" {
			return errors.New("scale plan file flags must not be empty")
		}
		if *planOut != "" && *applyPlan != "" || *planOut == "" && *applyPlan == "" && !*dryRun {
			return errors.New("scale requires exactly one of --plan-out or --apply-plan, unless --dry-run previews to stdout")
		}
		if isApply && provided["count"] {
			return errors.New("scale apply uses the manifest target; --count is forbidden")
		}
		if !isApply && !*dryRun && (*yes || *confirmDelete != "" || *noDrain || *singleWriter) {
			return errors.New("scale planning is read-only; approval flags belong to --apply-plan")
		}
	}
	mutation := !*dryRun && (command == "create" || command == "start" || command == "stop" || isApply)
	if mutation && !*yes {
		return errors.New("mutation requires --yes; review the target and appropriate plan first")
	}
	stage = "configuration"
	c, err := config.Load(*file)
	if err != nil {
		return err
	}
	logging := c.Logging
	if provided["log-level"] {
		logging.Level = *logLevel
	}
	if provided["log-format"] {
		logging.Format = *logFormat
	}
	serviceLogger := newLogger(stderr, logging)
	logger = serviceLogger.With("command", command)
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
		stage = "manifest"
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
		if !*dryRun && !*singleWriter {
			return errors.New("scale apply requires --ack-single-writer; the local lock does not prevent external writers")
		}
		if !*dryRun && len(reviewed.Delete) > 0 && (*confirmDelete != reviewed.Digest || !*noDrain) {
			return errors.New("irreversible deletion requires --confirm-delete with the exact plan SHA256 and --ack-no-drain")
		}
	}
	stage = "configuration"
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
	logger = logger.With("resource", c.VM.Name)
	if c.Pool != nil {
		logger = logger.With("pool", c.PoolName())
	}
	logger.InfoContext(ctx, "command started", "stage", "validated_target", "dry_run", *dryRun)
	logger.DebugContext(ctx, "configuration validated", "stage", "configuration")
	logSuccess = true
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
		stage = "material"
		material, err = c.ReadMaterial()
		if err != nil {
			return err
		}
	}
	if *dryRun && (command == "start" || command == "stop") {
		logger.InfoContext(ctx, "offline dry-run; Azure was not contacted", "stage", "preview")
		stage = "output"
		return writeJSON(stdout, map[string]any{"dry_run": true, "mode": "offline_no_azure_calls", "operation": lifecycleOperation(command, *poweroff), "vm": c.VM.Name, "subscription_id": c.Azure.SubscriptionID, "resource_group": c.Azure.ResourceGroup, "azure_checked": false, "initialization_status": "not_verified"})
	}
	if *dryRun && command == "create" {
		logger.InfoContext(ctx, "offline dry-run; Azure was not contacted", "stage", "preview")
		stage = "output"
		return writeJSON(stdout, azurevm.BuildPlan(c))
	}
	stage = "output"
	switch command {
	case "validate":
		return writeJSON(stdout, map[string]any{"valid": true, "scope": "offline_configuration_and_local_files", "azure_checked": false})
	case "plan":
		return writeJSON(stdout, azurevm.BuildPlan(c))
	}
	var state operationState
	if !*dryRun && (mutation || command == "scale") {
		stage = "state"
		state, err = newOperationState(c, *stateDir)
		if err != nil {
			return err
		}
	}
	if command == "scale" && !isApply && !*dryRun {
		if err := state.checkPending(); err != nil {
			return err
		}
	}
	stage = "authentication"
	service, err := deps.newService(c, serviceLogger, *dryRun)
	if err != nil {
		return err
	}
	if mutation {
		stage = "state"
		release, err := state.acquire()
		if err != nil {
			return err
		}
		defer release()
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	stage = "azure"
	if *dryRun {
		logger.InfoContext(ctx, "read-only Azure preview; no operations will be executed", "stage", "preview")
	}
	switch command {
	case "scale":
		if !isApply || *dryRun {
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
			if isApply && plan.Digest != reviewed.Digest {
				return errors.New("Azure inventory, resource identity, attachments or configuration changed since planning; no changes were started; generate and review a new plan")
			}
			stage = "output"
			if *planOut != "" {
				if err := saveExclusiveJSON(*planOut, plan); err != nil {
					return fmt.Errorf("save new scale plan (will not overwrite): %w", err)
				}
			}
			if isApply {
				return writeJSON(stdout, map[string]any{"dry_run": true, "mode": "online_read_only", "manifest_matches": true, "plan": plan})
			}
			return writeJSON(stdout, plan)
		}
		stage = "state"
		if err := state.begin(reviewed); err != nil {
			return err
		}
		options := azurevm.ScaleApplyOptions{Yes: *yes, ConfirmDelete: *confirmDelete, AcknowledgeNoDrain: *noDrain, AcknowledgeSingleWriter: *singleWriter, Record: func(result azurevm.ScaleResult) error {
			if err := state.record(reviewed, result); err != nil {
				return err
			}
			return nil
		}}
		stage = "azure"
		result, applyErr := service.ExecuteScale(ctx, c, material, reviewed, options)
		if finishErr := state.finish(result); finishErr != nil {
			applyErr = errors.Join(applyErr, fmt.Errorf("persist/close recovery journal failed: %w", finishErr))
		}
		if !result.Complete && result.MutationStarted {
			logger.WarnContext(ctx, "recovery required; journal retained in configured state directory", "stage", "recovery")
		}
		if err := writeJSON(stdout, result); err != nil {
			return err
		}
		return applyErr
	case "create":
		if c.Pool != nil {
			result, createErr := service.CreatePool(ctx, c, material, nil)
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
	operation := lifecycleOperation(command, *poweroff)
	return writeJSON(stdout, map[string]string{"operation": operation, "result": "arm_succeeded", "vm": c.VM.Name, "initialization_status": "not_verified"})
}
func writeJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(value); err != nil {
		return errors.New("write command JSON result failed")
	}
	return nil
}

func lifecycleOperation(command string, poweroff bool) string {
	if command == "stop" {
		if poweroff {
			return "poweroff"
		}
		return "deallocate"
	}
	return command
}

func writeUsage(w io.Writer) error {
	if _, err := io.WriteString(w, usage); err != nil {
		return errors.New("write help output failed")
	}
	return nil
}
