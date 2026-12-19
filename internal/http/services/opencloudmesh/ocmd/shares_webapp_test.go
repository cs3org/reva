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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	ocmincoming "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/wellknown"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/rs/zerolog"
)

func webappReceiveHandler(t *testing.T, targets []string) *sharesHandler {
	t.Helper()
	h := initSharesHandler(t, &config{OCMClientTimeout: 1, AllowLoopbackFederation: true})
	copied := append([]string{}, targets...)
	h.webappReceiveTargets = &copied
	return h
}

func webappReceiveHandlerWithMFAPolicy(t *testing.T, targets []string, policy *string) *sharesHandler {
	t.Helper()
	h := webappReceiveHandler(t, targets)
	h.mfaPolicy = policy
	return h
}

func postShareLogged(t *testing.T, h *sharesHandler, body map[string]any, logs *bytes.Buffer) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/ocm/shares", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.15:12345"
	if logs != nil {
		logger := zerolog.New(logs)
		req = req.WithContext(appctx.WithLogger(req.Context(), &logger))
	}
	rr := httptest.NewRecorder()
	h.CreateShare(rr, req)
	return rr
}

func postShare(t *testing.T, h *sharesHandler, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	return postShareLogged(t, h, body, nil)
}

func shareBody(sender, resourceType string, protocol map[string]any) map[string]any {
	return map[string]any{
		"shareWith":    "marie@local.example.org",
		"name":         "test.txt",
		"providerId":   "provider-id",
		"owner":        "einstein@" + sender,
		"sender":       "einstein@" + sender,
		"shareType":    "user",
		"resourceType": resourceType,
		"protocol":     protocol,
	}
}

func webappOffer(uri string, requirements, targets []string) map[string]any {
	return map[string]any{"webapp": map[string]any{
		"uri":          uri,
		"sharedSecret": "secret",
		"permissions":  []string{"read"},
		"requirements": requirements,
		"targets":      targets,
	}}
}

func capableDiscovery(r *http.Request) wellknown.OcmDiscoveryData {
	return wellknown.OcmDiscoveryData{
		Enabled:       true,
		Endpoint:      "http://" + r.Host + "/ocm/",
		Capabilities:  []string{"exchange-token"},
		TokenEndPoint: "token",
		ResourceTypes: []wellknown.ResourceTypes{{
			Name: "file",
			Protocols: map[string]any{
				"webapp": map[string]any{},
				"webdav": "/remote.php/dav/ocm",
			},
		}},
	}
}

func countingDiscovery(t *testing.T, payload func(*http.Request) wellknown.OcmDiscoveryData) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload(r))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestCreateShareWebappIngest(t *testing.T) {
	srv, hits := countingDiscovery(t, capableDiscovery)
	sender := srv.Listener.Addr().String()
	okCreate := &ocmincoming.CreateOCMIncomingShareResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
	}

	t.Run("mfa off admits must-use-mfa offer", func(t *testing.T) {
		before := hits.Load()
		gw := &sharesMockGW{createResp: okCreate}
		stampGateway(gw)
		off := wellknown.MFAPolicyOff
		rr := postShare(t, webappReceiveHandlerWithMFAPolicy(t, []string{"blank"}, &off), shareBody(
			sender,
			"file",
			webappOffer(
				"https://app.example/hub",
				[]string{"must-exchange-token", "must-use-mfa"},
				[]string{"blank"},
			),
		))
		if rr.Code != http.StatusCreated {
			t.Fatalf("status %d body %s", rr.Code, rr.Body.String())
		}
		if gw.createCalls != 1 || gw.created == nil {
			t.Fatalf("create calls %d", gw.createCalls)
		}
		if hits.Load()-before != 1 {
			t.Fatalf("discovery hits %d", hits.Load()-before)
		}
	})

	t.Run("absolute https is stored unchanged", func(t *testing.T) {
		before := hits.Load()
		gw := &sharesMockGW{createResp: okCreate}
		stampGateway(gw)
		const uri = "https://app.example/hub?x=1#y"
		rr := postShare(t, webappReceiveHandler(t, []string{"blank"}), shareBody(sender, "file", webappOffer(
			uri,
			[]string{"must-exchange-token"},
			[]string{"blank"},
		)))
		if rr.Code != http.StatusCreated {
			t.Fatalf("status %d body %s", rr.Code, rr.Body.String())
		}
		if gw.createCalls != 1 || gw.created == nil {
			t.Fatalf("create calls %d", gw.createCalls)
		}
		opts := gw.created.Protocols[0].GetWebappOptions()
		if opts == nil || opts.Uri != uri {
			t.Fatalf("stored uri %#v", opts)
		}
		if hits.Load()-before != 1 {
			t.Fatalf("discovery hits %d", hits.Load()-before)
		}
	})

	t.Run("absolute http is stored unchanged", func(t *testing.T) {
		gw := &sharesMockGW{createResp: okCreate}
		stampGateway(gw)
		const uri = "http://app.example/hub"
		rr := postShare(t, webappReceiveHandler(t, []string{"blank"}), shareBody(sender, "file", webappOffer(
			uri,
			[]string{"must-exchange-token"},
			[]string{"blank"},
		)))
		if rr.Code != http.StatusCreated {
			t.Fatalf("status %d body %s", rr.Code, rr.Body.String())
		}
		opts := gw.created.Protocols[0].GetWebappOptions()
		if opts == nil || opts.Uri != uri {
			t.Fatalf("stored uri %#v", opts)
		}
	})

	t.Run("padded app names are preserved", func(t *testing.T) {
		for _, appName := range []string{" Jupyter "} {
			gw := &sharesMockGW{createResp: okCreate}
			stampGateway(gw)
			offer := webappOffer("https://app.example/hub", []string{"must-exchange-token"}, []string{"blank"})
			offer["webapp"].(map[string]any)["apps"] = []map[string]any{{"name": appName, "mediaTypes": []string{"text/plain"}}}
			rr := postShare(t, webappReceiveHandler(t, []string{"blank"}), shareBody(sender, "file", offer))
			if rr.Code != http.StatusCreated {
				t.Fatalf("appName %q status %d body %s", appName, rr.Code, rr.Body.String())
			}
			opts := gw.created.Protocols[0].GetWebappOptions()
			if opts == nil || len(opts.Apps) != 1 || opts.Apps[0].Name != appName {
				t.Fatalf("apps stored %#v want %q", opts, appName)
			}
		}
	})

	cases := []struct {
		name         string
		protocol     map[string]any
		want         string
		exact        string
		wantStatus   int
		discoverZero bool
	}{
		{
			name:         "empty targets",
			protocol:     webappOffer("https://app.example/hub", []string{"must-exchange-token"}, []string{}),
			want:         errInvalidShareRequest.Error(),
			wantStatus:   http.StatusBadRequest,
			discoverZero: true,
		},
		{
			name:         "no intersection",
			protocol:     webappOffer("https://app.example/hub", []string{"must-exchange-token"}, []string{"iframe"}),
			want:         errInvalidShareRequest.Error(),
			wantStatus:   http.StatusBadRequest,
			discoverZero: true,
		},
		{
			name:         "mixed offer keeps blank intersection",
			protocol:     webappOffer("https://app.example/hub", []string{"must-exchange-token"}, []string{"iframe", "blank"}),
			want:         "",
			wantStatus:   http.StatusCreated,
			discoverZero: false,
		},
		{
			name:         "missing uri",
			protocol:     webappOffer(" ", []string{"must-exchange-token"}, []string{"blank"}),
			want:         errInvalidShareRequest.Error(),
			wantStatus:   http.StatusBadRequest,
			discoverZero: true,
		},
		{
			name: "missing secret",
			protocol: map[string]any{"webapp": map[string]any{
				"uri": "https://app.example/hub", "sharedSecret": "",
				"permissions": []string{"read"}, "requirements": []string{"must-exchange-token"},
				"targets": []string{"blank"},
			}},
			want:         errInvalidShareRequest.Error(),
			wantStatus:   http.StatusBadRequest,
			discoverZero: true,
		},
		{
			name:         "malformed requirement",
			protocol:     webappOffer("https://app.example/hub", []string{" must-exchange-token"}, []string{"blank"}),
			want:         errInvalidShareRequest.Error(),
			wantStatus:   http.StatusBadRequest,
			discoverZero: true,
		},
		{
			name:         "blank requirement",
			protocol:     webappOffer("https://app.example/hub", []string{" "}, []string{"blank"}),
			want:         errInvalidShareRequest.Error(),
			wantStatus:   http.StatusBadRequest,
			discoverZero: true,
		},
		{
			name:         "absent must-exchange-token",
			protocol:     webappOffer("https://app.example/hub", []string{"must-use-mfa"}, []string{"blank"}),
			want:         errInvalidShareRequest.Error(),
			wantStatus:   http.StatusBadRequest,
			discoverZero: true,
		},
		{
			name:         "malformed uri",
			protocol:     webappOffer("http://http://evil.example/hub", []string{"must-exchange-token"}, []string{"blank"}),
			want:         errInvalidShareRequest.Error(),
			wantStatus:   http.StatusBadRequest,
			discoverZero: true,
		},
		{
			name:         "network path uri",
			protocol:     webappOffer("//evil.example/hub", []string{"must-exchange-token"}, []string{"blank"}),
			want:         errInvalidShareRequest.Error(),
			wantStatus:   http.StatusBadRequest,
			discoverZero: true,
		},
		{
			name:         "userinfo uri",
			protocol:     webappOffer("https://user:pass@app.example/hub", []string{"must-exchange-token"}, []string{"blank"}),
			want:         errInvalidShareRequest.Error(),
			wantStatus:   http.StatusBadRequest,
			discoverZero: true,
		},
		{
			name:         "relative uri is not resolved",
			protocol:     webappOffer("/hub", []string{"must-exchange-token"}, []string{"blank"}),
			want:         errInvalidShareRequest.Error(),
			wantStatus:   http.StatusBadRequest,
			discoverZero: false,
		},
		{
			name:         "unknown mandatory requirement",
			protocol:     webappOffer("https://app.example/hub", []string{"must-exchange-token", "must-sign"}, []string{"blank"}),
			want:         errInvalidShareRequest.Error(),
			wantStatus:   http.StatusBadRequest,
			discoverZero: true,
		},
		{
			name:         "must-use-mfa",
			protocol:     webappOffer("https://app.example/hub", []string{"must-exchange-token", "must-use-mfa"}, []string{"blank"}),
			exact:        ErrWebappMFAUnproven.Error(),
			wantStatus:   http.StatusBadRequest,
			discoverZero: true,
		},
		{
			name: "mixed webdav and bad webapp",
			protocol: map[string]any{
				"webdav": map[string]any{
					"sharedSecret": "secret", "permissions": []string{"read"},
					"uri": "https://dav.example/file",
				},
				"webapp": map[string]any{
					"uri": "https://app.example/hub", "sharedSecret": "secret",
					"permissions": []string{"read"}, "requirements": []string{"must-exchange-token"},
					"targets": []string{"iframe"},
				},
			},
			want:         errInvalidShareRequest.Error(),
			wantStatus:   http.StatusBadRequest,
			discoverZero: true,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			before := hits.Load()
			gw := &sharesMockGW{createResp: okCreate}
			stampGateway(gw)
			rr := postShare(t, webappReceiveHandler(t, []string{"blank"}), shareBody(sender, "file", tt.protocol))
			if rr.Code != tt.wantStatus {
				t.Fatalf("status %d body %s", rr.Code, rr.Body.String())
			}
			if tt.wantStatus == http.StatusCreated {
				if gw.createCalls != 1 {
					t.Fatalf("create calls %d", gw.createCalls)
				}
				return
			}
			if gw.createCalls != 0 {
				t.Fatalf("create calls %d body %s", gw.createCalls, rr.Body.String())
			}
			if !strings.Contains(rr.Body.String(), "INVALID_PARAMETER") {
				t.Fatalf("class missing from %s", rr.Body.String())
			}
			want := tt.want
			if tt.exact != "" {
				want = tt.exact
			}
			if !strings.Contains(rr.Body.String(), want) {
				t.Fatalf("body %s", rr.Body.String())
			}
			if tt.exact != "" && !strings.Contains(rr.Body.String(), ErrWebappMFAUnproven.Error()) {
				t.Fatalf("mfa sentence %s", rr.Body.String())
			}
			if tt.discoverZero && hits.Load() != before {
				t.Fatalf("discovery hits %d", hits.Load()-before)
			}
		})
	}

	t.Run("nil webapp does not discover or save", func(t *testing.T) {
		before := hits.Load()
		gw := &sharesMockGW{createResp: okCreate}
		stampGateway(gw)
		rr := postShare(t, webappReceiveHandler(t, []string{"blank"}), shareBody(sender, "file", map[string]any{
			"webapp": nil,
		}))
		if rr.Code == http.StatusCreated || gw.createCalls != 0 {
			t.Fatalf("status %d calls %d body %s", rr.Code, gw.createCalls, rr.Body.String())
		}
		if hits.Load() != before {
			t.Fatalf("discovery hits %d", hits.Load()-before)
		}
	})

	t.Run("duplicate webapp does not discover or save", func(t *testing.T) {
		before := hits.Load()
		h := webappReceiveHandler(t, []string{"blank"})
		first := &Webapp{
			URI: "https://app.example/hub", SharedSecret: "secret",
			Permissions: []string{"read"}, Requirements: []string{"must-exchange-token"},
			Targets: []string{"blank"},
		}
		second := &Webapp{
			URI: "https://app.example/other", SharedSecret: "secret",
			Permissions: []string{"read"}, Requirements: []string{"must-exchange-token"},
			Targets: []string{"blank"},
		}
		protos, legacy, err := h.getAndResolveProtocols(Protocols{first, second}, "file", &wellknown.OcmDiscoveryData{})
		if err == nil || !strings.Contains(err.Error(), "ambiguous") {
			t.Fatalf("err %v", err)
		}
		if protos != nil || legacy {
			t.Fatalf("protocols %#v legacy %v", protos, legacy)
		}
		if hits.Load() != before {
			t.Fatalf("discovery hits %d", hits.Load()-before)
		}
	})

	t.Run("typed nil webapp does not discover", func(t *testing.T) {
		before := hits.Load()
		h := webappReceiveHandler(t, []string{"blank"})
		_, _, err := h.getAndResolveProtocols(Protocols{(*Webapp)(nil)}, "file", &wellknown.OcmDiscoveryData{})
		if err == nil || !strings.Contains(err.Error(), "nil webapp") {
			t.Fatalf("err %v", err)
		}
		if hits.Load() != before {
			t.Fatalf("discovery hits %d", hits.Load()-before)
		}
	})

	t.Run("webdav only still persists", func(t *testing.T) {
		gw := &sharesMockGW{createResp: okCreate}
		stampGateway(gw)
		rr := postShare(t, webappReceiveHandler(t, nil), shareBody(sender, "file", map[string]any{
			"webdav": map[string]any{
				"sharedSecret": "secret",
				"permissions":  []string{"read"},
				"uri":          "https://dav.example/file.txt",
			},
		}))
		if rr.Code != http.StatusCreated {
			t.Fatalf("status %d body %s", rr.Code, rr.Body.String())
		}
		if gw.createCalls != 1 {
			t.Fatalf("create calls %d", gw.createCalls)
		}
		if gw.created == nil || gw.created.Protocols[0].GetWebdavOptions() == nil {
			t.Fatal("expected webdav protocol to be stored")
		}
		if gw.created.Protocols[0].GetWebappOptions() != nil {
			t.Fatal("webdav share stored a webapp protocol")
		}
	})
}

func TestCreateShareWebappTokenEndpoint(t *testing.T) {
	okCreate := &ocmincoming.CreateOCMIncomingShareResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
	}
	offer := func() map[string]any {
		return webappOffer("https://app.example/hub", []string{"must-exchange-token"}, []string{"blank"})
	}

	t.Run("relative token endpoint allows store", func(t *testing.T) {
		srv, hits := countingDiscovery(t, func(r *http.Request) wellknown.OcmDiscoveryData {
			disco := capableDiscovery(r)
			disco.TokenEndPoint = "token"
			return disco
		})
		gw := &sharesMockGW{createResp: okCreate}
		stampGateway(gw)
		rr := postShare(t, webappReceiveHandler(t, []string{"blank"}), shareBody(
			srv.Listener.Addr().String(),
			"file",
			offer(),
		))
		if rr.Code != http.StatusCreated || gw.createCalls != 1 {
			t.Fatalf("status %d calls %d body %s", rr.Code, gw.createCalls, rr.Body.String())
		}
		opts := gw.created.Protocols[0].GetWebappOptions()
		if opts == nil || opts.Uri != "https://app.example/hub" {
			t.Fatalf("stored %#v", opts)
		}
		if hits.Load() != 1 {
			t.Fatalf("discovery hits %d", hits.Load())
		}
	})

	t.Run("missing exchange-token capability rejects before store", func(t *testing.T) {
		srv, hits := countingDiscovery(t, func(r *http.Request) wellknown.OcmDiscoveryData {
			disco := capableDiscovery(r)
			disco.Capabilities = nil
			disco.TokenEndPoint = "https://token.example/ocm/token"
			return disco
		})
		gw := &sharesMockGW{createResp: okCreate}
		stampGateway(gw)
		rr := postShare(t, webappReceiveHandler(t, []string{"blank"}), shareBody(
			srv.Listener.Addr().String(),
			"file",
			offer(),
		))
		if rr.Code == http.StatusCreated || gw.createCalls != 0 {
			t.Fatalf("status %d calls %d body %s", rr.Code, gw.createCalls, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), errInvalidShareRequest.Error()) {
			t.Fatalf("body %s", rr.Body.String())
		}
		if hits.Load() != 1 {
			t.Fatalf("discovery hits %d", hits.Load())
		}
	})

	t.Run("userinfo token endpoint rejects before store", func(t *testing.T) {
		srv, _ := countingDiscovery(t, func(r *http.Request) wellknown.OcmDiscoveryData {
			disco := capableDiscovery(r)
			disco.TokenEndPoint = "https://user:pass@token.example/token"
			return disco
		})
		gw := &sharesMockGW{createResp: okCreate}
		stampGateway(gw)
		rr := postShare(t, webappReceiveHandler(t, []string{"blank"}), shareBody(
			srv.Listener.Addr().String(),
			"file",
			offer(),
		))
		if rr.Code == http.StatusCreated || gw.createCalls != 0 {
			t.Fatalf("status %d calls %d body %s", rr.Code, gw.createCalls, rr.Body.String())
		}
		if strings.Contains(rr.Body.String(), "user:pass") {
			t.Fatalf("body leaked userinfo: %s", rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), errInvalidShareRequest.Error()) {
			t.Fatalf("body %s", rr.Body.String())
		}
	})
}

func TestCreateShareParserErrorOmitsPayload(t *testing.T) {
	const body = `{"sharedSecret":"unfinished`
	h := webappReceiveHandler(t, []string{"blank"})
	var logs bytes.Buffer
	req := httptest.NewRequest(http.MethodPost, "/ocm/shares", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.15:12345"
	logger := zerolog.New(&logs)
	req = req.WithContext(appctx.WithLogger(req.Context(), &logger))
	rr := httptest.NewRecorder()
	h.CreateShare(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status %d body %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), errInvalidShareRequest.Error()) {
		t.Fatalf("body %s", rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "INVALID_PARAMETER") {
		t.Fatalf("class missing from %s", rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "unfinished") {
		t.Fatalf("payload in response %s", rr.Body.String())
	}
	if !strings.Contains(logs.String(), `"payload":"[omitted]"`) || strings.Contains(logs.String(), "unfinished") ||
		strings.Contains(logs.String(), `"trailing_bytes"`) {
		t.Fatal("expected only an omission marker for malformed JSON")
	}
	if !strings.Contains(logs.String(), `"error":"unexpected EOF"`) || !strings.Contains(logs.String(), `"status":400`) ||
		!strings.Contains(logs.String(), `"length":`+strconv.FormatInt(req.ContentLength, 10)) {
		t.Fatal("missing parse error, status or body length")
	}
}

func TestCreateShareRejectionLog(t *testing.T) {
	h := webappReceiveHandler(t, []string{"blank"})
	const tail = " trailing-data-π"
	const webapp = `{"webapp":{"uri":"https://share-user:share-password-marker@app.example/hub",
		"sharedSecret":"private-a","permissions":["read"],"requirements":["must-exchange-token"],"targets":["blank"]}}`
	for _, tt := range []struct {
		name, protocol, trailing, cause string
		parsed                          bool
	}{
		{"missing permissions", `{"webdav":{"sharedSecret":"private-a\/b"},"embedded":{"payload":"private-embedded"}}`, tail, "protocol webdav missing permissions", true},
		{"trailing data", `{"webdav":{"sharedSecret":"private-tail"}}`, tail, "protocol webdav missing permissions", true},
		{"escaped equals", `{"webdav":{"sharedSecret":"private-c\u003d","copy":"private-c\u003d"}}`, tail, "protocol webdav missing permissions", true},
		{"URL password", webapp, tail, "protocol webapp has malformed uri", true},
		{"null protocol", `{"webdav":null}`, "", "nil protocol", true},
		{"numeric secret", `{"webdav":{"sharedSecret":123456789987654321}}`, "", "cannot unmarshal number", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := `{"sender":"alice@peer.example","owner":"bob@peer.example","shareWith":"marie@local.example",
				"providerId":"local-id","resourceType":"file","shareType":"user","name":"private-name",
				"extra":"private-field","protocol":` + tt.protocol + `}` + tt.trailing
			var logs bytes.Buffer
			logger := zerolog.New(&logs)
			req := httptest.NewRequest(http.MethodPost, "/ocm/shares", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			h.CreateShare(rr, req.WithContext(appctx.WithLogger(req.Context(), &logger)))
			if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), errInvalidShareRequest.Error()) {
				t.Fatalf("status %d body %s", rr.Code, rr.Body.String())
			}
			logged := logs.String()
			for _, value := range []string{"private-", "123456789987654321", `"payload"`} {
				if strings.Contains(rr.Body.String(), value) {
					t.Fatal("request payload in response")
				}
			}
			if !strings.Contains(logged, `"payload":"{`) || !strings.Contains(logged, "private-field") ||
				!strings.Contains(logged, "private-name") {
				t.Fatal("missing rejection payload")
			}
			if tt.trailing != "" {
				if strings.Contains(logged, "trailing-data") || !strings.Contains(logged, `"trailing_bytes":`+strconv.Itoa(len(tt.trailing))+`,`) {
					t.Fatal("expected only the trailing byte count")
				}
			} else if strings.Contains(logged, `"trailing_bytes"`) {
				t.Fatal("unexpected trailing byte count")
			}
			if tt.protocol == webapp && (!strings.Contains(logged, "https://share-user:xxxxx@app.example/hub") ||
				strings.Contains(logged+rr.Body.String(), "share-password-marker")) {
				t.Fatal("expected a rejected Webapp URL with only the password masked")
			}
			if strings.Contains(logged, "private-a") || strings.Contains(logged, "private-c") ||
				strings.Contains(logged, "private-tail") || strings.Contains(logged, "123456789987654321") ||
				strings.Contains(logged, secretLogPlaceholder) != strings.Contains(tt.protocol, "sharedSecret") {
				t.Fatal("incorrect masking in rejection log")
			}
			if strings.Contains(rr.Body.String(), tt.cause) || !strings.Contains(logged, tt.cause) || !strings.Contains(logged, `"length":`+strconv.Itoa(len(body))) {
				t.Fatal("expected rejection cause and body length in the log only")
			}
			for _, field := range []string{
				`"sender":"alice@peer.example"`, `"owner":"bob@peer.example"`, `"share_with":"marie@local.example"`,
				`"provider_id":"local-id"`, `"resource_type":"file"`,
			} {
				if strings.Contains(logged, field) != tt.parsed {
					t.Errorf("unexpected presence or absence of %s in rejection log", field)
				}
			}
		})
	}
}

func TestCreateShareWebappValidationErrorsAreSafe(t *testing.T) {
	srv, hits := countingDiscovery(t, capableDiscovery)
	sender := srv.Listener.Addr().String()
	okCreate := &ocmincoming.CreateOCMIncomingShareResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
	}
	const (
		paddedRequirement  = " padded-req-ATTACK"
		blankRequirement   = "\t\t"
		unknownRequirement = "req-ATTACK-unknown"
		unknownTarget      = "target-ATTACK-popup"
		unknownPermission  = "perm-ATTACK-admin"
	)
	permissionOffer := webappOffer(
		"https://app.example/hub",
		[]string{"must-exchange-token"},
		[]string{"blank"},
	)
	permissionOffer["webapp"].(map[string]any)["permissions"] = []string{unknownPermission}
	cases := []struct {
		name      string
		protocol  map[string]any
		classText string
		forbidden []string
	}{
		{
			name:      "padded requirement",
			protocol:  webappOffer("https://app.example/hub", []string{paddedRequirement}, []string{"blank"}),
			classText: "malformed requirement",
			forbidden: []string{paddedRequirement, "padded-req-ATTACK"},
		},
		{
			name:      "blank requirement",
			protocol:  webappOffer("https://app.example/hub", []string{blankRequirement}, []string{"blank"}),
			classText: "malformed requirement",
			forbidden: []string{blankRequirement},
		},
		{
			name:      "unknown requirement",
			protocol:  webappOffer("https://app.example/hub", []string{"must-exchange-token", unknownRequirement}, []string{"blank"}),
			classText: "unsupported requirement",
			forbidden: []string{unknownRequirement},
		},
		{
			name:      "unknown target",
			protocol:  webappOffer("https://app.example/hub", []string{"must-exchange-token"}, []string{unknownTarget}),
			classText: "unsupported target",
			forbidden: []string{unknownTarget},
		},
		{
			name:      "unknown permission",
			protocol:  permissionOffer,
			classText: "unsupported permission",
			forbidden: []string{unknownPermission},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := json.Marshal(tt.protocol)
			if err != nil {
				t.Fatal(err)
			}
			var decoded Protocols
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			verr := decoded.Validate()
			if verr == nil || !strings.Contains(verr.Error(), tt.classText) {
				t.Fatalf("validator error %v", verr)
			}
			screenErr := ScreenIncomingWebapps(decoded, []string{"blank"}, false)
			if screenErr == nil || !strings.Contains(screenErr.Error(), tt.classText) {
				t.Fatalf("screen error %v", screenErr)
			}
			for _, forbidden := range tt.forbidden {
				if strings.Contains(verr.Error(), forbidden) || strings.Contains(screenErr.Error(), forbidden) {
					t.Fatalf("validator leaked %q validate %v screen %v", forbidden, verr, screenErr)
				}
			}

			before := hits.Load()
			gw := &sharesMockGW{createResp: okCreate}
			stampGateway(gw)
			var logs bytes.Buffer
			rr := postShareLogged(t, webappReceiveHandler(t, []string{"blank"}), shareBody(sender, "file", tt.protocol), &logs)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status %d body %s", rr.Code, rr.Body.String())
			}
			body := rr.Body.String()
			if !strings.Contains(body, "INVALID_PARAMETER") {
				t.Fatalf("class missing from %s", body)
			}
			if !strings.Contains(body, errInvalidShareRequest.Error()) {
				t.Fatalf("body %s", body)
			}
			logged := logs.String()
			if !strings.Contains(logged, errInvalidShareRequest.Error()) {
				t.Fatalf("log %s", logged)
			}
			for _, forbidden := range tt.forbidden {
				if strings.Contains(body, forbidden) {
					t.Fatalf("leaked %q body %s", forbidden, body)
				}
			}
			if gw.createCalls != 0 {
				t.Fatalf("create calls %d body %s", gw.createCalls, body)
			}
			if hits.Load() != before {
				t.Fatalf("discovery hits %d", hits.Load()-before)
			}
		})
	}
}

func TestCreateShareWebappDiscoveryUsesConfiguredPolicy(t *testing.T) {
	const (
		marker = "synthetic-secret-marker"
		uri    = "https://app.example/hub"
	)
	srv, hits := countingDiscovery(t, capableDiscovery)
	sender := srv.Listener.Addr().String()
	okCreate := &ocmincoming.CreateOCMIncomingShareResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
	}
	cases := []struct {
		name       string
		conf       config
		reqs       []string
		wantStatus int
		wantHits   int32
		wantCalls  int
	}{
		{
			name:       "Default denial",
			conf:       config{OCMClientTimeout: 1},
			reqs:       []string{"must-exchange-token"},
			wantStatus: http.StatusBadRequest,
			wantHits:   0,
			wantCalls:  0,
		},
		{
			name:       "Controlled receipt",
			conf:       config{OCMClientTimeout: 1, AllowLoopbackFederation: true},
			reqs:       []string{"must-exchange-token"},
			wantStatus: http.StatusCreated,
			wantHits:   1,
			wantCalls:  1,
		},
		{
			name:       "Validation before network",
			conf:       config{OCMClientTimeout: 1, AllowLoopbackFederation: true},
			reqs:       []string{"must-use-mfa"},
			wantStatus: http.StatusBadRequest,
			wantHits:   0,
			wantCalls:  0,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			before := hits.Load()
			gw := &sharesMockGW{createResp: okCreate}
			stampGateway(gw)
			h := &sharesHandler{}
			conf := tt.conf
			if err := h.init(&conf); err != nil {
				t.Fatal(err)
			}
			targets := []string{"blank"}
			copied := append([]string{}, targets...)
			h.webappReceiveTargets = &copied

			offer := webappOffer(uri, tt.reqs, []string{"blank"})
			webapp, ok := offer["webapp"].(map[string]any)
			if !ok {
				t.Fatal("offer missing webapp object")
			}
			webapp["sharedSecret"] = marker
			raw, err := json.Marshal(shareBody(sender, "file", offer))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), marker) {
				t.Fatalf("posted body missing marker: %s", raw)
			}
			var logs bytes.Buffer
			rr := postShareLogged(
				t,
				h,
				shareBody(sender, "file", offer),
				&logs,
			)
			body := rr.Body.String()
			logged := logs.String()
			if logs.Len() == 0 {
				t.Fatal("expected captured logs")
			}
			if strings.Contains(body, marker) || strings.Contains(logged, marker) {
				t.Fatalf("secret marker leaked body %s logs %s", body, logged)
			}
			if rr.Code != tt.wantStatus {
				t.Fatalf("status %d body %s", rr.Code, body)
			}
			if got := hits.Load() - before; got != tt.wantHits {
				t.Fatalf("discovery hits %d", got)
			}
			if gw.createCalls != tt.wantCalls {
				t.Fatalf("create calls %d body %s", gw.createCalls, body)
			}
			if tt.wantStatus != http.StatusCreated {
				if !strings.Contains(body, "INVALID_PARAMETER") {
					t.Fatalf("class missing from %s", body)
				}
				if !strings.Contains(body, errInvalidShareRequest.Error()) {
					t.Fatalf("body %s", body)
				}
				if !strings.Contains(logged, errInvalidShareRequest.Error()) {
					t.Fatalf("log %s", logged)
				}
				return
			}
			if gw.created == nil || len(gw.created.Protocols) == 0 {
				t.Fatal("expected stored protocol")
			}
			opts := gw.created.Protocols[0].GetWebappOptions()
			if opts == nil || opts.Uri != uri {
				t.Fatalf("stored uri %#v", opts)
			}
			if len(opts.Requirements) != len(tt.reqs) {
				t.Fatalf("stored requirements %#v", opts.Requirements)
			}
			for i, req := range tt.reqs {
				if opts.Requirements[i] != req {
					t.Fatalf("stored requirements %#v", opts.Requirements)
				}
			}
		})
	}
}
