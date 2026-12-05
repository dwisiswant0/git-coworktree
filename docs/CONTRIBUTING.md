# Contributing

## Reflink tests

`internal/reflink` tests need real filesystems, so some of them skip until I set them up.

| Platform | Needs | Tests |
|---|---|---|
| macOS | Nothing, if `TMPDIR` is on APFS | File and directory clones |
| Linux | Loop mounts, set up below | File clones on XFS and btrfs, "unsupported" on ext4 and tmpfs |
| Windows | ReFS / Dev Drive for clones; NTFS (or similar) for "unsupported" | File clones on ReFS / Dev Drive; "unsupported" elsewhere |

Run them with:

```sh
go test -race ./internal/reflink
```

### macOS: APFS

The default `TMPDIR` is on APFS. The tests skip, naming the filesystem, when `TMPDIR` isn't.

### Windows: ReFS / Dev Drive and NTFS

Block cloning needs ReFS or a Dev Drive volume, and the source and destination must be on the same volume. GitHub-hosted Windows runners are NTFS, so CI only exercises the "unsupported" path there.

Point the same variables as on Linux at directories on the right volumes:

| Variable | Directories on | Checks |
|---|---|---|
| `COWORKTREE_TEST_REFLINK_DIRS` | ReFS or Dev Drive | The clone has the same content, and mutating the source leaves the clone unchanged. A large clone should not consume a full private copy of the bytes. |
| `COWORKTREE_TEST_NOREFLINK_DIRS` | NTFS (or another volume without block cloning) | The clone fails with an "unsupported" error and leaves no file behind. |

```powershell
# Example on a machine with a Dev Drive or ReFS volume at R: and NTFS at E:
$env:COWORKTREE_TEST_REFLINK_DIRS = 'R:\cowork-reflink-tests'
$env:COWORKTREE_TEST_NOREFLINK_DIRS = 'E:\coworktree-verify\ntfs-reflink-tests'
go test -race ./internal/reflink
```

`RenameNoReplace` and `Supported` do not need those variables.

### Linux: loop mounts

I need `xfsprogs`, `btrfs-progs` and `e2fsprogs` (which also ships `filefrag`). On Debian or Ubuntu:

```sh
sudo apt-get install xfsprogs btrfs-progs e2fsprogs
```

The images are sparse files, and `mkfs` writes to them as a regular user. `mount`, `chown` and `umount` need `sudo`. The `chown` hands each mount to me, so the tests run without root. 512 MiB is above the 300 MiB minimum that recent `mkfs.xfs` enforces.

```sh
base=$HOME/reflink-test
mkdir -p "$base"/{img,xfs,btrfs,ext4,tmpfs}

truncate -s 512M "$base"/img/{xfs,btrfs,ext4}.img
mkfs.xfs -q -m reflink=1 "$base/img/xfs.img"
mkfs.btrfs -q "$base/img/btrfs.img"
mkfs.ext4 -q -F "$base/img/ext4.img"

for fs in xfs btrfs ext4; do
	sudo mount -o loop "$base/img/$fs.img" "$base/$fs"
done
sudo mount -t tmpfs -o size=256m tmpfs "$base/tmpfs"

sudo chown "$(id -u):$(id -g)" "$base"/{xfs,btrfs,ext4,tmpfs}
```

Check that XFS has reflink on:

```sh
xfs_info "$base/xfs" | grep -o 'reflink=[01]'
```

The tests read two variables, each a list of directories separated like `PATH`. They skip a test whose variable is unset.

| Variable | Directories on | Checks |
|---|---|---|
| `COWORKTREE_TEST_REFLINK_DIRS` | Filesystems with reflink: XFS with `reflink=1`, btrfs | The clone has the same content, and `filefrag -v` marks both files' extents as shared. The shared-extent check is skipped when `filefrag` is missing. |
| `COWORKTREE_TEST_NOREFLINK_DIRS` | Filesystems without it: ext4, tmpfs | The clone fails with an "unsupported" error and leaves no file behind. |

```sh
export COWORKTREE_TEST_REFLINK_DIRS="$base/xfs:$base/btrfs"
export COWORKTREE_TEST_NOREFLINK_DIRS="$base/ext4:$base/tmpfs"
go test -race ./internal/reflink
```

Each test makes its own directory under the ones listed and removes it afterwards.

To tear down:

```sh
for fs in xfs btrfs ext4 tmpfs; do sudo umount "$base/$fs"; done
rm -rf "$base"
```

## Parity tests

The root package's tests run each scenario through native `git worktree add` and through `git coworktree add` on identical repositories, and require the same result. They clone wherever `TMPDIR` is, so that filesystem decides what they exercise: APFS, XFS and btrfs clone, while ext4 and tmpfs take the "unsupported" path.

```sh
go test -race .
```

On Linux, I run them once per loop mount from [Linux: loop mounts](#linux-loop-mounts):

```sh
for fs in xfs btrfs ext4 tmpfs; do
	mkdir -p "$base/$fs/tmp"
	TMPDIR="$base/$fs/tmp" go test -race -count=1 .
done
```

### Across filesystems

Two tests need a directory on a filesystem other than the one holding `TMPDIR`, named by `COWORKTREE_TEST_XDEV_DIR`, and skip when it's unset. A parity scenario puts the new worktree there, where it must behave exactly like native, without clones. `TestIncludeAcrossFilesystems` checks that `add` copies the `.worktreeinclude` entries there and prints the one copy notice.

On Linux, any other loop mount works:

```sh
mkdir -p "$base/ext4/xdev"
TMPDIR="$base/xfs/tmp" COWORKTREE_TEST_XDEV_DIR="$base/ext4/xdev" go test -race -run 'TestAddParity|TestIncludeAcrossFilesystems' .
```

On macOS, I use a small HFS+ disk image, because HFS+ has no clone support. `-nobrowse` keeps it out of Finder and Spotlight. The script's `trap` detaches and deletes the image when the test fails or I interrupt it.

```sh
#!/bin/sh
set -eu

work=$(mktemp -d)
mnt=$work/mnt
mkdir "$mnt"

cleanup() {
	hdiutil detach "$mnt" -force >/dev/null 2>&1 || true
	rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

hdiutil create -size 64m -fs HFS+ -volname coworktree-hfs "$work/hfs.dmg" >/dev/null
hdiutil attach -nobrowse -mountpoint "$mnt" "$work/hfs.dmg" >/dev/null

COWORKTREE_TEST_XDEV_DIR="$mnt" go test -race -run 'TestAddParity|TestIncludeAcrossFilesystems' .
```

If a run is killed with `SIGKILL`, the trap doesn't run. Find the leftover with `mount | grep coworktree-hfs`, and detach it with `hdiutil detach <mountpoint> -force`.
