package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSparkConfigIgnoresOnlyMacMetadata(t *testing.T) {
	dir := t.TempDir()
	c := validCluster()
	c.Spark = &SparkRuntime{
		JavaURLenv: "JAVA_URL", SparkURLenv: "SPARK_URL",
		JavaSHA: strings.Repeat("a", 64), SparkSHA: strings.Repeat("b", 64),
		ConfigDir: dir, SSHPrivateKeyFile: "key",
	}
	for _, name := range []string{"core-site.xml", ".DS_Store", "._core-site.xml"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "__MACOSX"), 0700); err != nil {
		t.Fatal(err)
	}
	in, err := c.ReadSparkInputs(false, false, true, Material{}, Material{})
	if err != nil || len(in.Files) != 1 || filepath.Base(in.Files[0]) != "core-site.xml" {
		t.Fatalf("expected only real configuration: %+v, %v", in, err)
	}
	if err := os.Mkdir(filepath.Join(dir, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReadSparkInputs(false, false, true, Material{}, Material{}); err == nil {
		t.Fatal("unexpected nested directory accepted")
	}
}
