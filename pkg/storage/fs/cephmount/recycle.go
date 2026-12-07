// Copyright 2018-2026 CERN
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// In applying this license, CERN does not waive the privileges and immunities
// granted to it by virtue of its status as an Intergovernmental Organization
// or submit itself to any jurisdiction.

package cephmount

import (
	"cmp"
	"context"
	"fmt"
	iofs "io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	typepb "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/storage"
	"github.com/pkg/errors"
	"github.com/pkg/xattr"
	"golang.org/x/sys/unix"
)

const (
	// The folder of the recycle bins, RecycleLevel folders above the space roots.
	recycleDir = ".recycle"
	// Everyone can move items in, but only root can list them.
	recycleDirPerms = 0o753
	// The day folders below the recycle bin of a space, in UTC.
	recycleDayDirs = "2006/01/02"
	// The first segment of a key: one day, or the first and last day of a listing.
	recycleKeyDay = "20060102"
)

// recycleBin returns the recycle bin of a space: <parent>/<space>/.recycle for the
// space <parent>/<space> with RecycleLevel 0, <parent>/.recycle/<space> with 1, and
// .recycle above it for a higher level.
func (fs *cephmountfs) recycleBin(spaceRoot string) string {
	parts := strings.Split(spaceRoot, string(filepath.Separator))
	depth := max(fs.conf.SpaceDepth-fs.conf.RecycleLevel, 0)
	return filepath.Join(filepath.Join(parts[:depth]...), recycleDir, filepath.Join(parts[depth:]...))
}

// inRecycle reports whether a chroot-relative path is in a recycle bin, which is
// RecycleLevel levels above the space roots.
func (fs *cephmountfs) inRecycle(chrootPath string) bool {
	parts := strings.Split(chrootPath, string(filepath.Separator))
	depth := max(fs.conf.SpaceDepth-fs.conf.RecycleLevel, 0)
	return len(parts) > depth && parts[depth] == recycleDir
}

// moveToRecycle moves path to the recycle bin of its space, in YYYY/MM/DD/<path in the space>.
// The date is in UTC, so that Reva and the Samba VFS plugin use the same day folder.
func (fs *cephmountfs) moveToRecycle(ctx context.Context, path string) error {
	spaceRoot := "."
	if root, ok := fs.spaceRootFor(path); ok {
		spaceRoot = root
	}
	rel, err := filepath.Rel(spaceRoot, path)
	if err != nil {
		return err
	}
	bin := fs.recycleBin(spaceRoot)
	target := filepath.Join(bin, time.Now().UTC().Format(recycleDayDirs), rel)
	if err := fs.createRecycleDirs(bin, filepath.Dir(target)); err != nil {
		return errors.Wrap(err, "cephmount: failed to create the recycle bin folders")
	}

	// Not Stat: a symlink to a folder must be moved as a link, not merged.
	info, err := fs.rootFS.Lstat(path)
	if err != nil {
		return err
	}
	return fs.recycleEntry(ctx, path, info, target)
}

// createRecycleDirs creates the missing folders of dir, a folder in bin, as root,
// so that a user who deletes an item first does not own a folder that others
// delete into. No symlink is followed: users put symlinks in the bin by deleting
// them, and root must not create folders where they point.
func (fs *cephmountfs) createRecycleDirs(bin, dir string) error {
	root, err := unix.Open(fs.chrootDir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: fs.chrootDir, Err: err}
	}
	defer unix.Close(root)

	parts := strings.Split(bin, string(filepath.Separator))
	depth := max(fs.conf.SpaceDepth-fs.conf.RecycleLevel, 0)
	p := filepath.Join(parts[:depth]...)
	rel, err := filepath.Rel(p, dir)
	if err != nil {
		return err
	}
	for i, part := range strings.Split(rel, string(filepath.Separator)) {
		p = filepath.Join(p, part)
		info, err := fs.rootFS.Lstat(p)
		if os.IsNotExist(err) {
			err = fs.rootFS.Mkdir(p, recycleDirPerms)
			if err == nil {
				// Mkdir applies the umask, which removes the write bit for others. Not
				// Chmod, which follows a symlink put in place of the folder since the Mkdir.
				fd, err := unix.Openat2(root, p, &unix.OpenHow{Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS})
				if err != nil {
					return &os.PathError{Op: "openat2", Path: p, Err: err}
				}
				// The folder takes the default ACL of its parent. The users in it could
				// list the bin, and the mask that Fchmod sets stops them moving items in.
				for _, name := range []string{xattrACLAccess, xattrACLDefault} {
					if err := unix.Fremovexattr(fd, name); err != nil && !errors.Is(err, unix.ENODATA) && !errors.Is(err, unix.EOPNOTSUPP) {
						unix.Close(fd)
						return &os.PathError{Op: "removexattr", Path: p, Err: err}
					}
				}
				err = unix.Fchmod(fd, recycleDirPerms)
				unix.Close(fd)
				if err != nil {
					return &os.PathError{Op: "fchmod", Path: p, Err: err}
				}
				continue
			}
			if os.IsExist(err) {
				info, err = fs.rootFS.Lstat(p)
			}
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return errors.New("cephmount: " + p + " in the recycle bin is not a folder")
		}
		// The bin and its folders down to the bin of the space must not be a user's
		// folder. Reva runs as root.
		if i < len(parts)-depth && info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
			return errors.New("cephmount: " + p + " is not owned by root")
		}
	}
	return nil
}

// recycleEntry moves src to target as the user. If target is a folder and src
// too, their content is merged. Any other item at target is a collision, and
// src gets the suffix .<inode>.
func (fs *cephmountfs) recycleEntry(ctx context.Context, src string, info os.FileInfo, target string) error {
	existing, err := fs.rootFS.Lstat(target)
	if os.IsNotExist(err) {
		if err = fs.renameNoReplace(ctx, src, target, true); !errors.Is(err, unix.EEXIST) {
			return err
		}
		// A second round if another delete put the same path in the bin meanwhile.
		existing, err = fs.rootFS.Lstat(target)
	}
	switch {
	case err != nil:
		return err
	case info.IsDir() && existing.IsDir():
		return fs.mergeIntoRecycle(ctx, src, target)
	}

	// rename(2) replaces an existing file without an error, so check the new name too.
	target += "." + strconv.FormatUint(info.Sys().(*syscall.Stat_t).Ino, 10)
	if _, err := fs.rootFS.Lstat(target); err == nil {
		return errtypes.AlreadyExists("cephmount: " + target + " is already in the recycle bin")
	} else if !os.IsNotExist(err) {
		return err
	}
	return fs.renameNoReplace(ctx, src, target, true)
}

// renameNoReplace renames src to target, as the user if asUser, and as root
// otherwise. The bin folders are write-only for users, but os.Root opens each
// folder of a path, which needs read access. O_PATH needs only search access, and
// RESOLVE_BENEATH keeps both paths inside the mount, as os.Root does. Only the source
// of a delete can go through a symlink. Root follows no symlink: after the access
// check, a user can change a folder of the path into one. A force restore must not
// move a live item aside through a symlink, because the restore then fails. In the
// bin, the path to target has no symlinks, as createRecycleDirs checked.
func (fs *cephmountfs) renameNoReplace(ctx context.Context, src, target string, asUser bool) error {
	// The callback opens the mount itself: after a cancel, Execute returns while
	// the callback can still run.
	rename := func() error {
		root, err := unix.Open(fs.chrootDir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return &os.PathError{Op: "open", Path: fs.chrootDir, Err: err}
		}
		defer unix.Close(root)

		how := &unix.OpenHow{Flags: unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS}
		srcHow := *how
		if asUser && fs.inRecycle(target) {
			srcHow.Resolve = unix.RESOLVE_BENEATH
		}
		srcDir, err := unix.Openat2(root, filepath.Dir(src), &srcHow)
		if err != nil {
			return &os.PathError{Op: "openat2", Path: filepath.Dir(src), Err: err}
		}
		defer unix.Close(srcDir)
		targetDir, err := unix.Openat2(root, filepath.Dir(target), how)
		if err != nil {
			return &os.PathError{Op: "openat2", Path: filepath.Dir(target), Err: err}
		}
		defer unix.Close(targetDir)
		err = unix.Renameat2(srcDir, filepath.Base(src), targetDir, filepath.Base(target), unix.RENAME_NOREPLACE)
		if err == unix.EINVAL {
			// Not all file systems support RENAME_NOREPLACE. The caller checked that target is free.
			err = unix.Renameat(srcDir, filepath.Base(src), targetDir, filepath.Base(target))
		}
		if err != nil {
			return &os.LinkError{Op: "renameat", Old: src, New: target, Err: err}
		}
		return nil
	}
	if asUser {
		return fs.executeOnUserThread(ctx, rename)
	}
	return rename()
}

// mergeIntoRecycle walks only the folders that exist on both sides. Everything
// else is moved with one rename.
func (fs *cephmountfs) mergeIntoRecycle(ctx context.Context, src, target string) error {
	entries, err := fs.readDirectoryAsUser(ctx, src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := fs.recycleEntry(ctx, filepath.Join(src, e.Name()), e, filepath.Join(target, e.Name())); err != nil {
			return err
		}
	}
	return fs.removeAsUser(ctx, src)
}

// ListRecycle lists one folder of the recycle bin of the space at basePath. A
// folder key is <first day>-<last day>/<original path>, also for one day, and
// covers the folders with that original path in each day of the range. Any other
// key is <day>/<path in the day folder>, one item of one day. Without a key, the
// root is listed for the days from and to, or for today. A file is one item per
// deletion, and a folder is merged over the days, so that the user sees one tree.
func (fs *cephmountfs) ListRecycle(ctx context.Context, basePath, key, relativePath string, from, to *typepb.Timestamp) ([]*provider.RecycleItem, error) {
	fs.logOperation(ctx, "ListRecycle", path.Join(basePath, key, relativePath))

	spaceRoot, bin, err := fs.spaceRecycle(ctx, basePath, unix.R_OK|unix.X_OK)
	if err != nil {
		return nil, err
	}

	var first, last, rel string
	folderKey := true
	// The storage provider gives the root as an empty key with relativePath "/".
	if key != "" {
		if first, last, rel, folderKey, err = parseRecycleKey(path.Join(key, relativePath)); err != nil {
			return nil, err
		}
	} else {
		first = time.Now().UTC().Format(recycleKeyDay)
		last, rel = first, "."
		if from != nil && to != nil {
			first = time.Unix(int64(from.Seconds), 0).UTC().Format(recycleKeyDay)
			last = time.Unix(int64(to.Seconds), 0).UTC().Format(recycleKeyDay)
		}
	}

	days, err := fs.recycleDays(bin, first, last)
	if err != nil {
		return nil, errors.Wrap(err, "cephmount: failed to read the recycle bin")
	}
	var items []*provider.RecycleItem
	folders := map[string]*provider.RecycleItem{}
	for _, day := range days {
		dayDir := filepath.Join(bin, day)
		original := rel
		var dirs []string
		if folderKey {
			if dirs, err = fs.recycleFolders(dayDir, rel); err != nil {
				return nil, err
			}
		} else {
			dir := filepath.Join(dayDir, rel)
			// Root reads the bin, thus a deleted symlink in the key must not lead it to another folder.
			if through, err := fs.throughSymlink(dir); err != nil {
				return nil, err
			} else if !through {
				dirs = []string{dir}
			}
			original = fs.originalPath(dayDir, rel)
		}
		parent := filepath.Join(spaceRoot, original)

		for _, dir := range dirs {
			entries, err := iofs.ReadDir(fs.rootFS.FS(), dir)
			if errors.Is(err, iofs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				continue
			}
			if err != nil {
				return nil, errors.Wrap(err, "cephmount: failed to read the recycle bin")
			}
			inDay, err := filepath.Rel(dayDir, dir)
			if err != nil {
				return nil, err
			}

			for _, e := range entries {
				info, err := e.Info()
				if errors.Is(err, iofs.ErrNotExist) {
					continue // purged since the read
				}
				if err != nil {
					return nil, errors.Wrap(err, "cephmount: failed to read the recycle bin")
				}
				name := withoutSuffix(e.Name(), info)
				deleted := uint64(info.Sys().(*syscall.Stat_t).Ctim.Sec)
				if !info.IsDir() {
					items = append(items, &provider.RecycleItem{
						Type:         provider.ResourceType_RESOURCE_TYPE_FILE,
						Key:          path.Join(strings.ReplaceAll(day, "/", ""), inDay, e.Name()),
						Ref:          &provider.Reference{Path: fs.fromChroot(filepath.Join(parent, name))},
						Size:         uint64(info.Size()),
						DeletionTime: &typepb.Timestamp{Seconds: deleted},
					})
					continue
				}

				// Later deletes of the same day can add to a folder, which its rctime reflects.
				itemPath := filepath.Join(dir, e.Name())
				if sec, ok := rctimeSeconds(fs.recursiveCtime(ctx, filepath.Join(fs.chrootDir, itemPath))); ok && sec > deleted {
					deleted = sec
				}
				size := fs.directorySize(itemPath)
				if f, ok := folders[name]; ok {
					f.Size += size
					if deleted > f.DeletionTime.Seconds {
						f.DeletionTime.Seconds = deleted
					}
					continue
				}
				f := &provider.RecycleItem{
					Type:         provider.ResourceType_RESOURCE_TYPE_CONTAINER,
					Key:          path.Join(first+"-"+last, original, name),
					Ref:          &provider.Reference{Path: fs.fromChroot(filepath.Join(parent, name))},
					Size:         size,
					DeletionTime: &typepb.Timestamp{Seconds: deleted},
					Opaque: &typepb.Opaque{Map: map[string]*typepb.OpaqueEntry{
						storage.RecycleItemBrowsable: {Decoder: "plain", Value: []byte("true")},
					}},
				}
				folders[name] = f
				items = append(items, f)
			}
		}
	}
	return items, nil
}

// recycleFolders returns the folders in dayDir whose original path is rel. A
// folder that collided with a file has the suffix, and a path can be deleted as
// a folder more than once a day. Only folders match, thus no symlink is followed.
// The newest comes first.
func (fs *cephmountfs) recycleFolders(dayDir, rel string) ([]string, error) {
	if rel == "." {
		return []string{dayDir}, nil
	}
	type folder struct {
		path  string
		ctime syscall.Timespec
	}
	folders := []folder{{path: dayDir}}
	for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
		var next []folder
		for _, dir := range folders {
			entries, err := iofs.ReadDir(fs.rootFS.FS(), dir.path)
			if errors.Is(err, iofs.ErrNotExist) {
				continue // restored or purged since the read
			}
			if err != nil {
				return nil, errors.Wrap(err, "cephmount: failed to read the recycle bin")
			}
			for _, e := range entries {
				if !e.IsDir() || (e.Name() != part && !strings.HasPrefix(e.Name(), part+".")) {
					continue
				}
				info, err := e.Info()
				if errors.Is(err, iofs.ErrNotExist) {
					continue
				}
				if err != nil {
					return nil, errors.Wrap(err, "cephmount: failed to read the recycle bin")
				}
				if withoutSuffix(e.Name(), info) == part {
					next = append(next, folder{filepath.Join(dir.path, e.Name()), info.Sys().(*syscall.Stat_t).Ctim})
				}
			}
		}
		folders = next
	}
	// As in mergeFromRecycle: of the copies of a path, a restore puts back the first.
	slices.SortFunc(folders, func(a, b folder) int {
		return cmp.Or(cmp.Compare(b.ctime.Sec, a.ctime.Sec), cmp.Compare(b.ctime.Nsec, a.ctime.Nsec))
	})
	dirs := make([]string, len(folders))
	for i, f := range folders {
		dirs[i] = f.path
	}
	return dirs, nil
}

// spaceRecycle returns the space root at basePath and its recycle bin. Reva uses
// the bin as root, thus the user must have the access of mode to the space: read
// to list the bin, as on EOS, and write to restore from it.
func (fs *cephmountfs) spaceRecycle(ctx context.Context, basePath string, mode uint32) (spaceRoot, bin string, err error) {
	if _, ok := externalUser(ctx); ok {
		return "", "", errtypes.PermissionDenied("cephmount: external accounts cannot use the recycle bin")
	}

	spaceRoot = fs.toChroot(basePath)
	depth := 0
	if spaceRoot != "." {
		depth = len(strings.Split(spaceRoot, string(filepath.Separator)))
	}
	if depth != fs.conf.SpaceDepth || fs.inRecycle(spaceRoot) {
		return "", "", errtypes.BadRequest("cephmount: " + basePath + " is not a space root")
	}

	allowed, err := fs.executeAsUser(ctx, func() (any, error) {
		return canAccess(filepath.Join(fs.chrootDir, spaceRoot), mode), nil
	})
	if err != nil {
		return "", "", err
	}
	if !allowed.(bool) {
		return "", "", errtypes.PermissionDenied("cephmount: not enough access to the recycle bin of " + basePath)
	}
	return spaceRoot, fs.recycleBin(spaceRoot), nil
}

// parseRecycleKey splits a key into its first and last day, and the path in the
// day folders. A folder key, with a range of days, has the original path.
func parseRecycleKey(key string) (first, last, rel string, folder bool, err error) {
	scope, rel, _ := strings.Cut(key, "/")
	first, last, folder = strings.Cut(scope, "-")
	if !folder {
		last = first
	}
	if rel == "" {
		rel = "."
	}
	_, errFirst := time.Parse(recycleKeyDay, first)
	_, errLast := time.Parse(recycleKeyDay, last)
	if errFirst != nil || errLast != nil || first > last || !filepath.IsLocal(rel) {
		return "", "", "", false, errtypes.BadRequest("cephmount: invalid recycle bin key " + key)
	}
	return first, last, rel, folder, nil
}

// recycleDays returns the day folders of bin from first to last, newest first.
// Only the years and months of the range are read. A folder that cannot be read
// is an error, so that a restore does not report success for a part of the range.
func (fs *cephmountfs) recycleDays(bin, first, last string) ([]string, error) {
	sub, err := iofs.Sub(fs.rootFS.FS(), bin)
	if err != nil {
		return nil, err
	}
	patterns := [...]string{"[0-9][0-9][0-9][0-9]", "[0-9][0-9][0-9][0-9]/[0-9][0-9]", "[0-9][0-9][0-9][0-9]/[0-9][0-9]/[0-9][0-9]"}
	var days []string
	err = iofs.WalkDir(sub, ".", func(p string, e iofs.DirEntry, err error) error {
		// A space without a bin has no days, and the retention job removes old folders.
		if errors.Is(err, iofs.ErrNotExist) {
			return iofs.SkipDir
		}
		if err != nil || p == "." || !e.IsDir() {
			return err
		}
		depth := strings.Count(p, "/")
		day := strings.ReplaceAll(p, "/", "")
		if ok, _ := path.Match(patterns[depth], p); !ok || day < first[:len(day)] || day > last[:len(day)] {
			return iofs.SkipDir
		}
		if depth == len(patterns)-1 {
			days = append(days, p)
			return iofs.SkipDir
		}
		return nil
	})
	slices.Reverse(days)
	return days, err
}

// originalPath removes the collision suffixes from rel, a path in the day folder.
func (fs *cephmountfs) originalPath(day, rel string) string {
	var parts []string
	p := day
	for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
		p = filepath.Join(p, part)
		if info, err := fs.rootFS.Lstat(p); err == nil {
			part = withoutSuffix(part, info)
		}
		parts = append(parts, part)
	}
	return filepath.Join(parts...)
}

// withoutSuffix removes the collision suffix. The suffix is the inode of the item
// itself, so that a name like report.2024 stays as it is. Users see the inode as
// the file id, thus a name like ...<inode> must not become "..", the folder above.
func withoutSuffix(name string, info os.FileInfo) string {
	suffix := "." + strconv.FormatUint(info.Sys().(*syscall.Stat_t).Ino, 10)
	if base, ok := strings.CutSuffix(name, suffix); ok && base != "" && base != "." && base != ".." {
		return base
	}
	return name
}

// RestoreRecycleItem moves the item of key back to its original path, and
// ignores restoreRef, as the eos driver does. A folder key restores the folders
// with its original path from each day of its range, newest first, and never a
// file with that path. Nothing is overwritten: an item that
// collides stays in the bin, and the call returns these items as
// storage.RecycleCollisions. With force, the item that is in the way is renamed
// to <name>.<inode> first, as EOS does.
func (fs *cephmountfs) RestoreRecycleItem(ctx context.Context, basePath, key, relativePath string, restoreRef *provider.Reference, force bool) error {
	fs.logOperation(ctx, "RestoreRecycleItem", path.Join(basePath, key, relativePath))

	spaceRoot, bin, err := fs.spaceRecycle(ctx, basePath, unix.W_OK|unix.X_OK)
	if err != nil {
		return err
	}
	first, last, rel, folderKey, err := parseRecycleKey(path.Join(key, relativePath))
	if err != nil {
		return err
	}
	if rel == "." {
		return errtypes.BadRequest("cephmount: the key " + key + " does not name an item")
	}

	days, err := fs.recycleDays(bin, first, last)
	if err != nil {
		return errors.Wrap(err, "cephmount: failed to read the recycle bin")
	}
	r := &recycleRestore{force: force, spaceRoot: spaceRoot}
	found := false
	for _, day := range days {
		dayDir := filepath.Join(bin, day)
		r.day, r.dayDir = strings.ReplaceAll(day, "/", ""), dayDir
		var srcs []string
		target := filepath.Join(spaceRoot, rel)
		if folderKey {
			if srcs, err = fs.recycleFolders(dayDir, rel); err != nil {
				return err
			}
		} else {
			src, info, err := fs.recycleItem(dayDir, rel)
			if err != nil {
				return err
			}
			if info != nil {
				srcs = []string{src}
			}
			target = filepath.Join(spaceRoot, fs.originalPath(dayDir, rel))
		}

		for _, src := range srcs {
			info, err := fs.rootFS.Lstat(src)
			if err != nil {
				return errors.Wrap(err, "cephmount: failed to read the recycle bin")
			}
			found = true
			if err := fs.restoreEntry(ctx, src, info, target, r); err != nil {
				if _, ok := err.(errtypes.IsPermissionDenied); ok {
					return err
				}
				return errors.Wrap(err, "cephmount: failed to restore "+fs.fromChroot(target))
			}
			fs.removeEmptyRecycleDirs(src, dayDir)
		}
	}

	if !found {
		return errtypes.NotFound("cephmount: no item in the recycle bin for " + path.Join(key, relativePath))
	}
	if len(r.collided) > 0 {
		return r.collided
	}
	return nil
}

// PurgeRecycleItem removes the item of key from the bin for good. A folder key
// removes the folders with its original path from each day of its range, as a
// restore puts them back. A purge needs the same access as a restore, and root
// removes the items, as only root can read the bin.
func (fs *cephmountfs) PurgeRecycleItem(ctx context.Context, basePath, key, relativePath string) error {
	fs.logOperation(ctx, "PurgeRecycleItem", path.Join(basePath, key, relativePath))

	_, bin, err := fs.spaceRecycle(ctx, basePath, unix.W_OK|unix.X_OK)
	if err != nil {
		return err
	}
	first, last, rel, folderKey, err := parseRecycleKey(path.Join(key, relativePath))
	if err != nil {
		return err
	}
	if rel == "." {
		return errtypes.BadRequest("cephmount: the key " + key + " does not name an item")
	}

	days, err := fs.recycleDays(bin, first, last)
	if err != nil {
		return errors.Wrap(err, "cephmount: failed to read the recycle bin")
	}
	found := false
	for _, day := range days {
		dayDir := filepath.Join(bin, day)
		var srcs []string
		if folderKey {
			if srcs, err = fs.recycleFolders(dayDir, rel); err != nil {
				return err
			}
		} else {
			src, info, err := fs.recycleItem(dayDir, rel)
			if err != nil {
				return err
			}
			if info != nil {
				srcs = []string{src}
			}
		}

		for _, src := range srcs {
			found = true
			// os.Root removes a symlink, not its target, and stays in the mount.
			if err := fs.rootFS.RemoveAll(src); err != nil {
				return errors.Wrap(err, "cephmount: failed to purge "+path.Join(key, relativePath))
			}
			fs.removeEmptyRecycleDirs(src, dayDir)
		}
	}

	if !found {
		return errtypes.NotFound("cephmount: no item in the recycle bin for " + path.Join(key, relativePath))
	}
	return nil
}

// EmptyRecycle removes all items from the bin of the space at basePath. It needs
// the same access as a purge. The bin folder stays, as the deletes expect it.
func (fs *cephmountfs) EmptyRecycle(ctx context.Context, basePath string) error {
	fs.logOperation(ctx, "EmptyRecycle", basePath)

	_, bin, err := fs.spaceRecycle(ctx, basePath, unix.W_OK|unix.X_OK)
	if err != nil {
		return err
	}
	entries, err := iofs.ReadDir(fs.rootFS.FS(), bin)
	if errors.Is(err, iofs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errors.Wrap(err, "cephmount: failed to read the recycle bin")
	}
	for _, e := range entries {
		if err := fs.rootFS.RemoveAll(filepath.Join(bin, e.Name())); err != nil {
			return errors.Wrap(err, "cephmount: failed to empty the recycle bin of "+basePath)
		}
	}
	return nil
}

// recycleRestore keeps what one restore did. An older copy of an item that the
// same restore put back stays in the bin, and is not a collision.
type recycleRestore struct {
	force     bool
	spaceRoot string
	// The day folder that is restored, for the key of a collision.
	day, dayDir string
	// The items moved back whole, with all that is below them.
	restored []string
	// The folders made for a restore item by item. Only the folder is from this
	// restore, as another client can add items in it at the same time.
	created  []string
	collided storage.RecycleCollisions
}

// restoreEntry is the reverse of recycleEntry. Root does the move after a check
// that the user can write to the target folder, so that any writer of the space
// can restore an item, whoever deleted or owns it. Only root can list the bin,
// thus root reads it.
func (fs *cephmountfs) restoreEntry(ctx context.Context, src string, info os.FileInfo, target string, r *recycleRestore) error {
	existing, err := fs.rootFS.Lstat(target)
	switch {
	case os.IsNotExist(err):
		if err := fs.createDirectoryAsUser(ctx, filepath.Dir(target), os.FileMode(fs.conf.DirPerms)); err != nil {
			return err
		}
		if err := fs.writableByUser(ctx, filepath.Dir(target)); err != nil {
			return err
		}
		// One move would also restore the older copies of a path, with their suffix.
		if info.IsDir() && fs.holdsCopies(src) {
			if err := fs.createDirectoryAsUser(ctx, target, os.FileMode(fs.conf.DirPerms)); err != nil {
				return err
			}
			r.created = append(r.created, target)
			return fs.mergeFromRecycle(ctx, src, target, r)
		}
		// Before the move, so that a failure leaves the item in the bin, with no old access.
		if err := fs.resetGrants(ctx, src, filepath.Dir(target), info.IsDir()); err != nil {
			return err
		}
		err := fs.renameNoReplace(ctx, src, target, false)
		if errors.Is(err, unix.EEXIST) {
			// Another item got the name since the Lstat.
			return fs.restoreEntry(ctx, src, info, target, r)
		}
		if err != nil {
			return err
		}
		r.restored = append(r.restored, target)
		return nil
	case err != nil:
		return err
	case info.IsDir() && existing.IsDir():
		return fs.mergeFromRecycle(ctx, src, target, r)
	}

	if slices.Contains(r.created, target) || slices.ContainsFunc(r.restored, func(p string) bool {
		return target == p || strings.HasPrefix(target, p+string(filepath.Separator))
	}) {
		return nil
	}

	if r.force {
		if err := fs.writableByUser(ctx, filepath.Dir(target)); err != nil {
			return err
		}
		// In hex, as EOS does. The decimal inode is the collision suffix of the bin, which
		// would remove it when this item is deleted and restored again.
		aside := fmt.Sprintf("%s.%016x", target, existing.Sys().(*syscall.Stat_t).Ino)
		// rename(2) replaces an existing file without an error, so check the new name too.
		if _, err := fs.rootFS.Lstat(aside); err == nil {
			return errtypes.AlreadyExists("cephmount: " + fs.fromChroot(aside) + " already exists")
		} else if !os.IsNotExist(err) {
			return err
		}
		// As the user, so that the kernel checks the rights of the user on the item, such as the sticky bit.
		if err := fs.renameNoReplace(ctx, target, aside, true); err != nil {
			return err
		}
		return fs.restoreEntry(ctx, src, info, target, r)
	}

	// The older copies of a path collide with the same item, thus it is reported once.
	rel, err := filepath.Rel(r.spaceRoot, target)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(r.collided, func(c storage.RecycleCollision) bool { return c.Path == rel }) {
		inDay, err := filepath.Rel(r.dayDir, src)
		if err != nil {
			return err
		}
		r.collided = append(r.collided, storage.RecycleCollision{Key: path.Join(r.day, inDay), Path: rel})
	}
	return nil
}

// holdsCopies reports whether an item below the folder dir has the collision
// suffix. If the bin cannot be read, it reports true: a restore item by item is
// correct in all cases, only slower.
func (fs *cephmountfs) holdsCopies(dir string) bool {
	found := false
	err := iofs.WalkDir(fs.rootFS.FS(), dir, func(p string, e iofs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		if withoutSuffix(e.Name(), info) != e.Name() {
			found = true
			return iofs.SkipAll
		}
		return nil
	})
	return found || err != nil
}

// writableByUser returns PermissionDenied if the user cannot create and remove
// items in dir. Root moves the items, thus the kernel does not check the user.
func (fs *cephmountfs) writableByUser(ctx context.Context, dir string) error {
	writable, err := fs.executeAsUser(ctx, func() (any, error) {
		return canAccess(filepath.Join(fs.chrootDir, dir), unix.W_OK|unix.X_OK), nil
	})
	if err != nil {
		return err
	}
	if !writable.(bool) {
		return errtypes.PermissionDenied("cephmount: no write access to " + fs.fromChroot(dir))
	}
	return nil
}

// mergeFromRecycle restores the content of the folder src into the folder target.
func (fs *cephmountfs) mergeFromRecycle(ctx context.Context, src, target string, r *recycleRestore) error {
	entries, err := iofs.ReadDir(fs.rootFS.FS(), src)
	if err != nil {
		return err
	}
	infos := make([]os.FileInfo, 0, len(entries))
	for _, e := range entries {
		info, err := e.Info()
		if errors.Is(err, iofs.ErrNotExist) {
			continue // restored or purged since the read
		}
		if err != nil {
			return err
		}
		infos = append(infos, info)
	}
	// One folder can hold several deletions of the same path: the newest goes first.
	slices.SortFunc(infos, func(a, b os.FileInfo) int {
		ca, cb := a.Sys().(*syscall.Stat_t).Ctim, b.Sys().(*syscall.Stat_t).Ctim
		return cmp.Or(cmp.Compare(cb.Sec, ca.Sec), cmp.Compare(cb.Nsec, ca.Nsec))
	})

	for _, info := range infos {
		if err := fs.restoreEntry(ctx, filepath.Join(src, info.Name()), info, filepath.Join(target, withoutSuffix(info.Name(), info)), r); err != nil {
			return err
		}
	}
	// Fails if a collision stays in it.
	_ = fs.rootFS.Remove(src)
	return nil
}

// resetGrants removes the ACL entries, the external account grants and the lock of
// path and of all items below it, and applies the named entries of the default ACL
// of the folder parent, as AddGrant applies a grant: to all items, and as default
// entries to folders. Old grants must not come back with a restore: the grants of
// the folder above can have changed since the delete. The mode bits stay the ones
// from before the delete.
func (fs *cephmountfs) resetGrants(ctx context.Context, path, parent string, isDir bool) error {
	fullPath := filepath.Join(fs.chrootDir, path)
	output, err := exec.CommandContext(ctx, "getfacl", "--default", "--omit-header", "--numeric", filepath.Join(fs.chrootDir, parent)).CombinedOutput()
	if err != nil {
		return errors.Wrapf(err, "cephmount: getfacl failed: %s", strings.TrimSpace(string(output)))
	}
	var entries []string
	for line := range strings.Lines(string(output)) {
		// setfacl calculates a new mask, thus an entry gets only the rights that the mask of parent leaves it.
		entry, effective, masked := strings.Cut(line, "#effective:")
		kind, rest, _ := strings.Cut(strings.TrimSpace(entry), ":")
		if id, perms, _ := strings.Cut(rest, ":"); (kind == "user" || kind == "group") && id != "" {
			if masked {
				perms = strings.TrimSpace(effective)
			}
			entries = append(entries, kind+":"+id+":"+perms)
		}
	}

	// One call: a second setfacl right after -b can fail with EINVAL on CephFS.
	// -P, so that root never changes the ACL of the target of a symlink.
	args := []string{"-R", "-P", "-b"}
	if len(entries) > 0 {
		args = append(args, "-m", strings.Join(entries, ","))
		if isDir {
			args = append(args, "-m", "d:"+strings.Join(entries, ",d:"))
		}
	}
	if err := fs.runSetfacl(ctx, append(args, fullPath), fullPath); err != nil {
		return err
	}
	return filepath.WalkDir(fullPath, func(p string, _ iofs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		names, err := xattr.LList(p)
		if err != nil {
			return err
		}
		for _, name := range names {
			if name == xattrLock || strings.HasPrefix(name, xattrExtShare) {
				if err := xattr.LRemove(p, name); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// recycleItem returns the item rel in a day folder, with no info if it is not
// there. The item can be a symlink, but no folder above it can: root changes the
// item, and must not be led to another folder.
func (fs *cephmountfs) recycleItem(dayDir, rel string) (string, os.FileInfo, error) {
	src := filepath.Join(dayDir, rel)
	if through, err := fs.throughSymlink(filepath.Dir(src)); err != nil || through {
		return src, nil, err
	}
	info, err := fs.rootFS.Lstat(src)
	if errors.Is(err, iofs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return src, nil, nil
	}
	if err != nil {
		return src, nil, errors.Wrap(err, "cephmount: failed to read the recycle bin")
	}
	return src, info, nil
}

// removeEmptyRecycleDirs removes the bin folders above src that are now empty,
// up to the day folder. Otherwise the listing shows them.
func (fs *cephmountfs) removeEmptyRecycleDirs(src, dayDir string) {
	for d := filepath.Dir(src); d != dayDir; d = filepath.Dir(d) {
		if fs.rootFS.Remove(d) != nil {
			return
		}
	}
}
