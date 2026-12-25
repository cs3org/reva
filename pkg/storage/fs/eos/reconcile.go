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

package eos

import (
	"context"
	"iter"
	"path"
	"strings"

	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/cs3org/reva/v3/pkg/reconciliation"
	"github.com/cs3org/reva/v3/pkg/sharehierarchy"
	"github.com/cs3org/reva/v3/pkg/storage/fs/eos/acl"
	eosclient "github.com/cs3org/reva/v3/pkg/storage/fs/eos/client"
	"github.com/cs3org/reva/v3/pkg/storage/fs/eos/nsdump"
	"github.com/cs3org/reva/v3/pkg/storage/utils/grants"
	"github.com/pkg/errors"
)

var _ reconciliation.ReconcilableFS = (*Eosfs)(nil)

// DumpNamespace reads the namespace under p with eos-ns-inspect. The paths are
// EOS paths, so they are not wrapped.
func (fs *Eosfs) DumpNamespace(ctx context.Context, p string) iter.Seq2[reconciliation.NSDumpInfo, error] {
	return func(yield func(reconciliation.NSDumpInfo, error) bool) {
		dumper, err := fs.nsDumper(false)
		if err != nil {
			yield(reconciliation.NSDumpInfo{}, err)
			return
		}

		for e, err := range dumper.Dump(ctx, p, 0) {
			if err != nil {
				yield(reconciliation.NSDumpInfo{}, err)
				return
			}
			info, ok := toNSDumpInfo(e)
			if !ok {
				continue
			}
			if !yield(info, nil) {
				return
			}
		}
	}
}

// ListSpaceRoots scans only the folders down to the space roots, so the scan
// does not read the content of the spaces.
func (fs *Eosfs) ListSpaceRoots(ctx context.Context, root string, depth int) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		dumper, err := fs.nsDumper(true)
		if err != nil {
			yield("", err)
			return
		}
		spaceRoots(dumper.Dump(ctx, root, depth), root, depth)(yield)
	}
}

// spaceRoots keeps the folders exactly depth levels below root. The scan also
// gives the folders above them, for example /eos/user/j.
func spaceRoots(entries iter.Seq2[nsdump.NameSpaceEntry, error], root string, depth int) iter.Seq2[string, error] {
	root = path.Clean(root)
	want := strings.Count(root, "/") + depth
	// "/" has a slash but no component.
	if root == "/" {
		want = depth
	}
	return func(yield func(string, error) bool) {
		for e, err := range entries {
			if err != nil {
				yield("", err)
				return
			}
			p := path.Clean(e.Path)
			if e.EntryType() != nsdump.EntryTypeFolder || strings.Count(p, "/") != want || strings.HasPrefix(path.Base(p), ".") {
				continue
			}
			if !yield(p, nil) {
				return
			}
		}
	}
}

func (fs *Eosfs) nsDumper(ignoreFiles bool) (nsdump.NSDumpClient, error) {
	if len(fs.conf.NSInspectQuarkDBNodes) == 0 || fs.conf.NSInspectPasswordFile == "" {
		return nil, errors.New("eosfs: set ns_inspect_quarkdb_nodes and ns_inspect_password_file to dump the namespace")
	}
	inspect := nsdump.NSInspectConfig{
		Binary:       fs.conf.NSInspectBinary,
		QuarkDBNodes: fs.conf.NSInspectQuarkDBNodes,
		PasswordFile: fs.conf.NSInspectPasswordFile,
		IgnoreFiles:  ignoreFiles,
	}

	var dumper nsdump.NSDumpClient
	var conf any
	switch fs.conf.NSDumpDriver {
	case "chunked":
		dumper = &nsdump.EOSChunkedNSInspect{}
		conf = nsdump.EOSChunkedNSInspectConfig{NSInspectConfig: inspect, TmpDir: fs.conf.NSDumpTmpDir}
	case "memory":
		dumper = &nsdump.EOSMemoryNSInspect{}
		conf = inspect
	default:
		return nil, errors.Errorf("eosfs: nsdump_driver %q is not chunked or memory", fs.conf.NSDumpDriver)
	}
	if err := dumper.Setup(conf); err != nil {
		return nil, err
	}
	return dumper, nil
}

// toNSDumpInfo converts one entry of eos-ns-inspect into the file or folder the
// job compares. It is false for an entry to leave out of the dump: a version,
// another .sys. entry, or an ACL we cannot read.
func toNSDumpInfo(e nsdump.NameSpaceEntry) (reconciliation.NSDumpInfo, bool) {
	info := reconciliation.NSDumpInfo{Path: e.Path, ID: e.ID(), Type: provider.ResourceType_RESOURCE_TYPE_FILE}
	if e.EntryType() == nsdump.EntryTypeFolder {
		info.Type = provider.ResourceType_RESOURCE_TYPE_CONTAINER
	}

	// a folder path ends with a separator, and path.Dir would keep the folder.
	clean := path.Clean(e.Path)
	if eosclient.IsVersionFolder(clean) {
		file := eosclient.GetFileFromVersionFolder(clean)
		// a version inside a version folder: a share never sets an ACL on it.
		if file == clean {
			return info, false
		}
		// AddGrant writes the ACL of a file on its version folder too, because
		// an overwrite wipes the one on the file.
		info.VersionOf = file
	} else if strings.HasPrefix(path.Base(clean), ".sys.") {
		return info, false
	}

	acls, err := acl.Parse(e.XattrSysAcl, acl.ShortTextForm)
	if err != nil {
		// an ACL we cannot read is one we could only break.
		return info, false
	}
	for _, a := range acls.Entries {
		var t provider.GranteeType
		switch a.Type {
		case acl.TypeUser:
			t = provider.GranteeType_GRANTEE_TYPE_USER
		case acl.TypeGroup:
			t = provider.GranteeType_GRANTEE_TYPE_GROUP
		default:
			continue
		}
		info.ACLs = append(info.ACLs, &reconciliation.ACLEntry{
			Type:        t,
			Qualifier:   a.Qualifier,
			Permissions: sharehierarchy.PermLevelFromCS3(grants.GetGrantPermissionSet(a.Permissions)),
		})
	}
	return info, true
}

// AddNodeACL writes e on the node at p only. The permissions are the ones
// AddGrant writes for the same level, so a share and the job agree.
func (fs *Eosfs) AddNodeACL(ctx context.Context, p string, e reconciliation.ACLEntry) error {
	t, err := grants.GetACLType(e.Type)
	if err != nil {
		return err
	}
	var perms *provider.ResourcePermissions
	position := eosclient.StartPosition
	switch e.Permissions {
	case sharehierarchy.PermRead:
		perms = permissions.NewViewerRole().CS3ResourcePermissions()
	case sharehierarchy.PermRW:
		info, err := fs.c.GetFileInfoByPath(ctx, getSystemAuth(), p)
		if err != nil {
			return err
		}
		perms = permissions.NewEditorRole().CS3ResourcePermissions()
		if !info.IsDir || eosclient.IsVersionFolder(p) {
			perms = permissions.NewFileEditorRole().CS3ResourcePermissions()
		}
	case sharehierarchy.PermDeny:
		perms = &provider.ResourcePermissions{}
		// as in DenyGrant
		position = eosclient.EndPosition
	default:
		return errors.Errorf("eosfs: no eos permissions for level %s", e.Permissions)
	}
	eosPerms, err := grants.GetACLPerm(perms)
	if err != nil {
		return err
	}
	a := &acl.Entry{Type: t, Qualifier: e.Qualifier, Permissions: eosPerms}
	return fs.c.AddACL(ctx, getSystemAuth(), p, position, a, false)
}

// RemoveNodeACL removes the entry of the grantee of e from the node at p only.
func (fs *Eosfs) RemoveNodeACL(ctx context.Context, p string, e reconciliation.ACLEntry) error {
	t, err := grants.GetACLType(e.Type)
	if err != nil {
		return err
	}
	return fs.c.RemoveACL(ctx, getSystemAuth(), p, &acl.Entry{Type: t, Qualifier: e.Qualifier}, false)
}
