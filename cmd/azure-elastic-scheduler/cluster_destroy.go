package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/azurevm"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
)

type clusterDestroyPlan struct {
	Version int               `json:"version"`
	Cluster string            `json:"cluster"`
	Workers azurevm.ScalePlan `json:"workers"`
	Master  azurevm.ScalePlan `json:"master"`
	Digest  string            `json:"sha256"`
}

func (p *clusterDestroyPlan) seal() error {
	p.Digest = ""
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	p.Digest = hex.EncodeToString(sum[:])
	return nil
}
func (p clusterDestroyPlan) validate() error {
	if p.Version != 1 || len(p.Digest) != 64 {
		return errors.New("invalid cluster destruction manifest version/digest")
	}
	expected := p.Digest
	if err := p.seal(); err != nil {
		return err
	}
	if p.Digest != expected {
		return errors.New("cluster destruction digest mismatch")
	}
	for _, role := range []azurevm.ScalePlan{p.Master, p.Workers} {
		if err := role.ValidateDigest(); err != nil {
			return err
		}
		if role.DesiredCount != 0 || len(role.Create) != 0 || len(role.Keep) != 0 || role.ObservedCount != len(role.Delete) {
			return errors.New("cluster destruction manifest must contain only whole-pool deletion")
		}
	}
	return nil
}
func (p clusterDestroyPlan) validateScope(c config.Cluster) error {
	if err := p.validate(); err != nil {
		return err
	}
	if p.Cluster != c.Name {
		return errors.New("reviewed cluster name differs from configuration")
	}
	for i, r := range []azurevm.ScalePlan{p.Master, p.Workers} {
		target := c.RoleConfig(i == 0, 0)
		if r.Pool != target.PoolName() || r.Cloud != target.Azure.Cloud || !strings.EqualFold(r.SubscriptionID, target.Azure.SubscriptionID) || !strings.EqualFold(r.ResourceGroup, target.Azure.ResourceGroup) {
			return errors.New("reviewed role scope differs from configuration")
		}
	}
	return nil
}
func loadClusterDestroy(path string) (clusterDestroyPlan, error) {
	var p clusterDestroyPlan
	f, err := os.Open(path)
	if err != nil {
		return p, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return p, err
	}
	if !info.Mode().IsRegular() || info.Size() > 16*1024*1024 {
		return p, errors.New("cluster manifest must be a regular JSON file no larger than 16 MiB")
	}
	data, err := io.ReadAll(io.LimitReader(f, 16*1024*1024+1))
	if err != nil {
		return p, err
	}
	if len(data) > 16*1024*1024 || !utf8.Valid(data) {
		return p, errors.New("cluster manifest exceeds size bound or is invalid UTF-8")
	}
	strict := json.NewDecoder(bytes.NewReader(data))
	strict.UseNumber()
	budget := 200000
	if err = strictJSONValue(strict, 0, &budget); err != nil {
		return p, err
	}
	if _, err = strict.Token(); err != io.EOF {
		return p, errors.New("manifest must contain exactly one object")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&p); err != nil {
		return p, errors.New("invalid cluster manifest JSON type or unknown field")
	}
	return p, p.validate()
}
func planClusterDestroy(ctx context.Context, c config.Cluster, svc clusterProvider) (clusterDestroyPlan, error) {
	var p clusterDestroyPlan
	p.Cluster = c.Name
	p.Version = 1
	var err error
	p.Workers, err = svc.PlanScale(ctx, c.RoleConfig(false, 0), config.Material{})
	if err != nil {
		return p, err
	}
	p.Master, err = svc.PlanScale(ctx, c.RoleConfig(true, 0), config.Material{})
	if err != nil {
		return p, err
	}
	if err = p.seal(); err != nil {
		return p, err
	}
	return p, p.validateScope(c)
}

type clusterDestroyResult struct {
	Cluster  string               `json:"cluster"`
	Digest   string               `json:"plan_sha256"`
	Workers  *azurevm.ScaleResult `json:"workers,omitempty"`
	Master   *azurevm.ScaleResult `json:"master,omitempty"`
	Complete bool                 `json:"complete"`
}

func destroyCluster(ctx context.Context, c config.Cluster, svc clusterProvider, state operationState, p clusterDestroyPlan, parallelism int) (clusterDestroyResult, error) {
	r := clusterDestroyResult{Cluster: c.Name, Digest: p.Digest}
	if err := p.validateScope(c); err != nil {
		return r, err
	}
	fresh, err := planClusterDestroy(ctx, c, svc)
	if err != nil {
		return r, err
	}
	if fresh.Digest != p.Digest {
		return r, errors.New("cluster manifest changed; no resources were deleted; generate a new destruction plan")
	}
	// Preserve the exact two-role plan. Both roles are checked before the first
	// DELETE, and each role's provider rechecks its own immutable IDs again.
	w, err := applyClusterRole(ctx, svc, state, c.RoleConfig(false, 0), config.Material{}, p.Workers, parallelism)
	r.Workers = &w
	if err != nil {
		return r, err
	}
	m, err := applyClusterRole(ctx, svc, state, c.RoleConfig(true, 0), config.Material{}, p.Master, 1)
	r.Master = &m
	if err != nil {
		return r, err
	}
	r.Complete = true
	return r, nil
}
