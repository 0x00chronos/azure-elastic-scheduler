package main

import (
	"encoding/csv"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/azurevm"
)

func displayTotal(v *int) string {
	if v == nil {
		return "unknown"
	}
	return strconv.Itoa(*v)
}
func displayValue(v string) string {
	if v == "" {
		return "-"
	}
	return v
}

type statusPool struct {
	role string
	pool azurevm.PoolStatusResult
}

func statusPools(r clusterStatusResult) []statusPool {
	return []statusPool{{"master", r.Master}, {"worker", r.Workers}}
}

func writeClusterStatus(w io.Writer, r clusterStatusResult, format string) error {
	switch format {
	case "json":
		return writeJSON(w, r)
	case "csv", "tsv":
		return writeStatusDelimited(w, r, format)
	case "table":
		return writeStatusTable(w, r)
	default:
		return fmt.Errorf("unsupported status output format")
	}
}

func writeStatusTable(w io.Writer, r clusterStatusResult) error {
	// Buffer all lines so a writer error is returned by the final write.
	var b strings.Builder
	fmt.Fprintf(&b, "Cluster: %s  Total VMs: %s  Desired Workers: %d  Partial: %t\n", r.Cluster, displayTotal(r.Total), r.DesiredWorkers, r.Partial)
	fmt.Fprintf(&b, "Master: %s  Spark readiness: %s\n\n", displayValue(r.MasterURL), displayValue(r.SparkReadiness))
	t := tabwriter.NewWriter(&b, 0, 4, 2, ' ', 0)
	fmt.Fprintln(t, "ROLE\tTOTAL\tKNOWN\tRUNNING\tSTOPPED\tDEALLOCATED\tUNKNOWN\tSTATUS ERRORS")
	for _, item := range statusPools(r) {
		p := item.pool.Summary
		fmt.Fprintf(t, "%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\n", item.role, displayTotal(p.Total), p.KnownTotal, p.Running, p.Stopped, p.Deallocated, p.Unknown, p.StatusErrors)
	}
	if err := t.Flush(); err != nil {
		return err
	}
	fmt.Fprintln(&b)
	t = tabwriter.NewWriter(&b, 0, 4, 2, ' ', 0)
	fmt.Fprintln(t, "ROLE\tNAME\tPOWER\tPROVISIONING\tMASTER IP\tERROR")
	for _, item := range statusPools(r) {
		for _, vm := range item.pool.Instances {
			ip := ""
			if item.role == "master" && len(item.pool.Instances) == 1 {
				ip = r.MasterIP
			}
			fmt.Fprintf(t, "%s\t%s\t%s\t%s\t%s\t%s\n", item.role, vm.Name, displayValue(vm.PowerState), displayValue(vm.ProvisioningState), displayValue(ip), displayValue(vm.Error))
		}
	}
	if err := t.Flush(); err != nil {
		return err
	}
	for _, item := range statusPools(r) {
		for _, err := range item.pool.Errors {
			fmt.Fprintf(&b, "%s inventory: %s\n", item.role, err)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// Delimited output keeps summary rows even when no VM is discovered or a list
// is incomplete. Each subsequent instance row is machine-readable. Unknown
// totals are empty, never presented as zero.
func writeStatusDelimited(w io.Writer, r clusterStatusResult, format string) error {
	c := csv.NewWriter(w)
	if format == "tsv" {
		c.Comma = '\t'
	}
	header := []string{"record_type", "cluster", "role", "name", "power_state", "provisioning_state", "initialization_status", "vm_id", "master_ip", "master_url", "desired_workers", "cluster_total", "role_total", "role_known_total", "role_running", "role_stopped", "role_deallocated", "role_unknown", "role_status_errors", "cluster_partial", "role_partial", "list_complete", "spark_readiness", "error"}
	if err := c.Write(header); err != nil {
		return err
	}
	total := func(v *int) string {
		if v == nil {
			return ""
		}
		return strconv.Itoa(*v)
	}
	for _, item := range statusPools(r) {
		p := item.pool
		summary := p.Summary
		row := func(kind string, vm azurevm.PoolInstance, errText string) []string {
			return []string{kind, r.Cluster, item.role, vm.Name, vm.PowerState, vm.ProvisioningState, vm.InitStatus, vm.VMID, r.MasterIP, r.MasterURL, strconv.Itoa(r.DesiredWorkers), total(r.Total), total(summary.Total), strconv.Itoa(summary.KnownTotal), strconv.Itoa(summary.Running), strconv.Itoa(summary.Stopped), strconv.Itoa(summary.Deallocated), strconv.Itoa(summary.Unknown), strconv.Itoa(summary.StatusErrors), strconv.FormatBool(r.Partial), strconv.FormatBool(p.Partial), strconv.FormatBool(p.ListComplete), r.SparkReadiness, errText}
		}
		if err := c.Write(row("pool", azurevm.PoolInstance{}, strings.Join(p.Errors, "; "))); err != nil {
			return err
		}
		for _, vm := range p.Instances {
			if err := c.Write(row("vm", vm, vm.Error)); err != nil {
				return err
			}
		}
	}
	c.Flush()
	return c.Error()
}
