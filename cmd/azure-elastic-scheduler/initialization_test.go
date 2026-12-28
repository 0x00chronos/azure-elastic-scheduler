package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitScriptCLIPlanAndDryRun(t *testing.T) {
	t.Setenv("AES_TEST_SECRET", "")
	for _, variant := range []struct{ name, value string }{
		{"file", "  init_script_file: init.yaml"},
		{"inline", "  init_script: |\n    #!/bin/sh\n    echo TOP_SECRET_SCRIPT_TEST"},
	} {
		t.Run(variant.name, func(t *testing.T) {
			file := fullFile(t)
			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			write(t, file, []byte(strings.Replace(string(b), "  custom_data_file: init.yaml", variant.value, 1)))
			for _, args := range [][]string{{"validate"}, {"plan"}, {"create", "--dry-run"}, {"create", "--dry-run", "--count", "2"}} {
				var out, stderr bytes.Buffer
				if err := run(context.Background(), append(args, "--config", file), &out, &stderr); err != nil {
					t.Fatal(err)
				}
				var parsed map[string]any
				if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
					t.Fatal(err)
				}
				if args[0] != "validate" && parsed["initialization_configured"] != true {
					t.Fatal("initialization not indicated in plan")
				}
				for _, forbidden := range []string{"TOP_SECRET_SCRIPT_TEST", "init.yaml", "#!/bin/sh"} {
					if strings.Contains(out.String()+stderr.String(), forbidden) {
						t.Fatal("CLI output leaked initialization data")
					}
				}
			}
			// Only creation commands read the file; lifecycle preview still works.
			if err := os.Remove(filepath.Join(filepath.Dir(file), "init.yaml")); err != nil {
				t.Fatal(err)
			}
			var out, stderr bytes.Buffer
			if err := run(context.Background(), []string{"stop", "--dry-run", "--config", file}, &out, &stderr); err != nil {
				t.Fatal(err)
			}
		})
	}
}
