package main

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows" //nolint:depguard // file times for git index fields
)

// statDataOfHandle returns the fields that Git for Windows records for an open
// file. Git for Windows zeroes dev/ino/uid/gid and uses creation time as ctime
// (compat/mingw.c:fill_stat_cache).
func statDataOfHandle(f *os.File) (statData, error) {
	var info windows.ByHandleFileInformation

	err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info)
	if err != nil {
		return statData{}, fmt.Errorf("GetFileInformationByHandle: %w", err)
	}

	ctime := info.CreationTime.Nanoseconds()
	mtime := info.LastWriteTime.Nanoseconds()

	return statData{
		ctimeSec: uint32(ctime / 1e9), ctimeNsec: uint32(ctime % 1e9), //nolint:gosec // index truncates
		mtimeSec: uint32(mtime / 1e9), mtimeNsec: uint32(mtime % 1e9), //nolint:gosec
		dev: 0, ino: 0, uid: 0, gid: 0,
		size: uint32(int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow)), //nolint:gosec
	}, nil
}

// statDataOfFile returns the fields that Git for Windows records for a file.
func statDataOfFile(info os.FileInfo) statData {
	// Fallback when only FileInfo is available: ModTime for both ctime and mtime.
	// Git for Windows uses creation time as ctime; prefer [statDataOfHandle].
	mtime := info.ModTime()

	return statData{
		ctimeSec: uint32(mtime.Unix()), ctimeNsec: uint32(mtime.Nanosecond()), //nolint:gosec
		mtimeSec: uint32(mtime.Unix()), mtimeNsec: uint32(mtime.Nanosecond()), //nolint:gosec
		dev: 0, ino: 0, uid: 0, gid: 0, size: uint32(info.Size()), //nolint:gosec
	}
}
