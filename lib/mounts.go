package dockerVolumeRbd

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

type mountBackend interface {
	isMounted(name string) (bool, error)
	isMapped(name string) (bool, error)
	verifyMountedDevice(name, device string) error
	remountMappedDevice(name, device string) error
	MountRbdImage(name string) (mountpoint, device string, err error)
	FreeUpRbdImage(name, device string) error
}

type mountedVolume struct {
	mountpoint string
	device     string
	ids        map[string]struct{}
}

// Unknown mounts must be reconciled by an operator rather than detached blindly.
type mountTracker map[string]*mountedVolume

func validateVolumeName(name string) error {
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name {
		return fmt.Errorf("invalid volume name %q", name)
	}
	if name == mountStateDirectory {
		return fmt.Errorf("volume name %q is reserved for driver state", name)
	}
	return nil
}

func (m mountTracker) mount(b mountBackend, name, id string) (string, error) {
	if err := validateVolumeName(name); err != nil {
		return "", err
	}
	if id == "" {
		return "", fmt.Errorf("mount ID is required for volume %s", name)
	}
	mounted, err := b.isMounted(name)
	if err != nil {
		return "", fmt.Errorf("cannot inspect mount for %s: %w", name, err)
	}
	if current := m[name]; current != nil {
		if !mounted {
			return "", fmt.Errorf("tracked volume %s is no longer mounted; manual reconciliation required", name)
		}
		if err := b.verifyMountedDevice(name, current.device); err != nil {
			return "", err
		}
		current.ids[id] = struct{}{}
		return current.mountpoint, nil
	}
	if mounted {
		return "", fmt.Errorf("volume %s has an untracked mount; manual reconciliation required", name)
	}
	mapped, err := b.isMapped(name)
	if err != nil {
		return "", fmt.Errorf("cannot inspect mappings for %s: %w", name, err)
	}
	if mapped {
		return "", fmt.Errorf("volume %s has an untracked mapping; manual reconciliation required", name)
	}
	mountpoint, device, err := b.MountRbdImage(name)
	if err != nil {
		return "", err
	}
	if err := b.verifyMountedDevice(name, device); err != nil {
		return "", fmt.Errorf("cannot verify new mount for %s; manual reconciliation required: %w", name, err)
	}
	m[name] = &mountedVolume{mountpoint: mountpoint, device: device, ids: map[string]struct{}{id: {}}}
	return mountpoint, nil
}

func (m mountTracker) unmount(b mountBackend, name, id string) error {
	if err := validateVolumeName(name); err != nil {
		return err
	}
	current := m[name]
	if id == "" || current == nil {
		return fmt.Errorf("unknown mount for %s; manual reconciliation required", name)
	}
	if _, ok := current.ids[id]; !ok {
		return fmt.Errorf("unknown mount ID for %s; refusing to detach", name)
	}
	if err := b.verifyMountedDevice(name, current.device); err != nil {
		return err
	}
	if len(current.ids) > 1 {
		delete(current.ids, id)
		return nil
	}
	if err := b.FreeUpRbdImage(name, current.device); err != nil {
		return err
	}
	delete(m, name)
	return nil
}

func mountInfoContains(r io.Reader, mountpoint string) (bool, error) {
	escaped := strings.NewReplacer(`\`, `\134`, " ", `\040`, "\t", `\011`, "\n", `\012`).Replace(filepath.Clean(mountpoint))
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 6 {
			return false, fmt.Errorf("invalid mountinfo entry")
		}
		if fields[4] == escaped {
			return true, nil
		}
	}
	return false, scanner.Err()
}

func (d *rbdDriver) isMounted(name string) (bool, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return false, err
	}
	defer f.Close()
	return mountInfoContains(f, d.GetMountPointPath(name))
}

func deviceMapsImage(dir, pool, namespace, name string) (bool, error) {
	read := func(field string) (string, error) {
		value, err := os.ReadFile(filepath.Join(dir, field))
		return strings.TrimSpace(string(value)), err
	}
	actualPool, err := read("pool")
	if err != nil {
		return false, err
	}
	actualName, err := read("name")
	if err != nil {
		return false, err
	}
	actualNamespace, err := read("pool_ns")
	if err != nil {
		if !os.IsNotExist(err) || namespace != "" {
			return false, err
		}
	}
	return actualPool == pool && actualNamespace == namespace && actualName == name, nil
}

func mappedImageAt(root, pool, namespace, name string) (bool, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		matches, err := deviceMapsImage(filepath.Join(root, entry.Name()), pool, namespace, name)
		if err != nil {
			return false, err
		}
		if matches {
			return true, nil
		}
	}
	return false, nil
}

func (d *rbdDriver) isMapped(name string) (bool, error) {
	const root = "/sys/bus/rbd/devices"
	mapped, err := mappedImageAt(root, d.conf["pool"], d.conf["namespace"], name)
	if os.IsNotExist(err) {
		if _, moduleErr := os.Stat("/sys/module/rbd"); os.IsNotExist(moduleErr) {
			return false, nil
		}
	}
	return mapped, err
}

func (d *rbdDriver) verifyMountedDevice(name, device string) error {
	mounted, err := d.isMounted(name)
	if err != nil {
		return fmt.Errorf("cannot inspect mount for %s: %w", name, err)
	}
	if !mounted {
		return fmt.Errorf("volume %s is not mounted; manual reconciliation required", name)
	}
	var mountStat, deviceStat unix.Stat_t
	if err := unix.Stat(d.GetMountPointPath(name), &mountStat); err != nil {
		return fmt.Errorf("cannot stat mount for %s: %w", name, err)
	}
	if !rbdDevicePath.MatchString(device) {
		return fmt.Errorf("invalid tracked device %q", device)
	}
	if err := unix.Stat(device, &deviceStat); err != nil {
		return fmt.Errorf("cannot stat device %s: %w", device, err)
	}
	if deviceStat.Mode&unix.S_IFMT != unix.S_IFBLK || mountStat.Dev != deviceStat.Rdev {
		return fmt.Errorf("mount for %s no longer matches %s; manual reconciliation required", name, device)
	}
	return nil
}

// Docker unmounts the propagated mount when a plugin stops, while running
// containers keep the filesystem and this host's exclusive mapping in use.
// Mounting the same mapped device again reuses that filesystem instance.
func (d *rbdDriver) remountMappedDevice(name, device string) error {
	if !rbdDevicePath.MatchString(device) {
		return fmt.Errorf("invalid tracked device %q", device)
	}
	sysfs := filepath.Join("/sys/bus/rbd/devices", strings.TrimPrefix(device, "/dev/rbd"))
	matches, err := deviceMapsImage(sysfs, d.conf["pool"], d.conf["namespace"], name)
	if err != nil {
		return fmt.Errorf("cannot inspect tracked device %s: %w", device, err)
	}
	if !matches {
		return fmt.Errorf("tracked device %s does not map %s; manual reconciliation required", device, name)
	}
	if err := os.MkdirAll(d.GetMountPointPath(name), 0775); err != nil {
		return fmt.Errorf("unable to make mountpoint for %s: %w", name, err)
	}
	if err := d.mountImage(name, device, os.Getenv("MOUNT_OPTIONS")); err != nil {
		return fmt.Errorf("unable to remount %s from %s: %w", name, device, err)
	}
	return d.verifyMountedDevice(name, device)
}
