package dockerVolumeRbd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeMountBackend struct {
	mounted    bool
	mapped     bool
	mounts     int
	unmounts   int
	remounts   int
	verifyErr  error
	unmountErr error
	remountErr error
}

func (b *fakeMountBackend) isMounted(string) (bool, error) { return b.mounted, nil }
func (b *fakeMountBackend) isMapped(string) (bool, error)  { return b.mapped, nil }
func (b *fakeMountBackend) verifyMountedDevice(string, string) error {
	if !b.mounted {
		return errors.New("not mounted")
	}
	return b.verifyErr
}
func (b *fakeMountBackend) remountMappedDevice(string, string) error {
	b.remounts++
	if b.remountErr != nil {
		return b.remountErr
	}
	b.mounted = true
	return nil
}
func (b *fakeMountBackend) MountRbdImage(string) (string, string, error) {
	b.mounts++
	b.mounted = true
	return "/mnt/volumes/test", "/dev/rbd1", nil
}
func (b *fakeMountBackend) FreeUpRbdImage(string, string) error {
	b.unmounts++
	if b.unmountErr != nil {
		return b.unmountErr
	}
	b.mounted = false
	return nil
}

func TestMountTrackerReferences(t *testing.T) {
	m := make(mountTracker)
	b := &fakeMountBackend{}
	for _, id := range []string{"a", "a", "b"} {
		if _, err := m.mount(b, "test", id); err != nil {
			t.Fatal(err)
		}
	}
	if b.mounts != 1 {
		t.Fatalf("mounted %d times, want 1", b.mounts)
	}
	if err := m.unmount(b, "test", "unknown"); err == nil {
		t.Fatal("unknown ID should not unmount")
	}
	if err := m.unmount(b, "test", "a"); err != nil {
		t.Fatal(err)
	}
	if b.unmounts != 0 || !b.mounted {
		t.Fatal("detached a volume with another active reference")
	}
	if err := m.unmount(b, "test", "b"); err != nil {
		t.Fatal(err)
	}
	if b.unmounts != 1 || b.mounted {
		t.Fatal("last reference did not detach the volume")
	}
}

func TestMountTrackerFailsClosed(t *testing.T) {
	b := &fakeMountBackend{mounted: true}
	m := make(mountTracker)
	if _, err := m.mount(b, "test", "a"); err == nil {
		t.Fatal("untracked mount accepted after restart")
	}
	if err := m.unmount(b, "test", "a"); err == nil || b.unmounts != 0 {
		t.Fatal("untracked mount detached after restart")
	}
	b.mounted = false
	b.mapped = true
	if _, err := m.mount(b, "test", "a"); err == nil {
		t.Fatal("untracked mapping accepted after restart")
	}
	b.mapped = false
	if _, err := m.mount(b, "test", "a"); err != nil {
		t.Fatal(err)
	}

	b.verifyErr = errors.New("different device")
	if err := m.unmount(b, "test", "a"); err == nil || b.unmounts != 0 {
		t.Fatal("mismatched mount was detached")
	}
	b.verifyErr = nil
	b.unmountErr = errors.New("busy")
	if err := m.unmount(b, "test", "a"); err == nil || m["test"] == nil {
		t.Fatal("failed cleanup must retain the reference")
	}
}

func TestMappedImageAt(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "1")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"pool": "pool\n", "pool_ns": "ns\n", "name": "volume\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		namespace string
		want      bool
	}{{"ns", true}, {"other", false}, {"", false}} {
		got, err := mappedImageAt(root, "pool", tt.namespace, "volume")
		if err != nil || got != tt.want {
			t.Fatalf("namespace %q: mapped = %v, err = %v", tt.namespace, got, err)
		}
	}
	if err := os.Remove(filepath.Join(dir, "name")); err != nil {
		t.Fatal(err)
	}
	if _, err := mappedImageAt(root, "pool", "ns", "volume"); err == nil {
		t.Fatal("incomplete sysfs entry accepted")
	}
}

func TestDeviceMapsImage(t *testing.T) {
	dir := t.TempDir()
	for name, value := range map[string]string{"pool": "rbd\n", "name": "volume\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := deviceMapsImage(dir, "rbd", "", "volume"); err != nil || !got {
		t.Fatalf("matching device = %v, err = %v", got, err)
	}
	if got, err := deviceMapsImage(dir, "rbd", "", "other"); err != nil || got {
		t.Fatalf("other image = %v, err = %v", got, err)
	}
	if _, err := deviceMapsImage(dir, "rbd", "ns", "volume"); err == nil {
		t.Fatal("accepted a device without namespace information for a namespaced image")
	}
	if _, err := deviceMapsImage(filepath.Join(dir, "missing"), "rbd", "", "volume"); err == nil {
		t.Fatal("accepted a missing device")
	}
}

func TestMountInfoContainsEscapedPath(t *testing.T) {
	info := "26 21 8:1 / /mnt/a\\040b rw - ext4 /dev/rbd1 rw\n"
	mounted, err := mountInfoContains(strings.NewReader(info), "/mnt/a b")
	if err != nil || !mounted {
		t.Fatalf("mounted = %v, err = %v", mounted, err)
	}
	if _, err := mountInfoContains(strings.NewReader("invalid\n"), "/mnt/a"); err == nil {
		t.Fatal("malformed mountinfo accepted")
	}
}

func TestInvalidMountRequests(t *testing.T) {
	m := make(mountTracker)
	b := &fakeMountBackend{}
	for _, name := range []string{"", ".", "..", "../test", "a/b", mountStateDirectory} {
		if _, err := m.mount(b, name, "id"); err == nil {
			t.Fatalf("accepted volume name %q", name)
		}
	}
	if _, err := m.mount(b, "test", ""); err == nil {
		t.Fatal("accepted empty mount ID")
	}
}

func TestMountStateRoundTrip(t *testing.T) {
	root := t.TempDir()
	path := mountStatePath(root)
	want := mountTracker{
		"test": {
			mountpoint: filepath.Join(root, "test"),
			device:     "/dev/rbd7",
			ids:        map[string]struct{}{"b": {}, "a": {}},
		},
	}
	if err := saveMountState(path, want); err != nil {
		t.Fatal(err)
	}
	got, exists, err := loadMountState(path)
	if err != nil {
		t.Fatal(err)
	}
	if !exists || len(got) != 1 || got["test"] == nil {
		t.Fatalf("loaded state = %#v, exists = %v", got, exists)
	}
	if got["test"].mountpoint != want["test"].mountpoint ||
		got["test"].device != want["test"].device ||
		len(got["test"].ids) != 2 {
		t.Fatalf("loaded volume state = %#v", got["test"])
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("state file permissions = %o, want 600", info.Mode().Perm())
	}
}

func TestLoadMountStateMissingOrInvalid(t *testing.T) {
	root := t.TempDir()
	path := mountStatePath(root)
	if got, exists, err := loadMountState(path); err != nil || exists || len(got) != 0 {
		t.Fatalf("missing state = %#v, exists = %v, err = %v", got, exists, err)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{
		"{",
		`{"version":99,"volumes":{}}`,
	} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if _, exists, err := loadMountState(path); err == nil || !exists {
			t.Fatalf("accepted invalid state %q: exists = %v, err = %v", content, exists, err)
		}
	}
}

func TestReconcileMountState(t *testing.T) {
	saved := mountTracker{
		"test": {
			mountpoint: "/mnt/volumes/test",
			device:     "/dev/rbd1",
			ids:        map[string]struct{}{"container": {}},
		},
	}
	live := map[string]struct{}{"test": {}}
	b := &fakeMountBackend{mounted: true, mapped: true}

	got, err := reconcileMountState(saved, true, live, b)
	if err != nil || len(got) != 1 || got["test"] == nil {
		t.Fatalf("reconcile = %#v, err = %v", got, err)
	}

	if _, err := reconcileMountState(saved, false, live, b); err == nil {
		t.Fatal("accepted a live mount without a journal")
	}
	if _, err := reconcileMountState(saved, true, map[string]struct{}{}, b); err == nil {
		t.Fatal("accepted a mount absent from mountinfo")
	}

	b.mapped = false
	if _, err := reconcileMountState(saved, true, live, b); err == nil {
		t.Fatal("accepted a mounted filesystem without its RBD mapping")
	}

	b.mounted = false
	if got, err := reconcileMountState(saved, true, map[string]struct{}{}, b); err != nil || len(got) != 0 {
		t.Fatalf("stale clean state = %#v, err = %v", got, err)
	}
}

func TestReconcileRemountsMappedVolumeAfterPluginStop(t *testing.T) {
	saved := mountTracker{
		"test": {
			mountpoint: "/mnt/volumes/test",
			device:     "/dev/rbd1",
			ids:        map[string]struct{}{"container": {}},
		},
	}
	b := &fakeMountBackend{mapped: true}
	got, err := reconcileMountState(saved, true, map[string]struct{}{}, b)
	if err != nil || b.remounts != 1 || got["test"] == nil || len(got["test"].ids) != 1 {
		t.Fatalf("reconcile = %#v, remounts = %d, err = %v", got, b.remounts, err)
	}

	b = &fakeMountBackend{mapped: true, remountErr: errors.New("device mismatch")}
	if _, err := reconcileMountState(saved, true, map[string]struct{}{}, b); err == nil {
		t.Fatal("accepted a mapped volume that could not be remounted")
	}

	b = &fakeMountBackend{mapped: true, verifyErr: errors.New("wrong device")}
	if _, err := reconcileMountState(saved, true, map[string]struct{}{}, b); err == nil {
		t.Fatal("accepted a remount that did not match the tracked device")
	}
}

func TestMountedVolumeNames(t *testing.T) {
	info := "26 21 8:1 / /mnt/volumes/a\\040b rw - ext4 /dev/rbd1 rw\n"
	names, err := mountedVolumeNames(strings.NewReader(info), "/mnt/volumes")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := names["a b"]; !ok || len(names) != 1 {
		t.Fatalf("mounted volume names = %#v", names)
	}

	nested := "26 21 8:1 / /mnt/volumes/test/child rw - ext4 /dev/rbd1 rw\n"
	if _, err := mountedVolumeNames(strings.NewReader(nested), "/mnt/volumes"); err == nil {
		t.Fatal("accepted an untracked nested mount")
	}
}
