package provider

import "context"

type directorySnapshotKey struct{}

func WithDirectorySnapshot(ctx context.Context) context.Context {
	return context.WithValue(ctx, directorySnapshotKey{}, true)
}

func DirectorySnapshotEnabled(ctx context.Context) bool {
	enabled, _ := ctx.Value(directorySnapshotKey{}).(bool)
	return enabled
}
