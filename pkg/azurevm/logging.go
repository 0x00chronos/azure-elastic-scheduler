package azurevm

import (
	"context"
	"io"
	"log/slog"
	"time"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
)

// ServiceOption configures optional provider behavior without changing Provider.
type ServiceOption func(*Service)

// WithLogger injects a caller-owned structured logger. No global logger or Azure
// SDK HTTP logging is enabled. A nil logger preserves the default discard logger.
// The caller chooses the handler, level, and output (the CLI uses stderr).
func WithLogger(logger *slog.Logger) ServiceOption {
	return func(s *Service) {
		if logger != nil {
			s.logger = logger
		}
	}
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// progress accepts only explicit, validated resource metadata and scalar counts.
// Never pass credentials, config/material objects, SDK responses, error strings,
// request URLs, tag maps, SSH keys, or initialization content as attributes.
func (s *Service) progress(ctx context.Context, level slog.Level, command string, c config.Config, resource, stage string, fields ...slog.Attr) {
	if s.logger == nil || !s.logger.Enabled(ctx, level) {
		return
	}
	attrs := []slog.Attr{slog.String("command", command), slog.String("stage", stage)}
	if c.Pool != nil {
		attrs = append(attrs, slog.String("pool", c.PoolName()))
	}
	if resource != "" {
		attrs = append(attrs, slog.String("resource", resource))
	}
	attrs = append(attrs, fields...)
	s.logger.LogAttrs(ctx, level, "Azure lifecycle progress", attrs...)
}

func (s *Service) operation(ctx context.Context, command string, c config.Config, resource string) func(bool) {
	started := time.Now()
	s.progress(ctx, slog.LevelInfo, command, c, resource, "started")
	return func(success bool) {
		level, stage := slog.LevelInfo, "completed"
		if !success {
			level, stage = slog.LevelWarn, "stopped"
		}
		s.progress(ctx, level, command, c, resource, stage, slog.Int64("duration_ms", time.Since(started).Milliseconds()))
	}
}
