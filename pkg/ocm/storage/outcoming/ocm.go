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

package outcoming

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userv1beta1 "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpcv1beta1 "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocmv1beta1 "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	typespb "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"

	"github.com/cs3org/reva/v3/internal/http/services/datagateway"
	"github.com/cs3org/reva/v3/internal/http/services/owncloud/ocdav"
	authscope "github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/permissions"

	"github.com/pkg/errors"
	"google.golang.org/grpc/metadata"

	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/httpclient"
	"github.com/cs3org/reva/v3/pkg/ocm/storage/internal/byterange"
	"github.com/cs3org/reva/v3/pkg/rhttp/router"
	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/cs3org/reva/v3/pkg/sharedconf"
	"github.com/cs3org/reva/v3/pkg/storage"
	"github.com/cs3org/reva/v3/pkg/storage/fs/registry"
	"github.com/cs3org/reva/v3/pkg/utils/cfg"
)

func init() {
	registry.Register("ocmoutcoming", New)
}

type driver struct {
	c *config
}

type config struct {
	GatewaySVC    string `mapstructure:"gatewaysvc"`
	MachineSecret string `mapstructure:"machine_secret"`
}

func (c *config) ApplyDefaults() {
	c.GatewaySVC = sharedconf.GetGatewaySVC(c.GatewaySVC)
}

// New creates an OCM storage driver.
// This driver exposes local resources to remote OCM users.
func New(ctx context.Context, m map[string]any) (storage.FS, error) {
	var c config
	if err := cfg.Decode(m, &c); err != nil {
		return nil, err
	}

	d := &driver{
		c: &c,
	}

	return d, nil
}

func (d *driver) resolveByShareID(ctx context.Context, shareID string) (*ocmv1beta1.Share, error) {
	gw, err := service.Gateway(ctx)
	if err != nil {
		return nil, err
	}
	shareRes, err := gw.GetOCMShare(ctx, &ocmv1beta1.GetOCMShareRequest{
		Ref: &ocmv1beta1.ShareReference{
			Spec: &ocmv1beta1.ShareReference_Id{
				Id: &ocmv1beta1.ShareId{OpaqueId: shareID},
			},
		},
	})

	switch {
	case err != nil:
		return nil, err
	case shareRes.Status.Code == rpcv1beta1.Code_CODE_NOT_FOUND:
		return nil, errtypes.NotFound(shareID)
	case shareRes.Status.Code != rpcv1beta1.Code_CODE_OK:
		return nil, errtypes.InternalError(shareRes.Status.Message)
	}

	return shareRes.Share, nil
}

func (d *driver) resolveToken(ctx context.Context, token string) (*ocmv1beta1.Share, error) {
	gw, err := service.Gateway(ctx)
	if err != nil {
		return nil, err
	}
	shareRes, err := gw.GetOCMShare(ctx, &ocmv1beta1.GetOCMShareRequest{
		Ref: &ocmv1beta1.ShareReference{
			Spec: &ocmv1beta1.ShareReference_Token{
				Token: token,
			},
		},
	})

	switch {
	case err != nil:
		return nil, err
	case shareRes.Status.Code == rpcv1beta1.Code_CODE_NOT_FOUND:
		return nil, errtypes.NotFound(token)
	case shareRes.Status.Code != rpcv1beta1.Code_CODE_OK:
		return nil, errtypes.InternalError(shareRes.Status.Message)
	}

	return shareRes.Share, nil
}

func (d *driver) stat(ctx context.Context, ref *provider.Reference) (*provider.ResourceInfo, error) {
	gw, err := service.Gateway(ctx)
	if err != nil {
		return nil, err
	}
	statRes, err := gw.Stat(ctx, &provider.StatRequest{Ref: ref})
	switch {
	case err != nil:
		return nil, err
	case statRes.Status.Code == rpcv1beta1.Code_CODE_NOT_FOUND:
		return nil, errtypes.NotFound(ref.String())
	case statRes.Status.Code != rpcv1beta1.Code_CODE_OK:
		return nil, errtypes.InternalError(statRes.Status.Message)
	}

	return statRes.Info, nil
}

func makeRelative(path string) string {
	if strings.HasPrefix(path, "/") {
		return "." + path
	}
	return path
}

func candidateAndRelativePathFromRef(ref *provider.Reference) (string, string) {
	if ref.ResourceId == nil {
		candidate, relPath := router.ShiftPath(ref.Path)
		if candidate == "ocm" {
			candidate, relPath = router.ShiftPath(relPath)
		}
		return candidate, relPath
	}

	s := strings.SplitN(ref.ResourceId.OpaqueId, ":", 2)
	candidate := s[0]
	var relPath string
	if len(s) == 2 {
		relPath = s[1]
	}
	return candidate, filepath.Join(relPath, ref.Path)
}

func shareIDFromContextScopes(ctx context.Context) string {
	scopes, ok := appctx.ContextGetScopes(ctx)
	if !ok || len(scopes) == 0 {
		return ""
	}

	shares, err := authscope.GetOCMSharesFromScopes(scopes)
	if err != nil || len(shares) != 1 {
		return ""
	}

	return shares[0].Id.GetOpaqueId()
}

// candidateInContextScopes reports whether candidate may be served for this caller. A caller
// whose token scope holds OCM shares reaches the id or token of those shares only, and one
// whose OCM scope cannot be read reaches nothing. Without an OCM scope (the owner's own
// services) any candidate is left to the repository lookup.
func candidateInContextScopes(ctx context.Context, candidate string) bool {
	scopes, _ := appctx.ContextGetScopes(ctx)
	shares, err := authscope.GetOCMSharesFromScopes(scopes)
	if err != nil {
		// the caller is scoped to OCM shares but the scope cannot be read: nothing is served for it
		return false
	}
	if len(shares) == 0 {
		return true
	}
	for _, share := range shares {
		if candidate == share.GetId().GetOpaqueId() || (share.GetToken() != "" && candidate == share.GetToken()) {
			return true
		}
	}
	return false
}

// Only use scoped shares that already carry enough metadata to execute
// sender-side operations directly. Older or incomplete scope payloads fall back
// to repository resolution. When candidate is empty, exactly one complete
// scoped share must exist; multiple complete shares are rejected as ambiguous.
func shareFromContextScopes(ctx context.Context, candidate string) *ocmv1beta1.Share {
	scopes, ok := appctx.ContextGetScopes(ctx)
	if !ok || len(scopes) == 0 {
		return nil
	}

	shares, err := authscope.GetOCMSharesFromScopes(scopes)
	if err != nil || len(shares) == 0 {
		return nil
	}

	if candidate != "" {
		for _, share := range shares {
			if candidate != share.GetId().GetOpaqueId() && candidate != share.GetToken() {
				continue
			}
			if share.GetResourceId() == nil || share.GetCreator() == nil || len(share.GetAccessMethods()) == 0 {
				continue
			}
			return share
		}
		return nil
	}

	// candidate == "": collect all complete shares and accept only if unambiguous.
	var complete []*ocmv1beta1.Share
	for _, share := range shares {
		if share.GetResourceId() == nil || share.GetCreator() == nil || len(share.GetAccessMethods()) == 0 {
			continue
		}
		complete = append(complete, share)
	}
	if len(complete) == 1 {
		return complete[0]
	}
	return nil
}

func (d *driver) shareAndRelativePathFromRef(ctx context.Context, ref *provider.Reference) (*ocmv1beta1.Share, string, error) {
	candidate, relPath := candidateAndRelativePathFromRef(ref)
	relPath = makeRelative(relPath)
	if candidate == "" {
		// Some OCM clients mount the generic DAV root instead of a share-specific path.
		// When the path does not carry a candidate, recover the single scoped share id
		// so root-mounted requests still resolve to the intended share.
		candidate = shareIDFromContextScopes(ctx)
	}
	if share := shareFromContextScopes(ctx, candidate); share != nil {
		return share, relPath, nil
	}
	if !candidateInContextScopes(ctx, candidate) {
		// A caller scoped to OCM shares only reaches those shares, not another one that exists.
		return nil, "", errtypes.NotFound(candidate)
	}

	log := appctx.GetLogger(ctx)
	log.Info().Str("path", relPath).Bool("has_candidate", candidate != "").Msg("Accessing OCM share via repository fallback")

	// Scoped share data is the preferred source for authenticated OCM requests.
	// Fall back to repository lookups for older paths that still rely on them.
	share, err := d.resolveByShareID(ctx, candidate)
	if _, ok := err.(errtypes.IsNotFound); ok {
		share, err = d.resolveToken(ctx, candidate)
	}
	if err != nil {
		return nil, "", err
	}
	return share, relPath, nil
}

// cleanShareRelativePath cleans a path relative to the share root. A path that would
// leave the share, such as "../other", is refused: it never names anything in the share.
func cleanShareRelativePath(rel string) (string, bool) {
	clean := filepath.Clean(makeRelative(rel))
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", false
	}
	return clean, true
}

// resolveOCMSharePath maps a relative path sent by a remote OCM receiver onto the
// shared resource. A folder share nests the child beneath the shared container. A
// single-file share has exactly one resource: the share root, the name the file was shared
// under and its current name resolve to the file itself, so nothing builds "<file>/<file>".
// Any other name is not in the share, and neither is a path that leaves it.
func resolveOCMSharePath(resourcePath, shareName string, isContainer bool, rel string) (string, bool) {
	rel, ok := cleanShareRelativePath(rel)
	if !ok {
		return "", false
	}
	if isContainer {
		return filepath.Join(resourcePath, rel), true
	}
	if rel == "." || rel == shareName || rel == filepath.Base(resourcePath) {
		return resourcePath, true
	}
	return "", false
}

// translateOCMShareResourceToCS3Refs reads the share root once and resolves every path against it,
// so the references of one request cannot come from two different locations of the shared folder.
func (d *driver) translateOCMShareResourceToCS3Refs(ctx context.Context, share *ocmv1beta1.Share, rels ...string) ([]*provider.Reference, *provider.ResourceInfo, error) {
	info, err := d.stat(ctx, &provider.Reference{ResourceId: share.GetResourceId()})
	if err != nil {
		return nil, nil, err
	}
	refs := make([]*provider.Reference, 0, len(rels))
	for _, rel := range rels {
		p, ok := resolveOCMSharePath(info.Path, share.GetName(), info.Type == provider.ResourceType_RESOURCE_TYPE_CONTAINER, rel)
		if !ok {
			return nil, nil, errtypes.NotFound(rel)
		}
		refs = append(refs, &provider.Reference{Path: p})
	}
	return refs, info, nil
}

func (d *driver) CreateDir(ctx context.Context, ref *provider.Reference) error {
	share, rel, err := d.shareAndRelativePathFromRef(ctx, ref)
	if err != nil {
		return err
	}

	return d.unwrappedOpFromShareCreator(ctx, share, rel, func(ctx context.Context, ref *provider.Reference) error {
		gw, err := service.Gateway(ctx)
		if err != nil {
			return err
		}
		res, err := gw.CreateContainer(ctx, &provider.CreateContainerRequest{Ref: ref})
		switch {
		case err != nil:
			return err
		case res.Status.Code != rpcv1beta1.Code_CODE_OK:
			// TODO: better error handling
			return errtypes.InternalError(res.Status.Message)
		}
		return nil
	})
}

func (d *driver) TouchFile(ctx context.Context, ref *provider.Reference) error {
	share, rel, err := d.shareAndRelativePathFromRef(ctx, ref)
	if err != nil {
		return err
	}

	return d.unwrappedOpFromShareCreator(ctx, share, rel, func(ctx context.Context, ref *provider.Reference) error {
		gw, err := service.Gateway(ctx)
		if err != nil {
			return err
		}
		res, err := gw.TouchFile(ctx, &provider.TouchFileRequest{Ref: ref})
		switch {
		case err != nil:
			return err
		case res.Status.Code != rpcv1beta1.Code_CODE_OK:
			// TODO: better error handling
			return errtypes.InternalError(res.Status.Message)
		}
		return nil
	})
}

func (d *driver) Delete(ctx context.Context, ref *provider.Reference) error {
	share, rel, err := d.shareAndRelativePathFromRef(ctx, ref)
	if err != nil {
		return err
	}

	return d.unwrappedOpFromShareCreator(ctx, share, rel, func(ctx context.Context, ref *provider.Reference) error {
		gw, err := service.Gateway(ctx)
		if err != nil {
			return err
		}
		res, err := gw.Delete(ctx, &provider.DeleteRequest{Ref: ref})
		switch {
		case err != nil:
			return err
		case res.Status.Code != rpcv1beta1.Code_CODE_OK:
			// TODO: better error handling
			return errtypes.InternalError(res.Status.Message)
		}
		return nil
	})
}

func (d *driver) Move(ctx context.Context, from, to *provider.Reference) error {
	share, fromRel, err := d.shareAndRelativePathFromRef(ctx, from)
	if err != nil {
		return err
	}
	toShare, toRel, err := d.shareAndRelativePathFromRef(ctx, to)
	if err != nil {
		return err
	}
	if share.GetId().GetOpaqueId() != toShare.GetId().GetOpaqueId() {
		return errtypes.PermissionDenied("a resource cannot be moved to another share")
	}
	if !slices.ContainsFunc(share.GetAccessMethods(), func(m *ocmv1beta1.AccessMethod) bool {
		return m.GetWebdavOptions().GetPermissions().GetMove()
	}) {
		return errtypes.PermissionDenied("the share does not allow moving")
	}
	// not every storage refuses this: EOS moves the source into the target when that is a folder
	if filepath.Clean(fromRel) == "." || filepath.Clean(toRel) == "." {
		return errtypes.PermissionDenied("the share root cannot be moved")
	}

	return d.opFromUser(ctx, share.Creator, func(ctx context.Context) error {
		refs, _, err := d.translateOCMShareResourceToCS3Refs(ctx, share, fromRel, toRel)
		if err != nil {
			return err
		}
		gw, err := service.Gateway(ctx)
		if err != nil {
			return err
		}
		res, err := gw.Move(ctx, &provider.MoveRequest{Source: refs[0], Destination: refs[1]})
		switch {
		case err != nil:
			return err
		case res.Status.Code != rpcv1beta1.Code_CODE_OK:
			// TODO: better error handling
			return errtypes.InternalError(res.Status.Message)
		}
		return nil
	})
}

func (d *driver) opFromUser(ctx context.Context, userID *userv1beta1.UserId, f func(ctx context.Context) error) error {
	gw, err := service.Gateway(ctx)
	if err != nil {
		return err
	}
	userRes, err := gw.GetUser(ctx, &userv1beta1.GetUserRequest{
		UserId: userID,
	})
	if err != nil {
		return err
	}
	if userRes.Status.Code != rpcv1beta1.Code_CODE_OK {
		return errors.New(userRes.Status.Message)
	}

	authRes, err := gw.Authenticate(context.TODO(), &gateway.AuthenticateRequest{
		Type:         "machine",
		ClientId:     userRes.User.Username,
		ClientSecret: d.c.MachineSecret,
	})
	if err != nil {
		return err
	}
	if authRes.Status.Code != rpcv1beta1.Code_CODE_OK {
		return errors.New(authRes.Status.Message)
	}

	ownerCtx := context.TODO()
	ownerCtx = appctx.ContextSetToken(ownerCtx, authRes.Token)
	ownerCtx = appctx.ContextSetUser(ownerCtx, authRes.User)
	ownerCtx = metadata.AppendToOutgoingContext(ownerCtx, appctx.TokenHeader, authRes.Token)

	return f(ownerCtx)
}

func (d *driver) unwrappedOpFromShareCreator(ctx context.Context, share *ocmv1beta1.Share, rel string, f func(ctx context.Context, ref *provider.Reference) error) error {
	return d.opFromUser(ctx, share.Creator, func(ctx context.Context) error {
		refs, _, err := d.translateOCMShareResourceToCS3Refs(ctx, share, rel)
		if err != nil {
			return err
		}
		return f(ctx, refs[0])
	})
}

func (d *driver) GetMD(ctx context.Context, ref *provider.Reference, _ []string) (*provider.ResourceInfo, error) {
	share, rel, err := d.shareAndRelativePathFromRef(ctx, ref)
	if err != nil {
		return nil, errors.Wrap(err, "Error from ocmoutcoming::shareAndRelativePathFromRef")
	}

	var info *provider.ResourceInfo
	if err := d.unwrappedOpFromShareCreator(ctx, share, rel, func(ctx context.Context, newRef *provider.Reference) error {
		info, err = d.stat(ctx, newRef)
		if err != nil {
			// we do not wrap this as we'd mask the original error code
			return err
		}
		return d.augmentResourceInfo(ctx, info, share)
	}); err != nil {
		return nil, err
	}

	return info, nil
}

func (d *driver) augmentResourceInfo(ctx context.Context, info *provider.ResourceInfo, share *ocmv1beta1.Share) error {
	// prevent leaking internal paths
	shareInfo, err := d.stat(ctx, &provider.Reference{ResourceId: share.ResourceId})
	if err != nil {
		return err
	}
	fixResourceInfo(info, shareInfo, share, getPermissionsFromShare(share))
	return nil
}

func getPermissionsFromShare(share *ocmv1beta1.Share) *provider.ResourcePermissions {
	for _, m := range share.AccessMethods {
		switch v := m.Term.(type) {
		case *ocmv1beta1.AccessMethod_WebdavOptions:
			return v.WebdavOptions.Permissions
		case *ocmv1beta1.AccessMethod_WebappOptions:
			if v.WebappOptions.GetPermissions().GetInitiateFileUpload() {
				return permissions.NewEditorRole().CS3ResourcePermissions()
			}
			return permissions.NewViewerRole().CS3ResourcePermissions()
		}
	}
	return nil
}

func fixResourceInfo(info, shareInfo *provider.ResourceInfo, share *ocmv1beta1.Share, perms *provider.ResourcePermissions) {
	relPath := makeRelative(strings.TrimPrefix(info.Path, shareInfo.Path))
	info.Path = filepath.Join("/", share.Id.OpaqueId, relPath)

	// to enable collaborative apps, the fileid must be the same
	// of the proxied storage

	info.PermissionSet = perms
}

func (d *driver) ListFolder(ctx context.Context, ref *provider.Reference, _ []string) ([]*provider.ResourceInfo, error) {
	share, rel, err := d.shareAndRelativePathFromRef(ctx, ref)
	if err != nil {
		return nil, err
	}

	var infos []*provider.ResourceInfo
	if err := d.unwrappedOpFromShareCreator(ctx, share, rel, func(ctx context.Context, newRef *provider.Reference) error {
		gw, err := service.Gateway(ctx)
		if err != nil {
			return err
		}
		lstRes, err := gw.ListContainer(ctx, &provider.ListContainerRequest{Ref: newRef})
		switch {
		case err != nil:
			return err
		case lstRes.Status.Code == rpcv1beta1.Code_CODE_NOT_FOUND:
			return errtypes.NotFound(ref.String())
		case lstRes.Status.Code != rpcv1beta1.Code_CODE_OK:
			return errtypes.InternalError(lstRes.Status.Message)
		}
		infos = lstRes.Infos

		shareInfo, err := d.stat(ctx, &provider.Reference{ResourceId: share.ResourceId})
		if err != nil {
			return err
		}

		perms := getPermissionsFromShare(share)
		for _, info := range infos {
			fixResourceInfo(info, shareInfo, share, perms)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	return infos, nil
}

func exposedPathFromReference(ref *provider.Reference) string {
	if ref.ResourceId == nil {
		return ref.Path
	}

	s := strings.SplitN(ref.ResourceId.StorageId, ":", 2)
	tkn := s[0]
	var rel string
	if len(s) == 2 {
		rel = s[1]
	}
	return filepath.Join("/", tkn, rel, ref.Path)
}

func (d *driver) InitiateUpload(ctx context.Context, ref *provider.Reference, _ int64, _ map[string]string) (map[string]string, error) {
	p := exposedPathFromReference(ref)
	return map[string]string{
		"simple": p,
	}, nil
}

func getUploadProtocol(protocols []*gateway.FileUploadProtocol, protocol string) (string, string, bool) {
	for _, p := range protocols {
		if p.Protocol == protocol {
			return p.UploadEndpoint, p.Token, true
		}
	}
	return "", "", false
}

func (d *driver) Upload(ctx context.Context, ref *provider.Reference, content io.ReadCloser, metadata map[string]string) error {
	share, rel, err := d.shareAndRelativePathFromRef(ctx, ref)
	if err != nil {
		return err
	}
	if metadata == nil {
		metadata = map[string]string{}
	}

	return d.unwrappedOpFromShareCreator(ctx, share, rel, func(ctx context.Context, newRef *provider.Reference) error {
		gw, err := service.Gateway(ctx)
		if err != nil {
			return err
		}
		initRes, err := gw.InitiateFileUpload(ctx, &provider.InitiateFileUploadRequest{
			Ref:    newRef,
			LockId: metadata["lockid"]})
		switch {
		case err != nil:
			return err
		case initRes.Status.Code != rpcv1beta1.Code_CODE_OK:
			return errtypes.InternalError(initRes.Status.Message)
		}

		endpoint, token, ok := getUploadProtocol(initRes.Protocols, "simple")
		if !ok {
			return errtypes.InternalError("simple upload not supported")
		}

		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, content)
		if err != nil {
			return errors.Wrap(err, "error creating new request")
		}

		httpReq.Header.Set(datagateway.TokenTransportHeader, token)
		if lockid := metadata["lockid"]; lockid != "" {
			httpReq.Header.Set(ocdav.HeaderLockID, lockid)
		}
		if lockholder := metadata["lockholder"]; lockholder != "" {
			httpReq.Header.Set(ocdav.HeaderLockHolder, lockholder)
		}
		httpReq.Header.Set("Content-Length", metadata["Content-Length"])
		httpReq.Header.Set("Upload-Length", metadata["Content-Length"])

		httpRes, err := httpclient.New().Do(httpReq)
		if err != nil {
			return errors.Wrap(err, "error doing put request")
		}
		defer httpRes.Body.Close()

		if httpRes.StatusCode != http.StatusOK {
			return errors.Errorf("error doing put request: %s", httpRes.Status)
		}

		return nil
	})
}

func getDownloadProtocol(protocols []*gateway.FileDownloadProtocol, lst []string) (string, string, bool) {
	for _, p := range protocols {
		if slices.Contains(lst, p.Protocol) {
			return p.DownloadEndpoint, p.Token, true
		}
	}
	return "", "", false
}

func (d *driver) Download(ctx context.Context, ref *provider.Reference, ranges []storage.Range) (io.ReadCloser, error) {
	if err := byterange.Validate(ranges); err != nil {
		return nil, err
	}
	share, rel, err := d.shareAndRelativePathFromRef(ctx, ref)
	if err != nil {
		return nil, err
	}

	var r io.ReadCloser
	if err := d.opFromUser(ctx, share.Creator, func(ownerCtx context.Context) error {
		refs, root, err := d.translateOCMShareResourceToCS3Refs(ownerCtx, share, rel)
		if err != nil {
			return err
		}
		gw, err := service.Gateway(ownerCtx)
		if err != nil {
			return err
		}
		initRes, err := gw.InitiateFileDownload(ownerCtx, &provider.InitiateFileDownloadRequest{Ref: refs[0]})
		switch {
		case err != nil:
			return err
		case initRes.Status.Code == rpcv1beta1.Code_CODE_NOT_FOUND:
			return errtypes.NotFound(ref.String())
		case initRes.Status.Code != rpcv1beta1.Code_CODE_OK:
			return errtypes.InternalError(initRes.Status.Message)
		}

		endpoint, token, ok := getDownloadProtocol(initRes.Protocols, []string{"simple", "spaces"})
		if !ok {
			return errtypes.InternalError("simple download not supported")
		}

		// The owner context has the credentials but not the caller's cancellation.
		transferCtx := appctx.ContextSetToken(ctx, appctx.ContextMustGetToken(ownerCtx))
		httpReq, err := http.NewRequestWithContext(transferCtx, http.MethodGet, endpoint, nil)
		if err != nil {
			return err
		}
		httpReq.Header.Set(datagateway.TokenTransportHeader, token)

		client := httpclient.New()
		if len(ranges) == 1 {
			rg := ranges[0]
			httpReq.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", rg.Start, rg.Start+rg.Length-1))
			client.GetNativeHTTP().CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		}
		httpRes, err := client.Do(httpReq)
		if err != nil {
			return err
		}

		if len(ranges) == 1 {
			var size *uint64
			if root.Type == provider.ResourceType_RESOURCE_TYPE_FILE {
				size = &root.Size
			}
			if err := byterange.CheckResponse(httpRes, ranges[0], size); err != nil {
				return err
			}
		} else if httpRes.StatusCode != http.StatusOK {
			httpRes.Body.Close()
			return errors.New(httpRes.Status)
		}
		r = httpRes.Body
		return nil
	}); err != nil {
		return nil, err
	}

	return r, nil
}

func (d *driver) GetPathByID(ctx context.Context, id *provider.ResourceId) (string, error) {
	info, err := d.GetMD(ctx, &provider.Reference{ResourceId: id}, nil)
	if err != nil {
		return "", err
	}
	return info.Path, nil
}

func (d *driver) SetLock(ctx context.Context, ref *provider.Reference, lock *provider.Lock) error {
	share, rel, err := d.shareAndRelativePathFromRef(ctx, ref)
	if err != nil {
		return err
	}

	return d.unwrappedOpFromShareCreator(ctx, share, rel, func(ctx context.Context, newRef *provider.Reference) error {
		gw, err := service.Gateway(ctx)
		if err != nil {
			return err
		}
		lockRes, err := gw.SetLock(ctx, &provider.SetLockRequest{
			Ref:  newRef,
			Lock: lock,
		})
		switch {
		case err != nil:
			return err
		case lockRes.Status.Code == rpcv1beta1.Code_CODE_NOT_FOUND:
			return errtypes.NotFound(ref.String())
		case lockRes.Status.Code == rpcv1beta1.Code_CODE_FAILED_PRECONDITION:
			return errtypes.BadRequest(lockRes.Status.Message)
		case lockRes.Status.Code != rpcv1beta1.Code_CODE_OK:
			return errtypes.InternalError(lockRes.Status.Message)
		}
		return nil
	})
}

func (d *driver) GetLock(ctx context.Context, ref *provider.Reference) (*provider.Lock, error) {
	share, rel, err := d.shareAndRelativePathFromRef(ctx, ref)
	if err != nil {
		return nil, err
	}

	var lock *provider.Lock
	if err := d.unwrappedOpFromShareCreator(ctx, share, rel, func(ctx context.Context, newRef *provider.Reference) error {
		gw, err := service.Gateway(ctx)
		if err != nil {
			return err
		}
		lockRes, err := gw.GetLock(ctx, &provider.GetLockRequest{Ref: newRef})
		switch {
		case err != nil:
			return err
		case lockRes.Status.Code == rpcv1beta1.Code_CODE_NOT_FOUND:
			return errtypes.NotFound(ref.String())
		case lockRes.Status.Code != rpcv1beta1.Code_CODE_OK:
			return errtypes.InternalError(lockRes.Status.Message)
		}

		lock = lockRes.Lock
		return nil
	}); err != nil {
		return nil, err
	}
	return lock, nil
}

func (d *driver) RefreshLock(ctx context.Context, ref *provider.Reference, lock *provider.Lock, existingLockID string) error {
	share, rel, err := d.shareAndRelativePathFromRef(ctx, ref)
	if err != nil {
		return err
	}

	return d.unwrappedOpFromShareCreator(ctx, share, rel, func(ctx context.Context, newRef *provider.Reference) error {
		gw, err := service.Gateway(ctx)
		if err != nil {
			return err
		}
		lockRes, err := gw.RefreshLock(ctx, &provider.RefreshLockRequest{
			Ref:            newRef,
			ExistingLockId: existingLockID,
			Lock:           lock,
		})
		switch {
		case err != nil:
			return err
		case lockRes.Status.Code == rpcv1beta1.Code_CODE_NOT_FOUND:
			return errtypes.NotFound(ref.String())
		case lockRes.Status.Code == rpcv1beta1.Code_CODE_FAILED_PRECONDITION:
			return errtypes.BadRequest(lockRes.Status.Message)
		case lockRes.Status.Code != rpcv1beta1.Code_CODE_OK:
			return errtypes.InternalError(lockRes.Status.Message)
		}
		return nil
	})
}

func (d *driver) Unlock(ctx context.Context, ref *provider.Reference, lock *provider.Lock) error {
	share, rel, err := d.shareAndRelativePathFromRef(ctx, ref)
	if err != nil {
		return err
	}

	return d.unwrappedOpFromShareCreator(ctx, share, rel, func(ctx context.Context, newRef *provider.Reference) error {
		gw, err := service.Gateway(ctx)
		if err != nil {
			return err
		}
		lockRes, err := gw.Unlock(ctx, &provider.UnlockRequest{
			Ref:  newRef,
			Lock: lock,
		})
		switch {
		case err != nil:
			return err
		case lockRes.Status.Code == rpcv1beta1.Code_CODE_NOT_FOUND:
			return errtypes.NotFound(ref.String())
		case lockRes.Status.Code == rpcv1beta1.Code_CODE_FAILED_PRECONDITION:
			return errtypes.BadRequest(lockRes.Status.Message)
		case lockRes.Status.Code != rpcv1beta1.Code_CODE_OK:
			return errtypes.InternalError(lockRes.Status.Message)
		}
		return nil
	})
}

func (d *driver) SetArbitraryMetadata(ctx context.Context, ref *provider.Reference, md *provider.ArbitraryMetadata) error {
	share, rel, err := d.shareAndRelativePathFromRef(ctx, ref)
	if err != nil {
		return err
	}

	return d.unwrappedOpFromShareCreator(ctx, share, rel, func(ctx context.Context, newRef *provider.Reference) error {
		gw, err := service.Gateway(ctx)
		if err != nil {
			return err
		}
		res, err := gw.SetArbitraryMetadata(ctx, &provider.SetArbitraryMetadataRequest{
			Ref:               newRef,
			ArbitraryMetadata: md,
		})
		switch {
		case err != nil:
			return err
		case res.Status.Code == rpcv1beta1.Code_CODE_NOT_FOUND:
			return errtypes.NotFound(ref.String())
		case res.Status.Code != rpcv1beta1.Code_CODE_OK:
			return errtypes.InternalError(res.Status.Message)
		}
		return nil
	})
}

func (d *driver) UnsetArbitraryMetadata(ctx context.Context, ref *provider.Reference, keys []string) error {
	share, rel, err := d.shareAndRelativePathFromRef(ctx, ref)
	if err != nil {
		return err
	}

	return d.unwrappedOpFromShareCreator(ctx, share, rel, func(ctx context.Context, newRef *provider.Reference) error {
		gw, err := service.Gateway(ctx)
		if err != nil {
			return err
		}
		res, err := gw.UnsetArbitraryMetadata(ctx, &provider.UnsetArbitraryMetadataRequest{
			Ref:                   newRef,
			ArbitraryMetadataKeys: keys,
		})
		switch {
		case err != nil:
			return err
		case res.Status.Code == rpcv1beta1.Code_CODE_NOT_FOUND:
			return errtypes.NotFound(ref.String())
		case res.Status.Code != rpcv1beta1.Code_CODE_OK:
			return errtypes.InternalError(res.Status.Message)
		}
		return nil
	})
}

func (d *driver) Shutdown(ctx context.Context) error {
	return nil
}

func (d *driver) GetHome(ctx context.Context) (string, error) {
	return "", errtypes.NotSupported("operation not supported")
}

func (d *driver) CreateHome(ctx context.Context) error {
	return errtypes.NotSupported("operation not supported")
}

func (d *driver) ListRevisions(ctx context.Context, ref *provider.Reference) ([]*provider.FileVersion, error) {
	return nil, errtypes.NotSupported("operation not supported")
}

func (d *driver) DownloadRevision(ctx context.Context, ref *provider.Reference, key string) (io.ReadCloser, error) {
	return nil, errtypes.NotSupported("operation not supported")
}
func (d *driver) RestoreRevision(ctx context.Context, ref *provider.Reference, key string) error {
	return errtypes.NotSupported("operation not supported")
}

func (d *driver) ListRecycle(ctx context.Context, basePath, key, relativePath string, from, to *typespb.Timestamp) ([]*provider.RecycleItem, error) {
	return nil, errtypes.NotSupported("operation not supported")
}

func (d *driver) RestoreRecycleItem(ctx context.Context, basePath, key, relativePath string, restoreRef *provider.Reference) error {
	return errtypes.NotSupported("operation not supported")
}

func (d *driver) PurgeRecycleItem(ctx context.Context, basePath, key, relativePath string) error {
	return errtypes.NotSupported("operation not supported")
}

func (d *driver) EmptyRecycle(ctx context.Context) error {
	return errtypes.NotSupported("operation not supported")
}

func (d *driver) AddGrant(ctx context.Context, ref *provider.Reference, g *provider.Grant) error {
	return errtypes.NotSupported("operation not supported")
}

func (d *driver) DenyGrant(ctx context.Context, ref *provider.Reference, g *provider.Grantee) error {
	return errtypes.NotSupported("operation not supported")
}

func (d *driver) RemoveGrant(ctx context.Context, ref *provider.Reference, g *provider.Grant) error {
	return errtypes.NotSupported("operation not supported")
}

func (d *driver) UpdateGrant(ctx context.Context, ref *provider.Reference, g *provider.Grant) error {
	return errtypes.NotSupported("operation not supported")
}

func (d *driver) ListGrants(ctx context.Context, ref *provider.Reference) ([]*provider.Grant, error) {
	return nil, errtypes.NotSupported("operation not supported")
}

func (d *driver) GetQuota(ctx context.Context, ref *provider.Reference) ( /*TotalBytes*/ uint64 /*UsedBytes*/, uint64, error) {
	return 0, 0, errtypes.NotSupported("operation not supported")
}

func (d *driver) CreateReference(ctx context.Context, path string, targetURI *url.URL) error {
	return errtypes.NotSupported("operation not supported")
}

func (d *driver) ListStorageSpaces(ctx context.Context, filter []*provider.ListStorageSpacesRequest_Filter) ([]*provider.StorageSpace, error) {
	return nil, errtypes.NotSupported("operation not supported")
}

func (d *driver) CreateStorageSpace(ctx context.Context, req *provider.CreateStorageSpaceRequest) (*provider.CreateStorageSpaceResponse, error) {
	return nil, errtypes.NotSupported("operation not supported")
}

func (d *driver) UpdateStorageSpace(ctx context.Context, req *provider.UpdateStorageSpaceRequest) (*provider.UpdateStorageSpaceResponse, error) {
	return nil, errtypes.NotSupported("operation not supported")
}
