//go:build windows

package live

import (
	"trace.invalid/trace/internal/diskspace"

	"encoding/binary"
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

const (
	ioctlStorageQueryProperty        = 0x002d1400
	storageDeviceProperty            = 0
	storageDeviceSeekPenaltyProperty = 7
	propertyStandardQuery            = 0
)

func probeVolumeStorage(dir string) VolumeStorageInfo {
	target := diskspace.NearestExistingDir(dir)
	targetPtr, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return VolumeStorageInfo{}
	}

	mountBuf := make([]uint16, max(len(target)+16, 260))
	if err := windows.GetVolumePathName(targetPtr, &mountBuf[0], uint32(len(mountBuf))); err != nil {
		return VolumeStorageInfo{}
	}
	mountPoint := windows.UTF16ToString(mountBuf)
	if mountPoint == "" {
		return VolumeStorageInfo{}
	}
	mountPtr, err := windows.UTF16PtrFromString(mountPoint)
	if err != nil {
		return VolumeStorageInfo{}
	}

	driveType := StorageDriveType(windows.GetDriveType(mountPtr))
	info := VolumeStorageInfo{
		DriveType: driveType,
	}
	if driveType == DriveTypeRemote {
		info.VolumeID = "remote:" + strings.ToLower(strings.TrimRight(mountPoint, `\`))
		return info
	}

	var volBuf [128]uint16
	if err := windows.GetVolumeNameForVolumeMountPoint(mountPtr, &volBuf[0], uint32(len(volBuf))); err == nil {
		volName := windows.UTF16ToString(volBuf[:])
		if volName != "" {
			info.VolumeID = strings.ToLower(volName)
			queryWindowsVolumeHandle(&info, strings.TrimRight(volName, `\`))
			return info
		}
	}

	// Fallback to \\.\X: when GetVolumeNameForVolumeMountPoint is unavailable.
	if len(mountPoint) >= 2 && mountPoint[1] == ':' {
		driveLetter := strings.ToUpper(mountPoint[:2])
		info.VolumeID = "drive:" + strings.ToLower(driveLetter)
		queryWindowsVolumeHandle(&info, `\\.\`+driveLetter)
	}
	return info
}

func queryWindowsVolumeHandle(info *VolumeStorageInfo, devicePath string) {
	devPtr, err := windows.UTF16PtrFromString(devicePath)
	if err != nil {
		return
	}
	// dwDesiredAccess=0 opens volume metadata handles without administrator rights.
	h, err := windows.CreateFile(
		devPtr,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil,
		windows.OPEN_EXISTING,
		0,
		0,
	)
	if err != nil {
		return
	}
	defer windows.CloseHandle(h)

	if incurs, ok := queryStorageSeekPenalty(h); ok {
		info.SeekPenaltyKnown = true
		info.IncursSeekPenalty = incurs
	}
	if bus, ok := queryStorageBusType(h); ok {
		info.BusTypeKnown = true
		info.BusType = bus
	}
}

func queryStorageSeekPenalty(h windows.Handle) (bool, bool) {
	var query [12]byte
	binary.LittleEndian.PutUint32(query[0:4], storageDeviceSeekPenaltyProperty)
	binary.LittleEndian.PutUint32(query[4:8], propertyStandardQuery)

	var out [16]byte
	var returned uint32
	err := windows.DeviceIoControl(
		h,
		ioctlStorageQueryProperty,
		&query[0],
		uint32(len(query)),
		&out[0],
		uint32(len(out)),
		&returned,
		nil,
	)
	if err != nil || returned < 9 {
		return false, false
	}
	return out[8] != 0, true
}

func queryStorageBusType(h windows.Handle) (StorageBusType, bool) {
	var query [12]byte
	binary.LittleEndian.PutUint32(query[0:4], storageDeviceProperty)
	binary.LittleEndian.PutUint32(query[4:8], propertyStandardQuery)

	var out [1024]byte
	var returned uint32
	err := windows.DeviceIoControl(
		h,
		ioctlStorageQueryProperty,
		&query[0],
		uint32(len(query)),
		&out[0],
		uint32(len(out)),
		&returned,
		nil,
	)
	if err != nil || returned < 32 {
		return BusTypeUnknown, false
	}
	return StorageBusType(binary.LittleEndian.Uint32(out[28:32])), true
}

func isSafeRealDir(path string) bool {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	attrs, err := windows.GetFileAttributes(ptr)
	if err != nil {
		return false
	}
	return attrs&windows.FILE_ATTRIBUTE_DIRECTORY != 0 && attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0
}

func isSafeRealRegularFile(path string) bool {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	attrs, err := windows.GetFileAttributes(ptr)
	if err != nil {
		return false
	}
	if attrs&windows.FILE_ATTRIBUTE_DIRECTORY != 0 || attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}
