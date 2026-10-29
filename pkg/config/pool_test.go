package config

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func poolCount(n int) *int { return &n }
func TestPoolOptInDefaultsAndCountBounds(t *testing.T) {
	c := validConfig()
	if c.Pool != nil {
		t.Fatal("legacy config unexpectedly pooled")
	}
	c.Pool = &Pool{}
	if err := c.ValidatePool(); err != nil {
		t.Fatal(err)
	}
	if c.PoolName() != c.VM.Name || c.PoolCount() != 1 || c.SlotName(1) != "vm-test-001" {
		t.Fatalf("unexpected defaults %+v", c)
	}
	for _, n := range []int{-1, 0, 101, 1000000} {
		c.Pool.Count = poolCount(n)
		if err := c.ValidatePool(); err == nil {
			t.Fatalf("accepted count %d", n)
		}
	}
	for _, n := range []int{1, 5, 100} {
		c.Pool.Count = poolCount(n)
		if err := c.ValidatePool(); err != nil {
			t.Fatal(err)
		}
	}
}
func TestPoolNamesDoNotTruncateOrCollide(t *testing.T) {
	c := validConfig()
	c.Pool = &Pool{Name: strings.Repeat("w", 53), Count: poolCount(100)}
	if err := c.ValidatePool(); err != nil {
		t.Fatal(err)
	}
	if len(c.SlotName(100)) != 57 || !strings.HasSuffix(c.SlotName(100), "-100") {
		t.Fatal(c.SlotName(100))
	}
	for _, name := range []string{strings.Repeat("w", 54), "Workers", "a_1", "1pool", "pool-", "-pool"} {
		c.Pool.Name = name
		if err := c.ValidatePool(); err == nil {
			t.Fatalf("accepted name %s", name)
		}
	}
	c.Pool.Name = ""
	c.VM.Name = strings.Repeat("v", 57)
	if err := c.ValidatePool(); err == nil {
		t.Fatal("oversized fallback pool name accepted")
	}
	c.Pool.Name = "short-explicit"
	if err := c.ValidatePool(); err != nil {
		t.Fatal(err)
	}
}
func TestPoolTagBudget(t *testing.T) {
	c := validConfig()
	c.Pool = &Pool{Name: "workers"}
	c.Tags = map[string]string{}
	for i := 0; i < 45; i++ {
		c.Tags[fmt.Sprintf("tag-%d", i)] = "v"
	}
	if err := c.ValidateCreate(); err != nil {
		t.Fatal(err)
	}
	c.Tags["one-too-many"] = "v"
	if err := c.ValidateCreate(); err == nil {
		t.Fatal("allowed >50 total tags")
	}
	c.Pool = nil
	if err := c.ValidateCreate(); err != nil {
		t.Fatalf("legacy tag budget changed: %v", err)
	}
}
func TestPoolYAMLStrictCounts(t *testing.T) {
	for _, value := range []string{"0", "-1", "101", "5"} {
		file := filepath.Join(t.TempDir(), "pool.yaml")
		put(t, file, []byte("pool:\n  name: workers\n  count: "+value+"\n"))
		c, err := Load(file)
		if err != nil {
			t.Fatal(err)
		}
		if (c.ValidatePool() == nil) != (value == "5") {
			t.Fatalf("count %s unexpected validation", value)
		}
	}
	for _, yaml := range []string{"pool:\n  name: workers\n  count: 1.5\n", "pool:\n  name: workers\n  unknown: x\n"} {
		file := filepath.Join(t.TempDir(), "pool.yaml")
		put(t, file, []byte(yaml))
		if _, err := Load(file); err == nil {
			t.Fatal("accepted invalid pool YAML")
		}
	}
}

func TestIntegerSchemaRejectsFractionalAndNullValues(t *testing.T) {
	for _, input := range []string{
		"version: 1.5\n",
		"pool:\n  count: null\n",
		"pool:\n  count: '5'\n",
		"pool:\n  count: &value 1.5\n",
		"pool:\n  <<: &defaults {count: 1.5}\n",
		"vm:\n  os_disk:\n    size_gib: 30.5\n",
		"vm:\n  data_disks:\n    - lun: 0.5\n      size_gib: 64\n",
		"vm:\n  data_disks:\n    - lun: 0\n      size_gib: 63.9\n",
	} {
		file := filepath.Join(t.TempDir(), "integer.yaml")
		put(t, file, []byte(input))
		if _, err := Load(file); err == nil {
			t.Fatalf("accepted fractional/null integer: %s", input)
		}
	}
}

func TestNumericValidationBoundsAliasExpansion(t *testing.T) {
	input := "a0: &a0 [1, 1]\n"
	for i := 1; i < 30; i++ {
		input += fmt.Sprintf("a%d: &a%d [*a%d, *a%d]\n", i, i, i-1, i-1)
	}
	file := filepath.Join(t.TempDir(), "aliases.yaml")
	put(t, file, []byte(input))
	if _, err := Load(file); err == nil || !strings.Contains(err.Error(), "work limit") {
		t.Fatalf("expected bounded alias validation; got %v", err)
	}
}

func TestScaleZeroAndMinimalConfiguration(t *testing.T) {
	c := validConfig()
	c.Pool = &Pool{Name: "workers", Count: poolCount(0)}
	if err := c.ValidateScalePool(); err != nil {
		t.Fatal(err)
	}
	if err := c.ValidateScale(); err != nil {
		t.Fatal(err)
	}
	if err := c.ValidateCreate(); err == nil {
		t.Fatal("create allowed count zero")
	}
	c.VM = VM{Name: "workers"}
	c.Azure.Location = ""
	c.Network = Network{}
	if err := c.ValidateTarget(); err != nil {
		t.Fatal(err)
	}
	if err := c.ValidateScalePool(); err != nil {
		t.Fatal(err)
	}
	if err := c.ValidateScale(); err == nil {
		t.Fatal("expansion accepted missing creation spec")
	}
}
