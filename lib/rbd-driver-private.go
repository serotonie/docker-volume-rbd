package dockerVolumeRbd

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ceph/go-ceph/rbd"
	"github.com/sirupsen/logrus"
	"golang.org/x/sys/unix"
)

var rbdDevicePath = regexp.MustCompile(`^/dev/rbd[0-9]+$`)

func (d *rbdDriver) mapImage(imageName string) (string, error) {
	logrus.Debugf("volume-rbd Name=%s Message=rbd map exclusive", imageName)

	device, err := d.rbdsh("map", "--exclusive", filepath.Join(d.conf["pool"], d.conf["namespace"], imageName))
	if err != nil {
		return "", err
	}
	if !rbdDevicePath.MatchString(device) {
		return "", fmt.Errorf("rbd map returned unexpected device %q; manual reconciliation required", device)
	}
	return device, nil
}

func (d *rbdDriver) unmapDevice(device string) error {
	if !rbdDevicePath.MatchString(device) {
		return fmt.Errorf("refusing to unmap invalid RBD device %q", device)
	}
	_, err := d.rbdsh("unmap", device)
	return err
}

func (d *rbdDriver) mountImage(imageName, device, mountOptions string) error {
	mountpoint := d.GetMountPointPath(imageName)
	logrus.Debugf("volume-rbd Name=%s Message=mount %s %s %s", imageName, mountOptions, device, mountpoint)
	_, err := shWithDefaultTimeout("mount", mountOptions, device, mountpoint)
	return err
}

func formatDevice(mkfs, mkfsOptions, device string) error {
	args := append(strings.Fields(mkfsOptions), device)
	_, err := shWithTimeout(5*time.Minute, mkfs, args...)
	return err
}

func (d *rbdDriver) unmountDevice(imageName string) error {
	return unix.Unmount(d.GetMountPointPath(imageName), 0)
}

func (d *rbdDriver) removeRbdImage(imageName string) error {
	return rbd.GetImage(d.ioctx, imageName).Remove()
}

func (d *rbdDriver) rbdsh(command string, args ...string) (string, error) {
	args = append([]string{"--cluster", d.conf["cluster"], "--pool", d.conf["pool"], "--name", d.conf["keyring_user"], command}, args...)
	return shWithDefaultTimeout("rbd", args...)
}
