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

package ocmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/client"
	"github.com/cs3org/reva/v3/pkg/ocm/httpsig"
	"github.com/cs3org/reva/v3/pkg/ocm/providerdomain"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
)

// OutgoingNotification omits payload values from generic formatting and JSON.
type OutgoingNotification struct {
	Type         string
	SenderDomain string
	ResourceType string
	ShareType    string
	Message      string
	File         *NotificationFile
	User         *NotificationUser

	// StillCurrent can skip a superseded share snapshot before delivery.
	StillCurrent func(context.Context) bool

	StateNotice *share.StateNotice
}

func (n OutgoingNotification) String() string {
	return "outgoing notification{type=" + n.Type + "}"
}

func (n OutgoingNotification) GoString() string { return n.String() }

type wireNotificationBody struct {
	Message string                `json:"message,omitempty"`
	File    *wireNotificationFile `json:"file,omitempty"`
	User    *NotificationUser     `json:"user,omitempty"`
}

type wireNotificationFile struct {
	ProviderID  string    `json:"providerId,omitempty"`
	Permissions *[]string `json:"permissions,omitempty"`
	ShareWith   string    `json:"shareWith,omitempty"`
}

type wireNotification struct {
	NotificationType string               `json:"notificationType"`
	SenderDomain     string               `json:"senderDomain"`
	ResourceType     string               `json:"resourceType,omitempty"`
	ShareType        string               `json:"shareType,omitempty"`
	Notification     wireNotificationBody `json:"notification"`
}

// MarshalJSON keeps payload values out of structured logs.
func (n OutgoingNotification) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]string{"notificationType": n.Type})
}

func (n *OutgoingNotification) wireBody() ([]byte, error) {
	w := wireNotification{
		NotificationType: n.Type,
		SenderDomain:     n.SenderDomain,
		ResourceType:     n.ResourceType,
		ShareType:        n.ShareType,
		Notification: wireNotificationBody{
			Message: n.Message,
			User:    n.User,
		},
	}
	if f := n.File; f != nil {
		wireFile := &wireNotificationFile{ProviderID: f.ProviderID, ShareWith: f.ShareWith}
		if f.Permissions != nil {
			wireFile.Permissions = &f.Permissions
		}
		w.Notification.File = wireFile
	}
	return json.Marshal(w)
}

// ShareStateNotification is the payload of the share-state notices.
type ShareStateNotification struct {
	Type         string
	SenderDomain string
	ResourceType string
	ShareType    string
	// ProviderID is always the ID the provider assigned to the share: our own
	// ID when we are the provider, the received remote ID otherwise.
	ProviderID  string
	Permissions []string

	StateNotice *share.StateNotice `json:"-"`
}

// Build validates the share-state payload and returns the notification.
func (s ShareStateNotification) Build() (*OutgoingNotification, error) {
	switch s.Type {
	case NotificationShareAccepted, NotificationShareDeclined, NotificationShareUnshared:
		if s.Permissions != nil {
			return nil, errors.New("permissions are only sent with SHARE_CHANGE_PERMISSION")
		}
	case NotificationShareChangePermission:
		for _, permission := range s.Permissions {
			if !isNotificationPermission(permission) {
				return nil, errors.New("invalid share-state permission")
			}
		}
	default:
		return nil, errors.New("not a share-state notification type")
	}
	if s.ResourceType == "" || s.ProviderID == "" {
		return nil, errors.New("incomplete share-state notification")
	}
	if isReservedGrantResourceType(s.ResourceType) {
		return nil, errors.New("invalid share-state resource type")
	}
	sender, err := providerdomain.CanonicalOCMHost(s.SenderDomain)
	if err != nil {
		return nil, errors.New("senderDomain is not an OCM host")
	}
	return &OutgoingNotification{
		Type:         s.Type,
		SenderDomain: sender,
		ResourceType: s.ResourceType,
		ShareType:    s.ShareType,
		File:         &NotificationFile{ProviderID: s.ProviderID, Permissions: s.Permissions},
		StateNotice:  s.StateNotice,
	}, nil
}

// BuildContactRemoved creates the canonical contact-only notification.
func BuildContactRemoved(local, remote *userpb.UserId, localHost string) (*OutgoingNotification, error) {
	localID, remoteID := local.GetOpaqueId(), remote.GetOpaqueId()
	if localID == "" || remoteID == "" || !utf8.ValidString(localID) || !utf8.ValidString(remoteID) {
		return nil, errors.New("invalid contact identity")
	}
	sender, err := providerdomain.CanonicalOCMHost(localHost)
	if err != nil {
		return nil, errors.New("invalid local provider")
	}
	target, err := providerdomain.CanonicalOCMHost(remote.GetIdp())
	if err != nil {
		return nil, errors.New("invalid remote provider")
	}
	return &OutgoingNotification{
		Type:         NotificationContactRemoved,
		SenderDomain: sender,
		ShareType:    "user",
		User:         &NotificationUser{UserID: localID + "@" + sender, TargetUserID: remoteID + "@" + target},
	}, nil
}

type ocmNotificationTransport struct {
	c           *OCMClient
	key         *httpsig.Key
	stateNotice *share.StateNotice
	current     func(context.Context) bool
}

var (
	errInvalidPeer     = errors.New("peer is not an OCM host")
	errUnsupportedPeer = errors.New("peer host cannot be reached over HTTP as written")
	errNoSigningKey    = errors.New("no notification signing key is configured")
	errSigningFailed   = errors.New("notification signing failed")
	errSuperseded      = errors.New("state notice superseded")
)

// Discovery uses the peer identity; the advertised endpoint only routes delivery.
func (t ocmNotificationTransport) DiscoverNotificationPeer(ctx context.Context, domain string) (*notificationPeer, error) {
	host, err := providerdomain.CanonicalOCMHost(domain)
	if err != nil {
		return nil, errInvalidPeer
	}
	base, ok := notificationDiscoveryBase(host)
	if !ok {
		return nil, errUnsupportedPeer
	}
	disco, err := t.c.Discover(ctx, base)
	if err != nil {
		return nil, err
	}
	peer := &notificationPeer{}
	if !disco.Enabled {
		return peer, nil
	}
	peer.Capabilities = disco.Capabilities
	route, err := absoluteDiscoveryBase(disco.Endpoint)
	if err != nil {
		return nil, errors.New("peer discovery has no usable endpoint")
	}
	endpoint, err := url.JoinPath(route.String(), notificationsPath)
	if err != nil {
		return nil, errors.New("peer discovery has no usable endpoint")
	}
	peer.Endpoint = endpoint
	return peer, nil
}

const maxRetryAfterDigits = 9

// parseRetryAfter reads a delay-seconds or HTTP-date Retry-After. A past date
// or any other value is ignored.
func parseRetryAfter(v string) time.Duration {
	if date, err := http.ParseTime(v); err == nil {
		return max(time.Until(date).Round(time.Second), 0)
	}
	v = strings.TrimLeft(v, "0")
	if v == "" || len(v) > maxRetryAfterDigits {
		return 0
	}
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return 0
		}
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0
	}
	return time.Duration(n) * time.Second
}

func (t ocmNotificationTransport) PostNotification(ctx context.Context, peer *notificationPeer, body []byte) (notificationResponse, error) {
	if peer == nil || peer.Endpoint == "" {
		return notificationResponse{}, errInvalidPeer
	}
	if t.key == nil {
		return notificationResponse{}, errNoSigningKey
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, peer.Endpoint, bytes.NewReader(body))
	if err != nil {
		return notificationResponse{}, errHTTPRequestFailed
	}
	if err := client.CheckRequestScheme(req, t.c.allowLoopback); err != nil {
		return notificationResponse{}, safeHTTPError(ctx, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.ContentLength = int64(len(body))
	// Prevent net/http from rewinding the POST body on a reused connection.
	req.GetBody = nil
	// The share can change while discovery runs. Check it again before signing.
	if t.current != nil {
		if err := ctx.Err(); err != nil {
			return notificationResponse{}, err
		}
		current := t.current(ctx)
		if err := ctx.Err(); err != nil {
			return notificationResponse{}, err
		}
		if !current {
			return notificationResponse{}, errSuperseded
		}
	}
	if err := t.key.Sign(req, body); err != nil {
		return notificationResponse{}, errSigningFailed
	}
	// A 307/308 could disclose the payload to another destination.
	noRedirect := *t.c.client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	// The issuer can retire the proof while peer discovery is in progress.
	if t.stateNotice != nil && !t.stateNotice.StillCurrent() {
		return notificationResponse{}, errSuperseded
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		return notificationResponse{}, safeHTTPError(ctx, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, DefaultResponseLimit))
	return notificationResponse{Status: resp.StatusCode, RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}, nil
}

// NewNotification sends a notification to the OCM server at domain if it
// advertises the notifications capability. It is attempted at most once.
// https://cs3org.github.io/OCM-API/docs.html?branch=develop&repo=OCM-API&user=cs3org#/paths/~1notifications/post
func (c *OCMClient) NewNotification(ctx context.Context, domain string, n *OutgoingNotification, key *httpsig.Key) SendResult {
	log := appctx.GetLogger(ctx)
	if n == nil {
		return SendResult{Outcome: SendPostFailed, Failure: FailureError}
	}
	body, err := n.wireBody()
	if err != nil {
		return SendResult{Outcome: SendPostFailed, Failure: FailureError}
	}
	res := sendNotification(ctx, ocmNotificationTransport{c: c, key: key, stateNotice: n.StateNotice, current: n.StillCurrent}, domain, body)
	event := log.Info()
	if res.Outcome != SendDelivered {
		event = log.Warn()
	}
	event = event.Str("type", n.Type).Str("domain", domain).Str("outcome", string(res.Outcome))
	if res.Status != 0 {
		event = event.Int("status", res.Status)
	}
	if res.Class != 0 {
		event = event.Int("class", int(res.Class))
	}
	if res.RetryAfter > 0 {
		event = event.Dur("retry_after", res.RetryAfter)
	}
	if res.Failure != "" {
		event = event.Str("failure", string(res.Failure))
	}
	event.Msg("OCM notification delivery outcome")
	return res
}
