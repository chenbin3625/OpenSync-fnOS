package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

var ErrRemoteChanged = errors.New("remote entry changed since it was observed")

type freshMetadataKey struct{}

// WithFreshMetadata requests uncached path resolution for a mutation precondition.
func WithFreshMetadata(ctx context.Context) context.Context {
	return context.WithValue(ctx, freshMetadataKey{}, true)
}

// WithoutFreshMetadata clears the FreshMetadataRequired flag while preserving
// cancellation and deadlines on ctx.
func WithoutFreshMetadata(ctx context.Context) context.Context {
	return context.WithValue(ctx, freshMetadataKey{}, false)
}

func FreshMetadataRequired(ctx context.Context) bool {
	fresh, _ := ctx.Value(freshMetadataKey{}).(bool)
	return fresh
}

// MatchesRemoteVersion checks the evidence captured by the caller's listing or Stat.
func MatchesRemoteVersion(expected, current RemoteEntry) bool {
	if current.IsDir != expected.IsDir ||
		(expected.RemoteID != "" && current.RemoteID != expected.RemoteID) ||
		(expected.ParentID != "" && current.ParentID != "" && current.ParentID != expected.ParentID) {
		return false
	}
	if expected.IsDir {
		return true
	}
	if current.Size != expected.Size {
		return false
	}
	if expected.ETag != "" {
		return expected.ETag == current.ETag
	}
	return (expected.ModTime.IsZero() || current.ModTime.Equal(expected.ModTime)) &&
		(expected.Hash == "" || (strings.EqualFold(string(expected.HashAlgo), string(current.HashAlgo)) &&
			strings.EqualFold(expected.Hash, current.Hash)))
}

// CheckRemoteVersion proves the named entry still matches a snapshot. A nil
// expected entry means that the path was absent.
func CheckRemoteVersion(ctx context.Context, backend Backend, rel string, expected *RemoteEntry) error {
	current, err := backend.Stat(WithFreshMetadata(ctx), rel)
	if expected == nil && errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if err != nil || expected == nil || !MatchesRemoteVersion(*expected, current) {
		return fmt.Errorf("%w: %q", ErrRemoteChanged, rel)
	}
	return nil
}

type versionedDeleter interface {
	DeleteIfUnchanged(ctx context.Context, rel string, expected RemoteEntry) error
}

// DeleteIfUnchanged verifies an observed entry and only removes empty directories.
func DeleteIfUnchanged(ctx context.Context, backend Backend, rel string, expected RemoteEntry) error {
	ctx = WithFreshMetadata(ctx)
	if b, ok := backend.(versionedDeleter); ok {
		return b.DeleteIfUnchanged(ctx, rel, expected)
	}
	current, err := backend.Stat(ctx, rel)
	if err != nil {
		return err
	}
	if !MatchesRemoteVersion(expected, current) {
		return fmt.Errorf("%w: %q", ErrRemoteChanged, rel)
	}
	if expected.IsDir {
		children, err := backend.List(ctx, rel)
		if err != nil {
			return err
		}
		if len(children) != 0 {
			return fmt.Errorf("%w: directory %q is no longer empty", ErrRemoteChanged, rel)
		}
	}
	return backend.Delete(ctx, rel)
}
