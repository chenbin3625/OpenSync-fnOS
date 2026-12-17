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
	if os.Geteuid() == 0 {
		t.Skip("the fnOS launcher requires an unprivileged user")
	}
	dir, err := os.MkdirTemp("", "fncs-launch-")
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
	for _, warning := range []string{"Couldn't find configuration directory", "Defaulting to storing config", "Use --config flag"} {
		if strings.Contains(string(logs), warning) {
			t.Fatalf("rclone configuration warning during startup: %s", logs)
		}
	}
}
