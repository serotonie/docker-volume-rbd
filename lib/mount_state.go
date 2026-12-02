package dockerVolumeRbd

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	mountStateDirectory = ".docker-volume-rbd"
	mountStateFilename  = "mount-state.json"
	mountStateVersion   = 1
)

type mountStateFile struct {
	Version int                         `json:"version"`
	Volumes map[string]mountStateVolume `json:"volumes"`
}

type mountStateVolume struct {
	Mountpoint string   `json:"mountpoint"`
	Device     string   `json:"device"`
	IDs        []string `json:"ids"`
}

func mountStatePath(root string) string {
	return filepath.Join(root, mountStateDirectory, mountStateFilename)
}

func saveMountState(path string, mounts mountTracker) error {
	state := mountStateFile{
		Version: mountStateVersion,
		Volumes: make(map[string]mountStateVolume, len(mounts)),
	}
	for name, current := range mounts {
		if current == nil || len(current.ids) == 0 {
			return fmt.Errorf("invalid tracked state for volume %s", name)
		}
		ids := make([]string, 0, len(current.ids))
		for id := range current.ids {
			if id == "" {
				return fmt.Errorf("empty mount ID for volume %s", name)
			}
			ids = append(ids, id)
		}
		sort.Strings(ids)
		state.Volumes[name] = mountStateVolume{
			Mountpoint: current.mountpoint,
			Device:     current.device,
			IDs:        ids,
		}
	}

	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode mount state: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create mount state directory: %w", err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return fmt.Errorf("secure mount state directory: %w", err)
	}
	temp, err := os.CreateTemp(dir, ".mount-state-*")
	if err != nil {
		return fmt.Errorf("create temporary mount state: %w", err)
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err := temp.Chmod(0600); err != nil {
		temp.Close()
		return fmt.Errorf("secure temporary mount state: %w", err)
	}
	if _, err := temp.Write(data); err != nil {
		temp.Close()
		return fmt.Errorf("write mount state: %w", err)
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return fmt.Errorf("sync mount state: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close mount state: %w", err)
	}
	if err := os.Rename(tempPath, path); err != nil {
		return fmt.Errorf("replace mount state: %w", err)
	}
	dirHandle, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open mount state directory: %w", err)
	}
	defer dirHandle.Close()
	if err := dirHandle.Sync(); err != nil {
		return fmt.Errorf("sync mount state directory: %w", err)
	}
	return nil
}

func loadMountState(path string) (mountTracker, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return make(mountTracker), false, nil
		}
		return nil, false, fmt.Errorf("read mount state: %w", err)
	}
	var state mountStateFile
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, true, fmt.Errorf("decode mount state: %w", err)
	}
	if state.Version != mountStateVersion || state.Volumes == nil {
		return nil, true, fmt.Errorf("unsupported or invalid mount state version %d", state.Version)
	}
	mounts := make(mountTracker, len(state.Volumes))
	for name, saved := range state.Volumes {
		if err := validateVolumeName(name); err != nil {
			return nil, true, fmt.Errorf("invalid volume in mount state: %w", err)
		}
		if saved.Mountpoint != filepath.Join(filepath.Dir(filepath.Dir(path)), name) {
			return nil, true, fmt.Errorf("unexpected mountpoint for volume %s in mount state", name)
		}
		if !rbdDevicePath.MatchString(saved.Device) || len(saved.IDs) == 0 {
			return nil, true, fmt.Errorf("invalid device or references for volume %s in mount state", name)
		}
		ids := make(map[string]struct{}, len(saved.IDs))
		for _, id := range saved.IDs {
			if id == "" {
				return nil, true, fmt.Errorf("empty mount ID for volume %s in mount state", name)
			}
			if _, exists := ids[id]; exists {
				return nil, true, fmt.Errorf("duplicate mount ID for volume %s in mount state", name)
			}
			ids[id] = struct{}{}
		}
		mounts[name] = &mountedVolume{
			mountpoint: saved.Mountpoint,
			device:     saved.Device,
			ids:        ids,
		}
	}
	return mounts, true, nil
}

func reconcileMountState(saved mountTracker, hasState bool, liveMounts map[string]struct{}, backend mountBackend) (mountTracker, error) {
	reconciled := make(mountTracker, len(saved))
	for name, current := range saved {
		mounted, err := backend.isMounted(name)
		if err != nil {
			return nil, fmt.Errorf("inspect restored mount for %s: %w", name, err)
		}
		mapped, err := backend.isMapped(name)
		if err != nil {
			return nil, fmt.Errorf("inspect restored mapping for %s: %w", name, err)
		}
		_, listed := liveMounts[name]
		if mounted != listed {
			return nil, fmt.Errorf("mount state for %s changed during reconciliation", name)
		}
		if !mounted && !mapped {
			continue
		}
		if !mounted {
			if err := backend.remountMappedDevice(name, current.device); err != nil {
				return nil, fmt.Errorf("cannot restore mount for mapped volume %s: %w", name, err)
			}
		} else if !mapped {
			return nil, fmt.Errorf("incomplete mount or mapping for %s; manual reconciliation required", name)
		}
		if err := backend.verifyMountedDevice(name, current.device); err != nil {
			return nil, fmt.Errorf("cannot verify restored mount for %s: %w", name, err)
		}
		reconciled[name] = current
	}
	if !hasState && len(liveMounts) != 0 {
		return nil, fmt.Errorf("found mounted RBD volumes without a state journal; manual reconciliation required")
	}
	for name := range liveMounts {
		if reconciled[name] == nil {
			return nil, fmt.Errorf("found untracked mounted volume %s; manual reconciliation required", name)
		}
	}
	return reconciled, nil
}

func mountedVolumeNames(r io.Reader, root string) (map[string]struct{}, error) {
	root = filepath.Clean(root)
	names := make(map[string]struct{})
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 6 {
			return nil, fmt.Errorf("invalid mountinfo entry")
		}
		mountpoint, err := unescapeMountField(fields[4])
		if err != nil {
			return nil, err
		}
		mountpoint = filepath.Clean(mountpoint)
		relative, err := filepath.Rel(root, mountpoint)
		if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
			continue
		}
		if strings.Contains(relative, string(os.PathSeparator)) {
			return nil, fmt.Errorf("unexpected nested mount under volume root: %s", mountpoint)
		}
		if err := validateVolumeName(relative); err != nil {
			return nil, err
		}
		if _, exists := names[relative]; exists {
			return nil, fmt.Errorf("multiple mounts found for volume %s", relative)
		}
		names[relative] = struct{}{}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return names, nil
}

func unescapeMountField(field string) (string, error) {
	var decoded strings.Builder
	for i := 0; i < len(field); i++ {
		if field[i] != '\\' {
			decoded.WriteByte(field[i])
			continue
		}
		if i+3 >= len(field) {
			return "", fmt.Errorf("invalid escape in mountinfo path")
		}
		value := 0
		for j := i + 1; j <= i+3; j++ {
			if field[j] < '0' || field[j] > '7' {
				return "", fmt.Errorf("invalid escape in mountinfo path")
			}
			value = value*8 + int(field[j]-'0')
		}
		decoded.WriteByte(byte(value))
		i += 3
	}
	return decoded.String(), nil
}

func (d *rbdDriver) restoreMountState() error {
	path := mountStatePath(d.root)
	saved, hasState, err := loadMountState(path)
	if err != nil {
		return err
	}
	mountInfo, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return fmt.Errorf("open mountinfo for reconciliation: %w", err)
	}
	live, parseErr := mountedVolumeNames(mountInfo, d.root)
	closeErr := mountInfo.Close()
	if parseErr != nil {
		return fmt.Errorf("read mounted volume state: %w", parseErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close mountinfo: %w", closeErr)
	}
	reconciled, err := reconcileMountState(saved, hasState, live, d)
	if err != nil {
		return err
	}
	d.mounts = reconciled
	if hasState && len(reconciled) != len(saved) {
		if err := saveMountState(path, reconciled); err != nil {
			return fmt.Errorf("persist reconciled mount state: %w", err)
		}
	}
	return nil
}

func (d *rbdDriver) persistMountState() error {
	return saveMountState(mountStatePath(d.root), d.mounts)
}
