package main

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/CodeByVoid/guildhall/backend/internal/config"
)

// newLogger returns a JSON slog logger writing to cfg.Log.File, and to stderr too when cfg.Log.Stderr
// is set (development). Log rotation is left to the host (newsyslog), see ADR 0023.
func newLogger(cfg config.Config, stderr io.Writer) (*slog.Logger, func(), error) {
	if err := os.MkdirAll(filepath.Dir(cfg.Log.File), 0o750); err != nil {
		return nil, nil, fmt.Errorf("create log directory: %w", err)
	}
	f, err := os.OpenFile(cfg.Log.File, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o640)
	if err != nil {
		return nil, nil, fmt.Errorf("open log file: %w", err)
	}
	var w io.Writer = f
	if cfg.Log.Stderr {
		w = io.MultiWriter(f, stderr)
	}
	logger := slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: cfg.SlogLevel()}))
	closeFn := func() {
		if err := f.Close(); err != nil {
			_, _ = fmt.Fprintf(stderr, "guildd: close log file: %v\n", err)
		}
	}
	return logger, closeFn, nil
}
