package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/service"
)

// These tests are intentionally opt-in: they exercise the real rclone backends
// against Box, Azure Blob and Seafile. They are skipped when no E2E
// configuration is present, so they do not affect normal unit-test runs.

func e2eConfigFromEnv(t *testing.T, key string) map[string]string {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		t.Skipf("%s is not set", key)
	}
	var cfg map[string]string
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("parse %s: %v", key, err)
	}
	return cfg
}

func runStorageE2E(t *testing.T, driver DriverType, cfg map[string]string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	factory := NewFactory(NewSQLiteConfigStorage(), nil, nil)
	backend, err := factory.Open(ctx, RemoteSpec{
		ID:     "e2e-" + string(driver),
		Driver: driver,
		Config: cfg,
	})
	if err != nil {
		t.Fatalf("open %s: %v", driver, err)
	}
	defer backend.Close()

	root := fmt.Sprintf("opensync-e2e-%d", time.Now().UnixNano())
	if _, err := backend.Mkdir(ctx, root); err != nil {
		t.Fatalf("mkdir %s: %v", root, err)
	}
	defer func() { _ = backend.Delete(context.Background(), root) }()
	now := time.Now().UTC().Truncate(time.Second)
	payload := "hello opensync e2e"
	filePath := root + "/hello.txt"
	putEntry, err := backend.Put(ctx, filePath, strings.NewReader(payload), int64(len(payload)), now)
	if err != nil {
		t.Fatalf("put %s: %v", filePath, err)
	}
	wantHash := HashNone
	switch driver {
	case DriverBox:
		wantHash = HashSHA1
	case DriverAzureBlob:
		wantHash = HashMD5
	}
	if putEntry.HashAlgo != wantHash {
		t.Fatalf("%s put hash = %q, want %q (entry=%+v)", driver, putEntry.HashAlgo, wantHash, putEntry)
	}
	entries, err := backend.List(ctx, root)
	if err != nil {
		t.Fatalf("list %s: %v", root, err)
	}
	found := false
	for _, entry := range entries {
		if entry.Name == "hello.txt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("hello.txt not found in %+v", entries)
	}
	reader, err := backend.Open(ctx, filePath, 6)
	if err != nil {
		t.Fatalf("open %s at offset: %v", filePath, err)
	}
	partial, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil || string(partial) != "opensync e2e" {
		t.Fatalf("range read = %q, err=%v", partial, err)
	}
	movedPath := root + "/moved.txt"
	if err := backend.Move(ctx, filePath, movedPath); err != nil {
		t.Fatalf("move %s -> %s: %v", filePath, movedPath, err)
	}
	if _, err := backend.Stat(ctx, movedPath); err != nil {
		t.Fatalf("stat moved file: %v", err)
	}
	if _, err := backend.Stat(ctx, filePath); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old path still exists: %v", err)
	}
	if err := backend.Delete(ctx, movedPath); err != nil {
		t.Fatalf("delete moved file: %v", err)
	}
	if err := backend.Delete(ctx, root); err != nil {
		t.Fatalf("delete e2e root: %v", err)
	}
}

func TestE2EBox(t *testing.T) {
	runStorageE2E(t, DriverBox, e2eConfigFromEnv(t, "OPENSYNC_E2E_BOX_CONFIG"))
}

func TestE2EAzureBlobAzurite(t *testing.T) {
	connectionString := strings.TrimSpace(os.Getenv("OPENSYNC_E2E_AZURE_CONNECTION_STRING"))
	if connectionString == "" {
		t.Skip("OPENSYNC_E2E_AZURE_CONNECTION_STRING is not set")
	}
	containerName := strings.TrimSpace(os.Getenv("OPENSYNC_E2E_AZURE_CONTAINER"))
	if containerName == "" {
		containerName = "opensync-e2e"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	svc, err := service.NewClientFromConnectionString(connectionString, nil)
	if err != nil {
		t.Fatalf("azure service client: %v", err)
	}
	container := svc.NewContainerClient(containerName)
	if _, err := container.Create(ctx, nil); err != nil {
		var responseErr *azcore.ResponseError
		if !errors.As(err, &responseErr) || responseErr.StatusCode != 409 {
			t.Fatalf("create azure container: %v", err)
		}
	}
	runStorageE2E(t, DriverAzureBlob, map[string]string{
		"auth_mode":         "connection_string",
		"connection_string": connectionString,
		"container":         containerName,
		"directory_markers": "true",
	})
}

func TestE2ESeafile(t *testing.T) {
	runStorageE2E(t, DriverSeafile, e2eConfigFromEnv(t, "OPENSYNC_E2E_SEAFILE_CONFIG"))
}
