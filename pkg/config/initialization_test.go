package config

import (
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitScriptSources(t *testing.T) {
	raw := "#!/bin/sh\nset -eu\necho INIT_MARKER\n"
	for name, input := range map[string]string{
		"legacy": "  custom_data_file: init.sh\n",
		"file":   "  init_script_file: init.sh\n",
		"inline": "  init_script: |\n    #!/bin/sh\n    set -eu\n    echo INIT_MARKER\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "config.yaml")
			put(t, file, []byte("version: 1\nvm:\n  ssh_public_key_file: id.pub\n"+input))
			put(t, filepath.Join(dir, "id.pub"), publicKey(t))
			put(t, filepath.Join(dir, "init.sh"), []byte(raw))
			c, err := Load(file)
			if err != nil {
				t.Fatal(err)
			}
			if !c.VM.InitializationConfigured() {
				t.Fatal("missing initialization selection")
			}
			m, err := c.ReadMaterial()
			if err != nil {
				t.Fatal(err)
			}
			if m.CustomDataBase64 != base64.StdEncoding.EncodeToString([]byte(raw)) {
				t.Fatal("initialization input was changed or encoded more than once")
			}
			if err := c.ValidateMaterial(m); err != nil {
				t.Fatal(err)
			}
			j, err := json.Marshal(c)
			if err != nil || strings.Contains(string(j), "INIT_MARKER") {
				t.Fatal("inline text must not be serialized to JSON")
			}
		})
	}
}

func TestInitScriptValidation(t *testing.T) {
	valid := "#!/bin/sh\necho OK\n"
	empty := ""
	invalid := "do not leak this script"
	max := "#!/bin/sh\n" + strings.Repeat("#", MaxCustomDataBytes-len("#!/bin/sh\n"))
	oversized := max + "#"
	for _, tc := range []struct {
		name  string
		file  string
		old   string
		body  *string
		valid bool
	}{
		{name: "none", valid: true},
		{name: "maximum inline", body: &max, valid: true},
		{name: "file alias", file: "init.sh", valid: true},
		{name: "legacy plus inline", old: "missing", body: &valid},
		{name: "file plus inline", file: "init.sh", body: &valid},
		{name: "both files", old: "missing", file: "init.sh"},
		{name: "empty inline", body: &empty},
		{name: "invalid inline", body: &invalid},
		{name: "oversized inline", body: &oversized},
		{name: "missing file", file: "missing", valid: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfig()
			c.baseDir = t.TempDir()
			put(t, filepath.Join(c.baseDir, "id.pub"), publicKey(t))
			put(t, filepath.Join(c.baseDir, "init.sh"), []byte(valid))
			c.VM.CustomDataFile, c.VM.InitScriptFile, c.VM.InitScript = tc.old, tc.file, tc.body
			err := c.ValidateCreate()
			if err == nil {
				_, err = c.ReadMaterial()
			}
			if (err == nil) != tc.valid {
				t.Fatalf("validation result: %v", err)
			}
			if err != nil && strings.Contains(err.Error(), invalid) {
				t.Fatal("validation leaked inline script")
			}
			if err := c.ValidateTarget(); err != nil {
				t.Fatal("existing VM target must not require initialization input", err)
			}
		})
	}
}
