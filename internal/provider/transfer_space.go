package provider

import (
	"context"
	"io"
)

// FreeSpaceProvider reports available bytes in the backend's storage quota.
type FreeSpaceProvider interface {
	FreeSpace(context.Context) (int64, error)
}

func (b *rootScopedBackend) FreeSpace(ctx context.Context) (int64, error) {
	if quota, ok := b.inner.(FreeSpaceProvider); ok {
		return quota.FreeSpace(ctx)
	}
	return 0, ErrUnsupported
}

func (b *RcloneBackend) FreeSpace(ctx context.Context) (int64, error) {
	for rfs := b.rfs; rfs != nil; {
		features := rfs.Features()
		if features == nil {
			break
		}
		if features.About != nil {
			usage, err := features.About(b.withConfig(ctx))
			if err != nil {
				return 0, err
			}
			if usage != nil && usage.Free != nil && *usage.Free >= 0 {
				return *usage.Free, nil
			}
			break
		}
		if features.UnWrap == nil {
			break
		}
		rfs = features.UnWrap()
	}
	return 0, ErrUnsupported
}

// UploadStoredSize returns the expected stored size when the transform has a
// deterministic size. Compressed uploads depend on the source content.
func (b *RcloneBackend) UploadStoredSize(size int64) int64 {
	if b.compressionEnabled {
		return -1
	}
	if b.cryptCipher != nil {
		return b.cryptCipher.EncryptedSize(size)
	}
	if b.cryptEnabled {
		return -1
	}
	return size
}

type cryptSpoolWriterKey struct{}

type CryptSpoolWriter func(dir string, dst io.Writer, size int64) (io.Writer, func(), error)

func WithCryptSpoolWriter(ctx context.Context, writer CryptSpoolWriter) context.Context {
	return context.WithValue(ctx, cryptSpoolWriterKey{}, writer)
}
