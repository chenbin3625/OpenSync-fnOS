package main

import (
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestFPKLaunchHelper(t *testing.T) {
	if os.Getenv("OPENSYNC_LAUNCH_TEST") != "1" {
		return
	}
	var socket string
	for _, arg := range os.Args {
		if strings.HasPrefix(arg, "--socket=") {
			socket = strings.TrimPrefix(arg, "--socket=")
		}
	}
	contents, err := json.Marshal(map[string]string{"config": os.Getenv("RCLONE_CONFIG"), "home": os.Getenv("HOME")})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("OPENSYNC_LAUNCH_ENV"), contents, 0o600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	_, _ = listener.Accept()
}

func TestFPKLaunchSetsInMemoryRcloneConfig(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "opensync-launch-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Mkdir(filepath.Join(dir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// exec -a keeps argv[0] as the installed path, as a real launch would, so the
	// start script's PID ownership check recognises the helper process.
	launcher := "#!/bin/bash\nexec -a \"$0\" " + strconv.Quote(testBinary) + " -test.run=^TestFPKLaunchHelper$ -- \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "bin", "opensync"), []byte(launcher), 0o700); err != nil {
		t.Fatal(err)
	}
	envFile := filepath.Join(dir, "env.json")
	command := exec.CommandContext(t.Context(), "bash", "../../fpk/cmd/main", "start")
	command.Env = append(os.Environ(), "TRIM_APPDEST="+dir, "TRIM_PKGVAR="+dir, "TRIM_PKGETC="+dir,
		"OPENSYNC_LAUNCH_TEST=1", "OPENSYNC_LAUNCH_ENV="+envFile, "HOME=/fncs-test-home", "RCLONE_CONFIG=/fncs-unwanted.conf")
	t.Cleanup(func() {
		pidData, _ := os.ReadFile(filepath.Join(dir, "app.pid"))
		if pid, err := strconv.Atoi(strings.TrimSpace(string(pidData))); err == nil {
			if process, err := os.FindProcess(pid); err == nil {
				_ = process.Kill()
			}
		}
	})
	if output, err := command.CombinedOutput(); err != nil {
		logs, _ := os.ReadFile(filepath.Join(dir, "logs", "app.log"))
		t.Fatalf("start = %v: %s\n%s", err, output, logs)
	}
	contents, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	var environment map[string]string
	if err := json.Unmarshal(contents, &environment); err != nil {
		t.Fatal(err)
	}
	if environment["config"] != "/dev/null" || environment["home"] != "/fncs-test-home" {
		t.Fatalf("launched environment = %+v", environment)
	}
	logs, err := os.ReadFile(filepath.Join(dir, "logs", "app.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, warning := range []string{
		"Couldn't find configuration directory",
		"Defaulting to storing config",
		"Use --config flag",
		"internal error: no overview data found",
		"ERROR :",
	} {
		if strings.Contains(string(logs), warning) {
			t.Fatalf("rclone configuration warning during startup: %s", logs)
		}
	}
}

func TestFPKStartRotatesOversizedLog(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "opensync-rotate-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o750); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "logs", "app.log")
	oversized := make([]byte, 10*1024*1024+1)
	if err := os.WriteFile(logPath, oversized, 0o600); err != nil {
		t.Fatal(err)
	}
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	launcher := "#!/bin/bash\nexec -a \"$0\" " + strconv.Quote(testBinary) + " -test.run=^TestFPKLaunchHelper$ -- \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "bin", "opensync"), []byte(launcher), 0o700); err != nil {
		t.Fatal(err)
	}
	envFile := filepath.Join(dir, "env.json")
	cmd := exec.CommandContext(t.Context(), "bash", "../../fpk/cmd/main", "start")
	cmd.Env = append(os.Environ(), "TRIM_APPDEST="+dir, "TRIM_PKGVAR="+dir, "TRIM_PKGETC="+dir,
		"OPENSYNC_LAUNCH_TEST=1", "OPENSYNC_LAUNCH_ENV="+envFile)
	t.Cleanup(func() {
		pidData, _ := os.ReadFile(filepath.Join(dir, "app.pid"))
		if pid, err := strconv.Atoi(strings.TrimSpace(string(pidData))); err == nil {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
			}
		}
	})
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("start = %v: %s", err, out)
	}
	rotInfo, err := os.Stat(logPath + ".1")
	if err != nil {
		t.Fatalf("expected rotated log app.log.1: %v", err)
	}
	if rotInfo.Size() != int64(len(oversized)) {
		t.Fatalf("rotated log size = %d, want %d", rotInfo.Size(), len(oversized))
	}
	curInfo, err := os.Stat(logPath)
	if err != nil {
		t.Fatalf("stat new app.log: %v", err)
	}
	if curInfo.Size() >= int64(len(oversized)) {
		t.Fatalf("new app.log was not rotated (size=%d)", curInfo.Size())
	}
}

func TestFPKStartTimeoutKillsChildAndShowsOnlyNewLogs(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp("/tmp", "opensync-timeout-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o750); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "logs", "app.log")
	if err := os.WriteFile(logPath, []byte("OLD_SENTINEL_LINE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	childPIDFile := filepath.Join(dir, "child.pid")
	launcher := "#!/bin/bash\necho $$ > " + strconv.Quote(childPIDFile) + "\necho NEW_STARTUP_LINE\nexec sleep 30\n"
	if err := os.WriteFile(filepath.Join(dir, "bin", "opensync"), []byte(launcher), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pidData, _ := os.ReadFile(childPIDFile)
		if pid, err := strconv.Atoi(strings.TrimSpace(string(pidData))); err == nil {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
			}
		}
	})
	cmd := exec.CommandContext(t.Context(), "bash", "../../fpk/cmd/main", "start")
	cmd.Env = append(os.Environ(), "TRIM_APPDEST="+dir, "TRIM_PKGVAR="+dir, "TRIM_PKGETC="+dir, "OPENSYNC_START_TIMEOUT_SEC=2")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected startup timeout failure, got success: %s", out)
	}
	msg := string(out)
	if !strings.Contains(msg, "启动超时（2s") {
		t.Fatalf("expected timeout diagnostic in error output: %s", msg)
	}
	if !strings.Contains(msg, "NEW_STARTUP_LINE") {
		t.Fatalf("expected new startup log line in error output: %s", msg)
	}
	if strings.Contains(msg, "OLD_SENTINEL_LINE") {
		t.Fatalf("error output leaked pre-launch log line: %s", msg)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "app.pid")); !os.IsNotExist(statErr) {
		t.Fatalf("expected app.pid to be removed after timeout, err=%v", statErr)
	}
	pidData, err := os.ReadFile(childPIDFile)
	if err != nil {
		t.Fatalf("read child.pid: %v", err)
	}
	childPID := strings.TrimSpace(string(pidData))
	if _, statErr := os.Stat(filepath.Join("/proc", childPID)); !os.IsNotExist(statErr) {
		t.Fatalf("child process %s still alive after startup timeout", childPID)
	}
}

func TestFPKStopAndUninstallInitPreserveSocketWithoutOwnedPID(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "opensync-stop-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "app.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := os.WriteFile(filepath.Join(dir, "app.pid"), []byte("999999\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Intentionally omit TRIM_PKGETC to verify stop/uninstall_init no longer require it.
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"TRIM_APPDEST=" + dir,
		"TRIM_PKGVAR=" + dir,
	}
	for _, script := range [][]string{{"../../fpk/cmd/main", "stop"}, {"../../fpk/cmd/uninstall_init"}, {"../../fpk/cmd/upgrade_init"}} {
		cmd := exec.CommandContext(t.Context(), "bash", script...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v failed: %v: %s", script, err, out)
		}
		if _, err := os.Stat(sock); err != nil {
			t.Fatalf("%v unlinked live socket: %v", script, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "app.pid")); !os.IsNotExist(err) {
			t.Fatalf("%v did not remove stale app.pid", script)
		}
		_ = os.WriteFile(filepath.Join(dir, "app.pid"), []byte("999999\n"), 0o600)
	}
}

func TestFPKCallbacksGuardAppDestChmod(t *testing.T) {
	for _, script := range []string{"../../fpk/cmd/install_callback", "../../fpk/cmd/upgrade_callback"} {
		t.Run(filepath.Base(script), func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
				t.Fatal(err)
			}
			binPath := filepath.Join(dir, "bin", "opensync")
			if err := os.WriteFile(binPath, []byte("#!/bin/sh\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "bash", script)
			cmd.Env = append(os.Environ(), "TRIM_APPDEST="+dir, "TRIM_PKGVAR="+dir, "TRIM_PKGETC="+dir)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s failed: %v: %s", script, err, out)
			}
			info, err := os.Stat(dir)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o755 {
				t.Fatalf("%s changed TRIM_APPDEST mode to %#o, want 0755", script, info.Mode().Perm())
			}
			logInfo, err := os.Stat(filepath.Join(dir, "logs"))
			if err != nil {
				t.Fatal(err)
			}
			if logInfo.Mode().Perm() != 0o750 {
				t.Fatalf("%s logs mode = %#o, want 0750", script, logInfo.Mode().Perm())
			}
			binInfo, err := os.Stat(binPath)
			if err != nil {
				t.Fatal(err)
			}
			if binInfo.Mode().Perm() != 0o755 {
				t.Fatalf("%s bin mode = %#o, want 0755", script, binInfo.Mode().Perm())
			}
		})
	}
}
