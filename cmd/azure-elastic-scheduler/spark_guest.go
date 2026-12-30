package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/0x00chronos/azure-elastic-scheduler/internal/batch"
	"github.com/0x00chronos/azure-elastic-scheduler/internal/sparkbootstrap"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
)

type sparkNode struct {
	Name  string `json:"name"`
	IP    string `json:"private_ip"`
	User  string `json:"-"`
	Alias string `json:"-"`
}
type guestRunner interface {
	Run(context.Context, sparkNode, string, string) ([]byte, error)
	Copy(context.Context, sparkNode, []string, string) error
}
type sshGuest struct {
	key, hosts, policy string
	// First-use host key writes share one known_hosts file. Serialize the
	// first successful probe per alias, then all connections use strict mode.
	mu      sync.Mutex
	trusted map[string]bool
}

func (s *sshGuest) opts(n sparkNode, policy string) []string {
	return []string{"-F", "/dev/null", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "IdentitiesOnly=yes", "-o", "GlobalKnownHostsFile=/dev/null", "-o", "UserKnownHostsFile=" + s.hosts, "-o", "HostKeyAlias=" + n.Alias, "-o", "StrictHostKeyChecking=" + policy, "-i", s.key}
}
func (s *sshGuest) Run(ctx context.Context, n sparkNode, command, input string) ([]byte, error) {
	policy := s.policy
	if policy == "accept-new" {
		s.mu.Lock()
		if s.trusted[n.Alias] {
			s.mu.Unlock()
			policy = "yes"
		} else {
			defer s.mu.Unlock()
		}
	}
	args := append(s.opts(n, policy), n.User+"@"+n.IP, command)
	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.Stdin = strings.NewReader(input)
	cmd.Stderr = io.Discard
	var out limitedOutput
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, errors.New("SSH command failed on " + n.Name)
	}
	if out.exceeded {
		return nil, errors.New("SSH response exceeds output limit on " + n.Name)
	}
	if policy == "accept-new" {
		s.trusted[n.Alias] = true
	}
	return out.b.Bytes(), nil
}

type limitedOutput struct {
	b        bytes.Buffer
	exceeded bool
}

func (o *limitedOutput) Write(p []byte) (int, error) {
	n := len(p)
	if o.b.Len()+n > 1024*1024 {
		o.exceeded = true
		return n, nil
	}
	_, _ = o.b.Write(p)
	return n, nil
}
func (s *sshGuest) Copy(ctx context.Context, n sparkNode, files []string, dest string) error {
	args := append(s.opts(n, "yes"), files...)
	args = append(args, n.User+"@"+n.IP+":"+dest+"/")
	cmd := exec.CommandContext(ctx, "scp", args...)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return errors.New("SCP configuration failed on " + n.Name)
	}
	return nil
}
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
func preflightSpark(in *config.SparkInputs) (func(), string, error) {
	if in == nil {
		return func() {}, "", nil
	}
	for _, bin := range []string{"ssh", "scp"} {
		if _, err := exec.LookPath(bin); err != nil {
			return nil, "", fmt.Errorf("spark runtime requires %s on the scheduler", bin)
		}
	}
	dir, err := os.MkdirTemp("", "aes-spark-conf-")
	if err != nil {
		return nil, "", errors.New("cannot stage Spark configuration")
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	h := sha256.New()
	var paths []string
	for _, file := range in.Files {
		data, err := os.ReadFile(file)
		if err != nil {
			cleanup()
			return nil, "", errors.New("cannot snapshot Spark config")
		}
		name := filepath.Base(file)
		p := filepath.Join(dir, name)
		if err = os.WriteFile(p, data, 0600); err != nil {
			cleanup()
			return nil, "", errors.New("cannot snapshot Spark config")
		}
		fmt.Fprintf(h, "%s\x00%d\x00", name, len(data))
		h.Write(data)
		paths = append(paths, p)
	}
	in.Files = paths
	return cleanup, hex.EncodeToString(h.Sum(nil)), nil
}
func sparkNodes(ctx context.Context, c config.Cluster, svc clusterProvider) ([]sparkNode, error) {
	var nodes []sparkNode
	seen := map[string]bool{}
	for _, master := range []bool{true, false} {
		count := c.Workers.Count
		if master {
			count = 1
		}
		role := c.RoleConfig(master, count)
		p, err := svc.PlanScale(ctx, role, config.Material{})
		if err != nil {
			return nil, err
		}
		if len(p.Create) != 0 || len(p.Delete) != 0 || len(p.Keep) != count {
			return nil, errors.New("cluster inventory changed before Spark setup")
		}
		for _, v := range p.Keep {
			ip, err := svc.PoolMemberIPv4(ctx, role, v.Name)
			if err != nil {
				return nil, err
			}
			addr, err := netip.ParseAddr(ip)
			if err != nil || !addr.Is4() || seen[ip] || v.UniqueID == "" {
				return nil, errors.New("invalid or duplicate verified Spark node address")
			}
			seen[ip] = true
			sum := sha256.Sum256([]byte(v.ID + "\x00" + v.UniqueID))
			nodes = append(nodes, sparkNode{v.Name, ip, role.VM.AdminUsername, "aes-" + hex.EncodeToString(sum[:])})
		}
	}
	return nodes, nil
}
func waitGuest(ctx context.Context, fn func() error) error {
	for {
		if err := fn(); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}
func provisionSpark(ctx context.Context, c config.Cluster, svc clusterProvider, state operationState, in *config.SparkInputs, confHash, phase string, logger *slog.Logger, parallelism int) ([]sparkNode, error) {
	nodes, err := sparkNodes(ctx, c, svc)
	if err != nil {
		return nil, err
	}
	hosts, err := filepath.Abs(filepath.Join(state.dir, state.key+".spark-known-hosts"))
	if err != nil || strings.ContainsAny(hosts, "\r\n\" ") {
		return nil, errors.New("Spark state directory must be a safe absolute SSH known-hosts path without spaces")
	}
	f, err := os.OpenFile(hosts, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, errors.New("cannot prepare Spark SSH known hosts file")
	}
	f.Close()
	policy := "yes"
	if in.TrustOnFirstUse && (phase == "create" || phase == "install") {
		policy = "accept-new"
	}
	runner := &sshGuest{key: in.KeyFile, hosts: hosts, policy: policy, trusted: make(map[string]bool)}
	return nodes, setupSpark(ctx, runner, nodes, in, confHash, phase, logger, parallelism)
}
func setupSpark(ctx context.Context, r guestRunner, nodes []sparkNode, in *config.SparkInputs, confHash, phase string, logger *slog.Logger, parallelism int) error {
	if len(nodes) < 2 {
		return errors.New("Spark requires Master and at least one Worker")
	}
	runAs := "spark"
	if in.RunAsRoot {
		runAs = "root"
	}
	runtimeHash := in.JavaSHA + " " + in.SparkSHA + " " + runAs
	runNodes := func(fn func(sparkNode) error) error {
		if err := fn(nodes[0]); err != nil {
			return err
		}
		return batch.Run(ctx, len(nodes)-1, parallelism, func(i int) error {
			n := nodes[i+1]
			err := fn(n)
			if err != nil {
				logger.WarnContext(ctx, "Spark Worker stage stopped", "vm", n.Name, "phase", phase, "error", diagnosticError(err, "spark_guest"))
			}
			return err
		})
	}

	readMarker := func(n sparkNode, name string) (string, error) {
		data, err := r.Run(ctx, n, "sudo -n sh -c 'if test -f /var/lib/spark-bootstrap/"+name+"; then cat /var/lib/spark-bootstrap/"+name+"; fi'", "")
		return strings.TrimSpace(string(data)), err
	}
	if phase == "create" || phase == "install" {
		if err := runNodes(func(n sparkNode) error {
			logger.InfoContext(ctx, "waiting for guest initialization", "vm", n.Name)
			probeCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
			err := waitGuest(probeCtx, func() error {
				trial, stop := context.WithTimeout(probeCtx, 30*time.Second)
				defer stop()
				_, err := r.Run(trial, n, "sudo -n true", "")
				return err
			})
			cancel()
			if err != nil {
				return fmt.Errorf("SSH unavailable on %s; verify SSH key, host trust, NSG and sudo", n.Name)
			}
			if _, err = r.Run(ctx, n, "sudo -n cloud-init status --wait", ""); err != nil {
				return fmt.Errorf("cloud-init failed on %s", n.Name)
			}
			previous, err := readMarker(n, "runtime")
			if err != nil {
				return err
			}
			if previous == runtimeHash {
				return nil
			}
			if previous != "" {
				return errors.New("existing Spark runtime differs on " + n.Name + "; refusing overwrite")
			}
			script := "JAVA_URL=" + quote(in.JavaURL) + "\nSPARK_URL=" + quote(in.SparkURL) + "\nJAVA_SHA=" + quote(in.JavaSHA) + "\nSPARK_SHA=" + quote(in.SparkSHA) + "\nRUN_AS=" + quote(runAs) + "\n" + sparkbootstrap.InstallScript()
			logger.InfoContext(ctx, "installing Spark runtime", "vm", n.Name)
			if _, err = r.Run(ctx, n, "sudo -n /bin/bash -s", script); err != nil {
				return fmt.Errorf("Spark installation failed on %s; inspect /var/log/spark-init.log", n.Name)
			}
			return nil
		}); err != nil {
			return err
		}
		if phase == "install" {
			return nil
		}
	}
	if err := runNodes(func(n sparkNode) error {
		previous, err := readMarker(n, "runtime")
		if err != nil || previous != runtimeHash {
			return errors.New("runtime not installed or differs on " + n.Name + "; run install")
		}
		return nil
	}); err != nil {
		return err
	}
	if phase == "create" || phase == "configure" {
		if err := runNodes(func(n sparkNode) error {
			previous, err := readMarker(n, "config")
			if err != nil {
				return err
			}
			if previous == confHash {
				return nil
			}
			if previous != "" {
				return errors.New("existing Spark configuration differs on " + n.Name + "; refusing overwrite")
			}
			var random [16]byte
			if _, err = rand.Read(random[:]); err != nil {
				return err
			}
			stage := ".aes-spark-conf-" + hex.EncodeToString(random[:])
			home, err := r.Run(ctx, n, "printf '%s' \"$HOME\"", "")
			if err != nil {
				return err
			}
			homePath := string(home)
			if !strings.HasPrefix(homePath, "/") || strings.ContainsAny(homePath, "\r\n\x00") {
				return errors.New("invalid guest home path")
			}
			stagePath := filepath.ToSlash(filepath.Join(homePath, stage))
			if _, err = r.Run(ctx, n, "umask 077; mkdir -- "+quote(stagePath), ""); err != nil {
				return err
			}
			if err = r.Copy(ctx, n, in.Files, stage); err != nil {
				return err
			}
			script := "set -euo pipefail\nCONF_STAGE=" + quote(stagePath) + "\n[[ -d $CONF_STAGE && ! -L $CONF_STAGE ]]\nfor f in \"$CONF_STAGE\"/*; do [[ -f $f && ! -L $f ]]; install -o root -g " + quote(runAs) + " -m 0640 -- \"$f\" \"/opt/spark/conf/$(basename \"$f\")\"; done\nprintf '%s\\n' " + quote(confHash) + " > /var/lib/spark-bootstrap/config\n"
			logger.InfoContext(ctx, "copying Spark configuration", "vm", n.Name)
			if _, err = r.Run(ctx, n, "sudo -n /bin/bash -s", script); err != nil {
				return fmt.Errorf("Spark configuration failed on %s", n.Name)
			}
			if _, err = r.Run(ctx, n, "rm -r -- "+quote(stagePath), ""); err != nil {
				return err
			}
			return nil
		}); err != nil {
			return err
		}
		if phase == "configure" {
			return nil
		}
	}
	if err := runNodes(func(n sparkNode) error {
		previous, err := readMarker(n, "config")
		if err != nil || previous != confHash {
			return errors.New("configuration missing or differs on " + n.Name + "; run configure")
		}
		return nil
	}); err != nil {
		return err
	}
	master := nodes[0]
	workerIPs := map[string]bool{}
	for _, n := range nodes[1:] {
		workerIPs[n.IP] = true
	}
	if checkSpark(ctx, r, master, workerIPs) == nil {
		return nil
	}
	if phase == "verify" {
		return errors.New("Spark readiness failed: not all expected Workers registered ALIVE")
	}
	if err := runNodes(func(n sparkNode) error {
		role, class, args := "worker", "org.apache.spark.deploy.worker.Worker", quote("spark://"+master.IP+":7077")+" --host "+quote(n.IP)
		if n.Name == master.Name {
			role, class, args = "master", "org.apache.spark.deploy.master.Master", "--host "+quote(master.IP)+" --port 7077 --webui-port 8080"
		}
		script := "set -euo pipefail\nsource /etc/profile.d/spark.sh\nexport SPARK_PID_DIR=/run/aes-spark SPARK_IDENT_STRING=aes-spark\ninstall -d -m 0755 -o " + quote(runAs) + " -g " + quote(runAs) + " \"$SPARK_PID_DIR\"\npidfile=\"$SPARK_PID_DIR/spark-aes-spark-" + class + "-1.pid\"\nif [[ -f $pidfile ]]; then p=$(cat \"$pidfile\"); if [[ $p =~ ^[0-9]+$ ]] && kill -0 \"$p\" 2>/dev/null; then tr '\\0' '\\n' </proc/$p/cmdline | grep -Fx " + quote(class) + " >/dev/null; exit; fi; fi\nrunuser -u " + quote(runAs) + " -- /opt/spark/sbin/start-" + role + ".sh " + args + "\n"
		if _, err := r.Run(ctx, n, "sudo -n /bin/bash -s", script); err != nil {
			return fmt.Errorf("Spark %s start failed on %s; existing processes not stopped", role, n.Name)
		}
		if n.Name == master.Name {
			probeCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			err := waitGuest(probeCtx, func() error { return checkSpark(probeCtx, r, master, nil) })
			cancel()
			if err != nil {
				return errors.New("Spark Master did not become ready")
			}
		}
		return nil
	}); err != nil {
		return err
	}
	poll, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err := waitGuest(poll, func() error { return checkSpark(poll, r, master, workerIPs) }); err != nil {
		return errors.New("Spark readiness failed: not all expected Workers registered ALIVE")
	}
	return nil
}
func checkSpark(ctx context.Context, r guestRunner, master sparkNode, expected map[string]bool) error {
	child, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	data, err := r.Run(child, master, "curl --noproxy '*' -fsS --connect-timeout 5 --max-time 10 "+quote("http://"+master.IP+":8080/json/"), "")
	if err != nil {
		return err
	}
	var response struct {
		Status  string `json:"status"`
		Workers []struct {
			Host  string `json:"host"`
			State string `json:"state"`
		} `json:"workers"`
	}
	if json.Unmarshal(data, &response) != nil || response.Status != "ALIVE" {
		return errors.New("Spark Master not ALIVE")
	}
	if expected == nil {
		return nil
	}
	alive := map[string]bool{}
	for _, w := range response.Workers {
		if w.State == "ALIVE" {
			if alive[w.Host] || !expected[w.Host] {
				return errors.New("unexpected Spark worker")
			}
			alive[w.Host] = true
		}
	}
	if len(alive) != len(expected) {
		return errors.New("missing Spark workers")
	}
	return nil
}
