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

const usage = `Azure elastic compute lifecycle provider (v1, not an autoscaling controller)
Usage: azure-elastic-scheduler <validate|plan|create|start|stop|status> --config FILE [options]
  --count N      plan/create: desired pool slots (1-100), overrides YAML pool.count
  --pool NAME    plan/create/status: pool identity (otherwise YAML, or vm.name)
  --yes          Required for create/start/stop; accepts Azure resource/cost changes
  --poweroff     stop only: power off without deallocation (compute charges may continue)
  --timeout      Azure operation deadline, default 30m
Plan and validate are offline. stop defaults to deallocation. No delete command.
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
	case "validate", "plan", "create", "start", "stop", "status":
	default:
		return errors.New("unknown command; use --help")
	}
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", "", "YAML configuration path")
	yes := fs.Bool("yes", false, "confirm mutation")
	poweroff := fs.Bool("poweroff", false, "power off without deallocation (stop only)")
	timeout := fs.Duration("timeout", 30*time.Minute, "Azure operation timeout")
	count := fs.Int("count", 0, "desired pool slots, plan/create only")
	poolName := fs.String("pool", "", "pool identity, plan/create/status only")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	countSet, poolSet := false, false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "count" {
			countSet = true
		}
		if f.Name == "pool" {
			poolSet = true
		}
	})
	if countSet && command != "plan" && command != "create" {
		return errors.New("--count is only valid for plan/create; status inventories the entire pool")
	}
	if countSet && (*count < 1 || *count > config.MaxPoolCount) {
		return fmt.Errorf("--count must be 1-%d", config.MaxPoolCount)
	}
	if poolSet && (command != "plan" && command != "create" && command != "status") {
		return errors.New("--pool is only valid for plan/create/status; start/stop remain single-VM operations")
	}
	if poolSet && *poolName == "" {
		return errors.New("--pool must not be empty")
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
	mutation := command == "create" || command == "start" || command == "stop"
	if mutation && !*yes {
		return errors.New("mutation requires --yes; inspect the target and run plan before creating")
	}
	c, err := config.Load(*file)
	if err != nil {
		return err
	}
	if countSet || poolSet {
		if c.Pool == nil {
			c.Pool = &config.Pool{}
		}
		if countSet {
			value := *count
			c.Pool.Count = &value
		}
		if poolSet {
			c.Pool.Name = *poolName
		}
	}
	if c.Pool != nil {
		if command == "start" || command == "stop" {
			return errors.New("start/stop are single-VM only; use a config without pool and set vm.name to the exact slot name")
		}
		if err := c.ValidatePool(); err != nil {
			return err
		}
	}
	if err := c.ValidateTarget(); err != nil {
		return err
	}
	var material config.Material
	if command == "validate" || command == "plan" || command == "create" {
		if err := c.ValidateCreate(); err != nil {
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
	credential, err := auth.New(c.Auth, c.Azure)
	if err != nil {
		return err
	}
	service, err := azurevm.New(c.Azure.SubscriptionID, credential, &arm.ClientOptions{ClientOptions: azcore.ClientOptions{Cloud: auth.Cloud(c.Azure.Cloud)}})
	if err != nil {
		return errors.New("construct Azure clients failed")
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	switch command {
	case "create":
		if c.Pool != nil {
			result, createErr := service.CreatePool(ctx, c, material, func(slot azurevm.PoolSlotResult) { fmt.Fprintf(stderr, "%s: %s\n", slot.Name, slot.Outcome) })
			if err := writeJSON(stdout, result); err != nil {
				return err
			}
			return createErr
		}
		result, createErr := service.Create(ctx, c, material)
		// Always emit recovery IDs, even if Azure's response was lost or polling timed out.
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
