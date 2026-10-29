package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/azurevm"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
)

// One local lock per cloud/subscription/RG also serializes legacy single-VM
// start/stop/create against scale. It is not a distributed lock or authorization.
type operationState struct{ dir, key, lock, pending string }
type recoveryJournal struct {
	Plan      azurevm.ScalePlan   `json:"plan"`
	Result    azurevm.ScaleResult `json:"result"`
	UpdatedAt string              `json:"updated_at"`
}

func newOperationState(c config.Config, dir string) (operationState, error) {
	if dir == "" {
		base := os.Getenv("XDG_STATE_HOME")
		if base == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return operationState{}, errors.New("cannot select persistent state directory; set --state-dir")
			}
			base = filepath.Join(home, ".local", "state")
		}
		if !filepath.IsAbs(base) {
			return operationState{}, errors.New("XDG_STATE_HOME must be absolute; or set --state-dir")
		}
		dir = filepath.Join(base, "azure-elastic-scheduler")
	}
	scope := c.Azure.Cloud + "\x00" + strings.ToLower(c.Azure.SubscriptionID) + "\x00" + strings.ToLower(c.Azure.ResourceGroup)
	sum := sha256.Sum256([]byte(scope))
	key := hex.EncodeToString(sum[:])
	return operationState{dir: dir, key: key, lock: filepath.Join(dir, key+".lock"), pending: filepath.Join(dir, key+".pending.json")}, nil
}
func (s operationState) checkPending() error {
	_, err := os.Lstat(s.pending)
	if err == nil {
		return fmt.Errorf("unresolved scale recovery journal %s; inspect exact Azure outcomes and archive the journal before manually clearing it; do not bypass with another state directory", s.pending)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cannot check recovery journal: %w", err)
	}
	return nil
}
func (s operationState) acquire() (func(), error) {
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(s.lock, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, fmt.Errorf("local operation lock unavailable at %s; another command or a crashed operation may hold it; never clear a live lock", s.lock)
	}
	_, writeErr := fmt.Fprintf(f, "pid=%d\nstarted=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339Nano))
	syncErr := f.Sync()
	closeErr := f.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		os.Remove(s.lock)
		return nil, errors.New("cannot persist local operation lock")
	}
	if err := syncDirectory(s.dir); err != nil {
		_ = os.Remove(s.lock)
		return nil, errors.New("cannot persist operation lock directory")
	}
	release := func() { _ = os.Remove(s.lock) }
	if err := s.checkPending(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}
func (s operationState) begin(plan azurevm.ScalePlan) error {
	return saveExclusiveJSON(s.pending, recoveryJournal{Plan: plan, Result: azurevm.ScaleResult{PlanDigest: plan.Digest, Pool: plan.Pool}, UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano)})
}
func (s operationState) record(plan azurevm.ScalePlan, result azurevm.ScaleResult) error {
	return replaceJSON(s.pending, recoveryJournal{Plan: plan, Result: result, UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano)})
}
func (s operationState) finish(result azurevm.ScaleResult) error {
	if !result.MutationStarted && !result.Complete {
		return os.Remove(s.pending)
	}
	if !result.Complete {
		return nil
	} // Pending blocks subsequent mutations until manual recovery.
	archive := filepath.Join(s.dir, s.key+"."+result.PlanDigest+"."+time.Now().UTC().Format("20060102T150405.000000000Z")+".completed.json")
	if err := os.Rename(s.pending, archive); err != nil {
		return err
	}
	return syncDirectory(s.dir)
}
func saveExclusiveJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	success := false
	defer func() {
		if !success {
			_ = os.Remove(path)
		}
	}()
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = syncDirectory(filepath.Dir(path)); err != nil {
		return err
	}
	success = true
	return nil
}
func replaceJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	f, err := os.CreateTemp(filepath.Dir(path), ".aes-recovery-*")
	if err != nil {
		return err
	}
	temp := f.Name()
	defer os.Remove(temp)
	if err = f.Chmod(0600); err != nil {
		f.Close()
		return err
	}
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(temp, path); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}
func syncDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
