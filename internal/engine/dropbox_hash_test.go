package engine

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/rclone/rclone/backend/dropbox/dbhash"
)

func TestDropboxContentHashStreaming(t *testing.T) {
	data := bytes.Repeat([]byte("opensync-dropbox-hash-"), 500_000)
	data = append(data, []byte("tail")...)
	want := dbhash.Sum(data)

	hasher := newContentHasher(provider.HashDropbox)
	if hasher == nil {
		t.Fatal("expected a Dropbox hash implementation")
	}
	for offset := 0; offset < len(data); {
		size := 511_111
		if remaining := len(data) - offset; remaining < size {
			size = remaining
		}
		if _, err := hasher.Write(data[offset : offset+size]); err != nil {
			t.Fatalf("write: %v", err)
		}
		offset += size
	}
	got := hasher.Sum(nil)
	if !bytes.Equal(got, want[:32]) {
		t.Fatalf("Dropbox hash mismatch: got %s want %s", hex.EncodeToString(got), hex.EncodeToString(want[:32]))
	}
}
