//go:build !windows

package main

const identityByVolume = false

// Outside Windows, catalogues are mount paths (for example Docker bind mounts),
// which stay stable across reconnects, so the path is the identity.
func identifyVolume(path string) volumeIdentity {
	return volumeIdentity{Key: pathVolumeKey(path)}
}

func driveMissing(string) bool { return false }

// volumeLabelAt is only meaningful on Windows, where filesystems carry a
// volume name; mount paths elsewhere have none to read.
func volumeLabelAt(string) (string, string, bool) { return "", "", false }

func locateVolume(v volumeRecord) (string, bool) {
	return existingDirPath(v.Path)
}
