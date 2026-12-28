package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"time"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/azurevm"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
)

const clusterUsage = `Azure Elastic Scheduler — manual Spark cluster infrastructure
Usage: azure-elastic-scheduler <validate|plan|create|status|destroy> --config FILE [options]
  --workers N       Desired worker count for validate/plan/create (1–100; --count alias)
  --dry-run         create: offline; destroy: online read-only, no writes
  --yes             Required for actual create or destroy apply
  --ack-single-writer   Required for mutations; exclude competing writers
  --timeout         Whole command deadline (default 60m)
  --state-dir       Persistent operation lock/recovery directory
  --log-level       debug|info|warn|error (stderr)
  --log-format      text|json (stderr)
Destroy (two-phase, only manually invoked after all workloads stop):
  --plan-out FILE       Save a NEW reviewed cluster destruction manifest
  --apply-plan FILE     Revalidate and apply the saved manifest
  --confirm-delete SHA256   Exact reviewed cluster manifest digest
  --ack-no-drain        Acknowledge no automated job drain or backup
One Master plus N Workers; create only fills missing resources, never overwrites
or shrinks. ARM success is not Spark readiness. No job submission or auto-delete.
`

type clusterProvider interface {
	azurevm.ScaleProvider
	PoolStatus(context.Context, config.Config) (azurevm.PoolStatusResult, error)
	PoolMemberIPv4(context.Context, config.Config, string) (string, error)
}
type clusterDeps struct {
	newService func(config.Config, *slog.Logger, bool) (clusterProvider, error)
}

func runCluster(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	return runClusterWithDeps(ctx, args, stdout, stderr, clusterDeps{newService: defaultClusterService})
}
func runClusterWithDeps(ctx context.Context, args []string, stdout, stderr io.Writer, deps clusterDeps) (runErr error) {
	logger := newLogger(stderr, bootstrapLogging(args))
	stage := "arguments"
	started := false
	defer func() {
		if runErr != nil {
			logger.Error("cluster command failed", "stage", stage, "error", diagnosticError(runErr, stage))
		} else if started {
			logger.Info("cluster command completed", "stage", "complete")
		}
	}()
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		_, err := io.WriteString(stdout, clusterUsage)
		return err
	}
	command := args[0]
	switch command {
	case "validate", "plan", "create", "status", "destroy":
	default:
		return errors.New("unknown cluster command; use --help")
	}
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	file := fs.String("config", "", "cluster YAML")
	workers := fs.Int("workers", 0, "number of Workers")
	fs.IntVar(workers, "count", 0, "alias for --workers")
	dry := fs.Bool("dry-run", false, "read-only preview")
	yes := fs.Bool("yes", false, "confirm mutation")
	single := fs.Bool("ack-single-writer", false, "exclusive external writer")
	noDrain := fs.Bool("ack-no-drain", false, "no automated drain or backup")
	timeout := fs.Duration("timeout", 60*time.Minute, "operation timeout")
	stateDir := fs.String("state-dir", "", "persistent local state directory")
	out := fs.String("plan-out", "", "save new destruction plan")
	apply := fs.String("apply-plan", "", "reviewed destruction plan")
	confirm := fs.String("confirm-delete", "", "reviewed cluster digest")
	level := fs.String("log-level", "", "logging level")
	format := fs.String("log-format", "", "logging format")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, err = io.WriteString(stdout, clusterUsage)
			return err
		}
		return errors.New("invalid cluster flags (values suppressed)")
	}
	provided := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { provided[f.Name] = true })
	if fs.NArg() != 0 || *file == "" || *timeout <= 0 {
		return errors.New("--config is required, timeout must be positive, no positional args")
	}
	if (provided["log-level"] && *level == "") || (provided["log-format"] && *format == "") {
		return errors.New("logging flags must not be empty")
	}
	if err := (config.Logging{Level: *level, Format: *format}).Validate(); err != nil {
		return err
	}
	creation := command == "create" || command == "plan" || command == "validate"
	if provided["workers"] && provided["count"] {
		return errors.New("choose either --workers or --count")
	}
	if provided["count"] {
		provided["workers"] = true
	}
	if provided["workers"] && (!creation || *workers < 1 || *workers > config.MaxPoolCount) {
		return errors.New("--workers is only valid for validate/plan/create and must be 1-100")
	}
	for _, f := range []string{"plan-out", "apply-plan", "confirm-delete", "ack-no-drain"} {
		if provided[f] && command != "destroy" {
			return fmt.Errorf("--%s is only valid for destroy", f)
		}
	}
	if command != "create" && command != "destroy" && (provided["yes"] || provided["ack-single-writer"]) {
		return errors.New("mutation confirmation flags are only valid for create/destroy")
	}
	if command == "create" && !*dry && (!*yes || !*single) {
		return errors.New("actual create requires --yes --ack-single-writer")
	}
	if command == "destroy" {
		if *apply != "" && *out != "" {
			return errors.New("--plan-out and --apply-plan are mutually exclusive")
		}
		if *apply == "" && !*dry && *out == "" {
			return errors.New("destroy requires --dry-run, --plan-out or --apply-plan")
		}
		if *apply != "" && !*dry && (!*yes || !*single || !*noDrain || *confirm == "") {
			return errors.New("destroy apply requires --yes --ack-no-drain --ack-single-writer --confirm-delete SHA256")
		}
	}
	stage = "config"
	c, err := config.LoadCluster(*file)
	if err != nil {
		return err
	}
	if provided["workers"] {
		c.Workers.Count = *workers
	}
	if *level != "" {
		c.Logging.Level = *level
	}
	if *format != "" {
		c.Logging.Format = *format
	}
	logger = newLogger(stderr, c.Logging).With("command", command, "cluster", c.Name)
	if err = c.ValidateTarget(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	logger.InfoContext(ctx, "cluster command started", "dry_run", *dry)
	started = true
	if creation {
		stage = "material"
		if err = c.ValidateCreate(); err != nil {
			return err
		}
		master, worker := c.RoleConfig(true, 1), c.RoleConfig(false, c.Workers.Count)
		mm, err := master.ReadMaterial()
		if err != nil {
			return err
		}
		wm, err := worker.ReadMaterial()
		if err != nil {
			return err
		}
		// Validate the worker material with a maximum-length address before any writes.
		previewIP := c.Master.PrivateIP
		if previewIP == "" {
			previewIP = "255.255.255.254"
		}
		if _, _, err = config.RenderWorkerInit(worker, wm, previewIP); err != nil {
			return err
		}
		if command == "validate" {
			return writeJSON(stdout, map[string]any{"valid": true, "cluster": c.Name, "workers": c.Workers.Count})
		}
		if command == "plan" || *dry {
			return writeJSON(stdout, map[string]any{"mode": "offline_no_azure_calls", "cluster": c.Name, "master": azurevm.BuildPlan(master), "workers": azurevm.BuildPlan(worker), "total_vms": c.Workers.Count + 1, "spark_readiness": "not_verified"})
		}
		stage = "authentication"
		svc, err := deps.newService(master, logger, false)
		if err != nil {
			return err
		}
		stage = "state"
		state, err := newOperationState(master, *stateDir)
		if err != nil {
			return err
		}
		release, err := state.acquire()
		if err != nil {
			return err
		}
		defer release()
		stage = "create"
		result, err := createCluster(ctx, c, svc, state, mm, wm, logger)
		if outputErr := writeJSON(stdout, result); outputErr != nil {
			return errors.Join(err, outputErr)
		}
		return err
	}
	var reviewed clusterDestroyPlan
	if command == "destroy" && *apply != "" {
		stage = "destroy_plan"
		reviewed, err = loadClusterDestroy(*apply)
		if err != nil {
			return err
		}
		if err = reviewed.validateScope(c); err != nil {
			return err
		}
		if !*dry && *confirm != reviewed.Digest {
			return errors.New("--confirm-delete must match the reviewed cluster manifest digest")
		}
	}
	readOnly := command == "status" || *dry || *apply == ""
	stage = "authentication"
	svc, err := deps.newService(c.RoleConfig(true, 0), logger, readOnly)
	if err != nil {
		return err
	}
	if command == "status" {
		stage = "status"
		res, e := clusterStatus(ctx, c, svc)
		if err = writeJSON(stdout, res); err != nil {
			return errors.Join(e, err)
		}
		return e
	}
	stage = "destroy_plan"
	if *apply == "" {
		plan, err := planClusterDestroy(ctx, c, svc)
		if err != nil {
			return err
		}
		if *out != "" {
			stage = "output"
			if err = saveExclusiveJSON(*out, plan); err != nil {
				return err
			}
		}
		return writeJSON(stdout, plan)
	}
	if *dry {
		fresh, err := planClusterDestroy(ctx, c, svc)
		if err != nil {
			return err
		}
		if fresh.Digest != reviewed.Digest {
			return errors.New("cluster resources or identity changed; generate a new destruction plan")
		}
		return writeJSON(stdout, map[string]any{"dry_run": true, "mode": "online_read_only", "manifest_matches": true, "plan": reviewed})
	}
	stage = "state"
	state, err := newOperationState(c.RoleConfig(true, 0), *stateDir)
	if err != nil {
		return err
	}
	release, err := state.acquire()
	if err != nil {
		return err
	}
	defer release()
	stage = "destroy"
	result, err := destroyCluster(ctx, c, svc, state, reviewed)
	if outputErr := writeJSON(stdout, result); outputErr != nil {
		return errors.Join(err, outputErr)
	}
	return err
}

type clusterCreateResult struct {
	Cluster        string               `json:"cluster"`
	Master         *azurevm.ScaleResult `json:"master,omitempty"`
	Workers        *azurevm.ScaleResult `json:"workers,omitempty"`
	MasterIP       string               `json:"master_ip,omitempty"`
	MasterURL      string               `json:"master_url,omitempty"`
	Complete       bool                 `json:"complete"`
	SparkReadiness string               `json:"spark_readiness"`
}

func applyClusterRole(ctx context.Context, svc clusterProvider, state operationState, c config.Config, m config.Material, p azurevm.ScalePlan) (azurevm.ScaleResult, error) {
	// Even when the role has no changes, revalidate via the provider; record and
	// archive the operation with the same journal semantics as legacy scale.
	if err := state.begin(p); err != nil {
		return azurevm.ScaleResult{}, err
	}
	result, err := svc.ExecuteScale(ctx, c, m, p, azurevm.ScaleApplyOptions{Yes: true, ConfirmDelete: p.Digest, AcknowledgeNoDrain: true, AcknowledgeSingleWriter: true, Record: func(result azurevm.ScaleResult) error { return state.record(p, result) }})
	if e := state.finish(result); e != nil {
		return result, errors.Join(err, e)
	}
	if err == nil && !result.Complete {
		return result, errors.New("role operation did not complete")
	}
	return result, err
}
func growOnly(p azurevm.ScalePlan) error {
	if len(p.Delete) != 0 {
		return errors.New("create never shrinks; existing role has extra VMs")
	}
	return nil
}
func sameInventory(a, b azurevm.ScalePlan) bool {
	return a.Pool == b.Pool && a.DesiredCount == b.DesiredCount && a.ObservedCount == b.ObservedCount && reflect.DeepEqual(a.Keep, b.Keep) && reflect.DeepEqual(a.Create, b.Create) && reflect.DeepEqual(a.Delete, b.Delete)
}
func createCluster(ctx context.Context, c config.Cluster, svc clusterProvider, state operationState, mm, wm config.Material, logger *slog.Logger) (clusterCreateResult, error) {
	result := clusterCreateResult{Cluster: c.Name, SparkReadiness: "not_verified"}
	master, worker := c.RoleConfig(true, 1), c.RoleConfig(false, c.Workers.Count)
	mp, err := svc.PlanScale(ctx, master, mm)
	if err != nil {
		return result, err
	}
	if err = growOnly(mp); err != nil {
		return result, err
	}
	previewIP := c.Master.PrivateIP
	if previewIP == "" {
		previewIP = "255.255.255.254"
	}
	if len(mp.Keep) == 1 {
		status, e := svc.PoolStatus(ctx, master)
		if e != nil {
			return result, e
		}
		if status.Partial || status.Summary.Total == nil || *status.Summary.Total != 1 || status.Summary.Running != 1 {
			return result, errors.New("existing Master is not confirmed running; refusing Worker creation")
		}
		previewIP, err = svc.PoolMemberIPv4(ctx, master, master.SlotName(1))
		if err != nil {
			return result, err
		}
		if c.Master.PrivateIP != "" && previewIP != c.Master.PrivateIP {
			return result, errors.New("existing Master IP differs from configured static IP; refusing Worker creation")
		}
	}
	preCfg, preMat, err := config.RenderWorkerInit(worker, wm, previewIP)
	if err != nil {
		return result, err
	}
	wp, err := svc.PlanScale(ctx, preCfg, preMat)
	if err != nil {
		return result, err
	}
	if err = growOnly(wp); err != nil {
		return result, err
	}
	if len(mp.Create) != 0 && wp.ObservedCount != 0 {
		return result, errors.New("existing Workers without the original Master; reconcile the cluster before creating anything")
	}
	if len(mp.Keep) == 0 && len(mp.Create) != 1 {
		return result, errors.New("Master role must contain exactly one slot")
	}
	mr, err := applyClusterRole(ctx, svc, state, master, mm, mp)
	result.Master = &mr
	if err != nil {
		return result, err
	}
	ip, err := svc.PoolMemberIPv4(ctx, master, master.SlotName(1))
	if err != nil {
		return result, err
	}
	if c.Master.PrivateIP != "" && ip != c.Master.PrivateIP {
		return result, errors.New("emitted Master IP differs from configured static IP")
	}
	result.MasterIP = ip
	result.MasterURL = "spark://" + ip + ":7077"
	logger.InfoContext(ctx, "Master NIC verified", "master_ip", ip)
	wc, material, err := config.RenderWorkerInit(worker, wm, ip)
	if err != nil {
		return result, err
	}
	fresh, err := svc.PlanScale(ctx, wc, material)
	if err != nil {
		return result, err
	}
	if err = growOnly(fresh); err != nil {
		return result, err
	}
	if !sameInventory(wp, fresh) {
		return result, errors.New("Worker inventory changed during Master creation; stopped before Worker mutation")
	}
	wr, err := applyClusterRole(ctx, svc, state, wc, material, fresh)
	result.Workers = &wr
	if err != nil {
		return result, err
	}
	result.Complete = true
	return result, nil
}

type clusterStatusResult struct {
	Cluster        string                   `json:"cluster"`
	DesiredWorkers int                      `json:"desired_workers,omitempty"`
	Master         azurevm.PoolStatusResult `json:"master"`
	Workers        azurevm.PoolStatusResult `json:"workers"`
	MasterIP       string                   `json:"master_ip,omitempty"`
	MasterURL      string                   `json:"master_url,omitempty"`
	Total          *int                     `json:"total"`
	Partial        bool                     `json:"partial"`
	SparkReadiness string                   `json:"spark_readiness"`
}

func clusterStatus(ctx context.Context, c config.Cluster, svc clusterProvider) (clusterStatusResult, error) {
	r := clusterStatusResult{Cluster: c.Name, DesiredWorkers: c.Workers.Count, SparkReadiness: "not_verified"}
	m, w := c.RoleConfig(true, 0), c.RoleConfig(false, 0)
	var e1, e2, e3 error
	r.Master, e1 = svc.PoolStatus(ctx, m)
	r.Workers, e2 = svc.PoolStatus(ctx, w)
	if r.Master.Summary.Total != nil && r.Workers.Summary.Total != nil {
		total := *r.Master.Summary.Total + *r.Workers.Summary.Total
		r.Total = &total
	}
	if r.Master.Summary.Total != nil && *r.Master.Summary.Total == 1 {
		r.MasterIP, e3 = svc.PoolMemberIPv4(ctx, m, m.SlotName(1))
		if e3 == nil {
			r.MasterURL = "spark://" + r.MasterIP + ":7077"
		}
	} else if r.Master.Summary.Total != nil && *r.Master.Summary.Total > 1 {
		e3 = errors.New("Master pool has more than one VM")
	}
	r.Partial = e1 != nil || e2 != nil || e3 != nil || r.Master.Partial || r.Workers.Partial
	return r, errors.Join(e1, e2, e3)
}
