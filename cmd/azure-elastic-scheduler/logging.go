package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
)

func newLogger(w io.Writer, options config.Logging) *slog.Logger {
	options = options.Defaults()
	level := slog.LevelInfo
	switch options.Level {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	h := &slog.HandlerOptions{Level: level}
	if options.Format == "json" {
		return slog.New(slog.NewJSONHandler(w, h))
	}
	return slog.New(slog.NewTextHandler(w, h))
}

// Only valid, explicitly selected logging settings affect early diagnostics.
// Never echo unknown flag names/values (which can contain pasted secrets).
func bootstrapLogging(args []string) config.Logging {
	options := config.Logging{}
	for i := 0; i < len(args); i++ {
		key, value, hasValue := strings.Cut(strings.TrimPrefix(args[i], "-"), "=")
		key = strings.TrimPrefix(key, "-")
		if key != "log-level" && key != "log-format" {
			continue
		}
		if !hasValue && i+1 < len(args) {
			i++
			value = args[i]
		}
		candidate := options
		if key == "log-level" {
			candidate.Level = value
		} else {
			candidate.Format = value
		}
		if candidate.Validate() == nil && value != "" {
			options = candidate
		}
	}
	return options
}

// CLI errors are from validation or sanitized provider diagnostics. Local paths
// and selected credential details are deliberately not printed. Never pass an
// arbitrary SDK error to slog: even its URL can hold sensitive parameters.
func diagnosticError(err error, stage string) string {
	if errors.Is(err, context.Canceled) {
		return "command canceled; verify Azure outcome before retrying any mutation"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "deadline exceeded; verify Azure outcome before retrying any mutation"
	}
	if stage == "authentication" {
		return "selected authentication is unavailable; verify configured identity and secret environment variable"
	}
	if stage == "state" || stage == "recovery" {
		return "local lock or recovery state unavailable; inspect the configured state directory; never bypass unresolved operations"
	}
	if stage == "output" {
		return "writing command result or requested plan failed"
	}
	var pathError *os.PathError
	if errors.As(err, &pathError) {
		return "local file access failed; check configured paths and permissions (paths suppressed)"
	}
	message := err.Error()
	if len(message) > 1024 || strings.Contains(message, "://") || strings.ContainsAny(message, "\r\n") {
		return "command failed; unsafe diagnostic details suppressed"
	}
	return message
}
