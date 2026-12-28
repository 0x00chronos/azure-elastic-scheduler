package azurevm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
)

func assertInitializationPUTs(t *testing.T, records []requestRecord, encoded string, expected int) {
	t.Helper()
	n := 0
	for _, record := range records {
		if record.method != "PUT" || !strings.Contains(record.path, "/virtualMachines/") {
			continue
		}
		n++
		var vm map[string]any
		if err := json.Unmarshal(record.body, &vm); err != nil {
			t.Fatal(err)
		}
		if vm["properties"].(map[string]any)["osProfile"].(map[string]any)["customData"] != encoded {
			t.Fatal("VM creation did not receive exactly the selected script")
		}
	}
	if n != expected {
		t.Fatalf("got %d VM PUTs; want %d", n, expected)
	}
}

func TestInitializationInCreatePoolAndScale(t *testing.T) {
	raw := "#!/bin/sh\necho initializer_test\n"
	for _, source := range []string{"file", "inline"} {
		t.Run(source, func(t *testing.T) {
			c := testConfig()
			if source == "inline" {
				c.VM.InitScript = &raw
			} else {
				c.VM.InitScriptFile = "init.sh"
			}
			m := testMaterial(t)
			m.CustomDataBase64 = base64.StdEncoding.EncodeToString([]byte(raw))
			s, records := mockedService(t, createSteps())
			if _, err := s.Create(context.Background(), c, m); err != nil {
				t.Fatal(err)
			}
			assertInitializationPUTs(t, *records, m.CustomDataBase64, 1)

			c.Pool = poolConfig(2).Pool
			steps := []restStep{
				{method: "GET", path: "/virtualMachines/workers-001", code: 200, body: jsonBody(poolVM("workers-001", "workers", "running", "Succeeded"))},
				poolMissingStep("workers-002"),
			}
			steps = append(steps, poolCreateSteps("workers-002")...)
			s, records = mockedService(t, steps)
			if result, err := s.CreatePool(context.Background(), c, m, nil); err != nil || result.Created != 1 || result.Existing != 1 {
				t.Fatalf("pool create: %+v %v", result, err)
			}
			assertInitializationPUTs(t, *records, m.CustomDataBase64, 1)

			w := newScaleWorld(t, 1)
			p := mustScalePlan(t, w, c, m)
			result, err := w.service.ExecuteScale(context.Background(), c, m, p, scaleApprove(p))
			if err != nil || !result.Complete {
				t.Fatalf("scale create failed: %+v %v", result, err)
			}
			assertInitializationPUTs(t, w.mutations(), m.CustomDataBase64, 1)
		})
	}
}

func TestInitializationScaleDigestUsesContentAndNotSource(t *testing.T) {
	c := poolConfig(2)
	m := testMaterial(t)
	raw := "#!/bin/sh\necho initializer_test\n"
	m.CustomDataBase64 = base64.StdEncoding.EncodeToString([]byte(raw))
	c.VM.CustomDataFile = "legacy.sh"
	legacy, err := ConfigSpecDigest(c, m)
	if err != nil {
		t.Fatal(err)
	}
	c.VM.CustomDataFile = ""
	c.VM.InitScriptFile = "renamed.sh"
	file, err := ConfigSpecDigest(c, m)
	if err != nil || file != legacy {
		t.Fatal("changing the source name changed the creation spec")
	}
	c.VM.InitScriptFile = ""
	c.VM.InitScript = &raw
	inline, err := ConfigSpecDigest(c, m)
	if err != nil || inline != legacy {
		t.Fatal("identical inline bytes must preserve the creation spec")
	}
	w := newScaleWorld(t, 1)
	plan := mustScalePlan(t, w, c, m)
	changed := raw + "echo changed\n"
	c.VM.InitScript = &changed
	m.CustomDataBase64 = base64.StdEncoding.EncodeToString([]byte(changed))
	result, err := w.service.ExecuteScale(context.Background(), c, m, plan, scaleApprove(plan))
	if err == nil || result.MutationStarted || len(w.mutations()) != 0 {
		t.Fatal("changed inline data must reject execution of reviewed plan")
	}
}

func TestInitializationRejectsMissingOrMismatchedMaterial(t *testing.T) {
	raw := "#!/bin/sh\necho OK\n"
	for _, source := range []string{"file", "inline"} {
		c := testConfig()
		if source == "file" {
			c.VM.InitScriptFile = "init.sh"
		} else {
			c.VM.InitScript = &raw
		}
		m := testMaterial(t)
		m.CustomDataBase64 = ""
		s, records := mockedService(t, nil)
		if _, err := s.Create(context.Background(), c, m); err == nil || len(*records) != 0 {
			t.Fatal("invalid material reached Azure during create")
		}
		c.Pool = poolConfig(2).Pool
		if _, err := s.CreatePool(context.Background(), c, m, nil); err == nil || len(*records) != 0 {
			t.Fatal("invalid material reached Azure during pool create")
		}
		w := newScaleWorld(t, 1)
		if _, err := w.service.PlanScale(context.Background(), c, m); err == nil || len(w.mutations()) != 0 {
			t.Fatal("scale accepted missing configured material")
		}
	}
	c := testConfig()
	c.VM.InitScript = &raw
	if err := c.ValidateMaterial(testMaterial(t)); err == nil {
		t.Fatal("mismatched inline payload accepted")
	}
	// No initialization validation/material access for a pure shrink.
	w := newScaleWorld(t, 2)
	c = shrinkConfig(1)
	invalid := "not a script"
	c.VM.InitScript = &invalid
	c.VM.InitScriptFile = "missing.sh"
	p := mustScalePlan(t, w, c, config.Material{})
	if len(p.Create) != 0 || len(p.Delete) != 1 {
		t.Fatal("pure shrink unexpectedly needs creation inputs")
	}
}
