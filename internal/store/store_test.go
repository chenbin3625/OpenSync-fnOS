package store

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/fn-cloudsync/fn-cloudsync/internal/config"
)

func TestStoreWALMigrationsAndCRUD(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	cipher, err := config.LoadOrCreateCipher(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	st, err := Open(ctx, filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	stats, err := st.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.JournalMode != "wal" {
		t.Fatalf("expected wal journal_mode, got %q", stats.JournalMode)
	}
	if stats.SchemaVersion != 3 {
		t.Fatalf("expected schema_version 3, got %d", stats.SchemaVersion)
	}

	// Settings roundtrip
	settings := config.DefaultAppSettings()
	settings.ProxyURL = "http://127.0.0.1:7890"
	settings.BandwidthUpKBps = 2048
	if err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	gotSettings, err := st.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if gotSettings.ProxyURL != settings.ProxyURL || gotSettings.BandwidthUpKBps != 2048 {
		t.Fatalf("unexpected settings: %+v", gotSettings)
	}

	// Create encrypted remote
	rem := Remote{
		ID:     "rem-1",
		Name:   "Test Quark",
		Driver: "quark",
		Config: map[string]string{
			"cookie": "__puus=secret-cookie-value",
			"root":   "0",
		},
		RateLimitQPS: 2.0,
	}
	if err := st.CreateRemote(ctx, cipher, rem); err != nil {
		t.Fatalf("CreateRemote: %v", err)
	}

	remotes, err := st.ListRemotes(ctx, cipher)
	if err != nil || len(remotes) != 1 {
		t.Fatalf("ListRemotes: %v (len=%d)", err, len(remotes))
	}
	if remotes[0].Config["cookie"] != "__puus=secret-cookie-value" {
		t.Fatalf("decrypted cookie mismatch: %q", remotes[0].Config["cookie"])
	}
	masked := MaskRemoteSecrets(remotes[0])
	if masked.Config["cookie"] != "********" || masked.Config["root"] != "0" {
		t.Fatalf("unexpected masked config: %+v", masked.Config)
	}

	// Verify 123Pan secret fields are redacted while non-secret metadata stays intact.
	panMasked := MaskRemoteSecrets(Remote{
		ID:     "rem-pan123",
		Name:   "123Pan Test",
		Driver: "pan123",
		Config: map[string]string{
			"protocol":        "open_api",
			"client_id":       "cid-123",
			"client_secret":   "sec-top",
			"access_token":    "tok-secret",
			"web_user":        "user@example.com",
			"web_password":    "web-pass-secret",
			"direct_link_key": "dl-private-key",
			"root_folder_id":  "0",
		},
	})
	for _, secretKey := range []string{"client_secret", "access_token", "web_password", "direct_link_key"} {
		if panMasked.Config[secretKey] != "********" {
			t.Fatalf("expected %q to be masked, got %q", secretKey, panMasked.Config[secretKey])
		}
	}
	for k, want := range map[string]string{
		"protocol":       "open_api",
		"client_id":      "cid-123",
		"web_user":       "user@example.com",
		"root_folder_id": "0",
	} {
		if panMasked.Config[k] != want {
			t.Fatalf("expected non-secret %q=%q, got %q", k, want, panMasked.Config[k])
		}
	}

	// Verify S3 and SFTP secret fields are redacted while non-secret metadata stays intact.
	s3SftpMasked := MaskRemoteSecrets(Remote{
		ID:     "rem-s3-sftp",
		Name:   "S3 & SFTP Secrets Test",
		Driver: "sftp",
		Config: map[string]string{
			"access_key_id":     "AKIAEXAMPLE123",
			"secret_access_key": "s3-super-secret-key",
			"session_token":     "s3-temp-session-token",
			"host":              "192.168.1.50",
			"port":              "22",
			"user":              "backup",
			"host_keys":         "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest",
			"key_pem":           "-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----",
			"key_file_pass":     "ssh-key-passphrase",
		},
	})
	for _, secretKey := range []string{"secret_access_key", "session_token", "key_pem", "key_file_pass"} {
		if s3SftpMasked.Config[secretKey] != "********" {
			t.Fatalf("expected %q to be masked, got %q", secretKey, s3SftpMasked.Config[secretKey])
		}
	}
	for k, want := range map[string]string{
		"access_key_id": "AKIAEXAMPLE123",
		"host":          "192.168.1.50",
		"port":          "22",
		"user":          "backup",
		"host_keys":     "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest",
	} {
		if s3SftpMasked.Config[k] != want {
			t.Fatalf("expected non-secret %q=%q, got %q", k, want, s3SftpMasked.Config[k])
		}
	}

	// Create task referencing remote -> deleting remote must fail with ErrConflict
	task := SyncTask{
		ID:          "task-1",
		Name:        "Photos Backup",
		RemoteID:    rem.ID,
		LocalPath:   "/vol1/1000/Photos",
		RemotePath:  "/Photos",
		Mode:        "upload_only",
		IgnoreRules: []string{".DS_Store", "@eaDir"},
		Enabled:     true,
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := st.DeleteRemote(ctx, rem.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict when deleting in-use remote, got %v", err)
	}

	// Concurrent reads while writing must not hit SQLITE_BUSY
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := st.ListTasks(ctx); err != nil {
					t.Errorf("concurrent ListTasks error: %v", err)
				}
			}
		}()
	}
	for i := 0; i < 10; i++ {
		if err := st.SaveSettings(ctx, settings); err != nil {
			t.Fatalf("concurrent SaveSettings error: %v", err)
		}
	}
	wg.Wait()

	if err := st.DeleteTask(ctx, task.ID); err != nil {
		t.Fatalf("DeleteTask: %v", err)
	}
	if err := st.DeleteRemote(ctx, rem.ID); err != nil {
		t.Fatalf("DeleteRemote after task delete: %v", err)
	}
}
