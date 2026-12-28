package main

import (
	"bytes"
	"encoding/json"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/azurevm"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"log/slog"
	"strings"
	"testing"
)

func logRecords(t *testing.T, data string) []map[string]any {
	t.Helper()
	records := []map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(data), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("stderr contains non-JSON log: %s", line)
		}
		if record["time"] == nil || record["level"] == nil || record["msg"] == nil {
			t.Fatal(record)
		}
		records = append(records, record)
	}
	return records
}
func TestLoggingThresholdAndFormat(t *testing.T) {
	for _, level := range []string{"debug", "info", "warn", "error"} {
		var out bytes.Buffer
		l := newLogger(&out, config.Logging{Level: level, Format: "json"})
		l.Debug("d")
		l.Info("i")
		l.Warn("w")
		l.Error("e")
		records := logRecords(t, out.String())
		want := map[string]int{"debug": 4, "info": 3, "warn": 2, "error": 1}[level]
		if len(records) != want {
			t.Fatal(level, records)
		}
	}
	var out bytes.Buffer
	newLogger(&out, config.Logging{}).Info("plain", slog.String("stage", "test"))
	if !strings.Contains(out.String(), "level=INFO") || !strings.Contains(out.String(), "time=") || !strings.Contains(out.String(), "stage=test") {
		t.Fatal(out.String())
	}
}
func TestLoggingDoesNotChangeScaleSpecDigest(t *testing.T) {
	c := config.Config{Version: 1, VM: config.VM{Name: "workers"}}
	a, err := azurevm.ConfigSpecDigest(c, config.Material{})
	if err != nil {
		t.Fatal(err)
	}
	c.Logging = config.Logging{Level: "debug", Format: "json"}
	b, err := azurevm.ConfigSpecDigest(c, config.Material{})
	if err != nil || a != b {
		t.Fatal(a, b, err)
	}
}
