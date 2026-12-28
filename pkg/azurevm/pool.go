package azurevm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
)

// PoolProvider is additive: existing single-VM Provider implementations are unchanged.
// Progress is optional, synchronous, and must not issue competing VM operations.
type PoolProvider interface {
	CreatePool(context.Context, config.Config, config.Material, func(PoolSlotResult)) (PoolCreateResult, error)
	PoolStatus(context.Context, config.Config) (PoolStatusResult, error)
}

var _ PoolProvider = (*Service)(nil)

type PoolSlotResult struct {
	Name    string        `json:"name"`
	Outcome string        `json:"outcome"`
	Create  *CreateResult `json:"create,omitempty"`
	Error   string        `json:"error,omitempty"`
}
type PoolCreateResult struct {
	Pool         string           `json:"pool"`
	DesiredCount int              `json:"desired_count"`
	Complete     bool             `json:"complete"`
	Created      int              `json:"created"`
	Existing     int              `json:"existing_not_modified"`
	Failed       int              `json:"failed"`
	NotAttempted int              `json:"not_attempted"`
	Instances    []PoolSlotResult `json:"instances"`
}

func (r *PoolCreateResult) summarize() {
	r.Created, r.Existing, r.Failed, r.NotAttempted = 0, 0, 0, 0
	for _, slot := range r.Instances {
		switch slot.Outcome {
		case "created":
			r.Created++
		case "existing_not_modified":
			r.Existing++
		case "failed":
			r.Failed++
		default:
			r.NotAttempted++
		}
	}
	r.Complete = r.Created+r.Existing == r.DesiredCount
}
func slotConfig(c config.Config, slot int) config.Config {
	name := c.PoolName()
	pool := *c.Pool
	pool.Name = name
	c.Pool = &pool
	c.VM.Name = c.SlotName(slot)
	return c
}

// CreatePool fills only missing deterministic slots. It never starts, updates,
// deletes, or adopts existing VMs. All desired names are checked before writes.
// No batch retry is attempted after any failure or uncertain Azure outcome.
func (s *Service) CreatePool(ctx context.Context, c config.Config, material config.Material, progress func(PoolSlotResult)) (PoolCreateResult, error) {
	result := PoolCreateResult{Pool: c.PoolName(), DesiredCount: c.PoolCount(), Instances: []PoolSlotResult{}}
	if err := s.target(c); err != nil {
		return result, err
	}
	if err := c.ValidatePool(); err != nil {
		return result, err
	}
	if err := c.ValidateCreate(); err != nil {
		return result, err
	}
	if err := c.ValidateMaterial(material); err != nil {
		return result, err
	}
	succeeded := false
	finish := s.operation(ctx, "create-pool", c, "")
	defer func() { finish(succeeded) }()
	for slot := 1; slot <= c.PoolCount(); slot++ {
		result.Instances = append(result.Instances, PoolSlotResult{Name: c.SlotName(slot), Outcome: "not_attempted"})
	}
	emit := func(slot PoolSlotResult) {
		level := slog.LevelInfo
		if slot.Outcome == "failed" {
			level = slog.LevelWarn
		}
		target := c
		target.VM.Name = slot.Name
		s.progress(ctx, level, "create-pool", c, vmID(target), slot.Outcome)
		if progress != nil {
			progress(slot)
		}
	}
	fail := func(i int, err error) (PoolCreateResult, error) {
		result.Instances[i].Outcome = "failed"
		result.Instances[i].Error = err.Error()
		emit(result.Instances[i])
		result.summarize()
		return result, err
	}
	for i := range result.Instances {
		target := slotConfig(c, i+1)
		response, err := s.vms.Get(ctx, c.Azure.ResourceGroup, target.VM.Name, nil)
		if err == nil {
			if !poolOwned(response.Tags, c.PoolName()) || !clusterTagsMatch(c, response.Tags) || stringValue(response.Tags["aes-slot"]) != target.VM.Name {
				return fail(i, fmt.Errorf("pool ownership conflict at %s; refusing adoption or overwrite", target.VM.Name))
			}
			result.Instances[i].Outcome = "existing_not_modified"
			emit(result.Instances[i])
			continue
		}
		if !isNotFound(err) {
			return fail(i, safeError("check pool slot "+target.VM.Name, err))
		}
	}
	for i := range result.Instances {
		if result.Instances[i].Outcome == "existing_not_modified" {
			continue
		}
		created, err := s.createVM(ctx, slotConfig(c, i+1), material)
		result.Instances[i].Create = &created
		if err != nil {
			return fail(i, err)
		}
		result.Instances[i].Outcome = "created"
		emit(result.Instances[i])
	}
	result.summarize()
	succeeded = true
	s.progress(ctx, slog.LevelInfo, "create-pool", c, "", "summary", slog.Int("created", result.Created), slog.Int("existing", result.Existing))
	return result, nil
}

type PoolInstance struct {
	Name string `json:"name"`
	Status
	Error string `json:"error,omitempty"`
}
type PoolSummary struct {
	// Total is nil if inventory pagination failed; known_total is then a lower bound.
	Total        *int `json:"total"`
	KnownTotal   int  `json:"known_total"`
	Running      int  `json:"running"`
	Deallocated  int  `json:"deallocated"`
	Stopped      int  `json:"stopped"`
	Unknown      int  `json:"unknown"`
	StatusErrors int  `json:"status_errors"`
}
type PoolStatusResult struct {
	Pool          string         `json:"pool"`
	ResourceGroup string         `json:"resource_group"`
	ListComplete  bool           `json:"list_complete"`
	Partial       bool           `json:"partial"`
	Summary       PoolSummary    `json:"summary"`
	Instances     []PoolInstance `json:"instances"`
	Errors        []string       `json:"errors,omitempty"`
}

func poolOwned(tags map[string]*string, pool string) bool {
	return stringValue(tags["aes-managed-by"]) == "azure-elastic-scheduler" && stringValue(tags["aes-pool"]) == pool
}

func clusterTagsMatch(c config.Config, tags map[string]*string) bool {
	if c.ClusterName != "" {
		return stringValue(tags["aes-cluster"]) == c.ClusterName && stringValue(tags["aes-role"]) == c.ClusterRole
	}
	_, hasCluster := tags["aes-cluster"]
	_, hasRole := tags["aes-role"]
	return !hasCluster && !hasRole
}

// PoolStatus inventories ALL matching VM resources in the configured RG, not
// just the current desired slots. ARM/running counts are not worker readiness.
func (s *Service) PoolStatus(ctx context.Context, c config.Config) (PoolStatusResult, error) {
	result := PoolStatusResult{Pool: c.PoolName(), ResourceGroup: c.Azure.ResourceGroup, Instances: []PoolInstance{}}
	if err := s.target(c); err != nil {
		return result, err
	}
	if err := c.ValidateScalePool(); err != nil {
		return result, err
	}
	started := time.Now()
	s.progress(ctx, slog.LevelDebug, "pool-status", c, "", "inventory_requested")
	pageNumber := 0
	pager := s.vms.NewListPager(c.Azure.ResourceGroup, nil)
	seen := map[string]bool{}
	var failures []error
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			e := safeError("list pool VMs (inventory incomplete)", err)
			result.Errors = append(result.Errors, e.Error())
			failures = append(failures, e)
			break
		}
		pageNumber++
		s.progress(ctx, slog.LevelDebug, "pool-status", c, "", "inventory_page", slog.Int("page", pageNumber), slog.Int("records", len(page.Value)))
		for _, vm := range page.Value {
			if vm == nil || !poolOwned(vm.Tags, c.PoolName()) {
				continue
			}
			if !clusterTagsMatch(c, vm.Tags) {
				e := errors.New("pool member has a conflicting cluster role; inventory incomplete")
				result.Errors = append(result.Errors, e.Error())
				failures = append(failures, e)
				continue
			}
			name, id := stringValue(vm.Name), stringValue(vm.ID)
			// Never count or query a record outside this RG/subscription. Surface the
			// inconsistency instead of presenting a complete inventory count.
			target := c
			target.VM.Name = name
			if target.ValidateTarget() != nil || !strings.EqualFold(id, vmID(target)) {
				e := errors.New("owned VM inventory record has an invalid name or out-of-scope resource ID; excluded from count")
				result.Errors = append(result.Errors, e.Error())
				failures = append(failures, e)
				continue
			}
			key := strings.ToLower(id)
			if key == "" {
				key = "name:" + strings.ToLower(name)
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			instance := PoolInstance{Name: name, Status: Status{VMID: id, PowerState: "unknown", ProvisioningState: "unknown", InitStatus: "not_verified"}}
			result.Instances = append(result.Instances, instance)
		}
	}
	result.ListComplete = len(result.Errors) == 0
	sort.Slice(result.Instances, func(i, j int) bool { return result.Instances[i].Name < result.Instances[j].Name })
	for i := range result.Instances {
		instance := &result.Instances[i]
		target := c
		target.VM.Name = instance.Name
		var err error
		if target.ValidateTarget() != nil || !strings.EqualFold(instance.VMID, vmID(target)) {
			err = errors.New("owned VM inventory record has an invalid name or out-of-scope resource ID")
		} else {
			response, getErr := s.vms.Get(ctx, c.Azure.ResourceGroup, instance.Name, &armcompute.VirtualMachinesClientGetOptions{Expand: to.Ptr(armcompute.InstanceViewTypesInstanceView)})
			if getErr != nil {
				err = safeError("get pool VM status "+instance.Name, getErr)
			} else if !poolOwned(response.Tags, c.PoolName()) || !clusterTagsMatch(c, response.Tags) {
				err = errors.New("VM ownership changed since inventory; status not trusted")
			} else {
				instance.Status = statusFromVM(instance.VMID, response.VirtualMachine)
			}
		}
		if err != nil {
			instance.Error = err.Error()
			failures = append(failures, err)
			result.Summary.StatusErrors++
		}
		switch instance.PowerState {
		case "running":
			result.Summary.Running++
		case "deallocated":
			result.Summary.Deallocated++
		case "stopped":
			result.Summary.Stopped++
		default:
			result.Summary.Unknown++
		}
	}
	result.Summary.KnownTotal = len(result.Instances)
	if result.ListComplete {
		result.Summary.Total = to.Ptr(len(result.Instances))
	}
	result.Partial = len(failures) > 0
	level, stage := slog.LevelInfo, "inventory_complete"
	if result.Partial {
		level, stage = slog.LevelWarn, "inventory_partial"
	}
	s.progress(ctx, level, "pool-status", c, "", stage, slog.Bool("list_complete", result.ListComplete), slog.Int("known_total", result.Summary.KnownTotal), slog.Int("status_errors", result.Summary.StatusErrors), slog.Int64("duration_ms", time.Since(started).Milliseconds()))
	return result, errors.Join(failures...)
}
func statusFromVM(id string, vm armcompute.VirtualMachine) Status {
	result := Status{VMID: id, PowerState: "unknown", ProvisioningState: "unknown", InitStatus: "not_verified"}
	if p := vm.Properties; p != nil {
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
	return result
}

func stringValue(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
