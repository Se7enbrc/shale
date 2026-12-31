//go:build !windows

package detect

import (
	"context"
	"log/slog"
)

type noopDetector struct{}

// New returns a no-op detector on non-Windows platforms (used for local dev/testing).
func New(_ Options, _ *slog.Logger) Detector {
	return noopDetector{}
}

func (noopDetector) Check(context.Context) (Result, error) {
	return Result{}, nil
}
