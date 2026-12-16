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

package localfs

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"io"
	iofs "io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	grouppb "github.com/cs3org/go-cs3apis/cs3/identity/group/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"

	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/mime"
	"github.com/cs3org/reva/v3/pkg/storage"
	"github.com/cs3org/reva/v3/pkg/storage/fs/eos/acl"
	"github.com/cs3org/reva/v3/pkg/storage/utils/chunking"
	"github.com/cs3org/reva/v3/pkg/storage/utils/grants"
	"github.com/cs3org/reva/v3/pkg/storage/utils/templates"
	"github.com/cs3org/reva/v3/pkg/utils"
	"github.com/pkg/errors"
)

// Config holds the configuration details for the local fs.
type Config struct {
	Root                string `mapstructure:"root"`
	DisableHome         bool   `mapstructure:"disable_home"`
	UserLayout          string `mapstructure:"user_layout"`
	VirtualHomeTemplate string `mapstructure:"virtual_home_template"`
	ShareFolder         string `mapstructure:"share_folder"`
	DataTransfersFolder string `mapstructure:"data_transfers_folder"`
	Uploads             string `mapstructure:"uploads"`
	DataDirectory       string `mapstructure:"data_directory"`
	RecycleBin          string `mapstructure:"recycle_bin"`
	Versions            string `mapstructure:"versions"`
	VersionsLayout      string `mapstructure:"versions_layout"`
	Shadow              string `mapstructure:"shadow"`
	References          string `mapstructure:"references"`
	// DBEngine selects where the ACLs, the favorites, the metadata, the share
	// references and the recycle bin live. When it is empty the shared engine is
	// used; sqlite (or an empty engine) keeps the file next to the tree, postgres
	// keeps the rows in a database the revad instances share.
	DBEngine   string `mapstructure:"db_engine"`
	DBUsername string `mapstructure:"db_username"`
	DBPassword string `mapstructure:"db_password"`
	DBHost     string `mapstructure:"db_host"`
	DBPort     int    `mapstructure:"db_port"`
	DBName     string `mapstructure:"db_name"`
}

func (c *Config) ApplyDefaults() {
	if c.Root == "" {
		c.Root = "/var/tmp/reva"
	}

	if c.UserLayout == "" {
		c.UserLayout = "{{.Username}}"
	}

	if c.ShareFolder == "" {
		c.ShareFolder = "/MyShares"
	}

	if c.DataTransfersFolder == "" {
		c.DataTransfersFolder = "/DataTransfers"
	}

	// ensure share folder always starts with slash
	c.ShareFolder = path.Join("/", c.ShareFolder)

	c.DataDirectory = path.Join(c.Root, "data")
	c.Uploads = path.Join(c.Root, ".uploads")
	c.Shadow = path.Join(c.Root, ".shadow")

	c.References = path.Join(c.Shadow, "references")
	c.RecycleBin = path.Join(c.Shadow, "recycle_bin")
	c.Versions = path.Join(c.Shadow, "versions")

	if c.VersionsLayout == "" {
		c.VersionsLayout = "path"
	}
}

type localfs struct {
	conf         *Config
	dialect      dbDialect
	db           *sql.DB
	chunkHandler *chunking.ChunkHandler
}

// NewLocalFS returns a storage.FS interface implementation that controls then
// local filesystem.
func NewLocalFS(c *Config) (storage.FS, error) {
	c.ApplyDefaults()

	if c.VersionsLayout != "path" && c.VersionsLayout != "id" {
		return nil, errors.New("localfs: versions_layout must be \"path\" or \"id\"")
	}

	// create namespaces if they do not exist
	namespaces := []string{c.DataDirectory, c.Uploads, c.Shadow, c.References, c.RecycleBin, c.Versions}
	for _, v := range namespaces {
		if err := os.MkdirAll(v, 0755); err != nil {
			return nil, errors.Wrap(err, "could not create home dir "+v)
		}
	}

	dialect, db, err := openDB(c)
	if err != nil {
		return nil, errors.Wrap(err, "localfs: error initializing db")
	}

	return &localfs{
		conf:         c,
		dialect:      dialect,
		db:           db,
		chunkHandler: chunking.NewChunkHandler(c.Uploads),
	}, nil
}

func (fs *localfs) Shutdown(ctx context.Context) error {
	err := fs.db.Close()
	if err != nil {
		return errors.Wrap(err, "localfs: error closing db connection")
	}
	return nil
}

func (fs *localfs) resolve(ctx context.Context, ref *provider.Reference) (p string, err error) {
	if ref.ResourceId != nil {
		if p, err = fs.GetPathByID(ctx, ref.ResourceId); err != nil {
			return "", err
		}
		return path.Join(p, path.Join("/", ref.Path)), nil
	}

	if ref.Path != "" {
		return path.Join("/", ref.Path), nil
	}

	// reference is invalid
	return "", fmt.Errorf("invalid reference %+v. at least resource_id or path must be set", ref)
}

func getUser(ctx context.Context) (*userpb.User, error) {
	u, ok := appctx.ContextGetUser(ctx)
	if !ok {
		err := errors.Wrap(errtypes.UserRequired(""), "local: error getting user from ctx")
		return nil, err
	}
	return u, nil
}

// mdKeyLastModifiedBy is the arbitrary-metadata key that records who last wrote
// a resource. It is surfaced over DAV as oc:last-modified-by so a client can
// tell the acting user of the last write without an activity store.
const mdKeyLastModifiedBy = "last-modified-by"

// recordLastModifiedBy stores the acting user in the metadata DB for the
// wrapped path np. Best effort: a request without a user in the context (an
// internal job, say) simply records no author, and a write must never fail
// because authorship could not be recorded.
func (fs *localfs) recordLastModifiedBy(ctx context.Context, np string) {
	u, err := getUser(ctx)
	if err != nil || u == nil || u.Id == nil {
		return
	}

	// The Graph drive root reports the last editor of the space, so a write to
	// any resource also stamps the storage root. Without this the space root has
	// no author: it is never written to directly.
	paths := []string{np}
	if root := fs.wrap(ctx, "/"); root != np {
		paths = append(paths, root)
	}

	for _, p := range paths {
		fs.setMetadataOrClear(ctx, p, mdKeyLastModifiedBy, u.Username)
		fs.setMetadataOrClear(ctx, p, mdKeyLastModifiedBy+"-id", u.Id.OpaqueId)
		fs.setMetadataOrClear(ctx, p, mdKeyLastModifiedBy+"-display-name", u.DisplayName)
	}
}

// setMetadataOrClear writes value under key, or removes the key when value is
// empty: a stale value left by a previous writer would otherwise be paired with
// the new one (the old display name next to the new user, say).
func (fs *localfs) setMetadataOrClear(ctx context.Context, resource, key, value string) {
	var err error
	if value == "" {
		err = fs.removeFromMetadataDB(ctx, resource, key)
	} else {
		err = fs.addToMetadataDB(ctx, resource, key, value)
	}
	if err != nil {
		appctx.GetLogger(ctx).Warn().Err(err).Str("path", resource).Str("key", key).Msg("localfs: could not record last-modified-by")
	}
}

// getVirtualHome returns the virtual home path for the current user when
// VirtualHomeTemplate is configured (e.g., "/home/einstein").
func (fs *localfs) getVirtualHome(ctx context.Context) (string, error) {
	if fs.conf.VirtualHomeTemplate == "" {
		return "", nil
	}
	u, err := getUser(ctx)
	if err != nil {
		return "", err
	}
	return templates.WithUser(u, fs.conf.VirtualHomeTemplate), nil
}

func (fs *localfs) wrap(ctx context.Context, p string) string {
	log := appctx.GetLogger(ctx)
	// Normalize and secure: path.Join("/", p) collapses ".." and "." and produces
	// a single leading slash so stripVirtualHomePrefix and later logic see a stable form.
	p = path.Join("/", p)

	// Strip virtual home prefix to map virtual namespace to flat per-user storage.
	// Example: /home/einstein/file.txt -> /file.txt (stored as data/einstein/file.txt)
	if virtualHome, err := fs.getVirtualHome(ctx); err == nil && virtualHome != "" {
		p = fs.stripVirtualHomePrefix(p, virtualHome)
	}

	// Build internal path under DataDirectory (and per-user layout). p is normalized
	// above with a leading slash; path.Join(dataDir, layout, "/file.txt") would
	// ignore dataDir and layout. Use a relative segment so the result stays under
	// the user dir.
	pRel := strings.TrimPrefix(p, "/")
	var internal string
	if !fs.conf.DisableHome {
		layout, err := fs.GetHome(ctx)
		if err != nil {
			panic(err)
		}
		internal = path.Join(fs.conf.DataDirectory, layout, pRel)
	} else {
		internal = path.Join(fs.conf.DataDirectory, pRel)
	}
	log.Debug().Str("old", p).Str("pRel", pRel).Str("wrapped", internal).Msg("localfs: wrap")
	return internal
}

// stripVirtualHomePrefix removes the virtual namespace prefix from incoming paths.
// Handles multiple path patterns caused by gateway routing behavior.
func (fs *localfs) stripVirtualHomePrefix(p, virtualHome string) string {
	virtualHomeParent := path.Dir(virtualHome)
	virtualHomeBase := path.Base(virtualHome)

	switch {
	case isExactVirtualHome(p, virtualHome):
		// /home/einstein -> /
		return "/"

	case isFullVirtualPath(p, virtualHome):
		// /home/einstein/Test.txt -> /Test.txt
		return strings.TrimPrefix(p, virtualHome)

	case isParentOfVirtualHome(p, virtualHome):
		// /home -> / (when virtual home is /home/einstein)
		return "/"

	case isGatewayStrippedParent(p, virtualHomeParent):
		// /home/Test.txt -> /Test.txt (gateway omits username)
		return strings.TrimPrefix(p, virtualHomeParent)

	case isGatewayStrippedUsername(p, virtualHomeBase):
		// /einstein/Test.txt -> /Test.txt (WebDAV "home" alias strips /home)
		return strings.TrimPrefix(p, "/"+virtualHomeBase)

	default:
		return p
	}
}

// Path pattern predicates for virtual home stripping

func isExactVirtualHome(p, virtualHome string) bool {
	return p == virtualHome
}

func isFullVirtualPath(p, virtualHome string) bool {
	return strings.HasPrefix(p, virtualHome+"/")
}

func isParentOfVirtualHome(p, virtualHome string) bool {
	return strings.HasPrefix(virtualHome, p+"/")
}

func isGatewayStrippedParent(p, virtualHomeParent string) bool {
	return virtualHomeParent != "/" && virtualHomeParent != "." &&
		strings.HasPrefix(p, virtualHomeParent+"/")
}

func isGatewayStrippedUsername(p, virtualHomeBase string) bool {
	return virtualHomeBase != "/" && virtualHomeBase != "." &&
		strings.HasPrefix(p, "/"+virtualHomeBase+"/")
}

func (fs *localfs) wrapReferences(ctx context.Context, p string) string {
	var internal string
	if !fs.conf.DisableHome {
		layout, err := fs.GetHome(ctx)
		if err != nil {
			panic(err)
		}
		internal = path.Join(fs.conf.References, layout, p)
	} else {
		internal = path.Join(fs.conf.References, p)
	}
	return internal
}

func (fs *localfs) wrapRecycleBin(ctx context.Context, p string) string {
	var internal string
	if !fs.conf.DisableHome {
		layout, err := fs.GetHome(ctx)
		if err != nil {
			panic(err)
		}
		internal = path.Join(fs.conf.RecycleBin, layout, p)
	} else {
		internal = path.Join(fs.conf.RecycleBin, p)
	}
	return internal
}

func (fs *localfs) wrapVersions(ctx context.Context, p string) string {
	p = path.Join("/", p)
	var internal string
	if !fs.conf.DisableHome {
		layout, err := fs.GetHome(ctx)
		if err != nil {
			panic(err)
		}
		internal = path.Join(fs.conf.Versions, layout, p)
	} else {
		internal = path.Join(fs.conf.Versions, p)
	}
	return internal
}

// versionsLayoutDir is the directory that holds the versions of the current
// user. The id-keyed layout keeps one directory per file under it.
func (fs *localfs) versionsLayoutDir(ctx context.Context) string {
	if fs.conf.DisableHome {
		return fs.conf.Versions
	}
	layout, err := fs.GetHome(ctx)
	if err != nil {
		panic(err)
	}
	return path.Join(fs.conf.Versions, layout)
}

// versionsDirForID returns the versions directory of the file with the given
// id. The directory does not move when the file is renamed or moved.
func (fs *localfs) versionsDirForID(ctx context.Context, id string) string {
	return path.Join(fs.versionsLayoutDir(ctx), id)
}

// adoptLegacyVersions moves the path-based versions of resource into the
// id-keyed directory, so a move keeps the history that predates the switch to
// versions_layout = "id".
func (fs *localfs) adoptLegacyVersions(ctx context.Context, resource, id string) error {
	legacy := fs.wrapVersions(ctx, resource)
	if _, err := os.Stat(legacy); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	idDir := fs.versionsDirForID(ctx, id)
	if err := os.MkdirAll(path.Dir(idDir), 0755); err != nil {
		return err
	}
	if _, err := os.Stat(idDir); os.IsNotExist(err) {
		return os.Rename(legacy, idDir)
	}
	entries, err := os.ReadDir(legacy)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		target := path.Join(idDir, e.Name())
		if _, err := os.Stat(target); err == nil {
			continue
		}
		if err := os.Rename(path.Join(legacy, e.Name()), target); err != nil {
			return err
		}
	}
	return os.RemoveAll(legacy)
}

// versionsDir returns the directory that receives the next revision of np.
// With versions_layout=id it is keyed by a stable id stored in the database;
// otherwise it mirrors the data tree, as before.
func (fs *localfs) versionsDir(ctx context.Context, np string) (string, error) {
	if fs.conf.VersionsLayout != "id" {
		return fs.wrapVersions(ctx, fs.unwrap(ctx, np)), nil
	}
	id, err := fs.ensureVersionID(ctx, np)
	if err != nil {
		return "", err
	}
	return fs.versionsDirForID(ctx, id), nil
}

// versionDirs returns the directories to read revisions from, in order. With
// versions_layout=id the id-keyed directory comes first and the old
// path-based directory is kept as a fallback, so versions written before the
// switch stay visible.
func (fs *localfs) versionDirs(ctx context.Context, np string) []string {
	pathDir := fs.wrapVersions(ctx, np)
	if fs.conf.VersionsLayout != "id" {
		return []string{pathDir}
	}
	dirs := []string{}
	if id, ok, err := fs.getVersionID(ctx, fs.wrap(ctx, np)); err == nil && ok {
		dirs = append(dirs, fs.versionsDirForID(ctx, id))
	}
	if len(dirs) == 0 || dirs[0] != pathDir {
		dirs = append(dirs, pathDir)
	}
	return dirs
}

// revisionPath returns the path of a revision, looking in the id-keyed
// directory first and in the old path-based directory after it. The key is
// accepted with or without the "v" prefix, because ListRevisions reports it
// without the prefix while the files carry it.
func (fs *localfs) revisionPath(ctx context.Context, np, revisionKey string) (string, error) {
	for _, dir := range fs.versionDirs(ctx, np) {
		for _, name := range []string{revisionKey, "v" + revisionKey} {
			vp := path.Join(dir, name)
			if fi, err := os.Stat(vp); err == nil && fi.Mode().IsRegular() {
				return vp, nil
			}
		}
	}
	return "", errtypes.NotFound(revisionKey)
}

// dropVersionsOf removes the versions of a destination that a move replaces.
func (fs *localfs) dropVersionsOf(ctx context.Context, internal string) error {
	if fs.conf.VersionsLayout != "id" {
		return nil
	}
	id, ok, err := fs.getVersionID(ctx, internal)
	if err != nil || !ok {
		return err
	}
	if err := os.RemoveAll(fs.versionsDirForID(ctx, id)); err != nil {
		return errors.Wrap(err, "localfs: error removing the versions of the destination")
	}
	return fs.removeVersionID(ctx, internal)
}

func (fs *localfs) unwrap(ctx context.Context, np string) string {
	log := appctx.GetLogger(ctx)
	ns := fs.getNsMatch(np, []string{fs.conf.DataDirectory, fs.conf.References, fs.conf.RecycleBin, fs.conf.Versions})
	var external string
	if !fs.conf.DisableHome {
		layout, err := fs.GetHome(ctx)
		if err != nil {
			panic(err)
		}
		ns = path.Join(ns, layout)
	}

	external = strings.TrimPrefix(np, ns)
	if external == "" {
		external = "/"
	}

	log.Debug().
		Str("internal_path", np).
		Str("namespace", ns).
		Str("external_path", external).
		Msg("localfs: unwrap")

	return external
}

func (fs *localfs) getNsMatch(internal string, nss []string) string {
	var match string
	for _, ns := range nss {
		if strings.HasPrefix(internal, ns) && len(ns) > len(match) {
			match = ns
		}
	}
	if match == "" {
		panic(fmt.Sprintf("local: path is outside namespaces: path=%s namespaces=%+v", internal, nss))
	}

	return match
}

func (fs *localfs) isShareFolder(ctx context.Context, p string) bool {
	return strings.HasPrefix(p, fs.conf.ShareFolder)
}

func (fs *localfs) isDataTransfersFolder(ctx context.Context, p string) bool {
	return strings.HasPrefix(p, fs.conf.DataTransfersFolder)
}

func (fs *localfs) isShareFolderRoot(ctx context.Context, p string) bool {
	return path.Clean(p) == fs.conf.ShareFolder
}

func (fs *localfs) isShareFolderChild(ctx context.Context, p string) bool {
	p = path.Clean(p)
	vals := strings.Split(p, fs.conf.ShareFolder+"/")
	return len(vals) > 1 && vals[1] != ""
}

// permissionSet returns the permission set for the current user.
func (fs *localfs) permissionSet(ctx context.Context, owner *userpb.UserId) *provider.ResourcePermissions {
	u, ok := appctx.ContextGetUser(ctx)
	if !ok {
		return &provider.ResourcePermissions{
			// no permissions
		}
	}
	if u.Id == nil {
		return &provider.ResourcePermissions{
			// no permissions
		}
	}
	if u.Id.OpaqueId == owner.OpaqueId && u.Id.Idp == owner.Idp {
		return &provider.ResourcePermissions{
			// owner has all permissions
			AddGrant:             true,
			CreateContainer:      true,
			Delete:               true,
			GetPath:              true,
			GetQuota:             true,
			InitiateFileDownload: true,
			InitiateFileUpload:   true,
			ListContainer:        true,
			ListFileVersions:     true,
			ListGrants:           true,
			ListRecycle:          true,
			Move:                 true,
			PurgeRecycle:         true,
			RemoveGrant:          true,
			RestoreFileVersion:   true,
			RestoreRecycleItem:   true,
			Stat:                 true,
			UpdateGrant:          true,
		}
	}
	// TODO fix permissions for share recipients by traversing reading acls up to the root? cache acls for the parent node and reuse it
	return &provider.ResourcePermissions{
		AddGrant:             true,
		CreateContainer:      true,
		Delete:               true,
		GetPath:              true,
		GetQuota:             true,
		InitiateFileDownload: true,
		InitiateFileUpload:   true,
		ListContainer:        true,
		ListFileVersions:     true,
		ListGrants:           true,
		ListRecycle:          true,
		Move:                 true,
		PurgeRecycle:         true,
		RemoveGrant:          true,
		RestoreFileVersion:   true,
		RestoreRecycleItem:   true,
		Stat:                 true,
		UpdateGrant:          true,
	}
}

func (fs *localfs) normalize(ctx context.Context, fi os.FileInfo, fn string, mdKeys []string) (*provider.ResourceInfo, error) {
	log := appctx.GetLogger(ctx)
	fp := fs.unwrap(ctx, fn)
	owner, err := getUser(ctx)
	if err != nil {
		return nil, err
	}
	metadata, err := fs.retrieveArbitraryMetadata(ctx, fn, mdKeys)
	if err != nil {
		return nil, err
	}

	var layout string
	if !fs.conf.DisableHome {
		layout, err = fs.GetHome(ctx)
		if err != nil {
			return nil, err
		}
	}

	// A fileid is constructed like `fileid-url_encoded_path`. See GetPathByID for the inverse conversion
	// OpaqueId uses storage-relative path (e.g., einstein/Test.txt)
	opaqueID := "fileid-" + url.QueryEscape(path.Join(layout, fp))

	// Path field needs virtual home prefix for space-based routing (PathToSpaceID)
	virtualPath := fp
	virtualHome, vhErr := fs.getVirtualHome(ctx)
	if vhErr == nil && virtualHome != "" {
		virtualPath = path.Join(virtualHome, fp)
	}

	log.Debug().
		Str("storage_relative", fp).
		Str("virtual_home", virtualHome).
		Str("final_path", virtualPath).
		Str("opaque_id", opaqueID).
		Msg("localfs: normalize paths")

	md := &provider.ResourceInfo{
		Id:            &provider.ResourceId{OpaqueId: opaqueID},
		Path:          virtualPath,
		Type:          getResourceType(fi.IsDir()),
		Etag:          calcEtag(ctx, fi),
		MimeType:      mime.Detect(fi.IsDir(), virtualPath),
		Size:          uint64(fi.Size()),
		PermissionSet: fs.permissionSet(ctx, owner.Id),
		Mtime: &types.Timestamp{
			Seconds: uint64(fi.ModTime().Unix()),
		},
		Owner:             owner.Id,
		ArbitraryMetadata: metadata,
	}

	return md, nil
}

func (fs *localfs) convertToFileReference(ctx context.Context, fi os.FileInfo, fn string, mdKeys []string) (*provider.ResourceInfo, error) {
	info, err := fs.normalize(ctx, fi, fn, mdKeys)
	if err != nil {
		return nil, err
	}
	info.Type = provider.ResourceType_RESOURCE_TYPE_REFERENCE
	target, err := fs.getReferenceEntry(ctx, fn)
	if err != nil {
		return nil, err
	}
	info.Target = target
	return info, nil
}

func getResourceType(isDir bool) provider.ResourceType {
	if isDir {
		return provider.ResourceType_RESOURCE_TYPE_CONTAINER
	}
	return provider.ResourceType_RESOURCE_TYPE_FILE
}

func (fs *localfs) retrieveArbitraryMetadata(ctx context.Context, fn string, mdKeys []string) (*provider.ArbitraryMetadata, error) {
	md, err := fs.getMetadata(ctx, fn)
	if err != nil {
		return nil, errors.Wrap(err, "localfs: error listing metadata")
	}
	var mdKey, mdVal string
	metadata := map[string]string{}

	mdKeysMap := make(map[string]struct{})
	for _, k := range mdKeys {
		mdKeysMap[k] = struct{}{}
	}

	var returnAllKeys bool
	if _, ok := mdKeysMap["*"]; len(mdKeys) == 0 || ok {
		returnAllKeys = true
	}

	for md.Next() {
		err = md.Scan(&mdKey, &mdVal)
		if err != nil {
			return nil, errors.Wrap(err, "localfs: error scanning db rows")
		}
		if _, ok := mdKeysMap[mdKey]; returnAllKeys || ok {
			metadata[mdKey] = mdVal
		}
	}
	return &provider.ArbitraryMetadata{
		Metadata: metadata,
	}, nil
}

// GetPathByID returns the path pointed by the file id
// In this implementation the file id is in the form `fileid-url_encoded_path`.
func (fs *localfs) GetPathByID(ctx context.Context, ref *provider.ResourceId) (string, error) {
	var layout string
	if !fs.conf.DisableHome {
		var err error
		layout, err = fs.GetHome(ctx)
		if err != nil {
			return "", err
		}
	}
	return url.QueryUnescape(strings.TrimPrefix(ref.OpaqueId, "fileid-"+layout))
}

func (fs *localfs) DenyGrant(ctx context.Context, ref *provider.Reference, g *provider.Grantee) error {
	return errtypes.NotSupported("localfs: deny grant not supported")
}

func (fs *localfs) AddGrant(ctx context.Context, ref *provider.Reference, g *provider.Grant) error {
	fn, err := fs.resolve(ctx, ref)
	if err != nil {
		return errors.Wrap(err, "localfs: error resolving ref")
	}
	fn = fs.wrap(ctx, fn)

	role, err := grants.GetACLPerm(g.Permissions)
	if err != nil {
		return errors.Wrap(err, "localfs: unknown set permissions")
	}

	granteeType, err := grants.GetACLType(g.Grantee.Type)
	if err != nil {
		return errors.Wrap(err, "localfs: error getting grantee type")
	}
	var grantee string
	if granteeType == acl.TypeUser {
		grantee = fmt.Sprintf("%s:%s:%s@%s", granteeType, g.Grantee.GetUserId().OpaqueId, utils.UserTypeToString(g.Grantee.GetUserId().Type), g.Grantee.GetUserId().Idp)
	} else if granteeType == acl.TypeGroup {
		grantee = fmt.Sprintf("%s::%s@%s", granteeType, g.Grantee.GetGroupId().OpaqueId, g.Grantee.GetGroupId().Idp)
	}

	err = fs.addToACLDB(ctx, fn, grantee, role)
	if err != nil {
		return errors.Wrap(err, "localfs: error adding entry to DB")
	}

	return fs.propagate(ctx, fn)
}

func (fs *localfs) ListGrants(ctx context.Context, ref *provider.Reference) ([]*provider.Grant, error) {
	fn, err := fs.resolve(ctx, ref)
	if err != nil {
		return nil, errors.Wrap(err, "localfs: error resolving ref")
	}
	fn = fs.wrap(ctx, fn)

	g, err := fs.getACLs(ctx, fn)
	if err != nil {
		return nil, errors.Wrap(err, "localfs: error listing grants")
	}
	var granteeID, role string
	var grantList []*provider.Grant

	for g.Next() {
		err = g.Scan(&granteeID, &role)
		if err != nil {
			return nil, errors.Wrap(err, "localfs: error scanning db rows")
		}
		grantee, ok := parseGrantee(granteeID, role)
		if !ok {
			continue
		}
		grantList = append(grantList, &provider.Grant{
			Grantee:     grantee,
			Permissions: grants.GetGrantPermissionSet(role),
		})
	}
	return grantList, nil
}

// parseGrantee decodes the grantee forms written by AddGrant. Favorites share
// the user_interaction table but carry no role and are not grants.
func parseGrantee(granteeID, role string) (*provider.Grantee, bool) {
	if role == "" {
		return nil, false
	}
	grantSplit := strings.SplitN(granteeID, ":", 3)
	if len(grantSplit) != 3 {
		return nil, false
	}
	parts := strings.SplitN(grantSplit[2], "@", 2)
	if len(parts) != 2 {
		return nil, false
	}
	switch grantSplit[0] {
	case acl.TypeUser:
		return &provider.Grantee{
			Type: grants.GetGranteeType(grantSplit[0]),
			Id: &provider.Grantee_UserId{UserId: &userpb.UserId{
				OpaqueId: grantSplit[1],
				Idp:      parts[1],
				Type:     utils.UserTypeMap(parts[0]),
			}},
		}, true
	case acl.TypeGroup:
		return &provider.Grantee{
			Type: grants.GetGranteeType(grantSplit[0]),
			Id: &provider.Grantee_GroupId{GroupId: &grouppb.GroupId{
				OpaqueId: parts[0],
				Idp:      parts[1],
			}},
		}, true
	default:
		return nil, false
	}
}

func (fs *localfs) RemoveGrant(ctx context.Context, ref *provider.Reference, g *provider.Grant) error {
	fn, err := fs.resolve(ctx, ref)
	if err != nil {
		return errors.Wrap(err, "localfs: error resolving ref")
	}
	fn = fs.wrap(ctx, fn)

	granteeType, err := grants.GetACLType(g.Grantee.Type)
	if err != nil {
		return errors.Wrap(err, "localfs: error getting grantee type")
	}
	var grantee string
	if granteeType == acl.TypeUser {
		grantee = fmt.Sprintf("%s:%s:%s@%s", granteeType, g.Grantee.GetUserId().OpaqueId, utils.UserTypeToString(g.Grantee.GetUserId().Type), g.Grantee.GetUserId().Idp)
	} else if granteeType == acl.TypeGroup {
		grantee = fmt.Sprintf("%s::%s@%s", granteeType, g.Grantee.GetGroupId().OpaqueId, g.Grantee.GetGroupId().Idp)
	}

	err = fs.removeFromACLDB(ctx, fn, grantee)
	if err != nil {
		return errors.Wrap(err, "localfs: error removing from DB")
	}

	return fs.propagate(ctx, fn)
}

func (fs *localfs) UpdateGrant(ctx context.Context, ref *provider.Reference, g *provider.Grant) error {
	return fs.AddGrant(ctx, ref, g)
}

func (fs *localfs) CreateReference(ctx context.Context, path string, targetURI *url.URL) error {
	var fn string
	switch {
	case fs.isShareFolder(ctx, path):
		fn = fs.wrapReferences(ctx, path)
	case fs.isDataTransfersFolder(ctx, path):
		fn = fs.wrap(ctx, path)
	default:
		return errtypes.PermissionDenied("localfs: cannot create references outside the share folder and data transfers folder")
	}

	err := os.MkdirAll(fn, 0700)
	if err != nil {
		if os.IsNotExist(err) {
			return errtypes.NotFound(fn)
		}
		return errors.Wrap(err, "localfs: error creating dir "+fn)
	}

	if err = fs.addToReferencesDB(ctx, fn, targetURI.String()); err != nil {
		return errors.Wrap(err, "localfs: error adding entry to DB")
	}

	return fs.propagate(ctx, fn)
}

// CreateStorageSpace creates a storage space.
func (fs *localfs) CreateStorageSpace(ctx context.Context, req *provider.CreateStorageSpaceRequest) (*provider.CreateStorageSpaceResponse, error) {
	return nil, fmt.Errorf("unimplemented: CreateStorageSpace")
}

func (fs *localfs) SetArbitraryMetadata(ctx context.Context, ref *provider.Reference, md *provider.ArbitraryMetadata) error {
	np, err := fs.resolve(ctx, ref)
	if err != nil {
		return errors.Wrap(err, "localfs: error resolving ref")
	}

	if fs.isShareFolderRoot(ctx, np) {
		return errtypes.PermissionDenied("localfs: cannot set metadata for the virtual share folder")
	}

	if fs.isShareFolderChild(ctx, np) {
		np = fs.wrapReferences(ctx, np)
	} else {
		np = fs.wrap(ctx, np)
	}

	fi, err := os.Stat(np)
	if err != nil {
		if os.IsNotExist(err) {
			return errtypes.NotFound(fs.unwrap(ctx, np))
		}
		return errors.Wrap(err, "localfs: error stating "+np)
	}

	if md.Metadata != nil {
		if val, ok := md.Metadata["mtime"]; ok {
			if mtime, err := parseMTime(val); err == nil {
				// updating mtime also updates atime
				if err := os.Chtimes(np, mtime, mtime); err != nil {
					return errors.Wrap(err, "could not set mtime")
				}
			} else {
				return errors.Wrap(err, "could not parse mtime")
			}
			delete(md.Metadata, "mtime")
		}

		if _, ok := md.Metadata["etag"]; ok {
			etag := calcEtag(ctx, fi)
			if etag != md.Metadata["etag"] {
				err = fs.addToMetadataDB(ctx, np, "etag", etag)
				if err != nil {
					return errors.Wrap(err, "localfs: error adding entry to DB")
				}
			}
			delete(md.Metadata, "etag")
		}

		if _, ok := md.Metadata["favorite"]; ok {
			u, err := getUser(ctx)
			if err != nil {
				return err
			}
			if uid := u.GetId(); uid != nil {
				usr := fmt.Sprintf("u:%s@%s", uid.GetOpaqueId(), uid.GetIdp())
				if err = fs.addToFavoritesDB(ctx, np, usr); err != nil {
					return errors.Wrap(err, "localfs: error adding entry to DB")
				}
			} else {
				return errors.Wrap(errtypes.UserRequired("userrequired"), "user has no id")
			}
			delete(md.Metadata, "favorite")
		}
	}

	for k, v := range md.Metadata {
		err = fs.addToMetadataDB(ctx, np, k, v)
		if err != nil {
			return errors.Wrap(err, "localfs: error adding entry to DB")
		}
	}

	return fs.propagate(ctx, np)
}

func parseMTime(v string) (t time.Time, err error) {
	p := strings.SplitN(v, ".", 2)
	var sec, nsec int64
	if sec, err = strconv.ParseInt(p[0], 10, 64); err == nil {
		if len(p) > 1 {
			nsec, err = strconv.ParseInt(p[1], 10, 64)
		}
	}
	return time.Unix(sec, nsec), err
}

func (fs *localfs) UnsetArbitraryMetadata(ctx context.Context, ref *provider.Reference, keys []string) error {
	np, err := fs.resolve(ctx, ref)
	if err != nil {
		return errors.Wrap(err, "localfs: error resolving ref")
	}

	if fs.isShareFolderRoot(ctx, np) {
		return errtypes.PermissionDenied("localfs: cannot set metadata for the virtual share folder")
	}

	if fs.isShareFolderChild(ctx, np) {
		np = fs.wrapReferences(ctx, np)
	} else {
		np = fs.wrap(ctx, np)
	}

	_, err = os.Stat(np)
	if err != nil {
		if os.IsNotExist(err) {
			return errtypes.NotFound(fs.unwrap(ctx, np))
		}
		return errors.Wrap(err, "localfs: error stating "+np)
	}

	for _, k := range keys {
		switch k {
		case "favorite":
			u, err := getUser(ctx)
			if err != nil {
				return err
			}
			if uid := u.GetId(); uid != nil {
				usr := fmt.Sprintf("u:%s@%s", uid.GetOpaqueId(), uid.GetIdp())
				if err = fs.removeFromFavoritesDB(ctx, np, usr); err != nil {
					return errors.Wrap(err, "localfs: error removing entry from DB")
				}
			} else {
				return errors.Wrap(errtypes.UserRequired("userrequired"), "user has no id")
			}
		case "etag":
			return errors.Wrap(errtypes.NotSupported("unsetting etag not supported"), "could not unset metadata")
		case "mtime":
			return errors.Wrap(errtypes.NotSupported("unsetting mtime not supported"), "could not unset metadata")
		default:
			err = fs.removeFromMetadataDB(ctx, np, k)
			if err != nil {
				return errors.Wrap(err, "localfs: error adding entry to DB")
			}
		}
	}

	return fs.propagate(ctx, np)
}

// GetLock returns an existing lock on the given reference.
func (fs *localfs) GetLock(ctx context.Context, ref *provider.Reference) (*provider.Lock, error) {
	return nil, errtypes.NotSupported("unimplemented")
}

// SetLock puts a lock on the given reference.
func (fs *localfs) SetLock(ctx context.Context, ref *provider.Reference, lock *provider.Lock) error {
	return errtypes.NotSupported("unimplemented")
}

// RefreshLock refreshes an existing lock on the given reference.
func (fs *localfs) RefreshLock(ctx context.Context, ref *provider.Reference, lock *provider.Lock, existingLockID string) error {
	return errtypes.NotSupported("unimplemented")
}

// Unlock removes an existing lock from the given reference.
func (fs *localfs) Unlock(ctx context.Context, ref *provider.Reference, lock *provider.Lock) error {
	return errtypes.NotSupported("unimplemented")
}

func (fs *localfs) GetHome(ctx context.Context) (string, error) {
	if fs.conf.DisableHome {
		return "", errtypes.NotSupported("local: get home not supported")
	}

	u, err := getUser(ctx)
	if err != nil {
		err = errors.Wrap(err, "local: wrap: no user in ctx and home is enabled")
		return "", err
	}
	relativeHome := templates.WithUser(u, fs.conf.UserLayout)

	return relativeHome, nil
}

func (fs *localfs) CreateHome(ctx context.Context) error {
	if fs.conf.DisableHome {
		return errtypes.NotSupported("localfs: create home not supported")
	}

	homePaths := []string{fs.wrap(ctx, "/"), fs.wrapRecycleBin(ctx, "/"), fs.wrapVersions(ctx, "/"), fs.wrapReferences(ctx, fs.conf.ShareFolder)}

	for _, v := range homePaths {
		if err := fs.createHomeInternal(ctx, v); err != nil {
			return errors.Wrap(err, "local: error creating home dir "+v)
		}
	}

	return nil
}

func (fs *localfs) createHomeInternal(ctx context.Context, fn string) error {
	_, err := os.Stat(fn)
	if err != nil {
		if !os.IsNotExist(err) {
			return errors.Wrap(err, "local: error stating:"+fn)
		}
	}
	err = os.MkdirAll(fn, 0700)
	if err != nil {
		return errors.Wrap(err, "local: error creating dir:"+fn)
	}
	return nil
}

func (fs *localfs) CreateDir(ctx context.Context, ref *provider.Reference) error {
	fn, err := fs.resolve(ctx, ref)
	if err != nil {
		return nil
	}

	if fs.isShareFolder(ctx, fn) {
		return errtypes.PermissionDenied("localfs: cannot create folder under the share folder")
	}

	fn = fs.wrap(ctx, fn)
	if _, err := os.Stat(fn); err == nil {
		return errtypes.AlreadyExists(fn)
	}
	err = os.Mkdir(fn, 0700)
	if err != nil {
		if os.IsNotExist(err) {
			return errtypes.NotFound(fn)
		}
		return errors.Wrap(err, "localfs: error creating dir "+fn)
	}

	fs.recordLastModifiedBy(ctx, fn)

	return fs.propagate(ctx, path.Dir(fn))
}

// TouchFile as defined in the storage.FS interface.
func (fs *localfs) TouchFile(ctx context.Context, ref *provider.Reference) error {
	fn, err := fs.resolve(ctx, ref)
	if err != nil {
		return errors.Wrap(err, "localfs: error resolving ref")
	}

	if fs.isShareFolder(ctx, fn) {
		return errtypes.PermissionDenied("localfs: cannot create file under the share folder")
	}

	fp := fs.wrap(ctx, fn)
	if _, err := os.Stat(fp); err == nil {
		return errtypes.AlreadyExists(fn)
	}

	// Check if parent directory exists
	parentDir := path.Dir(fp)
	if _, err := os.Stat(parentDir); err != nil {
		if os.IsNotExist(err) {
			return errtypes.NotFound("localfs: parent directory does not exist: " + parentDir)
		}
		return errors.Wrap(err, "localfs: error checking parent directory")
	}

	// Create empty file
	file, err := os.OpenFile(fp, os.O_CREATE|os.O_WRONLY, os.FileMode(0664))
	if err != nil {
		if os.IsNotExist(err) {
			return errtypes.NotFound(fn)
		}
		return errors.Wrap(err, "localfs: error creating file")
	}
	defer file.Close()

	fs.recordLastModifiedBy(ctx, fp)

	return fs.propagate(ctx, path.Dir(fp))
}

func (fs *localfs) Delete(ctx context.Context, ref *provider.Reference) error {
	fn, err := fs.resolve(ctx, ref)
	if err != nil {
		return errors.Wrap(err, "localfs: error resolving ref")
	}

	if fs.isShareFolderRoot(ctx, fn) {
		return errtypes.PermissionDenied("localfs: cannot delete the virtual share folder")
	}

	var fp string
	if fs.isShareFolderChild(ctx, fn) {
		fp = fs.wrapReferences(ctx, fn)
	} else {
		fp = fs.wrap(ctx, fn)
	}

	_, err = os.Stat(fp)
	if err != nil {
		if os.IsNotExist(err) {
			return errtypes.NotFound(fn)
		}
		return errors.Wrap(err, "localfs: error stating "+fp)
	}

	key := fmt.Sprintf("%s.d%d", path.Base(fn), time.Now().UnixNano()/int64(time.Millisecond))
	if err := os.Rename(fp, fs.wrapRecycleBin(ctx, key)); err != nil {
		return errors.Wrap(err, "localfs: could not delete item")
	}

	err = fs.addToRecycledDB(ctx, key, fn)
	if err != nil {
		return errors.Wrap(err, "localfs: error adding entry to DB")
	}

	return fs.propagate(ctx, path.Dir(fp))
}

func (fs *localfs) Move(ctx context.Context, oldRef, newRef *provider.Reference) error {
	log := appctx.GetLogger(ctx)
	log.Debug().Any("from", oldRef).Any("to", newRef).Msg("localfs: move")
	oldName, err := fs.resolve(ctx, oldRef)
	if err != nil {
		return errors.Wrap(err, "localfs: error resolving ref")
	}

	newName, err := fs.resolve(ctx, newRef)
	if err != nil {
		return errors.Wrap(err, "localfs: error resolving ref")
	}

	if fs.isShareFolder(ctx, oldName) || fs.isShareFolder(ctx, newName) {
		return fs.moveReferences(ctx, oldName, newName)
	}

	oldName = fs.wrap(ctx, oldName)
	newName = fs.wrap(ctx, newName)

	if oldName == newName {
		return nil
	}

	if fs.conf.VersionsLayout == "id" {
		if _, err := fs.ensureVersionID(ctx, oldName); err != nil {
			return err
		}
	}

	if err := os.Rename(oldName, newName); err != nil {
		log.Error().Err(err).Msg("localfs: error moving " + oldName + " to " + newName)
		return errors.Wrap(err, "localfs: error moving "+oldName+" to "+newName)
	}

	if err := fs.dropVersionsOf(ctx, newName); err != nil {
		return err
	}

	if err := fs.copyMD(oldName, newName); err != nil {
		return errors.Wrap(err, "localfs: error copying metadata")
	}

	fs.recordLastModifiedBy(ctx, newName)

	if err := fs.propagate(ctx, newName); err != nil {
		return err
	}
	if err := fs.propagate(ctx, path.Dir(oldName)); err != nil {
		return err
	}

	return nil
}

func (fs *localfs) moveReferences(ctx context.Context, oldName, newName string) error {
	if fs.isShareFolderRoot(ctx, oldName) || fs.isShareFolderRoot(ctx, newName) {
		return errtypes.PermissionDenied("localfs: cannot move/rename the virtual share folder")
	}

	// only rename of the reference is allowed, hence having the same basedir
	bold, _ := path.Split(oldName)
	bnew, _ := path.Split(newName)

	if bold != bnew {
		return errtypes.PermissionDenied("localfs: cannot move references under the virtual share folder")
	}

	oldName = fs.wrapReferences(ctx, oldName)
	newName = fs.wrapReferences(ctx, newName)

	if oldName == newName {
		return nil
	}

	if err := os.Rename(oldName, newName); err != nil {
		return errors.Wrap(err, "localfs: error moving "+oldName+" to "+newName)
	}

	if err := fs.dropVersionsOf(ctx, newName); err != nil {
		return err
	}

	if err := fs.copyMD(oldName, newName); err != nil {
		return errors.Wrap(err, "localfs: error copying metadata")
	}

	if err := fs.propagate(ctx, newName); err != nil {
		return err
	}
	if err := fs.propagate(ctx, path.Dir(oldName)); err != nil {
		return err
	}

	return nil
}

func (fs *localfs) GetMD(ctx context.Context, ref *provider.Reference, mdKeys []string) (*provider.ResourceInfo, error) {
	log := appctx.GetLogger(ctx)
	fn, err := fs.resolve(ctx, ref)
	if err != nil {
		return nil, errors.Wrap(err, "localfs: error resolving ref")
	}

	if !fs.conf.DisableHome {
		if fs.isShareFolder(ctx, fn) {
			return fs.getMDShareFolder(ctx, fn, mdKeys)
		}
	}

	wrapped := fs.wrap(ctx, fn)
	log.Debug().
		Str("ref_path", ref.GetPath()).
		Bool("ref_has_resource_id", ref.ResourceId != nil).
		Str("resolved", fn).
		Str("wrapped", wrapped).
		Msg("localfs: GetMD resolve+wrap")
	fn = wrapped
	md, err := os.Stat(fn)
	if err != nil {
		log.Warn().Str("path", fn).Any("md", md).Err(err).Msg("failed stat call in localfs")
		if os.IsNotExist(err) {
			return nil, errtypes.NotFound(fn)
		}
		return nil, errors.Wrap(err, "localfs: error stating "+fn)
	}

	return fs.normalize(ctx, md, fn, mdKeys)
}

func (fs *localfs) getMDShareFolder(ctx context.Context, p string, mdKeys []string) (*provider.ResourceInfo, error) {
	fn := fs.wrapReferences(ctx, p)
	md, err := os.Stat(fn)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errtypes.NotFound(fn)
		}
		return nil, errors.Wrap(err, "localfs: error stating "+fn)
	}

	if fs.isShareFolderRoot(ctx, p) {
		return fs.normalize(ctx, md, fn, mdKeys)
	}
	return fs.convertToFileReference(ctx, md, fn, mdKeys)
}

func (fs *localfs) ListFolder(ctx context.Context, ref *provider.Reference, mdKeys []string) ([]*provider.ResourceInfo, error) {
	log := appctx.GetLogger(ctx)
	fn, err := fs.resolve(ctx, ref)
	if err != nil {
		return nil, errors.Wrap(err, "localfs: error resolving ref")
	}

	if fn == "/" {
		homeFiles, err := fs.listFolder(ctx, fn, mdKeys)
		if err != nil {
			log.Warn().Err(err).Msg("failed to execute listFolder for root")
			return nil, err
		}
		if !fs.conf.DisableHome {
			sharedReferences, err := fs.listShareFolderRoot(ctx, fn, mdKeys)
			if err != nil {
				return nil, err
			}
			homeFiles = append(homeFiles, sharedReferences...)
		}
		return homeFiles, nil
	}

	if fs.isShareFolderRoot(ctx, fn) {
		res, err := fs.listShareFolderRoot(ctx, fn, mdKeys)
		if err != nil {
			log.Warn().Str("fn", fn).Err(err).Msg("failed to execute listShareFolderRoot")
		}
		return res, err
	}

	if fs.isShareFolderChild(ctx, fn) {
		return nil, errtypes.PermissionDenied("localfs: error listing folders inside the shared folder, only file references are stored inside")
	}

	res, err := fs.listFolder(ctx, fn, mdKeys)
	if err != nil {
		log.Warn().Str("fn", fn).Err(err).Msg("failed to execute listFolder")
	}
	return res, err
}

func (fs *localfs) listFolder(ctx context.Context, fn string, mdKeys []string) ([]*provider.ResourceInfo, error) {
	fn = fs.wrap(ctx, fn)

	entries, err := os.ReadDir(fn)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errtypes.NotFound(fn)
		}
		return nil, errors.Wrap(err, "localfs: error listing "+fn)
	}

	mds := make([]iofs.FileInfo, 0, len(entries))
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		mds = append(mds, info)
	}

	finfos := []*provider.ResourceInfo{}
	for _, md := range mds {
		info, err := fs.normalize(ctx, md, path.Join(fn, md.Name()), mdKeys)
		if err == nil {
			finfos = append(finfos, info)
		}
	}
	return finfos, nil
}

func (fs *localfs) listShareFolderRoot(ctx context.Context, home string, mdKeys []string) ([]*provider.ResourceInfo, error) {
	fn := fs.wrapReferences(ctx, home)

	entries, err := os.ReadDir(fn)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errtypes.NotFound(fn)
		}
		return nil, errors.Wrap(err, "localfs: error listing "+fn)
	}
	mds := make([]iofs.FileInfo, 0, len(entries))
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		mds = append(mds, info)
	}

	finfos := []*provider.ResourceInfo{}
	for _, md := range mds {
		var info *provider.ResourceInfo
		var err error
		if fs.isShareFolderRoot(ctx, path.Join("/", md.Name())) {
			info, err = fs.normalize(ctx, md, path.Join(fn, md.Name()), mdKeys)
		} else {
			info, err = fs.convertToFileReference(ctx, md, path.Join(fn, md.Name()), mdKeys)
		}
		if err == nil {
			finfos = append(finfos, info)
		}
	}
	return finfos, nil
}

func (fs *localfs) Download(ctx context.Context, ref *provider.Reference, ranges []storage.Range) (io.ReadCloser, error) {
	if len(ranges) > 0 {
		return nil, errtypes.NotSupported("Download with ranges is not supported with this storage driver")
	}
	fn, err := fs.resolve(ctx, ref)
	log := appctx.GetLogger(ctx)

	if err != nil {
		log.Error().Err(err).Any("ref", ref).Msg("localfs: error resolving ref")
		return nil, errors.Wrap(err, "localfs: error resolving ref")
	}

	if fs.isShareFolder(ctx, fn) {
		return nil, errtypes.PermissionDenied("localfs: cannot download under the virtual share folder")
	}

	fn = fs.wrap(ctx, fn)
	r, err := os.Open(fn)
	if err != nil {
		if os.IsNotExist(err) {
			log.Error().Err(err).Str("path", fn).Msg("localfs: file not found")
			return nil, errtypes.NotFound(fn)
		}
		log.Error().Err(err).Str("path", fn).Msg("localfs: error opening file")
		return nil, errors.Wrap(err, "localfs: error reading "+fn)
	}
	return r, nil
}

func (fs *localfs) archiveRevision(ctx context.Context, np, via, from string) error {
	versionsDir := fs.wrapVersions(ctx, fs.unwrap(ctx, np))
	if fs.conf.VersionsLayout == "id" {
		if _, err := os.Stat(np); err == nil {
			dir, err := fs.versionsDir(ctx, np)
			if err != nil {
				return err
			}
			versionsDir = dir
		}
	}

	if err := os.MkdirAll(versionsDir, 0700); err != nil {
		return errors.Wrap(err, "localfs: error creating file versions dir "+versionsDir)
	}

	vp := path.Join(versionsDir, versionName())
	if err := os.Rename(np, vp); err != nil {
		return errors.Wrap(err, "localfs: error renaming from "+np+" to "+vp)
	}

	fs.recordVersionAuthor(ctx, np, versionsDir, vp, via, from)
	return nil
}

// recordVersionAuthor stores the acting user on a newly archived revision. It is
// best effort: a request without a user, or the legacy path layout, records
// nothing.
func (fs *localfs) recordVersionAuthor(ctx context.Context, np, versionsDir, vp, via, from string) {
	if fs.conf.VersionsLayout != "id" {
		return
	}
	id := path.Base(versionsDir)
	key := strings.TrimPrefix(path.Base(vp), "v")
	// The revision holds the file as it was before this write, so its author is
	// the previous writer, which the file-level last-modified-by still records.
	username, opaqueID, displayName := fs.versionAuthorFromMetadata(ctx, np)
	restorer, restorerErr := getUser(ctx)
	if username == "" && restorerErr == nil && restorer != nil && restorer.Id != nil {
		username, opaqueID, displayName = restorer.Username, restorer.Id.OpaqueId, restorer.DisplayName
	}
	if username != "" {
		_ = fs.setVersionMetadata(ctx, id, key, "last-modified-by", username)
		_ = fs.setVersionMetadata(ctx, id, key, "last-modified-by-id", opaqueID)
		_ = fs.setVersionMetadata(ctx, id, key, "last-modified-by-display-name", displayName)
	}
	if via == "" {
		via = "upload"
	}
	_ = fs.setVersionMetadata(ctx, id, key, "via", via)
	if via == "restore" {
		_ = fs.setVersionMetadata(ctx, id, key, "from-version", from)
		if restorerErr == nil && restorer != nil {
			_ = fs.setVersionMetadata(ctx, id, key, "restored-by", restorer.Username)
		}
		_ = fs.setVersionMetadata(ctx, id, key, "restored-at", fmt.Sprintf("%d", time.Now().Unix()))
	}
}

// versionAuthorFromMetadata returns the file-level last editor of np, the user
// who wrote the content that is being archived.
func (fs *localfs) versionAuthorFromMetadata(ctx context.Context, np string) (username, opaqueID, displayName string) {
	rows, err := fs.getMetadata(ctx, np)
	if err != nil {
		return "", "", ""
	}
	defer rows.Close()
	md := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return "", "", ""
		}
		md[key] = value
	}
	return md[mdKeyLastModifiedBy], md[mdKeyLastModifiedBy+"-id"], md[mdKeyLastModifiedBy+"-display-name"]
}

func versionMetadataOpaque(md map[string]string) *types.Opaque {
	entries := make(map[string]*types.OpaqueEntry, len(md))
	for k, v := range md {
		entries[k] = &types.OpaqueEntry{Decoder: "plain", Value: []byte(v)}
	}
	return &types.Opaque{Map: entries}
}

// versionName returns a unique name for a revision. The millisecond timestamp
// keeps the old ordering and the suffix keeps two archives of the same
// millisecond apart.
func versionName() string {
	ms := time.Now().UnixNano() / int64(time.Millisecond)
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("v%d", ms)
	}
	return fmt.Sprintf("v%d-%x", ms, b)
}

// versionTimestamp extracts the millisecond timestamp from a revision key,
// which is either <ms> or <ms>-<suffix>.
func versionTimestamp(key string) int64 {
	if i := strings.IndexByte(key, '-'); i >= 0 {
		key = key[:i]
	}
	ts, _ := strconv.ParseInt(key, 10, 64)
	return ts
}

func (fs *localfs) ListRevisions(ctx context.Context, ref *provider.Reference) ([]*provider.FileVersion, error) {
	np, err := fs.resolve(ctx, ref)
	if err != nil {
		return nil, errors.Wrap(err, "localfs: error resolving ref")
	}

	if fs.isShareFolder(ctx, np) {
		return nil, errtypes.PermissionDenied("localfs: cannot list revisions under the virtual share folder")
	}

	revisions := []*provider.FileVersion{}
	seen := map[string]bool{}
	versionID := ""
	if fs.conf.VersionsLayout == "id" {
		if id, ok, err := fs.getVersionID(ctx, fs.wrap(ctx, np)); err == nil && ok {
			versionID = id
		}
	}
	for _, versionsDir := range fs.versionDirs(ctx, np) {
		entries, err := os.ReadDir(versionsDir)
		if err != nil {
			if os.IsNotExist(err) {
				// Versions directory doesn't exist yet.
				continue
			}
			return nil, errors.Wrap(err, "localfs: error reading "+versionsDir)
		}
		for _, entry := range entries {
			info, err := entry.Info()
			if err != nil {
				return nil, err
			}
			// versions resemble v12345678 or v12345678-<suffix>
			name := info.Name()
			if !strings.HasPrefix(name, "v") {
				continue
			}
			key := name[1:]
			if seen[key] {
				continue
			}
			seen[key] = true
			rev := &provider.FileVersion{
				Key:   key,
				Size:  uint64(info.Size()),
				Mtime: uint64(versionTimestamp(key) / 1000),
				Etag:  calcEtag(ctx, info),
			}
			if versionID != "" {
				if md, err := fs.getVersionMetadata(ctx, versionID, key); err == nil && len(md) > 0 {
					rev.Opaque = versionMetadataOpaque(md)
				}
			}
			revisions = append(revisions, rev)
		}
	}
	sort.SliceStable(revisions, func(i, j int) bool {
		return versionTimestamp(revisions[i].Key) < versionTimestamp(revisions[j].Key)
	})
	return revisions, nil
}

func (fs *localfs) DownloadRevision(ctx context.Context, ref *provider.Reference, revisionKey string) (io.ReadCloser, error) {
	np, err := fs.resolve(ctx, ref)
	if err != nil {
		return nil, errors.Wrap(err, "localfs: error resolving ref")
	}

	if fs.isShareFolder(ctx, np) {
		return nil, errtypes.PermissionDenied("localfs: cannot download revisions under the virtual share folder")
	}

	vp, err := fs.revisionPath(ctx, np, revisionKey)
	if err != nil {
		return nil, err
	}

	r, err := os.Open(vp)
	if err != nil {
		return nil, errors.Wrap(err, "localfs: error reading "+vp)
	}

	return r, nil
}

func (fs *localfs) RestoreRevision(ctx context.Context, ref *provider.Reference, revisionKey string) error {
	np, err := fs.resolve(ctx, ref)
	if err != nil {
		return errors.Wrap(err, "localfs: error resolving ref")
	}

	if fs.isShareFolder(ctx, np) {
		return errtypes.PermissionDenied("localfs: cannot restore revisions under the virtual share folder")
	}

	vp, err := fs.revisionPath(ctx, np, revisionKey)
	if err != nil {
		return err
	}
	np = fs.wrap(ctx, np)

	if err := fs.archiveRevision(ctx, np, "restore", revisionKey); err != nil {
		return err
	}

	if err := os.Rename(vp, np); err != nil {
		return errors.Wrap(err, "localfs: error renaming from "+vp+" to "+np)
	}

	return fs.propagate(ctx, np)
}

func (fs *localfs) PurgeRecycleItem(ctx context.Context, basePath, key, relativePath string) error {
	rp := fs.wrapRecycleBin(ctx, key)

	paths, err := fs.recycledVersionPaths(ctx, rp, key)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(rp); err != nil {
		return errors.Wrap(err, "localfs: error deleting recycle item")
	}
	return fs.removeVersionsOfPaths(ctx, paths)
}

// recycledVersionPaths returns the original paths whose versions belong to a
// recycled item. It must run before the item is removed, because the children
// of a recycled directory are only visible in the trash.
func (fs *localfs) recycledVersionPaths(ctx context.Context, rp, key string) ([]string, error) {
	original, err := fs.getRecycledEntry(ctx, key)
	if err != nil || original == "" {
		return nil, nil
	}
	paths := []string{original}
	if fs.conf.VersionsLayout != "id" {
		return paths, nil
	}
	err = filepath.Walk(rp, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if !fi.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(rp, p)
		if err != nil {
			return err
		}
		paths = append(paths, path.Join(original, filepath.ToSlash(rel)))
		return nil
	})
	return paths, err
}

func (fs *localfs) removeVersionsOfPaths(ctx context.Context, paths []string) error {
	for _, p := range paths {
		if err := fs.removeVersionsOfPath(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

func (fs *localfs) removeVersionsOfPath(ctx context.Context, original string) error {
	// A live file may have taken over the original path; its versions must
	// stay with it.
	if _, err := os.Stat(fs.wrap(ctx, original)); err == nil {
		return nil
	}
	// The old path-based location.
	if err := os.RemoveAll(fs.wrapVersions(ctx, original)); err != nil {
		return errors.Wrap(err, "localfs: error removing versions of "+original)
	}
	if fs.conf.VersionsLayout != "id" {
		return nil
	}
	internal := fs.wrap(ctx, original)
	id, ok, err := fs.getVersionID(ctx, internal)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	if err := os.RemoveAll(fs.versionsDirForID(ctx, id)); err != nil {
		return errors.Wrap(err, "localfs: error removing versions of "+original)
	}
	if err := fs.deleteVersionMetadata(ctx, id); err != nil {
		return err
	}
	return fs.removeVersionID(ctx, internal)
}

func (fs *localfs) EmptyRecycle(ctx context.Context) error {
	rp := fs.wrapRecycleBin(ctx, "/")

	var paths []string
	if entries, err := os.ReadDir(rp); err == nil {
		for _, entry := range entries {
			entryPaths, err := fs.recycledVersionPaths(ctx, path.Join(rp, entry.Name()), entry.Name())
			if err != nil {
				return err
			}
			paths = append(paths, entryPaths...)
		}
	}
	if err := os.RemoveAll(rp); err != nil {
		return errors.Wrap(err, "localfs: error deleting recycle files")
	}
	if err := fs.removeVersionsOfPaths(ctx, paths); err != nil {
		return err
	}
	if err := fs.createHomeInternal(ctx, rp); err != nil {
		return errors.Wrap(err, "localfs: error deleting recycle files")
	}
	return nil
}

func (fs *localfs) convertToRecycleItem(ctx context.Context, rp string, md os.FileInfo) *provider.RecycleItem {
	// trashbin items have filename.txt.d12345678
	suffix := path.Ext(md.Name())
	if len(suffix) == 0 || !strings.HasPrefix(suffix, ".d") {
		return nil
	}

	trashtime := suffix[2:]
	ttime, err := strconv.ParseInt(trashtime, 10, 64)
	if err != nil {
		return nil
	}

	filePath, err := fs.getRecycledEntry(ctx, md.Name())
	if err != nil {
		return nil
	}

	return &provider.RecycleItem{
		Type: getResourceType(md.IsDir()),
		Key:  md.Name(),
		Ref:  &provider.Reference{Path: filePath},
		Size: uint64(md.Size()),
		DeletionTime: &types.Timestamp{
			Seconds: uint64(ttime),
		},
	}
}

func (fs *localfs) ListRecycle(ctx context.Context, basePath, key, relativePath string, from, to *types.Timestamp) ([]*provider.RecycleItem, error) {
	rp := fs.wrapRecycleBin(ctx, "/")

	entries, err := os.ReadDir(rp)
	if err != nil {
		return nil, errors.Wrap(err, "localfs: error listing deleted files")
	}
	mds := make([]iofs.FileInfo, 0, len(entries))
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		mds = append(mds, info)
	}
	items := []*provider.RecycleItem{}
	for i := range mds {
		ri := fs.convertToRecycleItem(ctx, rp, mds[i])
		if ri != nil {
			items = append(items, ri)
		}
	}
	return items, nil
}

func (fs *localfs) RestoreRecycleItem(ctx context.Context, basePath, key, relativePath string, restoreRef *provider.Reference) error {
	suffix := path.Ext(key)
	if len(suffix) == 0 || !strings.HasPrefix(suffix, ".d") {
		return errors.New("localfs: invalid trash item suffix")
	}

	filePath, err := fs.getRecycledEntry(ctx, key)
	if err != nil {
		return errors.Wrap(err, "localfs: invalid key")
	}

	var localRestorePath string
	switch {
	case restoreRef != nil && restoreRef.Path != "":
		localRestorePath = fs.wrap(ctx, restoreRef.Path)
	case fs.isShareFolder(ctx, filePath):
		localRestorePath = fs.wrapReferences(ctx, filePath)
	default:
		localRestorePath = fs.wrap(ctx, filePath)
	}

	if _, err = os.Stat(localRestorePath); err == nil {
		return errors.New("localfs: can't restore - file already exists at original path")
	}

	rp := fs.wrapRecycleBin(ctx, key)
	if _, err = os.Stat(rp); err != nil {
		if os.IsNotExist(err) {
			return errtypes.NotFound(key)
		}
		return errors.Wrap(err, "localfs: error stating "+rp)
	}

	if err := os.Rename(rp, localRestorePath); err != nil {
		return errors.Wrap(err, "ocfs: could not restore item")
	}

	if fs.conf.VersionsLayout == "id" {
		oldInternal := fs.wrap(ctx, filePath)
		if fs.isShareFolder(ctx, filePath) {
			oldInternal = fs.wrapReferences(ctx, filePath)
		}
		if oldInternal != localRestorePath {
			if err := fs.moveVersionID(ctx, oldInternal, localRestorePath); err != nil {
				_ = os.Rename(localRestorePath, rp)
				return err
			}
		}
	}

	err = fs.removeFromRecycledDB(ctx, key)
	if err != nil {
		return errors.Wrap(err, "localfs: error adding entry to DB")
	}

	return fs.propagate(ctx, localRestorePath)
}

func (fs *localfs) ListStorageSpaces(ctx context.Context, filter []*provider.ListStorageSpacesRequest_Filter) ([]*provider.StorageSpace, error) {
	return nil, errtypes.NotSupported("list storage spaces")
}

// UpdateStorageSpace updates a storage space.
func (fs *localfs) UpdateStorageSpace(ctx context.Context, req *provider.UpdateStorageSpaceRequest) (*provider.UpdateStorageSpaceResponse, error) {
	return nil, errtypes.NotSupported("update storage space")
}

func (fs *localfs) propagate(ctx context.Context, leafPath string) error {
	var root string
	if fs.isShareFolderChild(ctx, leafPath) || strings.HasSuffix(path.Clean(leafPath), fs.conf.ShareFolder) {
		root = fs.wrapReferences(ctx, "/")
	} else {
		root = fs.wrap(ctx, "/")
	}

	if !strings.HasPrefix(leafPath, root) {
		return errors.New("internal path: " + leafPath + " outside root: " + root)
	}

	fi, err := os.Stat(leafPath)
	if err != nil {
		return err
	}

	parts := strings.Split(strings.TrimPrefix(leafPath, root), "/")
	// root never ends in / so the split returns an empty first element, which we can skip
	// we do not need to chmod the last element because it is the leaf path (< and not <= comparison)
	for i := 1; i < len(parts); i++ {
		if err := os.Chtimes(root, fi.ModTime(), fi.ModTime()); err != nil {
			return err
		}
		root = path.Join(root, parts[i])
	}
	return nil
}
