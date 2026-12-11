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

package ocdav

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/signing"
	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/cs3org/reva/v3/pkg/spaces"
	"github.com/cs3org/reva/v3/pkg/storage/utils/downloader"
)

// Links (symbolic links and Windows .lnk shortcuts) are exposed in PROPFIND
// through two properties, returned only when explicitly requested:
//
//   - oc:link-type: "symlink" or "lnk", for any resource recognized as a link;
//   - oc:link-target: the href of the target, only if the link is navigable.
//
// A link is navigable when:
//
//   - its target is a relative path that, once resolved against the folder
//     containing the link, stays within the root exposed to the client: the
//     space root, or the shared folder for public links; or
//   - for symbolic links only, its target is an absolute path that the gateway
//     resolves, on behalf of the user, to a resource in any storage space. The
//     href then points to that space (/spaces/<storage$space>/...).
//
// Any other link (e.g. pointing to a path local to the storage, to a resource
// the user can not access, or escaping the root through ..) is returned as a
// plain, opaque file, and its target is not disclosed. Absolute targets are
// never resolved within public links.
//
// A PROPFIND-aware client is expected to navigate to the target href itself,
// where the usual permission checks apply. A direct GET or HEAD on the link
// (e.g. a browser address bar, or a client that does not look at the
// properties) is instead redirected there by handleGet/handleHead, as long
// as the target is navigable; an opaque link is downloaded or rejected like
// any other resource of its reported type.

const (
	_propLinkType   = "link-type"
	_propLinkTarget = "link-target"

	linkTypeSymlink = "symlink"
	linkTypeLnk     = "lnk"

	// maximum number of .lnk files read or link targets stat'ed in parallel
	// for a single PROPFIND
	linkResolveConcurrency = 8

	// linkRedirectExpirySeconds is how long the signed URL minted for a link
	// redirect (see signRedirectHref) stays valid. It only needs to survive
	// the single, immediate hop the client's HTTP stack makes to follow the
	// redirect, so it is kept short.
	linkRedirectExpirySeconds = "60"
)

type linkInfo struct {
	Type string
	// TargetPath is the CS3 path of a target within the same root as the link,
	// whose href is relative to the one of the link.
	TargetPath string
	// TargetHref is the href of a target in another space.
	// If both TargetPath and TargetHref are empty the link is opaque.
	TargetHref string
}

func isLinkProp(n *propfindProps) bool {
	for _, p := range *n {
		if p.Space == _nsOwncloud && (p.Local == _propLinkType || p.Local == _propLinkTarget) {
			return true
		}
	}
	return false
}

func isLnkFile(md *provider.ResourceInfo) bool {
	return md.Type == provider.ResourceType_RESOURCE_TYPE_FILE && strings.EqualFold(path.Ext(md.Path), ".lnk")
}

func isPublicLinkRequest(ctx context.Context) bool {
	token, ok := ctx.Value(ctxPublicLink).(string)
	return ok && token != ""
}

// linkRoot returns the CS3 path above which the relative targets of the links
// contained in md cannot go.
func linkRoot(ctx context.Context, md *provider.ResourceInfo) (string, bool) {
	if token, ok := ctx.Value(ctxPublicLink).(string); ok && token != "" {
		// paths in public links look like /public/<token>/...
		parts := strings.SplitAfter(md.Path, "/"+token)
		if len(parts) < 2 || (parts[1] != "" && !strings.HasPrefix(parts[1], "/")) {
			return "", false
		}
		return parts[0], true
	}
	if md.Id == nil {
		return "", false
	}
	root, err := spaces.DecodeSpaceID(md.Id.SpaceId)
	if err != nil || !path.IsAbs(root) {
		return "", false
	}
	return path.Clean(root), true
}

func isWithin(p, root string) bool {
	return p == root || strings.HasPrefix(p, strings.TrimSuffix(root, "/")+"/")
}

// resolveLinkTarget returns the CS3 path of target, as stored in the link at
// linkPath, if target is relative and does not escape root.
func resolveLinkTarget(linkPath, target, root string, windows bool) (string, bool) {
	if windows {
		target = strings.ReplaceAll(target, `\`, "/")
		// drive letters (C:...) are absolute, or at least not relative to the link
		if len(target) >= 2 && target[1] == ':' {
			return "", false
		}
	}
	if target == "" || path.IsAbs(target) || strings.ContainsRune(target, 0) {
		return "", false
	}
	resolved := path.Join(path.Dir(linkPath), target)
	if resolved == path.Clean(linkPath) || !isWithin(resolved, root) {
		return "", false
	}
	return resolved, true
}

// spaceHref returns the href of info in the spaces endpoint rooted at davBase,
// e.g. /remote.php/dav/spaces/<storage$space>/path/relative/to/space.
func spaceHref(davBase string, info *provider.ResourceInfo) (string, bool) {
	if davBase == "" || info.GetId().GetStorageId() == "" || info.GetId().GetSpaceId() == "" {
		return "", false
	}
	spacePath, err := spaces.DecodeSpaceID(info.Id.SpaceId)
	if err != nil || !path.IsAbs(spacePath) || !isWithin(path.Clean(info.Path), path.Clean(spacePath)) {
		return "", false
	}
	relativePath, err := filepath.Rel(encodePath(spacePath), encodePath(info.Path))
	if err != nil {
		return "", false
	}
	href, err := url.JoinPath(encodePath(path.Join(davBase, "spaces")),
		spaces.EncodeStorageSpaceID(info.Id.StorageId, info.Id.SpaceId), relativePath)
	if err != nil {
		return "", false
	}
	if info.Type == provider.ResourceType_RESOURCE_TYPE_CONTAINER {
		href, _ = url.JoinPath(href, "/")
	}
	return href, true
}

// resolveLinks returns the link information for the links among mds, keyed
// by path. It reads the content of .lnk files and stats absolute symlink
// targets, in parallel, if enabled.
func (s *svc) resolveLinks(ctx context.Context, mds []*provider.ResourceInfo) map[string]*linkInfo {
	if !s.c.EnableLinkTargets {
		return nil
	}
	links := map[string]*linkInfo{}
	// slow resolutions, which need to contact the storage
	var tasks []func() (string, *linkInfo)
	for _, md := range mds {
		switch {
		case md.Type == provider.ResourceType_RESOURCE_TYPE_SYMLINK:
			li := &linkInfo{Type: linkTypeSymlink}
			links[md.Path] = li
			root, ok := linkRoot(ctx, md)
			if !path.IsAbs(md.Target) {
				if ok {
					li.TargetPath, _ = resolveLinkTarget(md.Path, md.Target, root, false)
				}
				continue
			}
			if isPublicLinkRequest(ctx) {
				continue
			}
			target := path.Clean(md.Target)
			if target == path.Clean(md.Path) {
				continue
			}
			if ok && isWithin(target, root) {
				li.TargetPath = target
				continue
			}
			md := md
			tasks = append(tasks, func() (string, *linkInfo) {
				href, _ := s.statLinkTarget(ctx, target)
				return md.Path, &linkInfo{Type: linkTypeSymlink, TargetHref: href}
			})
		case isLnkFile(md) && md.Size <= uint64(s.c.MaxShortcutSize) &&
			(md.PermissionSet == nil || md.PermissionSet.InitiateFileDownload):
			md := md
			tasks = append(tasks, func() (string, *linkInfo) {
				sl := s.readShellLink(ctx, md)
				if sl == nil {
					// not a valid shortcut: just a file with a .lnk extension
					return "", nil
				}
				li := &linkInfo{Type: linkTypeLnk}
				// the relative path is what makes a shortcut portable; an absolute
				// target (local or UNC path) alone is not resolvable for our clients
				if root, ok := linkRoot(ctx, md); ok && sl.RelativePath != "" {
					li.TargetPath, _ = resolveLinkTarget(md.Path, sl.RelativePath, root, true)
				}
				return md.Path, li
			})
		}
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, linkResolveConcurrency)
	for _, task := range tasks {
		wg.Add(1)
		sem <- struct{}{}
		go func(task func() (string, *linkInfo)) {
			defer func() { <-sem; wg.Done() }()
			if p, li := task(); li != nil {
				mu.Lock()
				links[p] = li
				mu.Unlock()
			}
		}(task)
	}
	wg.Wait()
	return links
}

// resolveLinkHref returns the href of the navigable target of md, for a
// direct GET or HEAD request on the link itself (as opposed to PROPFIND,
// where the target is only exposed as a property for the client to follow).
// It returns ok=false when md is not a link, or its target is opaque.
func (s *svc) resolveLinkHref(ctx context.Context, r *http.Request, md *provider.ResourceInfo) (href string, ok bool) {
	links := s.resolveLinks(ctx, []*provider.ResourceInfo{md})
	li, ok := links[md.Path]
	if !ok {
		return "", false
	}
	switch {
	case li.TargetHref != "":
		href, ok = li.TargetHref, true
	case li.TargetPath != "":
		var info *provider.ResourceInfo
		if info, ok = s.statTarget(ctx, li.TargetPath); ok {
			if isPublicLinkRequest(ctx) {
				href, ok = publicHref(ctx, info)
			} else {
				href, ok = spaceHref(davBaseURI(ctx), info)
			}
		}
	default:
		ok = false
	}
	if !ok {
		return "", false
	}
	if isPublicLinkRequest(ctx) {
		// public-files is not behind the signed_url authentication, and the
		// href already carries the token that scopes the request
		return href, true
	}
	return s.signRedirectHref(ctx, r, href), true
}

// publicHref returns the href of info, a resource within a public link, in the
// public-files endpoint serving the current request. The public storage
// provider reports the path of the resource under /public/<token> but keeps
// the space id of its owner, so spaceHref does not apply.
func publicHref(ctx context.Context, info *provider.ResourceInfo) (string, bool) {
	token, _ := ctx.Value(ctxPublicLink).(string)
	base, _ := ctx.Value(ctxKeyBaseURI).(string)
	prefix := "/public/" + token
	if token == "" || base == "" || !isWithin(path.Clean(info.Path), prefix) {
		return "", false
	}
	href := encodePath(path.Join(base, token, strings.TrimPrefix(path.Clean(info.Path), prefix)))
	if info.Type == provider.ResourceType_RESOURCE_TYPE_CONTAINER {
		href += "/"
	}
	return href, true
}

func davBaseURI(ctx context.Context) string {
	davBase, _ := ctx.Value(ctxKeyDavBaseURI).(string)
	return davBase
}

// signRedirectHref appends signed-url query parameters to href, when the
// service is configured with a signing key secret. A direct GET or HEAD on a
// link may itself be authenticated through a short-lived signed URL rather
// than a bearer token or cookie (see the signed_url authentication
// strategy); that credential is bound to the link's own URL and is not
// carried over to a plain Location header, so the request a client's
// browser issues natively when it follows the redirect (as opposed to the
// request that triggered it) would otherwise be unauthenticated. Signing the
// target the same way lets that request authenticate too.
func (s *svc) signRedirectHref(ctx context.Context, r *http.Request, href string) string {
	if s.c.SigningKeySecret == "" {
		return href
	}
	u, ok := appctx.ContextGetUser(ctx)
	if !ok {
		return href
	}
	hrefURL, err := url.Parse(href)
	if err != nil {
		return href
	}

	date := time.Now().UTC().Format(time.RFC3339)
	query := "OC-Credential=" + url.QueryEscape(u.Username) +
		"&OC-Date=" + url.QueryEscape(date) +
		"&OC-Expires=" + linkRedirectExpirySeconds +
		"&OC-Verb=" + url.QueryEscape(r.Method)

	// The verifier signs the path with uppercase percent-encoding hex, while
	// encodePath emits lowercase (%c3%a9): sign and emit the canonical form.
	hrefURL.RawPath = signing.UpperPercentHex(hrefURL.EscapedPath())
	signingKey := signing.DeriveSigningKey(u, s.c.SigningKeySecret, date)
	toSign := "https://" + r.Host + hrefURL.EscapedPath() + "?" + query
	sig := signing.Sign(toSign, signingKey)

	hrefURL.RawQuery = query + "&OC-Signature=" + sig
	return hrefURL.String()
}

// statLinkTarget stats the absolute target of a symlink on behalf of the
// current user, and returns its href in the spaces endpoint if it exists.
func (s *svc) statLinkTarget(ctx context.Context, target string) (string, bool) {
	davBase := davBaseURI(ctx)
	if davBase == "" {
		// e.g. the legacy /webdav endpoint, which does not expose spaces
		return "", false
	}
	info, ok := s.statTarget(ctx, target)
	if !ok {
		return "", false
	}
	return spaceHref(davBase, info)
}

// statTarget stats target on behalf of the current user.
func (s *svc) statTarget(ctx context.Context, target string) (*provider.ResourceInfo, bool) {
	log := appctx.GetLogger(ctx)
	client, err := service.Gateway(ctx)
	if err != nil {
		log.Error().Err(err).Msg("ocdav: error getting gateway client to stat link target")
		return nil, false
	}
	res, err := client.Stat(ctx, &provider.StatRequest{Ref: &provider.Reference{Path: target}})
	if err != nil || res.Status.Code != rpc.Code_CODE_OK {
		// no storage for this path, not found or not accessible: the link stays opaque
		log.Debug().Err(err).Str("target", target).Interface("status", res.GetStatus()).Msg("ocdav: link target not resolved")
		return nil, false
	}
	return res.Info, true
}

// readShellLink returns the parsed content of a .lnk file, or nil if it can
// not be read or parsed. Results are cached by resource id and etag.
func (s *svc) readShellLink(ctx context.Context, md *provider.ResourceInfo) *shellLink {
	log := appctx.GetLogger(ctx)
	key := md.Path + ":" + md.Etag
	if md.Id != nil {
		key = spaces.EncodeToStringifiedResourceID(md.Id) + ":" + md.Etag
	}
	if v, err := s.lnkCache.Get(key); err == nil {
		sl, _ := v.(*shellLink)
		return sl
	}

	client, err := service.Gateway(ctx)
	if err != nil {
		log.Error().Err(err).Msg("ocdav: error getting gateway client to read shortcut")
		return nil
	}
	r, err := downloader.NewDownloader(client, s.client).Download(ctx, md.Path, "")
	if err != nil {
		log.Debug().Err(err).Str("path", md.Path).Msg("ocdav: could not read shortcut")
		return nil
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, s.c.MaxShortcutSize))
	if err != nil {
		log.Debug().Err(err).Str("path", md.Path).Msg("ocdav: could not read shortcut")
		return nil
	}

	sl, err := parseShellLink(data)
	if err != nil {
		sl = nil
	}
	// negative results are cached as well, as the etag changes with the content
	_ = s.lnkCache.Set(key, sl)
	return sl
}
