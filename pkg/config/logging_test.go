package config

import "testing"

func TestLoggingOptions(t *testing.T) {
	if got := (Logging{}).Defaults(); got.Level != "info" || got.Format != "text" {
		t.Fatal(got)
	}
	for _, level := range []string{"", "debug", "info", "warn", "error"} {
		for _, format := range []string{"", "json", "text"} {
			if err := (Logging{Level: level, Format: format}).Validate(); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, options := range []Logging{{Level: "INFO"}, {Level: "trace"}, {Format: "yaml"}, {Format: "JSON"}} {
		if options.Validate() == nil {
			t.Fatal("accepted", options)
		}
	}
}
