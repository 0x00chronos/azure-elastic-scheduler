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
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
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
	mutation := command == "create" || command == "start" || command == "stop"
	if mutation && !*yes {
		return errors.New("mutation requires --yes; inspect the target and run plan before creating")
	}
	c, err := config.Load(*file)
	if err != nil {
		return err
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
		result, createErr := service.Create(ctx, c, material)
		// Always emit recovery IDs, even if Azure's response was lost or polling timed out.
		if err := writeJSON(stdout, result); err != nil {
			return err
		}
		return createErr
	case "status":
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
