package provider

import "context"

// ScanProgress reports live progress from remote delta or directory scans.
type ScanProgress struct {
	Stage  string // "delta_init" | "delta_sync" | "remote_bfs"
	Pages  int
	Dirs   int
	Items  int
	Detail string
}

type scanProgressKey struct{}

// WithScanProgress attaches a progress callback to ctx for remote scan reporting.
func WithScanProgress(ctx context.Context, fn func(ScanProgress)) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, scanProgressKey{}, fn)
}

// ReportScanProgress invokes the progress callback attached to ctx, if any.
func ReportScanProgress(ctx context.Context, p ScanProgress) {
	if ctx == nil {
		return
	}
	if fn, ok := ctx.Value(scanProgressKey{}).(func(ScanProgress)); ok && fn != nil {
		fn(p)
	}
}
