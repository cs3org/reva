// Copyright 2018-2024 CERN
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

// Package cephmount provides a local filesystem implementation that mimics ceph operations
package cephmount

import (
	"context"
	b64 "encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ReneKroon/ttlcache/v2"
	grouppb "github.com/cs3org/go-cs3apis/cs3/identity/group/v1beta1"
	userv1beta1 "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	typepb "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/mime"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/cs3org/reva/v3/pkg/storage"
	"github.com/cs3org/reva/v3/pkg/storage/fs/registry"
	"github.com/cs3org/reva/v3/pkg/utils"
	"github.com/mitchellh/mapstructure"
	"github.com/pkg/errors"
	"github.com/pkg/xattr"
)

const (
	xattrUserNs = "user."
	xattrLock   = xattrUserNs + "reva.lockpayload"
	// xattrExtShare + <account> holds the rwx permissions granted to an external
	// account, which has no local uid to put in a POSIX ACL.
	xattrExtShare = xattrUserNs + "reva.extshare."
	// xattrCephRctime is the recursive ctime ceph maintains on a directory: the
	// most recent change anywhere in its subtree, propagated up by the MDS.
	xattrCephRctime = "ceph.dir.rctime"
	// recursive size in bytes of a directory subtree, maintained by the MDS
	xattrCephRbytes = "ceph.dir.rbytes"
)

// cephmountfs is a local filesystem implementation that provides a ceph-like interface
type cephmountfs struct {
	conf            *Options
	cephAdminConn   *CephAdminConn  // Only used for GetPathByID (defined in build-tag files)
	rootFS          *os.Root        // Chrooted filesystem root using os.Root
	threadPool      *UserThreadPool // Pool of per-user threads with dedicated UIDs
	cephVolumePath  string          // Auto-discovered Ceph volume path (RADOS canonical form)
	localMountPoint string          // Auto-discovered local mount point (where Ceph is mounted locally), see fstab
	chrootDir       string          // The local mount point (see fstab), but configurable for unit tests
	userIDCache     *ttlcache.Cache // uid to user id, see lookupUserID
}

func init() {
	registry.Register("cephmount", New)
}

func parseOptions(m map[string]any) (Options, error) {
	var o Options
	if err := mapstructure.Decode(m, &o); err != nil {
		return o, errors.Wrap(err, "error decoding conf")
	}
	o.ApplyDefaults()
	return o, nil
}

// New returns an implementation of the storage.FS interface that talks to
// the local filesystem using os.Root operations instead of libcephfs.
func New(ctx context.Context, m map[string]any) (storage.FS, error) {
	o, err := parseOptions(m)
	if err != nil {
		return nil, err
	}

	// FstabEntry is now required since manual configuration has been removed
	// However, for testing purposes, TestingAllowLocalMode can bypass this requirement
	if o.FstabEntry == "" && !o.TestingAllowLocalMode {
		return nil, errors.New("cephmount: fstabentry must be provided")
	}

	// Zero means the whole mount is a single space. Negative means the provider
	// counts its space roots above its own mount path, which is not a layout this
	// driver can grant on.
	if o.SpaceDepth < 0 {
		return nil, errors.Errorf("cephmount: space_depth must not be negative, got %d", o.SpaceDepth)
	}

	// Below 1, the bin is in the space and counts in its quota. Above the space
	// depth, it is outside the mount.
	if o.EnableRecycle && (o.RecycleLevel < 1 || o.RecycleLevel > max(o.SpaceDepth, 1)) {
		return nil, errors.Errorf("cephmount: recycle_level must be between 1 and space_depth, got %d", o.RecycleLevel)
	}

	log := appctx.GetLogger(ctx)

	var discoveredCephVolumePath string
	var discoveredLocalMountPoint string

	if o.FstabEntry != "" {
		// Parse Ceph configuration from fstab entry
		log.Info().Str("fstab_entry", o.FstabEntry).Msg("cephmount: Parsing Ceph configuration from fstab entry")

		mountInfo, err := ParseFstabEntry(ctx, o.FstabEntry)
		if err != nil {
			log.Fatal().Err(err).Msg("cephmount: Failed to parse fstab entry")
			return nil, errors.Wrap(err, "cephmount: failed to parse fstab entry")
		}

		// Store discovered values
		discoveredCephVolumePath = mountInfo.CephVolumePath
		discoveredLocalMountPoint = mountInfo.LocalMountPoint

		log.Info().
			Str("ceph_volume_path", mountInfo.CephVolumePath).
			Str("local_mount_point", mountInfo.LocalMountPoint).
			Str("monitor_host", mountInfo.MonitorHost).
			Str("client_name", mountInfo.ClientName).
			Msg("cephmount: Successfully parsed fstab entry")

	} else if o.TestingAllowLocalMode {
		// Local mode for testing - no Ceph configuration
		log.Info().Msg("cephmount: Running in local mode (Ceph features disabled)")
		discoveredCephVolumePath = ""
		discoveredLocalMountPoint = ""
	} else {
		log.Fatal().Msg("cephmount: No fstab entry provided and local mode not allowed")
		return nil, errors.New("cephmount: no fstab entry provided and local mode not allowed")
	}

	if o.RootDir != "" {
		discoveredLocalMountPoint = filepath.Join(discoveredLocalMountPoint, o.RootDir)
	}
	// Use discovered local mount point as chroot directory
	chrootDir := discoveredLocalMountPoint

	// We need to also append the o.rootdir to the ceph volume path if it was discovered,
	// since the driver operates within that subdirectory as the root of the filesystem view.
	// This ensures that operations like GetPathByID which return paths in the Ceph volume coordinate
	// system will be correctly mapped to the local filesystem paths within the chroot.
	discoveredCephVolumePath = filepath.Join(discoveredCephVolumePath, o.RootDir)

	// Override chroot directory from environment variable for testing (does not pollute Options)
	if testChrootDir := os.Getenv("CEPHMOUNT_TEST_CHROOT_DIR"); testChrootDir != "" {
		log.Info().
			Str("original_chroot_dir", chrootDir).
			Str("override_chroot_dir", testChrootDir).
			Msg("cephmount: Overriding chroot directory from CEPHMOUNT_TEST_CHROOT_DIR environment variable")
		chrootDir = testChrootDir
	}

	// Validate that we have a chroot directory
	if chrootDir == "" {
		log.Error().Msg("cephmount: no chroot directory available")
		return nil, errors.New("cephmount: no chroot directory available (either provide fstabentry or set CEPHMOUNT_TEST_CHROOT_DIR for testing)")
	}

	log.Info().
		Str("ceph_volume_path", discoveredCephVolumePath).
		Str("chroot_dir", chrootDir).
		Msg("cephmount: Configuration applied")

	// Ensure chroot directory exists and get absolute path
	absChrootDir, err := filepath.Abs(chrootDir)
	if err != nil {
		return nil, errors.Wrap(err, "cephmount: failed to get absolute path for chroot directory")
	}

	// Create a chrooted filesystem using os.OpenRoot to jail all operations to the local mount point
	rootFS, err := os.OpenRoot(absChrootDir)
	if err != nil {
		return nil, errors.Wrap(err, "cephmount: failed to create chroot jail with os.OpenRoot")
	}

	// Initialize ceph admin connection if fstab entry was parsed successfully
	var cephAdminConn *CephAdminConn
	if o.FstabEntry != "" && discoveredCephVolumePath != "" {
		// Use the updated newCephAdminConn which will parse the fstab entry internally
		cephAdminConn, err = newCephAdminConn(ctx, &o)
		if err != nil {
			if !o.TestingAllowLocalMode {
				log.Fatal().Err(err).Msg("cephmount: failed to create Ceph admin connection")
				return nil, errors.Wrap(err, "cephmount: failed to create Ceph admin connection")
			} else {
				log.Warn().Err(err).Msg("cephmount: failed to create Ceph admin connection, moving on in test mode")
			}
		}
	}

	// Initialize user thread pool for per-user filesystem operations
	threadPool, privResult, err := NewUserThreadPool(UserThreadPoolConfig{
		ThreadTTL:     5 * time.Minute, // Keep threads alive for 5 minutes after last use
		CleanupPeriod: 1 * time.Minute, // Check for expired threads every minute
		NobodyUID:     o.NobodyUID,     // Use configured nobody UID
		NobodyGID:     o.NobodyGID,     // Use configured nobody GID
		ExternalUID:   o.ExternalAccountsUserUID,
		ExternalGID:   o.ExternalAccountsUserGID,
		MaxThreads:    o.MaxUserThreads,

		MaxThreadsPerUser:  o.MaxThreadsPerUser,
		MaxThreadsExternal: o.MaxThreadsExternal,
	})
	if err != nil {
		return nil, errors.Wrap(err, "cephmount: failed to initialize user thread pool")
	}

	// Log privilege verification results
	// Reuse the logger from auto-discovery above

	// Always log basic privilege status first
	log.Info().
		Int("current_uid", privResult.CurrentUID).
		Int("current_gid", privResult.CurrentGID).
		Int("current_fsuid", privResult.CurrentFsUID).
		Int("current_fsgid", privResult.CurrentFsGID).
		Bool("can_change_uid", privResult.CanChangeUID).
		Bool("can_change_gid", privResult.CanChangeGID).
		Msg("cephmount: privilege verification status")

	// Log detailed test information
	log.Info().
		Interface("tested_uids", privResult.TestedUIDs).
		Interface("tested_gids", privResult.TestedGIDs).
		Int("target_nobody_uid", o.NobodyUID).
		Int("target_nobody_gid", o.NobodyGID).
		Msg("cephmount: privilege verification details")

	// Verify that privilege testing properly restored original fsuid/fsgid
	finalFsUID := setfsuidSafe(-1)
	finalFsGID := setfsgidSafe(-1)

	if (finalFsUID != privResult.CurrentFsUID) || (finalFsGID != privResult.CurrentFsGID) {
		if !o.TestingAllowLocalMode {
			log.Fatal().
				Int("expected_fsuid", privResult.CurrentFsUID).
				Int("actual_fsuid", finalFsUID).
				Int("expected_fsgid", privResult.CurrentFsGID).
				Int("actual_fsgid", finalFsGID).
				Msg("cephmount: privilege verification failed to restore original fsuid or fsgid")
			return nil, errors.New("cephmount: failed to restore original fsuid or fsgid")
		} else {
			// In testing local mode, we allow this to continue since we may not have the necessary privileges to change fsuid/fsgid at all
			log.Warn().
				Int("expected_fsuid", privResult.CurrentFsUID).
				Int("actual_fsuid", finalFsUID).
				Int("expected_fsgid", privResult.CurrentFsGID).
				Int("actual_fsgid", finalFsGID).
				Msg("cephmount: privilege verification failed to restore original fsuid or fsgid")
		}
	}
	log.Debug().
		Int("original_fsuid", privResult.CurrentFsUID).
		Int("final_fsuid", finalFsUID).
		Int("original_fsgid", privResult.CurrentFsGID).
		Int("final_fsgid", finalFsGID).
		Msg("cephmount: privilege verification restoration status")

	if !privResult.HasSufficientPrivileges() {
		if privResult.HasPartialPrivileges() {
			log.Warn().
				Bool("can_change_uid", privResult.CanChangeUID).
				Bool("can_change_gid", privResult.CanChangeGID).
				Interface("error_messages", privResult.ErrorMessages).
				Interface("recommendations", privResult.Recommendations).
				Str("impact", "some per-user operations may not work correctly").
				Msg("cephmount: partial privileges detected")
		} else {
			if !o.TestingAllowLocalMode {
				log.Fatal().
					Int("current_uid", privResult.CurrentUID).
					Int("current_gid", privResult.CurrentGID).
					Int("current_fsuid", privResult.CurrentFsUID).
					Int("current_fsgid", privResult.CurrentFsGID).
					Interface("tested_uids", privResult.TestedUIDs).
					Interface("tested_gids", privResult.TestedGIDs).
					Interface("error_messages", privResult.ErrorMessages).
					Interface("recommendations", privResult.Recommendations).
					Str("impact", "per-user thread isolation does not work").
					Msg("cephmount: insufficient privileges for setfsuid/setfsgid")
				return nil, errors.New("cephmount: insufficient privileges for setfsuid/setfsgid")
			}
		}
	} else {
		log.Debug().
			Bool("can_change_uid", privResult.CanChangeUID).
			Bool("can_change_gid", privResult.CanChangeGID).
			Int("current_uid", privResult.CurrentUID).
			Int("current_gid", privResult.CurrentGID).
			Int("current_fsuid", privResult.CurrentFsUID).
			Int("current_fsgid", privResult.CurrentFsGID).
			Int("nobody_uid", o.NobodyUID).
			Int("nobody_gid", o.NobodyGID).
			Interface("tested_uids", privResult.TestedUIDs).
			Interface("tested_gids", privResult.TestedGIDs).
			Str("capability", "full per-user thread isolation available").
			Msg("cephmount: sufficient privileges verified for per-user thread isolation")
	}

	userIDCache := ttlcache.NewCache()
	// Without this, an owner that is listed often is never looked up again.
	userIDCache.SkipTTLExtensionOnHit(true)
	_ = userIDCache.SetTTL(userIDCacheTTL)
	userIDCache.SetCacheSizeLimit(userIDCacheSize)

	fs := &cephmountfs{
		conf:            &o,
		cephAdminConn:   cephAdminConn,
		rootFS:          rootFS,
		threadPool:      threadPool,
		cephVolumePath:  discoveredCephVolumePath,
		localMountPoint: discoveredLocalMountPoint,
		chrootDir:       chrootDir,
		userIDCache:     userIDCache,
	}

	// Don't check for active MDS if we don't have a Ceph volume path
	// this allows the driver to be used in a limited local mode without Ceph for testing or non-Ceph use cases
	if !o.TestingAllowLocalMode {
		_, err = fs.GetActiveMDS(ctx)
		if err != nil {
			log.Fatal().Err(err).Msg("cephmount: failed to get active MDS at init time. This is required for GetPathByID to work")
			return nil, errors.Wrap(err, "cephmount: failed to get active MDS at init time")
		}
	}

	return fs, nil
}

// resolveRef converts a provider.Reference to a chroot-relative path
func (fs *cephmountfs) resolveRef(ctx context.Context, ref *provider.Reference) (string, error) {
	var path string
	switch {
	case ref.ResourceId != nil && ref.ResourceId.OpaqueId != "":
		externalPath, err := fs.GetPathByID(ctx, ref.ResourceId)
		if err != nil {
			return "", err
		}
		path = fs.toChroot(externalPath)
		// Apply the relative path component, if any ("." means the resource
		// itself, "./sub/file" navigates below it).
		if rel := strings.TrimPrefix(ref.Path, "."); rel != "" {
			path = filepath.Join(path, rel)
		}
	case ref.ResourceId != nil:
		return "", errors.New("cephmount: invalid resource id")
	case ref.Path != "":
		// Absolute path reference: convert to chroot-relative path.
		path = fs.toChroot(ref.Path)
	default:
		return "", errors.New("cephmount: invalid reference")
	}

	// Only the recycle calls may use the bin, and they do not come here.
	if fs.inRecycle(path) {
		return "", errtypes.NotFound("cephmount: " + path)
	}
	return path, nil
}

// readArbitraryMetadata reads the file's user.* extended attributes and returns
// them as a logical metadata map with the "user." prefix stripped. This is the
// inverse of SetArbitraryMetadata, which stores an incoming logical key K as the
// on-disk xattr user.K, so the round-trip stays symmetric. The lock payload
// xattr is included too, since it lives in the user namespace and represents a
// userspace lock. Reads are best-effort: any failure is skipped and
// whatever was read so far is returned. If mdKeys is non-empty and does not
// contain "*", only the requested logical keys are returned.
func (fs *cephmountfs) readArbitraryMetadata(path string, mdKeys []string) map[string]string {
	var fullPath string
	if path == "." {
		fullPath = fs.chrootDir
	} else {
		fullPath = filepath.Join(fs.chrootDir, path)
	}

	wantAll := len(mdKeys) == 0
	want := make(map[string]bool, len(mdKeys))
	for _, k := range mdKeys {
		if k == "*" {
			wantAll = true
			break
		}
		want[k] = true
	}

	md := map[string]string{}
	names, err := xattr.List(fullPath)
	if err != nil {
		return md
	}
	for _, name := range names {
		if !strings.HasPrefix(name, xattrUserNs) {
			continue
		}
		if strings.HasPrefix(name, xattrExtShare) {
			// Grants to external accounts are exposed through ListGrants, not as metadata.
			continue
		}
		key := strings.TrimPrefix(name, xattrUserNs)
		if !wantAll && !want[key] {
			continue
		}
		buf, err := xattr.Get(fullPath, name)
		if err != nil {
			continue
		}
		md[key] = string(buf)
	}
	return md
}

const (
	// An account that is renamed or deleted keeps its old user id for at most this long.
	userIDCacheTTL  = 12 * time.Hour
	userIDCacheSize = 1000000
)

// lookupUserID resolves a uid through the gateway, as the eos driver does. sssd
// can take tens of seconds for a uid that it has not cached, and a listing looks
// up the owner of every entry. A uid without an account gives errtypes.NotFound.
func (fs *cephmountfs) lookupUserID(ctx context.Context, uid string) (*userv1beta1.UserId, error) {
	if v, err := fs.userIDCache.Get(uid); err == nil {
		if id := v.(*userv1beta1.UserId); id != nil {
			return id, nil
		}
		return nil, errtypes.NotFound("cephmount: no user with uid " + uid)
	}

	gw, err := service.Gateway(ctx)
	if err != nil {
		return nil, err
	}
	res, err := gw.GetUserByClaim(ctx, &userv1beta1.GetUserByClaimRequest{
		Claim:                  "uid",
		Value:                  uid,
		SkipFetchingUserGroups: true,
	})
	if err != nil {
		return nil, err
	}
	switch code := res.GetStatus().GetCode(); code {
	case rpc.Code_CODE_OK:
		_ = fs.userIDCache.Set(uid, res.GetUser().GetId())
		return res.GetUser().GetId(), nil
	case rpc.Code_CODE_NOT_FOUND:
		// A deleted account can own many files, thus do not ask again for each one.
		// Other errors are not kept, so that a gateway failure does not hide the owner for hours.
		_ = fs.userIDCache.Set(uid, (*userv1beta1.UserId)(nil))
		return nil, errtypes.NotFound("cephmount: no user with uid " + uid)
	default:
		return nil, errors.Errorf("cephmount: get user with uid %s: %s: %s", uid, code, res.GetStatus().GetMessage())
	}
}

// fileAsResourceInfo converts file info to ResourceInfo
func (fs *cephmountfs) fileAsResourceInfo(ctx context.Context, path string, info os.FileInfo, mdKeys []string) (*provider.ResourceInfo, error) {
	var (
		resourceType provider.ResourceType
		target       string
		size         uint64
	)

	// The absolute filesystem path, needed to read the link of a symlink and the
	// extended attributes of a directory.
	fullPath := fs.chrootDir
	if path != "." {
		fullPath = filepath.Join(fs.chrootDir, path)
	}

	// Determine resource type
	if info.IsDir() {
		resourceType = provider.ResourceType_RESOURCE_TYPE_CONTAINER
		// info.Size() is the size of the directory entry itself, not of its contents
		size = fs.directorySize(path)
	} else if info.Mode()&os.ModeSymlink != 0 {
		resourceType = provider.ResourceType_RESOURCE_TYPE_SYMLINK
		if linkTarget, err := os.Readlink(fullPath); err == nil {
			target = linkTarget
		}
	} else {
		resourceType = provider.ResourceType_RESOURCE_TYPE_FILE
		size = uint64(info.Size())
	}

	// Get file system stat for additional info
	stat := info.Sys().(*syscall.Stat_t)

	// Create resource ID using inode number
	resourceId := &provider.ResourceId{
		OpaqueId: strconv.FormatUint(stat.Ino, 10),
	}

	// A uid without an account, such as a deleted user, can still own files.
	// Like the eos driver, leave the owner empty, so the listing works.
	owner, err := fs.lookupUserID(ctx, fmt.Sprint(stat.Uid))
	if err != nil {
		appctx.GetLogger(ctx).Debug().Uint32("uid", stat.Uid).Err(err).Msg("cephmount: cannot find the owner, leaving it empty")
	}

	externalPath := fs.fromChroot(path)

	// The mtime of a directory only moves when its direct entries change, so the
	// subtree is what a client should see as the time of last change. The later
	// of the two wins: rctime propagates lazily and can lag a direct change.
	mtime := uint64(info.ModTime().Unix())
	var rctime string
	if info.IsDir() {
		rctime = fs.recursiveCtime(ctx, fullPath)
		if sec, ok := rctimeSeconds(rctime); ok && sec > mtime {
			mtime = sec
		}
	}

	// An external account only ever sees what it was granted, since the uid the
	// operation runs under is a service account and says nothing about them.
	var perms *provider.ResourcePermissions
	if u, ok := externalUser(ctx); ok {
		var found bool
		if perms, found = fs.externalAccountGrant(u.Id.OpaqueId, path); !found {
			perms = &provider.ResourcePermissions{}
		}
	} else {
		var err error
		if perms, err = fs.permissionsAsUser(ctx, path, info.IsDir()); err != nil {
			return nil, errors.Wrap(err, "cephmount: failed to check permissions")
		}
	}

	ri := &provider.ResourceInfo{
		Type:     resourceType,
		Id:       resourceId,
		Checksum: &provider.ResourceChecksum{},
		Size:     size,
		Mtime:    &typepb.Timestamp{Seconds: mtime},
		Path:     externalPath,
		// Clients list a received share by its name and etag, so both must be set
		// even though the resource itself is addressed by path or id.
		Name:              filepath.Base(externalPath),
		Etag:              calcEtag(info, stat, rctime),
		Owner:             owner,
		PermissionSet:     perms,
		ArbitraryMetadata: &provider.ArbitraryMetadata{Metadata: map[string]string{}},
	}

	// An external account only ever sees what it was granted, since the uid the
	// operation runs under is a service account and says nothing about them.
	if u, ok := externalUser(ctx); ok {
		perms, found := fs.externalPermissions(u, path)
		if !found {
			perms = &provider.ResourcePermissions{}
		}
		ri.PermissionSet = perms
	}

	// Set target for symlinks
	if target != "" {
		ri.Target = target
	}

	// Set MIME type for files
	if resourceType == provider.ResourceType_RESOURCE_TYPE_FILE {
		if mimeType := mime.Detect(false, info.Name()); mimeType != "" {
			ri.MimeType = mimeType
		}
	}
	// Populate arbitrary metadata from the file's stored user.* xattrs, then add
	// the computed inode/device entries (added last so they always win).
	maps.Copy(ri.ArbitraryMetadata.Metadata, fs.readArbitraryMetadata(path, mdKeys))
	// Set inode and device info
	ri.ArbitraryMetadata.Metadata["inode"] = strconv.FormatUint(stat.Ino, 10)
	ri.ArbitraryMetadata.Metadata["device"] = strconv.FormatUint(uint64(stat.Dev), 10)

	return ri, nil
}

// calcEtag derives an etag from the inode and the mtime, so it changes whenever
// the resource is modified. A directory also folds in the rctime of its subtree,
// as an opaque token, so that deeper changes reach it too; without one the etag
// reflects direct entries only.
func calcEtag(info os.FileInfo, stat *syscall.Stat_t, rctime string) string {
	mtime := info.ModTime()
	etag := fmt.Sprintf("%d:%d.%d", stat.Ino, mtime.Unix(), mtime.Nanosecond())
	if rctime != "" {
		etag += ":" + rctime
	}
	return `"` + etag + `"`
}

// recursiveCtime returns the rctime of a directory, or an empty string when
// there is none: a non-ceph mount, or local mode in tests. Read once per entry
// of a listing, so a miss is logged at debug level to keep large listings quiet.
func (fs *cephmountfs) recursiveCtime(ctx context.Context, fullPath string) string {
	rctime, err := xattr.Get(fullPath, xattrCephRctime)
	if err != nil {
		appctx.GetLogger(ctx).Debug().Str("path", fullPath).Err(err).
			Msg("cephmount: no recursive ctime, this directory will not reflect changes below its direct entries")
		return ""
	}
	return string(rctime)
}

// rctimeSeconds pulls the whole seconds out of an rctime, which ceph reports as
// <seconds>.<fraction>. The fraction is dropped: clients have formatted it
// differently, and a CS3 timestamp only carries seconds here anyway.
func rctimeSeconds(rctime string) (uint64, bool) {
	if rctime == "" {
		return 0, false
	}
	seconds, _, _ := strings.Cut(rctime, ".")
	parsed, err := strconv.ParseUint(seconds, 10, 64)
	if err != nil {
		return 0, false
	}
	return parsed, true
}

// toChroot converts an external path to a chroot-relative path
// External paths like "/some/file.txt" become "some/file.txt"
func (fs *cephmountfs) toChroot(externalPath string) string {
	// Clean the path and remove leading slash to make it relative
	cleanPath := filepath.Clean(externalPath)
	if cleanPath == "/" || cleanPath == "." {
		return "."
	}
	// Remove leading slash to make it relative to chroot
	return strings.TrimPrefix(cleanPath, "/")
}

// fromChroot converts a chroot-relative path back to external logical path
// Chroot paths like "some/file.txt" become "/some/file.txt"
func (fs *cephmountfs) fromChroot(chrootPath string) string {
	if chrootPath == "." {
		return "/"
	}
	// Ensure the returned path starts with /
	if strings.HasPrefix(chrootPath, "/") {
		return chrootPath
	}
	return "/" + chrootPath
}

func (fs *cephmountfs) GetHome(ctx context.Context) (string, error) {
	return "", errtypes.NotSupported("cephmount: GetHome not implemented")
}

func (fs *cephmountfs) CreateHome(ctx context.Context) error {
	return errtypes.NotSupported("cephmount: CreateHome not implemented")
}

func (fs *cephmountfs) CreateDir(ctx context.Context, ref *provider.Reference) error {
	// Capture the original received path for logging
	var receivedPath string
	if ref != nil && ref.Path != "" {
		receivedPath = ref.Path
	} else if ref != nil && ref.ResourceId != nil {
		receivedPath = fmt.Sprintf("ResourceId{StorageId:%s, OpaqueId:%s}", ref.ResourceId.StorageId, ref.ResourceId.OpaqueId)
	}

	path, err := fs.resolveRef(ctx, ref)
	if err != nil {
		return err
	}

	fs.logOperationWithPaths(ctx, "CreateDir", receivedPath, path)

	if err := fs.authorizeExternal(ctx, path, "CreateDir", canCreate); err != nil {
		fs.logOperationError(ctx, "CreateDir", path, err)
		return err
	}

	// Execute directory creation on user's thread with correct UID
	err = fs.createDirectoryAsUser(ctx, path, os.FileMode(fs.conf.DirPerms))
	if err != nil {
		wrappedErr := errors.Wrap(err, "cephmount: failed to create directory")
		fs.logOperationError(ctx, "CreateDir", path, wrappedErr)
		return wrappedErr
	}

	return nil
}

func (fs *cephmountfs) Delete(ctx context.Context, ref *provider.Reference) (err error) {
	// Capture the original received path for logging
	var receivedPath string
	if ref != nil && ref.Path != "" {
		receivedPath = ref.Path
	} else if ref != nil && ref.ResourceId != nil {
		receivedPath = fmt.Sprintf("ResourceId{StorageId:%s, OpaqueId:%s}", ref.ResourceId.StorageId, ref.ResourceId.OpaqueId)
	}

	path, err := fs.resolveRef(ctx, ref)
	if err != nil {
		return err
	}

	fs.logOperationWithPaths(ctx, "Delete", receivedPath, path)

	if err := fs.authorizeExternal(ctx, path, "Delete", canDelete); err != nil {
		fs.logOperationError(ctx, "Delete", path, err)
		return err
	}

	// Execute stat and delete operations on user's thread with correct UID
	info, err := fs.statAsUser(ctx, path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // Already deleted
		}
		wrappedErr := errors.Wrap(err, "cephmount: failed to stat file for deletion")
		fs.logOperationError(ctx, "Delete", path, wrappedErr)
		return wrappedErr
	}

	// The recycle bin keeps items per space, thus a space root or a folder above it has no place in it.
	if fs.conf.EnableRecycle && !fs.insideSpace(path) {
		err := errtypes.PermissionDenied("cephmount: only items inside a space can be deleted")
		fs.logOperationError(ctx, "Delete", path, err)
		return err
	}

	switch {
	case fs.conf.EnableRecycle:
		err = fs.moveToRecycle(ctx, path)
	case info.IsDir():
		err = fs.removeAllAsUser(ctx, path)
	default:
		err = fs.removeAsUser(ctx, path)
	}

	if err != nil {
		wrappedErr := errors.Wrap(err, "cephmount: failed to delete")
		fs.logOperationError(ctx, "Delete", path, wrappedErr)
		return wrappedErr
	}

	return nil
}

func (fs *cephmountfs) Move(ctx context.Context, oldRef, newRef *provider.Reference) (err error) {
	// Capture the original received paths for logging
	var oldReceivedPath, newReceivedPath string
	if oldRef != nil && oldRef.Path != "" {
		oldReceivedPath = oldRef.Path
	} else if oldRef != nil && oldRef.ResourceId != nil {
		oldReceivedPath = fmt.Sprintf("ResourceId{StorageId:%s, OpaqueId:%s}", oldRef.ResourceId.StorageId, oldRef.ResourceId.OpaqueId)
	}
	if newRef != nil && newRef.Path != "" {
		newReceivedPath = newRef.Path
	} else if newRef != nil && newRef.ResourceId != nil {
		newReceivedPath = fmt.Sprintf("ResourceId{StorageId:%s, OpaqueId:%s}", newRef.ResourceId.StorageId, newRef.ResourceId.OpaqueId)
	}

	oldPath, err := fs.resolveRef(ctx, oldRef)
	if err != nil {
		wrappedErr := errors.Wrap(err, "cephmount: failed to resolve old path")
		fs.logOperationError(ctx, "Move", "", wrappedErr)
		return wrappedErr
	}
	newPath, err := fs.resolveRef(ctx, newRef)
	if err != nil {
		wrappedErr := errors.Wrap(err, "cephmount: failed to resolve new path")
		fs.logOperationError(ctx, "Move", oldPath, wrappedErr)
		return wrappedErr
	}

	fs.logOperationWithPaths(ctx, "Move", fmt.Sprintf("%s -> %s", oldReceivedPath, newReceivedPath), fmt.Sprintf("%s -> %s", oldPath, newPath))

	// Both ends have to be covered by a grant: a share can be moved within itself,
	// not out of one share and into another the account may not write to.
	for _, p := range []string{oldPath, newPath} {
		if err := fs.authorizeExternal(ctx, p, "Move", canMove); err != nil {
			fs.logOperationError(ctx, "Move", p, err)
			return err
		}
	}

	// oldPath and newPath are already chroot-relative from resolveRef
	// Create parent directory if needed and execute move on user's thread with correct UID
	parentPath := path.Dir(newPath)
	if parentPath != "." {
		if err := fs.createDirectoryAsUser(ctx, parentPath, os.FileMode(fs.conf.DirPerms)); err != nil {
			wrappedErr := errors.Wrap(err, "cephmount: failed to create parent directory for move")
			fs.logOperationError(ctx, "Move", fmt.Sprintf("%s -> %s", oldPath, newPath), wrappedErr)
			return wrappedErr
		}
	}

	err = fs.renameAsUser(ctx, oldPath, newPath)
	if err != nil {
		wrappedErr := errors.Wrap(err, "cephmount: failed to move file")
		fs.logOperationError(ctx, "Move", fmt.Sprintf("%s -> %s", oldPath, newPath), wrappedErr)
		return wrappedErr
	}

	return nil
}

func (fs *cephmountfs) GetMD(ctx context.Context, ref *provider.Reference, mdKeys []string) (ri *provider.ResourceInfo, err error) {
	if ref == nil {
		wrappedErr := errors.New("error: ref is nil")
		fs.logOperationError(ctx, "GetMD", "", wrappedErr)
		return nil, wrappedErr
	}

	log := appctx.GetLogger(ctx)

	// Capture the original received path for logging
	var receivedPath string
	if ref.Path != "" {
		receivedPath = ref.Path
	} else if ref.ResourceId != nil {
		receivedPath = fmt.Sprintf("ResourceId{StorageId:%s, OpaqueId:%s}", ref.ResourceId.StorageId, ref.ResourceId.OpaqueId)
	}

	path, err := fs.resolveRef(ctx, ref)
	if err != nil {
		wrappedErr := errors.Wrap(err, "cephmount: failed to resolve reference")
		fs.logOperationError(ctx, "GetMD", "", wrappedErr)
		return nil, wrappedErr
	}

	fs.logOperationWithPaths(ctx, "GetMD", receivedPath, path)

	// The scope check stats resources before knowing they are shared, so this must not grant.
	if err := fs.checkExternal(ctx, path, "GetMD", canStat); err != nil {
		fs.logOperationError(ctx, "GetMD", path, err)
		return nil, err
	}

	// path is already chroot-relative from resolveRef
	var info os.FileInfo
	if _, external := externalUser(ctx); external {
		// Checked above, so stat as the driver, as eos does.
		info, err = fs.rootFS.Stat(path)
	} else {
		// Execute stat operation on user's thread with correct UID
		info, err = fs.statAsUser(ctx, path)
	}
	if err != nil {
		if os.IsNotExist(err) {
			wrappedErr := errtypes.NotFound("file not found")
			fs.logOperationError(ctx, "GetMD", path, wrappedErr)
			return nil, wrappedErr
		}
		wrappedErr := errors.Wrap(err, "cephmount: failed to stat file")
		fs.logOperationError(ctx, "GetMD", path, wrappedErr)
		return nil, wrappedErr
	}

	ri, err = fs.fileAsResourceInfo(ctx, path, info, mdKeys)
	if err != nil {
		log.Debug().Any("resourceInfo", ri).Err(err).Msg("fileAsResourceInfo returned error")
		wrappedErr := errors.Wrap(err, "cephmount: failed to convert file to resource info")
		fs.logOperationError(ctx, "GetMD", path, wrappedErr)
		return nil, wrappedErr
	}

	return ri, nil
}

func (fs *cephmountfs) ListFolder(ctx context.Context, ref *provider.Reference, mdKeys []string) (files []*provider.ResourceInfo, err error) {
	if ref == nil {
		wrappedErr := errors.New("error: ref is nil")
		fs.logOperationError(ctx, "ListFolder", "", wrappedErr)
		return nil, wrappedErr
	}

	log := appctx.GetLogger(ctx)

	// Capture the original received path for logging
	var receivedPath string
	if ref.Path != "" {
		receivedPath = ref.Path
	} else if ref.ResourceId != nil {
		receivedPath = fmt.Sprintf("ResourceId{StorageId:%s, OpaqueId:%s}", ref.ResourceId.StorageId, ref.ResourceId.OpaqueId)
	}

	path, err := fs.resolveRef(ctx, ref)
	if err != nil {
		wrappedErr := errors.Wrap(err, "cephmount: failed to resolve reference")
		fs.logOperationError(ctx, "ListFolder", "", wrappedErr)
		return nil, wrappedErr
	}

	fs.logOperationWithPaths(ctx, "ListFolder", receivedPath, path)

	if err := fs.authorizeExternal(ctx, path, "ListFolder", canList); err != nil {
		fs.logOperationError(ctx, "ListFolder", path, err)
		return nil, err
	}

	// INFO: About to call readDirectoryAsUser
	log.Debug().
		Str("operation", "ListFolder").
		Str("chroot_path", path).
		Str("full_filesystem_path", filepath.Join(fs.chrootDir, path)).
		Msg("cephmount ListFolder about to call readDirectoryAsUser")

	// Execute directory listing on user's thread with correct UID
	entries, err := fs.readDirectoryAsUser(ctx, path)
	if err != nil {
		// INFO: readDirectoryAsUser failed
		log.Debug().
			Str("operation", "ListFolder").
			Str("chroot_path", path).
			Str("full_filesystem_path", filepath.Join(fs.chrootDir, path)).
			Err(err).
			Msg("cephmount ListFolder readDirectoryAsUser failed")

		wrappedErr := errors.Wrap(err, "cephmount: failed to read directory")
		fs.logOperationError(ctx, "ListFolder", path, wrappedErr)
		return nil, wrappedErr
	}

	// INFO: readDirectoryAsUser succeeded
	log.Debug().
		Str("operation", "ListFolder").
		Str("chroot_path", path).
		Str("full_filesystem_path", filepath.Join(fs.chrootDir, path)).
		Int("entries_returned", len(entries)).
		Msg("cephmount ListFolder readDirectoryAsUser succeeded")

	// Debug log what entries were found from filesystem
	log.Debug().
		Str("operation", "ListFolder").
		Str("filesystem_path", path).
		Int("raw_entries_found", len(entries)).
		Msg("cephmount ListFolder raw directory read completed")

	// Log individual raw entries if there are any
	for i, entry := range entries {
		log.Trace().
			Str("operation", "ListFolder").
			Int("entry_index", i).
			Str("entry_name", entry.Name()).
			Bool("is_dir", entry.IsDir()).
			Str("filesystem_path", path).
			Msg("cephmount ListFolder found raw directory entry")
	}

	for _, entry := range entries {
		// Only at the level of the bins, so that a folder of a user with the same name stays visible.
		if fs.conf.HiddenDirs[entry.Name()] || fs.inRecycle(filepath.Join(path, entry.Name())) {
			log.Debug().
				Str("operation", "ListFolder").
				Str("entry_name", entry.Name()).
				Str("reason", "hidden_directory").
				Msg("cephmount ListFolder skipping entry")
			continue
		}

		ri, err := fs.fileAsResourceInfo(ctx, filepath.Join(path, entry.Name()), entry, mdKeys)
		if ri == nil || err != nil {
			if err != nil {
				log.Debug().
					Str("operation", "ListFolder").
					Str("entry_name", entry.Name()).
					Str("reason", "fileAsResourceInfo_error").
					Err(err).
					Any("resourceInfo", ri).
					Msg("cephmount ListFolder skipping entry")
			} else {
				log.Debug().
					Str("operation", "ListFolder").
					Str("entry_name", entry.Name()).
					Str("reason", "fileAsResourceInfo_returned_nil").
					Msg("cephmount ListFolder skipping entry")
			}
			continue
		}

		files = append(files, ri)

		// Debug log each entry being returned
		log.Trace().
			Str("operation", "ListFolder").
			Str("entry_path", ri.Path).
			Str("entry_name", entry.Name()).
			Str("entry_type", ri.Type.String()).
			Uint64("entry_size", ri.Size).
			Str("entry_id", ri.Id.OpaqueId).
			Str("storage_id", ri.Id.StorageId).
			Str("filesystem_path", filepath.Join(path, entry.Name())).
			Str("chroot_path_input", filepath.Join(path, entry.Name())).
			Str("fromChroot_output", fs.fromChroot(filepath.Join(path, entry.Name()))).
			Msg("cephmount ListFolder returning entry - PATH DEBUG")
	}

	// Debug log summary of all entries returned
	log.Debug().
		Str("operation", "ListFolder").
		Str("requested_path", receivedPath).
		Str("filesystem_path", path).
		Int("total_entries", len(files)).
		Msg("cephmount ListFolder operation completed")

	return files, nil
}

func (fs *cephmountfs) Download(ctx context.Context, ref *provider.Reference, ranges []storage.Range) (rc io.ReadCloser, err error) {
	// Capture the original received path for logging
	var receivedPath string
	if ref != nil && ref.Path != "" {
		receivedPath = ref.Path
	} else if ref != nil && ref.ResourceId != nil {
		receivedPath = fmt.Sprintf("ResourceId{StorageId:%s, OpaqueId:%s}", ref.ResourceId.StorageId, ref.ResourceId.OpaqueId)
	}

	path, err := fs.resolveRef(ctx, ref)
	if err != nil {
		wrappedErr := errors.Wrap(err, "cephmount: error resolving ref")
		fs.logOperationError(ctx, "Download", "", wrappedErr)
		return nil, wrappedErr
	}

	fs.logOperationWithPaths(ctx, "Download", receivedPath, path)

	if err := fs.authorizeExternal(ctx, path, "Download", canDownload); err != nil {
		fs.logOperationError(ctx, "Download", path, err)
		return nil, err
	}

	// Execute file open on user's thread with correct UID
	file, err := fs.openFileAsUser(ctx, path)
	if err != nil {
		wrappedErr := errors.Wrap(err, "cephmount: failed to open file for download")
		fs.logOperationError(ctx, "Download", path, wrappedErr)
		return nil, wrappedErr
	}

	if len(ranges) == 0 {
		return file, nil
	}

	// The download handler expects the ranges one after the other in a single stream.
	// A section reads with ReadAt, so it does not depend on the offset of the file.
	parts := make([]io.Reader, 0, len(ranges))
	for _, r := range ranges {
		parts = append(parts, io.NewSectionReader(file, r.Start, r.Length))
	}
	return struct {
		io.Reader
		io.Closer
	}{io.MultiReader(parts...), file}, nil
}

// Upload handles file uploads to the local filesystem
func (fs *cephmountfs) Upload(ctx context.Context, ref *provider.Reference, r io.ReadCloser, metadata map[string]string) error {
	// Capture the original received path for logging
	var receivedPath string
	if ref != nil && ref.Path != "" {
		receivedPath = ref.Path
	} else if ref != nil && ref.ResourceId != nil {
		receivedPath = fmt.Sprintf("ResourceId{StorageId:%s, OpaqueId:%s}", ref.ResourceId.StorageId, ref.ResourceId.OpaqueId)
	}

	path, err := fs.resolveRef(ctx, ref)
	if err != nil {
		wrappedErr := errors.Wrap(err, "cephmount: error resolving reference")
		fs.logOperationError(ctx, "Upload", "", wrappedErr)
		return wrappedErr
	}

	fs.logOperationWithPaths(ctx, "Upload", receivedPath, path)

	if err := fs.authorizeExternal(ctx, path, "Upload", canUpload); err != nil {
		fs.logOperationError(ctx, "Upload", path, err)
		return err
	}

	// Create parent directory if needed and execute upload on user's thread with correct UID
	parentDir := filepath.Dir(path)
	if parentDir != "." {
		if err := fs.createDirectoryAsUser(ctx, parentDir, os.FileMode(fs.conf.DirPerms)); err != nil {
			wrappedErr := errors.Wrap(err, "cephmount: failed to create parent directory for upload")
			fs.logOperationError(ctx, "Upload", path, wrappedErr)
			return wrappedErr
		}
	}

	// Create and upload the file on user's thread
	err = fs.uploadFileAsUser(ctx, path, r, os.FileMode(fs.conf.FilePerms))
	if err != nil {
		wrappedErr := errors.Wrap(err, "cephmount: error uploading file")
		fs.logOperationError(ctx, "Upload", path, wrappedErr)
		return wrappedErr
	}

	return nil
}

func (fs *cephmountfs) InitiateUpload(ctx context.Context, ref *provider.Reference, uploadLength int64, metadata map[string]string) (map[string]string, error) {
	path, err := fs.resolveRef(ctx, ref)
	if err != nil {
		wrappedErr := errors.Wrap(err, "cephmount: error resolving reference")
		fs.logOperationError(ctx, "InitiateUpload", "", wrappedErr)
		return nil, wrappedErr
	}

	fs.logOperation(ctx, "InitiateUpload", fmt.Sprintf("%s (length: %d)", path, uploadLength))

	if err := fs.authorizeExternal(ctx, path, "InitiateUpload", canUpload); err != nil {
		fs.logOperationError(ctx, "InitiateUpload", path, err)
		return nil, err
	}

	return map[string]string{
		"simple": path,
	}, nil
}

func (fs *cephmountfs) ListRevisions(ctx context.Context, ref *provider.Reference) (fvs []*provider.FileVersion, err error) {
	wrappedErr := errtypes.NotSupported("cephmount: ListRevisions not supported")
	fs.logOperationError(ctx, "ListRevisions", "", wrappedErr)
	// return an empty list
	return []*provider.FileVersion{}, nil
}

func (fs *cephmountfs) DownloadRevision(ctx context.Context, ref *provider.Reference, key string) (file io.ReadCloser, err error) {
	wrappedErr := errtypes.NotSupported("cephmount: DownloadRevision not supported")
	fs.logOperationError(ctx, "DownloadRevision", "", wrappedErr)
	return nil, wrappedErr
}

func (fs *cephmountfs) RestoreRevision(ctx context.Context, ref *provider.Reference, key string) (err error) {
	wrappedErr := errtypes.NotSupported("cephmount: RestoreRevision not supported")
	fs.logOperationError(ctx, "RestoreRevision", "", wrappedErr)
	return wrappedErr
}

func (fs *cephmountfs) AddGrant(ctx context.Context, ref *provider.Reference, g *provider.Grant) (err error) {
	path, err := fs.resolveRef(ctx, ref)
	if err != nil {
		wrappedErr := errors.Wrap(err, "cephmount: failed to resolve reference")
		fs.logOperationError(ctx, "AddGrant", "", wrappedErr)
		return wrappedErr
	}

	fs.logOperation(ctx, "AddGrant", path)

	if err := fs.authorizeExternal(ctx, path, "AddGrant", canAddGrant); err != nil {
		fs.logOperationError(ctx, "AddGrant", path, err)
		return err
	}

	// External accounts have no local uid, so they go to an xattr, not the ACL.
	if qualifier, ok := externalAccountQualifier(g.Grantee); ok {
		if err := fs.addExternalAccountGrant(ctx, path, qualifier, g.Permissions); err != nil {
			wrappedErr := errors.Wrap(err, "cephmount: failed to add grant for external account")
			fs.logOperationError(ctx, "AddGrant", path, wrappedErr)
			return wrappedErr
		}
		return nil
	}

	// Use setfacl system command to set permissions
	err = fs.addGrantViaSetfacl(ctx, path, g)
	if err != nil {
		wrappedErr := errors.Wrap(err, "cephmount: failed to add grant via setfacl")
		fs.logOperationError(ctx, "AddGrant", path, wrappedErr)
		return wrappedErr
	}

	return nil
}

func (fs *cephmountfs) RemoveGrant(ctx context.Context, ref *provider.Reference, g *provider.Grant) (err error) {
	path, err := fs.resolveRef(ctx, ref)
	if err != nil {
		wrappedErr := errors.Wrap(err, "cephmount: failed to resolve reference")
		fs.logOperationError(ctx, "RemoveGrant", "", wrappedErr)
		return wrappedErr
	}

	fs.logOperation(ctx, "RemoveGrant", path)

	if err := fs.authorizeExternal(ctx, path, "RemoveGrant", canRemoveGrant); err != nil {
		fs.logOperationError(ctx, "RemoveGrant", path, err)
		return err
	}

	if qualifier, ok := externalAccountQualifier(g.Grantee); ok {
		if err := fs.removeExternalAccountGrant(ctx, path, qualifier); err != nil {
			wrappedErr := errors.Wrap(err, "cephmount: failed to remove grant for external account")
			fs.logOperationError(ctx, "RemoveGrant", path, wrappedErr)
			return wrappedErr
		}
		return nil
	}

	// Use setfacl system command to remove permissions
	err = fs.removeGrantViaSetfacl(ctx, path, g)
	if err != nil {
		wrappedErr := errors.Wrap(err, "cephmount: failed to remove grant via setfacl")
		fs.logOperationError(ctx, "RemoveGrant", path, wrappedErr)
		return wrappedErr
	}

	return nil
}

func (fs *cephmountfs) UpdateGrant(ctx context.Context, ref *provider.Reference, g *provider.Grant) (err error) {
	// Update is the same as add for setfacl
	return fs.AddGrant(ctx, ref, g)
}

func (fs *cephmountfs) DenyGrant(ctx context.Context, ref *provider.Reference, g *provider.Grantee) (err error) {
	// Deny is the same as remove
	grant := &provider.Grant{
		Grantee:     g,
		Permissions: &provider.ResourcePermissions{},
	}
	return fs.RemoveGrant(ctx, ref, grant)
}

func (fs *cephmountfs) ListGrants(ctx context.Context, ref *provider.Reference) (glist []*provider.Grant, err error) {
	path, err := fs.resolveRef(ctx, ref)
	if err != nil {
		wrappedErr := errors.Wrap(err, "cephmount: failed to resolve reference")
		fs.logOperationError(ctx, "ListGrants", "", wrappedErr)
		return nil, wrappedErr
	}

	fs.logOperation(ctx, "ListGrants", path)

	if err := fs.authorizeExternal(ctx, path, "ListGrants", canListGrants); err != nil {
		fs.logOperationError(ctx, "ListGrants", path, err)
		return nil, err
	}

	fullPath := filepath.Join(fs.chrootDir, path)

	log := appctx.GetLogger(ctx)

	// Grants to external accounts live in xattrs, not in the POSIX ACL.
	external, err := fs.listExternalAccountGrants(ctx, fullPath)
	if err != nil {
		return nil, fs.grantsReadError(ctx, path, fullPath, err)
	}
	glist = append(glist, external...)

	// Use getfacl to read ACLs. A resource without any extended ACL is not an
	// error: getfacl succeeds and prints the base entries, which the loop below
	// skips. Anything failing here is a genuine read failure, and reporting it as
	// an empty grant list would be indistinguishable from an unshared resource.
	cmd := exec.CommandContext(ctx, "getfacl", "--omit-header", "--numeric", fullPath)
	output, err := cmd.CombinedOutput()
	if err != nil {
		// CombinedOutput folds in the stderr of getfacl, which says why.
		return nil, fs.grantsReadError(ctx, path, fullPath,
			errors.Wrapf(err, "cephmount: getfacl failed: %s", strings.TrimSpace(string(output))))
	}

	// Parse getfacl output
	lines := strings.SplitSeq(string(output), "\n")
	for line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// Parse ACL entry format: user:uid:rwx or group:gid:rwx (numeric due to --numeric flag)
		parts := strings.Split(line, ":")
		if len(parts) < 3 {
			continue
		}

		entryType := parts[0]
		identifier := parts[1] // This is numeric UID or GID
		permsStr := parts[2]

		// Skip base entries (owner, group, other, mask)
		if identifier == "" || entryType == "mask" || entryType == "other" {
			continue
		}

		// Convert rwx string to ResourcePermissions
		perms := fs.aclStringToPermissions(permsStr)

		var grant *provider.Grant
		switch entryType {
		case "user":
			// This entry lets the external accounts through the kernel. Their grants are the xattrs above.
			if identifier == strconv.Itoa(fs.conf.ExternalAccountsUserUID) {
				continue
			}
			userID, err := fs.lookupUserID(ctx, identifier)
			if _, ok := err.(errtypes.IsNotFound); ok {
				// Cannot resolve UID to username - skip this entry
				log.Debug().
					Str("uid", identifier).
					Err(err).
					Msg("cephmount: skipping user ACL entry - cannot resolve UID to username")
				continue
			}
			if err != nil {
				// A grant left out reads as a grant that is not there.
				return nil, fs.grantsReadError(ctx, path, fullPath, err)
			}

			grant = &provider.Grant{
				Grantee: &provider.Grantee{
					Type: provider.GranteeType_GRANTEE_TYPE_USER,
					Id:   &provider.Grantee_UserId{UserId: userID},
				},
				Permissions: perms,
			}

		case "group":
			// Not through the gateway like users: the rest group provider reads any claim
			// other than the group name as a name, thus a gid can match the wrong group.
			// Resolve numeric GID back to groupname
			groupInfo, err := user.LookupGroupId(identifier)
			if err != nil {
				// Cannot resolve GID to groupname - skip this entry
				log.Debug().
					Str("gid", identifier).
					Err(err).
					Msg("cephmount: skipping group ACL entry - cannot resolve GID to groupname")
				continue
			}

			grant = &provider.Grant{
				Grantee: &provider.Grantee{
					Type: provider.GranteeType_GRANTEE_TYPE_GROUP,
					Id:   &provider.Grantee_GroupId{GroupId: &grouppb.GroupId{OpaqueId: groupInfo.Name}},
				},
				Permissions: perms,
			}

		default:
			continue
		}

		if grant != nil {
			glist = append(glist, grant)
		}
	}

	return glist, nil
}

// updatePerms updates ResourcePermissions based on rwx string
func (fs *cephmountfs) GetQuota(ctx context.Context, ref *provider.Reference) (total uint64, used uint64, err error) {
	if ref == nil {
		wrappedErr := errors.New("error: ref is nil")
		fs.logOperationError(ctx, "GetQuota", "", wrappedErr)
		return 0, 0, wrappedErr
	}

	log := appctx.GetLogger(ctx)

	// capture the original received path for logging
	var receivedPath string
	if ref.Path != "" {
		receivedPath = ref.Path
	} else if ref.ResourceId != nil {
		receivedPath = fmt.Sprintf("ResourceId{StorageId:%s, OpaqueId:%s}", ref.ResourceId.StorageId, ref.ResourceId.OpaqueId)
	}

	path, err := fs.resolveRef(ctx, ref)
	if err != nil {
		wrappedErr := errors.Wrap(err, "cephmount: failed to resolve reference")
		fs.logOperationError(ctx, "GetQuota", "", wrappedErr)
		return 0, 0, wrappedErr
	}

	fs.logOperationWithPaths(ctx, "GetQuota", receivedPath, path)

	if err := fs.authorizeExternal(ctx, path, "GetQuota", canGetQuota); err != nil {
		fs.logOperationError(ctx, "GetQuota", path, err)
		return 0, 0, err
	}

	// build absolute path for xattr operations
	fullPath := filepath.Join(fs.chrootDir, path)

	// try to find ceph.quota.max_bytes in current path or ancestors
	total = fs.conf.UserQuotaBytes // default value
	currentPath := fullPath
	for {
		maxQuotaData, err := xattr.Get(currentPath, "ceph.quota.max_bytes")
		if err == nil {
			// Found the attribute
			total, _ = strconv.ParseUint(string(maxQuotaData), 10, 64)
			log.Debug().Str("found_at", currentPath).Msg("cephmount: ceph.quota.max_bytes found in ancestor")
			break
		}

		// check if error is "attribute not found" (continue to parent) vs other errors (stop)
		if errors.Is(err, xattr.ENOATTR) {
			// Attribute not found, try parent
			parentPath := filepath.Dir(currentPath)
			if parentPath == currentPath || parentPath == fs.chrootDir || parentPath == "/" {
				// Reached root without finding attribute
				log.Debug().Msg("cephmount: ceph.quota.max_bytes xattr not found in path or ancestors, using default")
				break
			}
			currentPath = parentPath
		} else {
			// other error occurred (path not found, permission denied, etc.), use default
			log.Debug().Err(err).Msg("cephmount: error reading ceph.quota.max_bytes xattr, using default")
			break
		}
	}

	// rbytes exists at every level and is not inherited like max_bytes
	// so we only check the path where the quota was found.
	usedQuotaData, err := xattr.Get(currentPath, xattrCephRbytes)
	if err == nil {
		// Found the attribute
		used, _ = strconv.ParseUint(string(usedQuotaData), 10, 64)
	} else {
		log.Debug().Err(err).Msg("cephmount: error reading ceph.dir.rbytes xattr, using 0")
	}

	return total, used, nil
}

// directorySize returns the recursive size in bytes of the subtree rooted at the
// given chroot-relative directory, or 0 if it cannot be measured.
func (fs *cephmountfs) directorySize(path string) uint64 {
	fullPath := filepath.Join(fs.chrootDir, path)

	if rbytes, err := xattr.Get(fullPath, xattrCephRbytes); err == nil {
		size, err := strconv.ParseUint(string(rbytes), 10, 64)
		if err == nil {
			return size
		}
	}

	// Only walk without Ceph: a listing would otherwise walk once per subdirectory.
	if !fs.conf.TestingAllowLocalMode {
		return 0
	}

	size, err := fs.calculateDirectorySize(fullPath)
	if err != nil {
		return 0
	}
	return size
}

func (fs *cephmountfs) calculateDirectorySize(root string) (uint64, error) {
	var size uint64

	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			size += uint64(info.Size())
		}
		return nil
	})

	return size, err
}

func (fs *cephmountfs) CreateReference(ctx context.Context, path string, targetURI *url.URL) (err error) {
	return errors.New("error: CreateReference not implemented")
}

func (fs *cephmountfs) Shutdown(ctx context.Context) (err error) {
	// Clean up ceph connection if it exists
	if fs.cephAdminConn != nil {
		// Currently disabled to avoid ceph dependencies
		// if fs.cephAdminConn.adminMount != nil {
		//     _ = fs.cephAdminConn.adminMount.Unmount()
		//     _ = fs.cephAdminConn.adminMount.Release()
		// }
		// if fs.cephAdminConn.radosConn != nil {
		//     fs.cephAdminConn.radosConn.Shutdown()
		// }
	}
	return nil
}

func (fs *cephmountfs) SetArbitraryMetadata(ctx context.Context, ref *provider.Reference, md *provider.ArbitraryMetadata) (err error) {
	path, err := fs.resolveRef(ctx, ref)
	if err != nil {
		wrappedErr := errors.Wrap(err, "cephmount: failed to resolve reference")
		fs.logOperationError(ctx, "SetArbitraryMetadata", "", wrappedErr)
		return wrappedErr
	}

	fs.logOperation(ctx, "SetArbitraryMetadata", path)

	if err := fs.authorizeExternal(ctx, path, "SetArbitraryMetadata", canUpload); err != nil {
		fs.logOperationError(ctx, "SetArbitraryMetadata", path, err)
		return err
	}

	fullPath := filepath.Join(fs.chrootDir, path)
	for k, v := range md.Metadata {
		if !strings.HasPrefix(k, xattrUserNs) {
			k = xattrUserNs + k
		}
		if strings.HasPrefix(k, xattrExtShare) {
			// These hold grants to external accounts and are owned by AddGrant/RemoveGrant.
			wrappedErr := errtypes.BadRequest(fmt.Sprintf("cephmount: key %s is reserved", k))
			fs.logOperationError(ctx, "SetArbitraryMetadata", path, wrappedErr)
			return wrappedErr
		}
		if err := xattr.Set(fullPath, k, []byte(v)); err != nil {
			wrappedErr := errors.Wrap(err, "cephmount: failed to set xattr")
			fs.logOperationError(ctx, "SetArbitraryMetadata", path, wrappedErr)
			return wrappedErr
		}
	}

	return nil
}

func (fs *cephmountfs) UnsetArbitraryMetadata(ctx context.Context, ref *provider.Reference, keys []string) (err error) {
	path, err := fs.resolveRef(ctx, ref)
	if err != nil {
		wrappedErr := errors.Wrap(err, "cephmount: failed to resolve reference")
		fs.logOperationError(ctx, "UnsetArbitraryMetadata", "", wrappedErr)
		return wrappedErr
	}

	fs.logOperation(ctx, "UnsetArbitraryMetadata", path)

	if err := fs.authorizeExternal(ctx, path, "UnsetArbitraryMetadata", canUpload); err != nil {
		fs.logOperationError(ctx, "UnsetArbitraryMetadata", path, err)
		return err
	}

	fullPath := filepath.Join(fs.chrootDir, path)
	for _, key := range keys {
		if !strings.HasPrefix(key, xattrUserNs) {
			key = xattrUserNs + key
		}
		if strings.HasPrefix(key, xattrExtShare) {
			// These hold grants to external accounts and are owned by AddGrant/RemoveGrant.
			wrappedErr := errtypes.BadRequest(fmt.Sprintf("cephmount: key %s is reserved", key))
			fs.logOperationError(ctx, "UnsetArbitraryMetadata", path, wrappedErr)
			return wrappedErr
		}
		if err := xattr.Remove(fullPath, key); err != nil {
			// Ignore if the attribute doesn't exist
			if !errors.Is(err, xattr.ENOATTR) {
				wrappedErr := errors.Wrap(err, "cephmount: failed to remove xattr")
				fs.logOperationError(ctx, "UnsetArbitraryMetadata", path, wrappedErr)
				return wrappedErr
			}
		}
	}

	return nil
}

func (fs *cephmountfs) TouchFile(ctx context.Context, ref *provider.Reference) error {
	path, err := fs.resolveRef(ctx, ref)
	if err != nil {
		return err
	}

	fs.logOperation(ctx, "TouchFile", path)

	if err := fs.authorizeExternal(ctx, path, "TouchFile", canUpload); err != nil {
		fs.logOperationError(ctx, "TouchFile", path, err)
		return err
	}

	// Create parent directory if needed using chrooted operations
	parentDir := filepath.Dir(path)
	if parentDir != "." {
		if err := fs.rootFS.MkdirAll(parentDir, os.FileMode(fs.conf.DirPerms)); err != nil {
			return errors.Wrap(err, "cephmount: failed to create parent directory")
		}
	}

	// Use chrooted file operations
	file, err := fs.rootFS.OpenFile(path, os.O_CREATE|os.O_WRONLY, os.FileMode(fs.conf.FilePerms))
	if err != nil {
		return errors.Wrap(err, "cephmount: failed to touch file")
	}
	defer file.Close()

	return nil
}

func (fs *cephmountfs) EmptyRecycle(ctx context.Context) error {
	return errtypes.NotSupported("unimplemented")
}

func (fs *cephmountfs) CreateStorageSpace(ctx context.Context, req *provider.CreateStorageSpaceRequest) (r *provider.CreateStorageSpaceResponse, err error) {
	return nil, errtypes.NotSupported("unimplemented")
}

func (fs *cephmountfs) PurgeRecycleItem(ctx context.Context, basePath, key, relativePath string) error {
	return errtypes.NotSupported("unimplemented")
}

func (fs *cephmountfs) ListStorageSpaces(ctx context.Context, filter []*provider.ListStorageSpacesRequest_Filter) ([]*provider.StorageSpace, error) {
	return nil, errtypes.NotSupported("unimplemented")
}

func (fs *cephmountfs) UpdateStorageSpace(ctx context.Context, req *provider.UpdateStorageSpaceRequest) (*provider.UpdateStorageSpaceResponse, error) {
	return nil, errtypes.NotSupported("unimplemented")
}

// Lock implementation using file locks

func encodeLock(l *provider.Lock) string {
	data, _ := json.Marshal(l)
	return b64.StdEncoding.EncodeToString(data)
}

func decodeLock(content string) (*provider.Lock, error) {
	d, err := b64.StdEncoding.DecodeString(content)
	if err != nil {
		return nil, err
	}

	l := &provider.Lock{}
	if err = json.Unmarshal(d, l); err != nil {
		return nil, err
	}

	return l, nil
}

func (fs *cephmountfs) SetLock(ctx context.Context, ref *provider.Reference, lock *provider.Lock) error {
	path, err := fs.resolveRef(ctx, ref)
	if err != nil {
		return err
	}

	fs.logOperation(ctx, "SetLock", path)

	if err := fs.authorizeExternal(ctx, path, "SetLock", canUpload); err != nil {
		fs.logOperationError(ctx, "SetLock", path, err)
		return err
	}

	log := appctx.GetLogger(ctx)
	log.Debug().Str("path", path).Str("lockId", lock.LockId).Str("appName", lock.AppName).
		Int32("type", int32(lock.Type)).Msg("cephmount: SetLock: requested")

	// Open the file for locking
	fullPath := filepath.Join(fs.chrootDir, path)
	file, err := os.OpenFile(fullPath, os.O_RDWR, os.FileMode(fs.conf.FilePerms))
	if err != nil {
		log.Error().Str("path", path).Str("fullPath", fullPath).Err(err).Msg("cephmount: SetLock: failed to open file for locking")
		return errors.Wrap(err, "cephmount: failed to open file for locking")
	}
	defer file.Close()

	// Try to acquire a file lock
	lockType := syscall.LOCK_EX
	if lock.Type == provider.LockType_LOCK_TYPE_SHARED {
		lockType = syscall.LOCK_SH
	}

	if err := syscall.Flock(int(file.Fd()), lockType|syscall.LOCK_NB); err != nil {
		log.Error().Str("path", path).Err(err).Msg("cephmount: SetLock: failed to acquire flock")
		return errors.Wrap(err, "cephmount: failed to acquire file lock")
	}

	// Store lock metadata as extended attribute
	md := &provider.ArbitraryMetadata{
		Metadata: map[string]string{
			xattrLock: encodeLock(lock),
		},
	}
	if err := fs.SetArbitraryMetadata(ctx, ref, md); err != nil {
		log.Error().Str("path", path).Str("lockId", lock.LockId).Err(err).Msg("cephmount: SetLock: failed to store lock xattr")
		return err
	}
	log.Debug().Str("path", path).Str("lockId", lock.LockId).Str("appName", lock.AppName).Msg("cephmount: SetLock: lock stored")
	return nil
}

func (fs *cephmountfs) GetLock(ctx context.Context, ref *provider.Reference) (*provider.Lock, error) {
	path, err := fs.resolveRef(ctx, ref)
	if err != nil {
		return nil, err
	}

	fs.logOperation(ctx, "GetLock", path)

	if err := fs.authorizeExternal(ctx, path, "GetLock", canStat); err != nil {
		fs.logOperationError(ctx, "GetLock", path, err)
		return nil, err
	}

	log := appctx.GetLogger(ctx)

	// Try to read lock metadata
	fullPath := filepath.Join(fs.chrootDir, path)
	buf, err := xattr.Get(fullPath, xattrLock)
	// ENOATTR (ENODATA on Linux, "no data available") means the lock
	// xattr is not set, i.e. the file is not locked.
	if len(buf) == 0 || (err != nil && !errors.Is(err, xattr.ENOATTR)) {
		log.Debug().Str("path", path).Err(err).Msg("cephmount: GetLock: no lock xattr present, returning NotFound")
		return nil, errtypes.NotFound("lock not found for ref")
	}
	if err != nil {
		log.Error().Str("path", path).Err(err).Msg("cephmount: GetLock: unreadable lock payload")
		return nil, errors.Wrap(err, "cephmount: unreadable lock payload")
	}

	lock, err := decodeLock(string(buf))
	if err != nil {
		log.Error().Str("path", path).Err(err).Msg("cephmount: GetLock: malformed lock payload")
		return nil, errors.Wrap(err, "cephmount: malformed lock payload")
	}

	// Check if lock has expired. The stale xattr is left where it is: reading a
	// lock must not write, and SetLock overwrites it without looking anyway.
	ttl := time.Until(time.Unix(int64(lock.Expiration.Seconds), 0))
	if ttl < 0 {
		log.Debug().Str("path", path).Str("lockId", lock.LockId).Str("appName", lock.AppName).
			Dur("expired_ago", -ttl).Msg("cephmount: GetLock: lock expired, returning NotFound")
		return nil, errtypes.NotFound("lock not found for ref")
	}

	log.Debug().Str("path", path).Str("lockId", lock.LockId).Str("appName", lock.AppName).
		Dur("ttl", ttl).Msg("cephmount: GetLock: returning active lock")
	return lock, nil
}

func (fs *cephmountfs) RefreshLock(ctx context.Context, ref *provider.Reference, newLock *provider.Lock, existingLockID string) error {
	oldLock, err := fs.GetLock(ctx, ref)
	if err != nil {
		switch err.(type) {
		case errtypes.NotFound:
			return errtypes.BadRequest("file was not locked")
		default:
			return err
		}
	}

	// Check if the holder is the same
	if !sameHolder(oldLock, newLock) {
		return errtypes.BadRequest("caller does not hold the lock")
	}

	if existingLockID != "" && oldLock.LockId != existingLockID {
		return errtypes.BadRequest("lock id does not match")
	}

	return fs.SetLock(ctx, ref, newLock)
}

func (fs *cephmountfs) Unlock(ctx context.Context, ref *provider.Reference, lock *provider.Lock) error {
	path, err := fs.resolveRef(ctx, ref)
	if err != nil {
		return err
	}

	fs.logOperation(ctx, "Unlock", path)

	if err := fs.authorizeExternal(ctx, path, "Unlock", canUpload); err != nil {
		fs.logOperationError(ctx, "Unlock", path, err)
		return err
	}

	log := appctx.GetLogger(ctx)
	log.Debug().Str("path", path).Str("lockId", lock.LockId).Str("appName", lock.AppName).Msg("cephmount: Unlock: requested")

	oldLock, err := fs.GetLock(ctx, ref)
	if err != nil {
		switch err.(type) {
		case errtypes.NotFound:
			log.Debug().Str("path", path).Msg("cephmount: Unlock: file not locked")
			return errtypes.BadRequest("file not found or not locked")
		default:
			return err
		}
	}

	// Check if the lock id matches
	if oldLock.LockId != lock.LockId {
		log.Warn().Str("path", path).Str("requestedLockId", lock.LockId).Str("storedLockId", oldLock.LockId).
			Msg("cephmount: Unlock: lock id does not match")
		return errtypes.BadRequest("lock id does not match")
	}

	if !sameHolder(oldLock, lock) {
		log.Warn().Str("path", path).Str("storedAppName", oldLock.AppName).Str("requestedAppName", lock.AppName).
			Msg("cephmount: Unlock: caller does not hold the lock")
		return errtypes.BadRequest("caller does not hold the lock")
	}

	// Open the file and unlock it
	fullPath := filepath.Join(fs.chrootDir, path)
	file, err := os.OpenFile(fullPath, os.O_RDWR, os.FileMode(fs.conf.FilePerms))
	if err != nil {
		log.Error().Str("path", path).Str("fullPath", fullPath).Err(err).Msg("cephmount: Unlock: failed to open file for unlocking")
		return errors.Wrap(err, "cephmount: failed to open file for unlocking")
	}
	defer file.Close()

	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_UN); err != nil {
		log.Error().Str("path", path).Err(err).Msg("cephmount: Unlock: failed to release flock")
		return errors.Wrap(err, "cephmount: failed to release file lock")
	}

	// Remove lock metadata
	if err := fs.UnsetArbitraryMetadata(ctx, ref, []string{xattrLock}); err != nil {
		log.Error().Str("path", path).Str("lockId", lock.LockId).Err(err).Msg("cephmount: Unlock: failed to remove lock xattr")
		return err
	}
	log.Debug().Str("path", path).Str("lockId", lock.LockId).Msg("cephmount: Unlock: lock removed")
	return nil
}

// grantsReadError reports a failure to read the grants of a resource. A resource
// that is gone is a NotFound rather than an internal error, which is what the
// caller of ListGrants needs to tell the two apart.
func (fs *cephmountfs) grantsReadError(ctx context.Context, path, fullPath string, err error) error {
	if _, statErr := os.Stat(fullPath); os.IsNotExist(statErr) {
		err = errtypes.NotFound(path)
	}
	fs.logOperationError(ctx, "ListGrants", path, err)
	return err
}

// resolveGranteeIdentifier resolves a grantee (user or group) to their system identifier (UID or GID)
func (fs *cephmountfs) resolveGranteeIdentifier(ctx context.Context, grant *provider.Grant) (granteeType, identifier string, err error) {
	log := appctx.GetLogger(ctx)

	// Not through sssd, which can take tens of seconds for a name that it has not cached.
	gw, err := service.Gateway(ctx)
	if err != nil {
		return "", "", errors.Wrap(err, "cephmount: error getting gateway grpc client")
	}

	switch grant.Grantee.Type {
	case provider.GranteeType_GRANTEE_TYPE_USER:
		userId := grant.Grantee.GetUserId()
		if userId == nil {
			return "", "", errors.New("cephmount: user grantee without user ID")
		}

		res, err := gw.GetUser(ctx, &userv1beta1.GetUserRequest{UserId: userId, SkipFetchingUserGroups: true})
		if err != nil {
			return "", "", errors.Wrapf(err, "cephmount: failed to get user '%s'", userId.OpaqueId)
		}
		if code := res.GetStatus().GetCode(); code != rpc.Code_CODE_OK {
			return "", "", errors.Errorf("cephmount: failed to get user '%s': %s: %s", userId.OpaqueId, code, res.GetStatus().GetMessage())
		}
		// Zero means that the user has no uid. The ACL entry would then name root.
		uid := res.GetUser().GetUidNumber()
		if uid == 0 {
			return "", "", errors.Errorf("cephmount: user '%s' has no uid", userId.OpaqueId)
		}
		if id := res.GetUser().GetId(); id != nil {
			// Replace a cached NOT_FOUND for this UID, which would hide the new grant from ListGrants.
			_ = fs.userIDCache.Set(strconv.FormatInt(uid, 10), id)
		}
		log.Debug().
			Str("username", userId.OpaqueId).
			Int64("uid", uid).
			Msg("cephmount: resolved username to UID")

		return "u", strconv.FormatInt(uid, 10), nil

	case provider.GranteeType_GRANTEE_TYPE_GROUP:
		groupId := grant.Grantee.GetGroupId()
		if groupId == nil {
			return "", "", errors.New("cephmount: group grantee without group ID")
		}

		// Without the members: a large e-group takes long to expand.
		res, err := gw.GetGroup(ctx, &grouppb.GetGroupRequest{GroupId: groupId, SkipFetchingMembers: true})
		if err != nil {
			return "", "", errors.Wrapf(err, "cephmount: failed to get group '%s'", groupId.OpaqueId)
		}
		if code := res.GetStatus().GetCode(); code != rpc.Code_CODE_OK {
			return "", "", errors.Errorf("cephmount: failed to get group '%s': %s: %s", groupId.OpaqueId, code, res.GetStatus().GetMessage())
		}
		gid := res.GetGroup().GetGidNumber()
		if gid == 0 {
			return "", "", errors.Errorf("cephmount: group '%s' has no gid", groupId.OpaqueId)
		}
		log.Debug().
			Str("groupname", groupId.OpaqueId).
			Int64("gid", gid).
			Msg("cephmount: resolved groupname to GID")

		return "g", strconv.FormatInt(gid, 10), nil

	default:
		return "", "", errors.New("cephmount: invalid grantee type")
	}
}

// addGrantViaSetfacl adds a grant using the setfacl system command
func (fs *cephmountfs) addGrantViaSetfacl(ctx context.Context, path string, grant *provider.Grant) error {
	log := appctx.GetLogger(ctx)
	fullPath := filepath.Join(fs.chrootDir, path)

	info, err := os.Stat(fullPath)
	if err != nil {
		return errors.Wrap(err, "cephmount: failed to stat path")
	}

	granteeType, identifier, err := fs.resolveGranteeIdentifier(ctx, grant)
	if err != nil {
		return err
	}

	aclEntry := fmt.Sprintf("%s:%s:%s", granteeType, identifier, fs.permissionsToACLString(grant.Permissions))

	// Build setfacl command
	args := []string{"-m", aclEntry}
	if info.IsDir() {
		// Also set default ACLs for directories
		args = append(args, "-m", "d:"+aclEntry)
		// Recursive flag must come last before the path
		args = append(args, "-R")
	}
	args = append(args, fullPath)

	log.Debug().
		Str("path", fullPath).
		Str("acl_entry", aclEntry).
		Strs("args", args).
		Msg("cephmount: executing setfacl")

	// Execute setfacl
	cmd := exec.CommandContext(ctx, "setfacl", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		log.Error().
			Err(err).
			Str("path", fullPath).
			Str("output", string(output)).
			Msg("cephmount: setfacl failed")
		return errors.Wrapf(err, "cephmount: setfacl failed: %s", string(output))
	}

	log.Debug().
		Str("path", fullPath).
		Msg("cephmount: setfacl succeeded")

	return nil
}

// removeGrantViaSetfacl removes a grant using the setfacl system command
func (fs *cephmountfs) removeGrantViaSetfacl(ctx context.Context, path string, grant *provider.Grant) error {
	log := appctx.GetLogger(ctx)
	fullPath := filepath.Join(fs.chrootDir, path)

	info, err := os.Stat(fullPath)
	if err != nil {
		return errors.Wrap(err, "cephmount: failed to stat path")
	}

	granteeType, identifier, err := fs.resolveGranteeIdentifier(ctx, grant)
	if err != nil {
		return err
	}

	aclEntry := fmt.Sprintf("%s:%s", granteeType, identifier)

	// Build setfacl command with -x to remove
	args := []string{"-x", aclEntry}
	if info.IsDir() {
		// Also remove from default ACLs for directories
		args = append(args, "-x", "d:"+aclEntry)
		// Recursive flag must come last before the path
		args = append(args, "-R")
	}
	args = append(args, fullPath)

	log.Debug().
		Str("path", fullPath).
		Str("acl_entry", aclEntry).
		Strs("args", args).
		Msg("cephmount: executing setfacl for removal")

	// Execute setfacl
	cmd := exec.CommandContext(ctx, "setfacl", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		// Ignore error if entry doesn't exist
		if !strings.Contains(string(output), "No such file or directory") {
			log.Error().
				Err(err).
				Str("path", fullPath).
				Str("output", string(output)).
				Msg("cephmount: setfacl removal failed")
			return errors.Wrapf(err, "cephmount: setfacl removal failed: %s", string(output))
		}
	}

	log.Debug().
		Str("path", fullPath).
		Msg("cephmount: setfacl removal succeeded")

	return nil
}

// roleForAccess maps read and write access on a resource to the role that grants it
func roleForAccess(canRead, canWrite bool) *permissions.Role {
	switch {
	case canRead && canWrite:
		return permissions.NewEditorRole()
	case canRead:
		return permissions.NewViewerRole()
	case canWrite:
		return permissions.NewUploaderRole()
	default:
		return permissions.NewDeniedRole()
	}
}

// aclStringToPermissions converts ACL rwx string to CS3 ResourcePermissions
func (fs *cephmountfs) aclStringToPermissions(aclStr string) *provider.ResourcePermissions {
	return roleForAccess(strings.Contains(aclStr, "r"), strings.Contains(aclStr, "w")).CS3ResourcePermissions()
}

// permissionsToACLString converts CS3 ResourcePermissions to ACL rwx string
func (fs *cephmountfs) permissionsToACLString(perms *provider.ResourcePermissions) string {
	var result string

	// Read permission
	if perms.Stat || perms.GetPath || perms.GetQuota || perms.ListGrants || perms.InitiateFileDownload {
		result += "r"
	} else {
		result += "-"
	}

	// Write permission
	if perms.CreateContainer || perms.Move || perms.Delete || perms.InitiateFileUpload ||
		perms.AddGrant || perms.UpdateGrant || perms.RemoveGrant || perms.DenyGrant ||
		perms.RestoreFileVersion || perms.PurgeRecycle || perms.RestoreRecycleItem {
		result += "w"
	} else {
		result += "-"
	}

	// Execute permission
	if perms.ListRecycle || perms.ListContainer || perms.ListFileVersions {
		result += "x"
	} else {
		result += "-"
	}

	return result
}

// permToInt converts ResourcePermissions to rwx bits
func permToInt(rp *provider.ResourcePermissions) (result uint16) {
	if rp == nil {
		return 0b111 // rwx
	}
	if rp.Stat || rp.GetPath || rp.GetQuota || rp.ListGrants || rp.InitiateFileDownload {
		result |= 4
	}
	if rp.CreateContainer || rp.Move || rp.Delete || rp.InitiateFileUpload || rp.AddGrant || rp.UpdateGrant ||
		rp.RemoveGrant || rp.DenyGrant || rp.RestoreFileVersion || rp.PurgeRecycle || rp.RestoreRecycleItem {
		result |= 2
	}
	if rp.ListRecycle || rp.ListContainer || rp.ListFileVersions {
		result |= 1
	}
	return
}

// Helper function from the original ceph implementation
func sameHolder(l1, l2 *provider.Lock) bool {
	same := true
	if l1.User != nil || l2.User != nil {
		same = utils.UserEqual(l1.User, l2.User)
	}
	if l1.AppName != "" || l2.AppName != "" {
		same = l1.AppName == l2.AppName
	}
	return same
}
