package dockerVolumeRbd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestShellTimeoutKillsProcessGroup(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "late")
	_, err := shWithTimeout(100*time.Millisecond, "sh", "-c", `sleep 0.4; echo late > "$1"`, "sh", marker)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout error = %v", err)
	}
	time.Sleep(500 * time.Millisecond)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("timed-out command left a process running: %v", err)
	}
}

func TestShellReportsStderr(t *testing.T) {
	_, err := shWithTimeout(time.Second, "sh", "-c", "echo diagnostic >&2; exit 1")
	if err == nil || !strings.Contains(err.Error(), "diagnostic") {
		t.Fatalf("missing stderr in error: %v", err)
	}
}

func TestMapImageUsesExclusiveAndNamespace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rbd")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$ARGS_FILE\"\nprintf '/dev/rbd7\\n'\n"
	if err := os.WriteFile(path, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}

	argsFile := filepath.Join(dir, "args")
	t.Setenv("PATH", dir)
	t.Setenv("ARGS_FILE", argsFile)
	d := &rbdDriver{conf: map[string]string{"pool": "pool", "namespace": "ns", "cluster": "ceph", "keyring_user": "client.test"}}
	device, err := d.mapImage("image")
	if err != nil || device != "/dev/rbd7" {
		t.Fatalf("map = %q, %v", device, err)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args), "\nmap\n--exclusive\npool/ns/image\n") {
		t.Fatalf("unexpected map arguments: %s", args)
	}
}

func TestFormatDeviceSplitsOptions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mkfs")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$ARGS_FILE\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(dir, "args")
	t.Setenv("ARGS_FILE", argsFile)
	if err := formatDevice(path, "-O mmp", "/dev/rbd7"); err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(args) != "-O\nmmp\n/dev/rbd7\n" {
		t.Fatalf("unexpected mkfs arguments: %q", args)
	}
}

func TestMountFailureReportsCleanupFailure(t *testing.T) {
	dir := t.TempDir()
	rbd := "#!/bin/sh\ncase \"$7\" in map) echo /dev/rbd7;; unmap) echo unmap-failed >&2; exit 1;; *) exit 2;; esac\n"
	mount := "#!/bin/sh\necho mount-failed >&2\nexit 1\n"
	for name, script := range map[string]string{"rbd": rbd, "mount": mount} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	t.Setenv("MOUNT_OPTIONS", "--options=noatime")
	d := &rbdDriver{
		root: filepath.Join(dir, "mounts"),
		conf: map[string]string{"pool": "pool", "cluster": "ceph", "keyring_user": "client.test"},
	}
	_, _, err := d.MountRbdImage("image")
	if err == nil || !strings.Contains(err.Error(), "mount-failed") || !strings.Contains(err.Error(), "unmap-failed") {
		t.Fatalf("mount error should include both failures: %v", err)
	}
}
