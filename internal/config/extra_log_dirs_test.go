package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestExtraLogDirsDefaultsToEmpty(t *testing.T) {
	cfg, err := ParseConfigBytes([]byte("config-version: 8\nobservability:\n  logs:\n    logging-to-file: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ExtraLogDirs) != 0 {
		t.Fatalf("ExtraLogDirs = %#v, want empty", cfg.ExtraLogDirs)
	}
}

func TestExtraLogDirsParsesV8AndLegacyPaths(t *testing.T) {
	want := []string{"/srv/green/logs", "/srv/blue/logs"}
	v8 := "config-version: 8\nobservability:\n  logs:\n    extra-log-dirs:\n      - /srv/green/logs\n      - /srv/blue/logs\n"
	if err := ValidateV8Config([]byte(v8)); err != nil {
		t.Fatalf("ValidateV8Config() error = %v", err)
	}
	for name, data := range map[string]string{
		"v8":     v8,
		"legacy": "extra-log-dirs: [/srv/green/logs, /srv/blue/logs]\n",
	} {
		cfg, err := ParseConfigBytes([]byte(data))
		if err != nil {
			t.Fatalf("%s: ParseConfigBytes() error = %v", name, err)
		}
		if !reflect.DeepEqual(cfg.ExtraLogDirs, want) {
			t.Fatalf("%s: ExtraLogDirs = %#v, want %#v", name, cfg.ExtraLogDirs, want)
		}
	}
}

func TestExtraLogDirsRoundTripsThroughSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	original := "config-version: 8\nobservability:\n  logs:\n    logging-to-file: true\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = SaveConfigPreserveComments(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "extra-log-dirs") {
		t.Fatalf("saving the default wrote extra-log-dirs:\n%s", data)
	}

	cfg.ExtraLogDirs = []string{"/srv/green/logs"}
	if err = SaveConfigPreserveComments(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var tree struct {
		Observability struct {
			Logs map[string]any `yaml:"logs"`
		} `yaml:"observability"`
		Legacy any `yaml:"extra-log-dirs"`
	}
	if err = yaml.Unmarshal(data, &tree); err != nil {
		t.Fatal(err)
	}
	if tree.Legacy != nil || !reflect.DeepEqual(tree.Observability.Logs["extra-log-dirs"], []any{"/srv/green/logs"}) {
		t.Fatalf("extra-log-dirs not saved at observability.logs.extra-log-dirs:\n%s", data)
	}
	reloaded, err := ParseConfigBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reloaded.ExtraLogDirs, cfg.ExtraLogDirs) {
		t.Fatalf("reloaded ExtraLogDirs = %#v, want %#v", reloaded.ExtraLogDirs, cfg.ExtraLogDirs)
	}
	if clone := cfg.CloneForRuntime(); !reflect.DeepEqual(clone.ExtraLogDirs, cfg.ExtraLogDirs) {
		t.Fatalf("clone ExtraLogDirs = %#v, want %#v", clone.ExtraLogDirs, cfg.ExtraLogDirs)
	}
}
