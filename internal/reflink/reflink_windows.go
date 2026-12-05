package reflink

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows" //nolint:depguard // the only dependency for clone syscalls; the default depguard list denies every non-stdlib import
)

// Supported reports whether this build has a clone primitive. When it is
// false, every clone fails with an error that [IsUnsupported] recognizes.
//
// On Windows the primitive is FSCTL_DUPLICATE_EXTENTS_TO_FILE, which ReFS and
// Dev Drive volumes implement. A volume without it fails each clone with an
// error that [IsUnsupported] recognizes, and the caller stops seeding.
const Supported = true

const (
	fsctlDuplicateExtentsToFile = 0x00098344
	fsctlSetSparse              = 0x000900c4
)

type duplicateExtentsData struct {
	FileHandle       windows.Handle
	SourceFileOffset int64
	TargetFileOffset int64
	ByteCount        int64
}

var (
	modkernel32           = windows.NewLazySystemDLL("kernel32.dll")
	procGetDiskFreeSpaceW = modkernel32.NewProc("GetDiskFreeSpaceW")
)

// CloneFile creates name in dstDir and clones the open file src into it with
// FSCTL_DUPLICATE_EXTENTS_TO_FILE. It never falls back to a full copy of the
// file's data when the volume can't share blocks: that failure is reported as
// unsupported. A trailing partial cluster, which the ioctl can't express, is
// written from src after the shared extents; it is at most one cluster minus
// one byte.
//
// The file is created exclusively, so the call fails when name exists and
// leaves that file alone. perm is accepted for API parity with the Unix
// clones; Windows ignores Unix permission bits on ordinary files. If the
// clone fails, the new file is removed.
//
// The clone gets src's modification time, as clonefile(2) gives one on macOS
// and as the Linux clone does after FICLONE. Without that, an index that
// records the clone's mtime treats it as racy for the next second.
func CloneFile(src, dstDir *os.File, name string, perm os.FileMode) error {
	err := checkName(name)
	if err != nil {
		return err
	}

	return withFDs(src, dstDir, func(srcFD, _ int) error {
		return cloneFile(windows.Handle(srcFD), dstDir.Name(), name, perm)
	})
}

func cloneFile(srcHandle windows.Handle, dirPath, name string, _ os.FileMode) error {
	info, err := readFileStandardInfo(srcHandle)
	if err != nil {
		return fmt.Errorf("reflink: stat the source of %q: %w", name, err)
	}
	if info.Directory != 0 {
		return fmt.Errorf("reflink: %w: %q is a directory", errUnsupported, name)
	}

	size := info.EndOfFile
	dstPath := filepath.Join(dirPath, name)

	dst, err := os.OpenFile(dstPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o666) //nolint:gosec // exclusive create under the caller's directory
	if err != nil {
		return fmt.Errorf("reflink: create %q: %w", name, err)
	}

	err = cloneInto(windows.Handle(dst.Fd()), srcHandle, size, name)

	closeErr := dst.Close()
	if err == nil && closeErr != nil {
		err = fmt.Errorf("reflink: close %q: %w", name, closeErr)
	}

	if err == nil {
		return nil
	}

	unlinkErr := os.Remove(dstPath)
	if unlinkErr != nil && !errors.Is(unlinkErr, os.ErrNotExist) {
		err = errors.Join(err, fmt.Errorf("reflink: remove %q: %w", name, unlinkErr))
	}

	return err
}

func cloneInto(dst, src windows.Handle, size int64, name string) error {
	if size < 0 {
		return fmt.Errorf("reflink: %q: negative size", name)
	}

	if size > 0 {
		// Mark the destination sparse before sizing it. Without that, ReFS
		// allocates a private copy of the whole file even when the subsequent
		// duplicate-extents call succeeds and preserves CoW semantics.
		err := setSparse(dst)
		if err != nil {
			return wrapCloneErr(fmt.Errorf("reflink: set sparse on %q: %w", name, err))
		}

		err = setEndOfFile(dst, size)
		if err != nil {
			return wrapCloneErr(fmt.Errorf("reflink: set size of %q: %w", name, err))
		}

		cluster, err := clusterSize(dst)
		if err != nil {
			return wrapCloneErr(fmt.Errorf("reflink: cluster size for %q: %w", name, err))
		}

		aligned := size - (size % int64(cluster))
		if aligned > 0 {
			err = duplicateExtents(dst, src, aligned)
			if err != nil {
				return wrapCloneErr(fmt.Errorf("reflink: duplicate extents %q: %w", name, err))
			}
		}

		if size > aligned {
			err = copyFileRange(dst, src, aligned, size-aligned)
			if err != nil {
				return fmt.Errorf("reflink: copy tail of %q: %w", name, err)
			}
		}
	}

	return copyMtime(dst, src, name)
}

func setSparse(h windows.Handle) error {
	var returned uint32
	return windows.DeviceIoControl(h, fsctlSetSparse, nil, 0, nil, 0, &returned, nil)
}

func setEndOfFile(h windows.Handle, size int64) error {
	return windows.SetFileInformationByHandle(
		h,
		windows.FileEndOfFileInfo,
		(*byte)(unsafe.Pointer(&size)),
		uint32(unsafe.Sizeof(size)),
	)
}

func duplicateExtents(dst, src windows.Handle, count int64) error {
	data := duplicateExtentsData{
		FileHandle:       src,
		SourceFileOffset: 0,
		TargetFileOffset: 0,
		ByteCount:        count,
	}

	var returned uint32

	return windows.DeviceIoControl(
		dst,
		fsctlDuplicateExtentsToFile,
		(*byte)(unsafe.Pointer(&data)),
		uint32(unsafe.Sizeof(data)),
		nil,
		0,
		&returned,
		nil,
	)
}

func copyFileRange(dst, src windows.Handle, offset, length int64) error {
	buf := make([]byte, length)

	var read uint32
	var ovRead windows.Overlapped
	ovRead.Offset = uint32(offset)
	ovRead.OffsetHigh = uint32(uint64(offset) >> 32)

	err := windows.ReadFile(src, buf, &read, &ovRead)
	if err != nil {
		return err
	}
	if int64(read) != length {
		return io.ErrUnexpectedEOF
	}

	var written uint32
	var ovWrite windows.Overlapped
	ovWrite.Offset = uint32(offset)
	ovWrite.OffsetHigh = uint32(uint64(offset) >> 32)

	err = windows.WriteFile(dst, buf, &written, &ovWrite)
	if err != nil {
		return err
	}
	if int64(written) != length {
		return io.ErrShortWrite
	}

	return nil
}

func copyMtime(dst, src windows.Handle, name string) error {
	var ctime, atime, mtime windows.Filetime

	err := windows.GetFileTime(src, &ctime, &atime, &mtime)
	if err != nil {
		return fmt.Errorf("reflink: get time of the source of %q: %w", name, err)
	}

	err = windows.SetFileTime(dst, nil, nil, &mtime)
	if err != nil {
		return fmt.Errorf("reflink: set mtime of %q: %w", name, err)
	}

	return nil
}

type winFileStandardInfo struct {
	AllocationSize int64
	EndOfFile      int64
	NumberOfLinks  uint32
	DeletePending  uint32
	Directory      uint32
}

func readFileStandardInfo(h windows.Handle) (winFileStandardInfo, error) {
	var info winFileStandardInfo

	err := windows.GetFileInformationByHandleEx(
		h,
		windows.FileStandardInfo,
		(*byte)(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	)

	return info, err
}

func clusterSize(h windows.Handle) (uint32, error) {
	buf := make([]uint16, windows.MAX_LONG_PATH)

	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
	if err != nil {
		return 0, err
	}
	if n == 0 || n >= uint32(len(buf)) {
		return 0, errUnsupported
	}

	path := windows.UTF16ToString(buf[:n])
	root := volumeRoot(path)
	if root == "" {
		return 0, errUnsupported
	}

	rootPtr, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return 0, err
	}

	var sectorsPerCluster, bytesPerSector, nFree, nTotal uint32

	r1, _, e1 := procGetDiskFreeSpaceW.Call(
		uintptr(unsafe.Pointer(rootPtr)),
		uintptr(unsafe.Pointer(&sectorsPerCluster)),
		uintptr(unsafe.Pointer(&bytesPerSector)),
		uintptr(unsafe.Pointer(&nFree)),
		uintptr(unsafe.Pointer(&nTotal)),
	)
	if r1 == 0 {
		if e1 != nil && e1 != syscall.Errno(0) {
			return 0, e1
		}

		return 0, errUnsupported
	}

	size := sectorsPerCluster * bytesPerSector
	if size == 0 {
		return 0, errUnsupported
	}

	return size, nil
}

func volumeRoot(path string) string {
	path = strings.TrimPrefix(path, `\\?\`)
	path = strings.TrimPrefix(path, `\??\`)
	if len(path) >= 2 && path[1] == ':' {
		return strings.ToUpper(path[:1]) + `:\`
	}

	return ""
}

// CloneDir always fails on Windows, which has no directory clone. The caller
// clones files one by one.
func CloneDir(_, _ *os.File, name string) error {
	err := checkName(name)
	if err != nil {
		return err
	}

	return errUnsupported
}

func wrapCloneErr(err error) error {
	if isUnsupportedErrno(err) {
		return fmt.Errorf("%w: %w", errUnsupported, err)
	}

	return err
}

func isUnsupportedErrno(err error) bool {
	return errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, windows.ERROR_INVALID_FUNCTION) ||
		errors.Is(err, windows.ERROR_NOT_SAME_DEVICE) ||
		errors.Is(err, windows.Errno(1)) ||
		errors.Is(err, windows.Errno(50))
}
