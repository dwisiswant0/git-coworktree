package reflink

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows" //nolint:depguard // MoveFileEx for a rename that can't replace
)

// RenameNoReplace renames the entry oldName to newName inside dir, and fails
// with an exists error, changing nothing, when newName exists.
//
// It uses MoveFileExW without MOVEFILE_REPLACE_EXISTING. When newName exists
// the call fails with ERROR_ALREADY_EXISTS. A sharing violation is returned as
// is, so the caller can retry or fall back.
func RenameNoReplace(dir *os.File, oldName, newName string) error {
	err := checkName(oldName)
	if err != nil {
		return err
	}

	err = checkName(newName)
	if err != nil {
		return err
	}

	from := filepath.Join(dir.Name(), oldName)
	to := filepath.Join(dir.Name(), newName)

	err = windows.MoveFileEx(windows.StringToUTF16Ptr(from), windows.StringToUTF16Ptr(to), 0)
	if err != nil {
		if errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_FILE_EXISTS) {
			return fmt.Errorf("reflink: rename %q to %q: %w", oldName, newName, os.ErrExist)
		}

		return fmt.Errorf("reflink: rename %q to %q: %w", oldName, newName, err)
	}

	return nil
}
