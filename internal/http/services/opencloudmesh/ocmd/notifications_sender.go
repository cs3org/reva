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
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/httpsig"
	"github.com/cs3org/reva/v3/pkg/ocm/providerdomain"
)

const notificationsCapability = "notifications"

var errNotificationNotImplemented = errors.New("peer does not implement this notification")

// OutgoingNotification is the body of a notification to another OCM server.
type OutgoingNotification struct {
	Type         string                   `json:"notificationType"`
	SenderDomain string                   `json:"senderDomain"`
	ResourceType string                   `json:"resourceType,omitempty"`
	ShareType    string                   `json:"shareType,omitempty"`
	Notification OutgoingNotificationBody `json:"notification"`
	// StillCurrent, if set, is asked right before the POST: the share or
	// contact can change again while the peer is discovered. If false, nothing is sent.
	StillCurrent func(context.Context) bool `json:"-"`
}

// OutgoingNotificationBody is the nested notification object.
type OutgoingNotificationBody struct {
	File *NotificationFile `json:"file,omitempty"`
	User *NotificationUser `json:"user,omitempty"`
}

// ShareStateNotification is a notice about one share with a user.
type ShareStateNotification struct {
	Type         string
	SenderDomain string
	ResourceType string
	// ProviderID is always the ID the provider assigned to the share: our own
	// ID when we are the provider, the received remote ID otherwise.
	ProviderID  string
	Permissions []string
}

// Build checks the values that come from the share and returns the notification.
func (s ShareStateNotification) Build() (*OutgoingNotification, error) {
	if s.ResourceType == "" || s.ProviderID == "" {
		return nil, errors.New("share notification without resource type or provider ID")
	}
	sender, err := providerdomain.CanonicalOCMHost(s.SenderDomain)
	if err != nil {
		return nil, fmt.Errorf("invalid senderDomain: %w", err)
	}
	return &OutgoingNotification{
		Type:         s.Type,
		SenderDomain: sender,
		ResourceType: s.ResourceType,
		ShareType:    "user",
		Notification: OutgoingNotificationBody{
			File: &NotificationFile{ProviderID: s.ProviderID, Permissions: s.Permissions},
		},
	}, nil
}

// BuildContactRemoved returns the notification that the local user removed the
// contact with remote.
func BuildContactRemoved(localID string, remote *userpb.UserId, localHost string) (*OutgoingNotification, error) {
	sender, err := providerdomain.CanonicalOCMHost(localHost)
	if err != nil {
		return nil, fmt.Errorf("invalid senderDomain: %w", err)
	}
	peer, err := providerdomain.CanonicalOCMHost(remote.GetIdp())
	if err != nil {
		return nil, fmt.Errorf("invalid provider of the contact: %w", err)
	}
	return &OutgoingNotification{
		Type:         NotificationContactRemoved,
		SenderDomain: sender,
		ShareType:    "user",
		Notification: OutgoingNotificationBody{
			User: &NotificationUser{
				// The peer stored the ID as we sent it in the invite, so it stays complete
				// even if it ends in our own host.
				UserID:       localID + "@" + sender,
				TargetUserID: FormatOCMUser(&userpb.UserId{OpaqueId: remote.OpaqueId, Idp: peer}),
			},
		},
	}, nil
}

// NewNotification sends n, signed with key, to the OCM server at domain. A
// failed notification is not sent again. A peer that does not support
// notifications, or not this one, is not an error.
// https://cs3org.github.io/OCM-API/docs.html?branch=develop&repo=OCM-API&user=cs3org#/paths/~1notifications/post
func (c *OCMClient) NewNotification(ctx context.Context, domain string, n *OutgoingNotification, key *httpsig.Key) error {
	log := appctx.GetLogger(ctx).With().Str("type", n.Type).Str("domain", domain).Logger()
	body, err := json.Marshal(n)
	if err != nil {
		return err
	}
	endpoint, err := c.notificationsEndpoint(ctx, domain)
	if err == nil && endpoint == "" {
		log.Info().Msg("remote OCM server does not support notifications")
		return nil
	}
	if err == nil && n.StillCurrent != nil && !n.StillCurrent(ctx) {
		log.Info().Msg("OCM notification skipped, the change was undone")
		return nil
	}
	var response []byte
	if err == nil {
		response, err = c.postNotification(ctx, endpoint, body, key)
	}
	if errors.Is(err, errNotificationNotImplemented) {
		log.Info().Str("endpoint", endpoint).Str("response", truncateForLog(response)).Msg(err.Error())
		return nil
	}
	if err != nil {
		log.Warn().Err(err).Str("endpoint", endpoint).Str("payload", string(body)).
			Str("response", truncateForLog(response)).Msg("error sending OCM notification")
		return err
	}
	log.Info().Str("endpoint", endpoint).Msg("OCM notification delivered")
	return nil
}

// notificationsEndpoint discovers domain. It returns an empty string if the
// server does not support notifications.
func (c *OCMClient) notificationsEndpoint(ctx context.Context, domain string) (string, error) {
	host, err := providerdomain.CanonicalOCMHost(domain)
	if err != nil {
		return "", err
	}
	base, ok := notificationDiscoveryBase(host)
	if !ok {
		return "", fmt.Errorf("OCM server %q cannot be reached over HTTP", host)
	}
	disco, err := c.Discover(ctx, base)
	if err != nil {
		return "", err
	}
	if !disco.Enabled || !slices.Contains(disco.Capabilities, notificationsCapability) {
		return "", nil
	}
	route, err := absoluteDiscoveryBase(disco.Endpoint)
	if err != nil {
		return "", fmt.Errorf("invalid endPoint %q in OCM discovery of %s: %w", disco.Endpoint, host, err)
	}
	return url.JoinPath(route.String(), notificationsPath)
}

func (c *OCMClient) postNotification(ctx context.Context, endpoint string, body []byte, key *httpsig.Key) ([]byte, error) {
	if key == nil {
		return nil, errors.New("no signing key")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := key.Sign(req, body); err != nil {
		return nil, fmt.Errorf("error signing request: %w", err)
	}
	// The signature covers this URL only, so redirects are not followed.
	noRedirect := *c.client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := noRedirect.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		return nil, nil
	}
	// The body is only for the log, so a failed read does not matter.
	response, _ := io.ReadAll(io.LimitReader(resp.Body, maxLoggedResponse+1))
	if resp.StatusCode == http.StatusNotImplemented {
		return response, errNotificationNotImplemented
	}
	return response, fmt.Errorf("remote OCM server responded %s", resp.Status)
}
