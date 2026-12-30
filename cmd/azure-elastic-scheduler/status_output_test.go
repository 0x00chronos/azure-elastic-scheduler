package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/azurevm"
	"strings"
	"testing"
)

func TestStatusOutputCLI(t *testing.T) {
	p := newFakeCluster()
	p.counts["master"] = 1
	p.counts["workers"] = 2
	f := clusterFile(t)
	table, err := callCluster(t, p, "status", "--config", f)
	if err != nil || !strings.Contains(table, "Total VMs: 3") || !strings.Contains(table, "RUNNING") || strings.HasPrefix(table, "{") {
		t.Fatal(table, err)
	}
	out, err := callCluster(t, p, "status", "--config", f, "--output", "json")
	var r clusterStatusResult
	if err != nil || json.Unmarshal([]byte(out), &r) != nil || r.Total == nil || *r.Total != 3 || !p.readOnly {
		t.Fatal(out, err)
	}
	for _, format := range []string{"csv", "tsv"} {
		out, err := callCluster(t, p, "status", "--config", f, "-o", format)
		reader := csv.NewReader(strings.NewReader(out))
		if format == "tsv" {
			reader.Comma = '\t'
		}
		rows, e := reader.ReadAll()
		if err != nil || e != nil || len(rows) != 3 || rows[1][0] != "pool" || rows[2][12] != "2" {
			t.Fatal(out, err, e)
		}
	}
	for _, flags := range [][]string{{"-o", "yaml"}, {"--output", "csv", "-o", "csv"}, {"--parallelism", "2"}} {
		before := p.factoryCalls
		if _, err := callCluster(t, p, append([]string{"status", "--config", f}, flags...)...); err == nil || p.factoryCalls != before {
			t.Fatal(flags, err)
		}
	}
}
func TestPartialStatusUnknownCountsAndRows(t *testing.T) {
	r := clusterStatusResult{Cluster: "spark", DesiredWorkers: 2, Partial: true, Master: azurevm.PoolStatusResult{Partial: true, Errors: []string{"incomplete"}}, Workers: azurevm.PoolStatusResult{Partial: true, Instances: []azurevm.PoolInstance{{Name: "spark-workers-001", Status: azurevm.Status{PowerState: "running"}, Error: "synthetic, detail"}}, Summary: azurevm.PoolSummary{KnownTotal: 1, Running: 1}}}
	var b bytes.Buffer
	if err := writeClusterStatus(&b, r, "table"); err != nil || !strings.Contains(b.String(), "Total VMs: unknown") || !strings.Contains(b.String(), "spark-workers-001") {
		t.Fatal(b.String(), err)
	}
	b.Reset()
	if err := writeClusterStatus(&b, r, "csv"); err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(&b).ReadAll()
	if err != nil || len(rows) != 4 || rows[3][0] != "vm" || rows[3][11] != "" || rows[3][12] != "" || rows[3][23] != "synthetic, detail" {
		t.Fatal(rows, err)
	}
}
