package config

import (
	"errors"
	"fmt"
	"golang.org/x/crypto/ssh"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// SparkRuntime opts into guest setup after ARM creation. URL environment values
// (including short-lived SAS) never enter the ARM payload or saved plans.
type SparkRuntime struct {
	JavaURLenv        string `yaml:"java_url_env"`
	SparkURLenv       string `yaml:"spark_url_env"`
	JavaSHA           string `yaml:"java_sha256"`
	SparkSHA          string `yaml:"spark_sha256"`
	ConfigDir         string `yaml:"config_dir"`
	SSHPrivateKeyFile string `yaml:"ssh_private_key_file"`
	TrustOnFirstUse   bool   `yaml:"trust_on_first_use,omitempty"`
	RunAsRoot         bool   `yaml:"run_as_root,omitempty"`
}

type SparkInputs struct {
	JavaURL, SparkURL, JavaSHA, SparkSHA, ConfigDir, KeyFile string
	TrustOnFirstUse                                          bool
	RunAsRoot                                                bool
	Files                                                    []string
}

var shaPattern = regexp.MustCompile(`^[a-fA-F0-9]{64}$`)
var envPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var confName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

// Known Finder metadata is not Spark configuration. Keep other paths subject
// to the strict flat, regular-file policy.
func macMetadataName(name string) bool {
	if strings.HasPrefix(name, "._") {
		return true
	}
	switch name {
	case ".DS_Store", "__MACOSX", ".AppleDouble", ".Spotlight-V100", ".Trashes", ".fseventsd", ".TemporaryItems", ".DocumentRevisions-V100", ".VolumeIcon.icns", ".LSOverride":
		return true
	default:
		return false
	}
}

func (c Cluster) ReadSparkInputs(online, needURLs, needConfig bool, mm, wm Material) (*SparkInputs, error) {
	if c.Spark == nil {
		return nil, nil
	}
	s := c.Spark
	if c.Master.VM.InitializationConfigured() || c.Workers.VM.InitializationConfigured() {
		return nil, errors.New("spark runtime setup and role initialization scripts are mutually exclusive; remove role init scripts")
	}
	if !shaPattern.MatchString(s.JavaSHA) || !shaPattern.MatchString(s.SparkSHA) || !envPattern.MatchString(s.JavaURLenv) || !envPattern.MatchString(s.SparkURLenv) || s.ConfigDir == "" || s.SSHPrivateKeyFile == "" {
		return nil, errors.New("spark requires URL environment names, SHA256 hashes, config_dir and ssh_private_key_file")
	}
	resolve := func(p string) string {
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(c.baseDir, p)
	}
	in := &SparkInputs{JavaSHA: strings.ToLower(s.JavaSHA), SparkSHA: strings.ToLower(s.SparkSHA), ConfigDir: resolve(s.ConfigDir), KeyFile: resolve(s.SSHPrivateKeyFile), TrustOnFirstUse: s.TrustOnFirstUse, RunAsRoot: s.RunAsRoot}
	if needConfig {
		entries, err := os.ReadDir(in.ConfigDir)
		if err != nil {
			return nil, errors.New("cannot read spark.config_dir")
		}
		var total int64
		for _, e := range entries {
			if macMetadataName(e.Name()) {
				continue
			}
			info, err := e.Info()
			if err != nil || !info.Mode().IsRegular() || !confName.MatchString(e.Name()) {
				return nil, errors.New("spark.config_dir must contain only regular, safely named files")
			}
			total += info.Size()
			if total > 64*1024*1024 || len(in.Files) >= 256 {
				return nil, errors.New("spark config exceeds 64 MiB or 256 files")
			}
			in.Files = append(in.Files, filepath.Join(in.ConfigDir, e.Name()))
		}
		if len(in.Files) == 0 {
			return nil, errors.New("spark.config_dir must not be empty")
		}
	}

	if !online {
		return in, nil
	}
	// Require key match before allocating anything. OpenSSH is noninteractive.
	info, err := os.Stat(in.KeyFile)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 1024*1024 {
		return nil, errors.New("spark SSH private key must be a regular private file (chmod 600)")
	}
	raw, err := os.ReadFile(in.KeyFile)
	if err != nil {
		return nil, errors.New("cannot read spark SSH private key")
	}
	signer, err := ssh.ParsePrivateKey(raw)
	if err != nil {
		return nil, errors.New("spark requires an unencrypted SSH private key for noninteractive operation")
	}
	for _, m := range []Material{mm, wm} {
		pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(m.SSHPublicKey))
		if err != nil || string(pub.Marshal()) != string(signer.PublicKey().Marshal()) {
			return nil, errors.New("spark SSH private key does not match both VM public keys")
		}
	}
	if !needURLs {
		return in, nil
	}
	if s.JavaSHA == strings.Repeat("0", 64) || s.SparkSHA == strings.Repeat("0", 64) {
		return nil, errors.New("replace example SHA256 values before install")
	}
	for _, entry := range []struct {
		name   string
		target *string
	}{{s.JavaURLenv, &in.JavaURL}, {s.SparkURLenv, &in.SparkURL}} {
		value := os.Getenv(entry.name)
		u, err := url.Parse(value)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || strings.ContainsAny(value, "\r\n\x00\"\\") {
			return nil, fmt.Errorf("spark URL environment variable %s must contain a valid HTTPS Blob URL", entry.name)
		}
		*entry.target = value
	}
	return in, nil
}
