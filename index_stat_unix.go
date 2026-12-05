//go:build darwin || linux

package main

import "golang.org/x/sys/unix" //nolint:depguard // Stat_t for index fields

// statDataOf returns the fields that git records for a file, truncated to 32 bits
// as fill_stat_data does (statinfo.c).
//
//nolint:gosec // The truncation is the point: the index has 32 bits for each field.
func statDataOf(stat *unix.Stat_t) statData {
	return statData{
		ctimeSec: uint32(stat.Ctim.Sec), ctimeNsec: uint32(stat.Ctim.Nsec),
		mtimeSec: uint32(stat.Mtim.Sec), mtimeNsec: uint32(stat.Mtim.Nsec),
		dev: uint32(stat.Dev), ino: uint32(stat.Ino), uid: stat.Uid, gid: stat.Gid, size: uint32(stat.Size),
	}
}
