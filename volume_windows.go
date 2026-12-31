//go:build windows

package main

import (
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

const identityByVolume = true

// identifyVolume resolves the filesystem that holds path. Fixed and removable
// disks are identified by their Windows volume GUID plus the filesystem serial
// number, so the identity follows the drive when its letter changes. Optical
// drives keep one GUID for every disc inserted, so discs use the serial alone.
// Network shares have no volume GUID and fall back to their path.
func identifyVolume(path string) volumeIdentity {
	id := volumeIdentity{Key: pathVolumeKey(path)}
	mount, ok := volumeMountPoint(path)
	if !ok {
		return id
	}
	rel := ""
	if len(path) >= len(mount) && strings.EqualFold(path[:len(mount)], mount) {
		rel = strings.Trim(path[len(mount):], `\/`)
	}
	serial, name, ok := volumeInfo(mount)
	if !ok {
		return id
	}
	id.Serial, id.Name, id.Rel = serial, name, rel
	m16, err := windows.UTF16PtrFromString(mount)
	if err != nil {
		return id
	}
	if windows.GetDriveType(m16) == windows.DRIVE_CDROM {
		id.Key = "media:" + serial + "|" + strings.ToLower(rel)
		return id
	}
	buf := make([]uint16, 64)
	if err := windows.GetVolumeNameForVolumeMountPoint(m16, &buf[0], uint32(len(buf))); err != nil {
		return volumeIdentity{Key: pathVolumeKey(path)}
	}
	id.GUID = strings.ToLower(windows.UTF16ToString(buf))
	id.Key = "guid:" + id.GUID + "|" + serial + "|" + strings.ToLower(rel)
	return id
}

// driveMissing reports a drive letter with nothing assigned to it, without
// touching the filesystem: a stat on a vanished letter or a disconnected
// network mapping can stall for a long time.
func driveMissing(path string) bool {
	if len(path) < 2 || path[1] != ':' {
		return false
	}
	root, err := windows.UTF16PtrFromString(path[:2] + `\`)
	if err != nil {
		return false
	}
	return windows.GetDriveType(root) == windows.DRIVE_NO_ROOT_DIR
}

func volumeMountPoint(path string) (string, bool) {
	p16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", false
	}
	buf := make([]uint16, windows.MAX_PATH+1)
	if err := windows.GetVolumePathName(p16, &buf[0], uint32(len(buf))); err != nil {
		return "", false
	}
	mount := windows.UTF16ToString(buf)
	if strings.HasPrefix(mount, `\\`) {
		return "", false // UNC share: no stable local volume identity
	}
	return mount, mount != ""
}

// volumeInfo returns the filesystem serial number and its volume label.
func volumeInfo(mount string) (string, string, bool) {
	m16, err := windows.UTF16PtrFromString(mount)
	if err != nil {
		return "", "", false
	}
	var serial uint32
	name := make([]uint16, windows.MAX_PATH+1)
	if err := windows.GetVolumeInformation(m16, &name[0], uint32(len(name)), &serial, nil, nil, nil, 0); err != nil {
		return "", "", false
	}
	return fmt.Sprintf("%08X", serial), windows.UTF16ToString(name), true
}

// canonicalVolumeGUID restores the "\\?\Volume{" prefix of a stored GUID.
// Identities are stored lowercase, but the mount manager only recognises a
// volume name whose prefix is spelled exactly "Volume" (capital V).
func canonicalVolumeGUID(g string) string {
	const prefix = `\\?\volume{`
	if len(g) >= len(prefix) && strings.EqualFold(g[:len(prefix)], prefix) {
		return `\\?\Volume{` + strings.ToLower(g[len(prefix):])
	}
	return g
}

// mountForVolumeGUID returns the first drive letter or folder where the
// volume is mounted now.
func mountForVolumeGUID(guid string) (string, bool) {
	g16, err := windows.UTF16PtrFromString(canonicalVolumeGUID(guid))
	if err != nil {
		return "", false
	}
	buf := make([]uint16, 1024)
	var n uint32
	if err := windows.GetVolumePathNamesForVolumeName(g16, &buf[0], uint32(len(buf)), &n); err != nil {
		return "", false
	}
	mount := windows.UTF16ToString(buf)
	return mount, mount != ""
}

// volumeLabelAt returns the filesystem volume name (the label shown in
// Explorer) of the drive holding path, and that drive's mount point.
func volumeLabelAt(path string) (string, string, bool) {
	mount, ok := volumeMountPoint(path)
	if !ok {
		return "", "", false
	}
	_, name, ok := volumeInfo(mount)
	return name, mount, ok
}

func volumeSerial(mount string) (string, bool) {
	serial, _, ok := volumeInfo(mount)
	return serial, ok
}

// locateVolume finds where a catalogued volume is mounted right now. It never
// trusts the stored drive letter: the letter may now belong to another drive.
func locateVolume(v volumeRecord) (string, bool) {
	switch {
	case strings.HasPrefix(v.Key, "guid:"):
		if mount, ok := mountForVolumeGUID(v.GUID); ok {
			if serial, ok := volumeSerial(mount); ok && serial == v.Serial {
				if p, ok := existingDirPath(filepath.Join(mount, v.Rel)); ok {
					return p, true
				}
			}
		}
		// Fallback: compare the identity of every local drive letter.
		for c := 'A'; c <= 'Z'; c++ {
			mount := string(c) + `:\`
			m16, _ := windows.UTF16PtrFromString(mount)
			switch windows.GetDriveType(m16) {
			case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE, windows.DRIVE_RAMDISK:
			default:
				continue
			}
			buf := make([]uint16, 64)
			if windows.GetVolumeNameForVolumeMountPoint(m16, &buf[0], uint32(len(buf))) != nil {
				continue
			}
			if !strings.EqualFold(windows.UTF16ToString(buf), v.GUID) {
				continue
			}
			if serial, ok := volumeSerial(mount); ok && serial == v.Serial {
				return existingDirPath(filepath.Join(mount, v.Rel))
			}
		}
		return "", false
	case strings.HasPrefix(v.Key, "media:"):
		for c := 'A'; c <= 'Z'; c++ {
			mount := string(c) + `:\`
			m16, _ := windows.UTF16PtrFromString(mount)
			if windows.GetDriveType(m16) != windows.DRIVE_CDROM {
				continue
			}
			if serial, ok := volumeSerial(mount); ok && serial == v.Serial {
				return existingDirPath(filepath.Join(mount, v.Rel))
			}
		}
		return "", false
	}
	return existingDirPath(v.Path)
}
