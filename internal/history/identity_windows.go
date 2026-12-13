//go:build windows

package history

import (
	"fmt"
	"golang.org/x/sys/windows"
	"os"
	"strconv"
)

func directoryVolumeId(path string) string {
	return volumeIdentity(path, true)
}

// fileIdentity keeps every index bit so adjacent files on Windows remain distinct.
func fileIdentity(path string) string {
	return volumeIdentity(path, false)
}

// volumeIdentity preserves the original directory fingerprint used by persisted sources.
func volumeIdentity(path string, isDirectory bool) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info) != nil {
		return ""
	}
	index := uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)
	if !isDirectory {
		return fmt.Sprintf("%d:%d", info.VolumeSerialNumber, index)
	}
	return fmt.Sprintf("%d:%s", info.VolumeSerialNumber, strconv.FormatFloat(float64(index), 'f', -1, 64))
}
