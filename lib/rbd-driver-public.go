package dockerVolumeRbd

import (
	"errors"
	"fmt"
	"github.com/ceph/go-ceph/rados"
	"github.com/ceph/go-ceph/rbd"
	"github.com/sirupsen/logrus"
	"github.com/wetopi/docker-volume-rbd/lib/try"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

type rbdDriver struct {
	root string            // scratch dir for mounts for this plugin
	conf map[string]string // ceph config params

	sync.RWMutex // mutex to guard operations that change volume maps or use conn

	conn   *rados.Conn      // create a connection for each API operation
	ioctx  *rados.IOContext // context for requested pool
	mounts mountTracker
}

var (
	rbdBusyRegexp = regexp.MustCompile(`ret=-16$`)
)

// newDriver factory
// builds the driver struct,
// and sets config and
func NewDriver() (error, *rbdDriver) {
	logrus.Debugf("volume-rbd Message=launching rbd driver")

	driver := &rbdDriver{
		root:   filepath.Join("/mnt", "volumes"),
		conf:   make(map[string]string),
		mounts: make(mountTracker),
	}

	driver.configure()
	if err := os.MkdirAll(driver.root, 0755); err != nil {
		return fmt.Errorf("unable to create mount root %s: %w", driver.root, err), nil
	}
	if err := driver.restoreMountState(); err != nil {
		return fmt.Errorf("unable to reconcile persisted mount state: %w", err), nil
	}

	return nil, driver
}

// connect builds up the ceph connection
func (d *rbdDriver) Connect() error {
	logrus.Debugf("volume-rbd Message=connect to ceph pool(%s)", d.conf["pool"])

	// create the go-ceph Client Connection
	var cephConn *rados.Conn
	var err error

	if d.conf["cluster"] == "" {
		cephConn, err = rados.NewConnWithUser(d.conf["keyring_user"])
	} else {
		cephConn, err = rados.NewConnWithClusterAndUser(d.conf["cluster"], d.conf["keyring_user"])
	}
	if err != nil {
		return fmt.Errorf("unable to create ceph connection to cluster(%s) with user(%s): %s", d.conf["cluster"], d.conf["keyring_user"], err)
	}

	err = cephConn.ReadDefaultConfigFile()
	if err != nil {
		return fmt.Errorf("unable to read default config /etc/ceph/ceph.conf: %s", err)
	}

	err = cephConn.Connect()
	if err != nil {
		return fmt.Errorf("unable to open the ceph cluster connection: %s", err)
	}

	// can now set conn in driver
	d.conn = cephConn

	// setup the requested pool context
	ioctx, err := d.conn.OpenIOContext(d.conf["pool"])
	if err != nil {
		return fmt.Errorf("unable to open context(%s): %s", d.conf["pool"], err)
	}

	d.ioctx = ioctx
	// Setup the namespace for the volumes we are working on
	// default is ""  as it is the name 'internal' name for image without namespace
	// Calling ioctx.SetNamespace("") is basically a noop
	ioctx.SetNamespace(d.conf["namespace"])

	return nil
}

func (d *rbdDriver) Shutdown() {
	logrus.Debugf("volume-rbd Message=connection shutdown from ceph")

	if d.ioctx != nil {
		d.ioctx.Destroy()
	}
	if d.conn != nil {
		d.conn.Shutdown()
	}
}

func (d *rbdDriver) RbdImageExists(imageName string) (error, bool) {
	logrus.Debugf("volume-rbd Name=%s Message=checking if exists rbd image in pool(%s)", imageName, d.conf["pool"])

	if imageName == "" {
		return fmt.Errorf("error checking empty imageName in pool(%s)", d.conf["pool"]), false
	}

	img := rbd.GetImage(d.ioctx, imageName)
	err := img.Open(true)
	if err != nil {
		if err == rbd.RbdErrorNotFound {
			return nil, false
		}
		return err, false
	}
	defer img.Close()
	return nil, true
}

func (d *rbdDriver) GetRbdImages() (err error, imageNames []string) {

	imageNames, err = rbd.GetImageNames(d.ioctx)

	return err, imageNames
}

func (d *rbdDriver) CreateRbdImage(imageName string, size uint64, order int, fstype string, mkfsOptions string) error {
	logrus.Debugf("volume-rbd Name=%s Message=create image in pool(%s) with size(%dMB) and fstype(%s)", imageName, d.conf["pool"], size, fstype)

	// check that fs is valid type (needs mkfs.fstype in PATH)
	mkfs, err := exec.LookPath("mkfs." + fstype)
	if err != nil {
		return fmt.Errorf("unable to find mkfs.(%s): %s", fstype, err)
	}

	// create the image
	sizeInBytes := size * 1024 * 1024
	_, err = rbd.Create(d.ioctx, imageName, sizeInBytes, order)
	if err != nil {
		return err
	}

	// map to kernel to let initialize fs
	device, err := d.mapImage(imageName)
	if err != nil {
		return fmt.Errorf("image created but mapping failed; manual reconciliation required: %w", err)
	}

	// make the filesystem (give it some time)
	err = formatDevice(mkfs, mkfsOptions, device)
	if err != nil {
		unmapErr := d.unmapDevice(device)
		return fmt.Errorf("filesystem creation failed; image retained for manual reconciliation: %w", errors.Join(err, unmapErr))
	}

	// leave the image unmaped
	if err := d.unmapDevice(device); err != nil {
		return fmt.Errorf("filesystem created but device could not be unmapped: %w", err)
	}
	return nil
}

func (d *rbdDriver) RemoveRbdImageWithRetries(imageName string) error {

	err := try.Do(func(attempt int) (bool, error) {
		var err error
		err = d.removeRbdImage(imageName)

		if err != nil && rbdBusyRegexp.MatchString(err.Error()) {
			const MAX_ATTEMPTS = 3
			time.Sleep(2 * time.Second)

			return attempt < MAX_ATTEMPTS, err
		}

		return false, err
	})

	return err
}

func (d *rbdDriver) MountRbdImage(imageName string) (mountpoint, device string, err error) {
	logrus.Debugf("volume-rbd Name=%s Message=MountRbdImage map and mount", imageName)
	device, err = d.mapImage(imageName)
	if err != nil {
		return "", "", fmt.Errorf("unable to map %s: %w", imageName, err)
	}

	// check for mountdir - create if necessary
	mountpoint = d.GetMountPointPath(imageName)
	err = os.MkdirAll(mountpoint, os.ModeDir|os.FileMode(int(0775)))
	if err != nil {
		return "", "", fmt.Errorf("unable to make mountpoint %s: %w", mountpoint, errors.Join(err, d.unmapDevice(device)))
	}

	// mount
	mountOptions := os.Getenv("MOUNT_OPTIONS")
	err = d.mountImage(imageName, device, mountOptions)
	if err != nil {
		mounted, checkErr := d.isMounted(imageName)
		if checkErr != nil || mounted {
			return "", "", fmt.Errorf("mount failed and state is uncertain; manual reconciliation required: %w", errors.Join(err, checkErr))
		}
		return "", "", fmt.Errorf("unable to mount: %w", errors.Join(err, d.unmapDevice(device)))
	}

	return mountpoint, device, nil

}

func (d *rbdDriver) FreeUpRbdImage(imageName, device string) error {
	logrus.Debugf("volume-rbd Name=%s Message=free up image", imageName)
	if err := d.unmountDevice(imageName); err != nil {
		return fmt.Errorf("unable to unmount %s: %w", imageName, err)
	}
	if err := d.unmapDevice(device); err != nil {
		return fmt.Errorf("unable to unmap %s: %w", device, err)
	}
	if err := os.Remove(d.GetMountPointPath(imageName)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("unable to remove mountpoint for %s: %w", imageName, err)
	}
	return nil
}

// returns the expected path inside plugin container. The named "propagated mount"
func (d *rbdDriver) GetMountPointPath(imageName string) string {
	return filepath.Join(d.root, imageName)
}
