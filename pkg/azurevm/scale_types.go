package azurevm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
)

// ErrScaleCreateMaterialRequired asks a caller to supply local create-only material.
var ErrScaleCreateMaterialRequired = errors.New("scale would create missing slots; validated SSH/init material is required")

// ScaleProvider adds reviewed desired-count changes without changing Provider.
type ScaleProvider interface {
	PlanScale(context.Context, config.Config, config.Material) (ScalePlan, error)
	ExecuteScale(context.Context, config.Config, config.Material, ScalePlan, ScaleApplyOptions) (ScaleResult, error)
}

var _ ScaleProvider = (*Service)(nil)

// ScalePlan is an immutable, reviewable manifest, not a bearer authorization.
// ExecuteScale re-reads Azure and checks the manifest before any mutation.
type ScalePlan struct {
	Version        int            `json:"version"`
	Cloud          string         `json:"cloud"`
	SubscriptionID string         `json:"subscription_id"`
	ResourceGroup  string         `json:"resource_group"`
	Pool           string         `json:"pool"`
	DesiredCount   int            `json:"desired_count"`
	ObservedCount  int            `json:"observed_count"`
	SpecDigest     string         `json:"spec_digest"`
	Keep           []VMIdentity   `json:"keep"`
	Create         []string       `json:"create"`
	Delete         []DeleteTarget `json:"delete_highest_slot_first"`
	Warnings       []string       `json:"warnings"`
	Digest         string         `json:"sha256"`
}
type VMIdentity struct {
	Name      string `json:"name"`
	ID        string `json:"id"`
	UniqueID  string `json:"unique_id"`
	Operation string `json:"operation"`
	Slot      int    `json:"slot"`
	Cluster   string `json:"cluster,omitempty"`
	Role      string `json:"role,omitempty"`
}
type AssetIdentity struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	ID       string `json:"id"`
	UniqueID string `json:"unique_id"`
}
type DeleteTarget struct {
	VM              VMIdentity `json:"vm"`
	EphemeralOSDisk bool       `json:"ephemeral_os_disk,omitempty"`
	// Some ARM VM responses expose a logical disk ID for a Local OS disk.
	// This reference is verified absent as a separate disk and is never a delete target.
	EphemeralOSDiskReference string          `json:"ephemeral_os_disk_reference,omitempty"`
	Disks                    []AssetIdentity `json:"disks"`
	NICs                     []AssetIdentity `json:"nics"`
}

func (p *ScalePlan) Seal() error {
	p.Digest = ""
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	p.Digest = hex.EncodeToString(sum[:])
	return nil
}
func (p ScalePlan) ValidateDigest() error {
	expected := p.Digest
	if p.Version != 1 || p.DesiredCount < 0 || p.DesiredCount > config.MaxPoolCount || len(expected) != 64 {
		return errors.New("invalid scale plan version, target count or digest")
	}
	if err := p.Seal(); err != nil {
		return err
	}
	if p.Digest != expected {
		return errors.New("scale plan digest mismatch; do not edit a reviewed manifest")
	}
	return nil
}

// ConfigSpecDigest binds local creation inputs without disclosing script/key text
// or reading authentication environment values. Credentials may rotate between
// plan/apply; the explicit target cloud/subscription remains part of the spec.
func ConfigSpecDigest(c config.Config, m config.Material) (string, error) {
	c.Auth = config.Auth{}
	if c.Pool != nil {
		p := *c.Pool
		p.Name = c.PoolName()
		c.Pool = &p
	}
	c.VM.SSHPublicKeyFile = ""
	c.VM.CustomDataFile = ""
	data, err := json.Marshal(struct {
		Config                  config.Config
		KeyHash, CustomDataHash string
	}{c, hashText(m.SSHPublicKey), hashText(m.CustomDataBase64)})
	if err != nil {
		return "", err
	}
	return hashText(string(data)), nil
}
func hashText(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

type ScaleStep struct {
	Action     string        `json:"action"`
	ResourceID string        `json:"resource_id"`
	State      string        `json:"state"`
	Error      string        `json:"error,omitempty"`
	Create     *CreateResult `json:"create,omitempty"`
}
type ScaleResult struct {
	PlanDigest      string      `json:"plan_sha256"`
	Pool            string      `json:"pool"`
	Complete        bool        `json:"complete"`
	MutationStarted bool        `json:"mutation_started"`
	Steps           []ScaleStep `json:"steps"`
	Recovery        string      `json:"recovery,omitempty"`
}
type ScaleApplyOptions struct {
	Yes                     bool
	ConfirmDelete           string
	AcknowledgeNoDrain      bool
	AcknowledgeSingleWriter bool
	// Parallelism bounds independent VM operations. Zero preserves serial behavior.
	Parallelism int
	// Record must durably persist the manifest and supplied state before returning.
	// A failure stops the workflow. Callers must retain failed/pending records and
	// block new mutations until a human establishes the exact Azure outcome.
	Record func(ScaleResult) error
}

func (p ScalePlan) validateApproval(options ScaleApplyOptions) error {
	if !options.Yes {
		return errors.New("scale apply requires explicit confirmation")
	}
	if options.Record == nil {
		return errors.New("scale apply requires a durable recovery recorder")
	}
	if !options.AcknowledgeSingleWriter {
		return errors.New("scale apply requires an external single-writer window acknowledgement")
	}
	if len(p.Delete) > 0 {
		if options.ConfirmDelete != p.Digest {
			return errors.New("irreversible deletion requires --confirm-delete equal to the reviewed plan SHA256")
		}
		if !options.AcknowledgeNoDrain {
			return errors.New("deletion requires --ack-no-drain: this tool cannot drain or preserve running workloads")
		}
	}
	return nil
}
func sameManifest(a, b ScalePlan) error {
	if a.Digest != b.Digest {
		return fmt.Errorf("Azure inventory, resource identity, attachments or configuration changed since planning; no changes were started; generate and review a new plan")
	}
	return nil
}
