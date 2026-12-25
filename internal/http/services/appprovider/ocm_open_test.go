package appprovider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	apppb "github.com/cs3org/go-cs3apis/cs3/app/provider/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	typespb "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	ocmshare "github.com/cs3org/reva/v3/pkg/ocm/share"
	"google.golang.org/grpc"
)

type ocmOpenGateway struct {
	gateway.GatewayAPIClient
	perms   *provider.ResourcePermissions
	open    *gateway.OpenInAppRequest
	openRes *apppb.OpenInAppResponse
	// authCode replaces the result of a valid token when it is set.
	authCode rpc.Code
}

func (g *ocmOpenGateway) Authenticate(_ context.Context, req *gateway.AuthenticateRequest, _ ...grpc.CallOption) (*gateway.AuthenticateResponse, error) {
	if req.Type != "ocmexchangedtoken" || req.ClientId != ocmshare.WebappClientID || req.ClientSecret != "exchanged.jwt.token" {
		return &gateway.AuthenticateResponse{Status: &rpc.Status{Code: rpc.Code_CODE_UNAUTHENTICATED}}, nil
	}
	if g.authCode != rpc.Code_CODE_INVALID {
		return &gateway.AuthenticateResponse{Status: &rpc.Status{Code: g.authCode}}, nil
	}
	return &gateway.AuthenticateResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
		Token:  "gateway-token",
		User: &userpb.User{Opaque: &typespb.Opaque{Map: map[string]*typespb.OpaqueEntry{
			"ocm-share-id": {Decoder: "plain", Value: []byte("share1")},
		}}},
	}, nil
}

func (g *ocmOpenGateway) GetOCMShare(_ context.Context, _ *ocm.GetOCMShareRequest, _ ...grpc.CallOption) (*ocm.GetOCMShareResponse, error) {
	return &ocm.GetOCMShareResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
		Share: &ocm.Share{Name: "a<b>.odt", AccessMethods: []*ocm.AccessMethod{
			{Term: &ocm.AccessMethod_WebappOptions{WebappOptions: &ocm.WebappAccessMethod{Permissions: g.perms}}},
		}},
	}, nil
}

func (g *ocmOpenGateway) OpenInApp(_ context.Context, req *gateway.OpenInAppRequest, _ ...grpc.CallOption) (*apppb.OpenInAppResponse, error) {
	g.open = req
	return g.openRes, nil
}

func postOCMOpen(t *testing.T, gw *ocmOpenGateway, target string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	stampGateway(gw)
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if i := strings.Index(target, "/ocm-open/"); i >= 0 {
		req.SetPathValue("rel", target[i+len("/ocm-open/"):])
	}
	rec := httptest.NewRecorder()
	(&svc{conf: &Config{}}).handleOCMOpen(rec, req)
	return rec
}

func okOpen() *apppb.OpenInAppResponse {
	return &apppb.OpenInAppResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
		AppUrl: &apppb.OpenInAppURL{
			AppUrl:         "https://collabora.example/edit?x=1",
			Method:         http.MethodPost,
			FormParameters: map[string]string{"access_token": "wopi-token"},
		},
	}
}

func TestHandleOCMOpenLaunchesAppForShareRole(t *testing.T) {
	view := &provider.ResourcePermissions{Stat: true, GetPath: true, ListContainer: true}
	for name, tt := range map[string]struct {
		perms *provider.ResourcePermissions
		want  gateway.OpenInAppRequest_ViewMode
	}{
		"write": {&provider.ResourcePermissions{Stat: true, InitiateFileUpload: true}, gateway.OpenInAppRequest_VIEW_MODE_READ_WRITE},
		"read":  {&provider.ResourcePermissions{Stat: true, InitiateFileDownload: true}, gateway.OpenInAppRequest_VIEW_MODE_READ_ONLY},
		"view":  {view, gateway.OpenInAppRequest_VIEW_MODE_VIEW_ONLY},
	} {
		want := tt.want
		t.Run(name, func(t *testing.T) {
			gw := &ocmOpenGateway{perms: tt.perms, openRes: okOpen()}
			rec := postOCMOpen(t, gw, "/app/ocm-open/dir/notes.md", url.Values{
				"access_token": {"exchanged.jwt.token"},
				"appname":      {"CodiMD"},
			})
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
			}
			if gw.open.GetRef().GetPath() != "/ocm/share1/dir/notes.md" || gw.open.GetApp() != "CodiMD" || gw.open.GetViewMode() != want {
				t.Fatalf("OpenInApp request = %v", gw.open)
			}
			body := rec.Body.String()
			if !strings.Contains(body, `action="https://collabora.example/edit?x=1"`) ||
				!strings.Contains(body, `name="access_token" value="wopi-token"`) {
				t.Fatalf("launch form missing: %s", body)
			}
			if strings.Contains(body, "<iframe") {
				t.Fatalf("app framed without a frame target: %s", body)
			}
			if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "form-action https://collabora.example;") {
				t.Fatalf("CSP = %q", csp)
			}
		})
	}
}

func TestHandleOCMOpenKeepsAppInFrame(t *testing.T) {
	const (
		appURL = "https://collabora.example:9980/cool.html?&WOPISrc=https%3A%2F%2Fwopi.example%3A8443%2Fwopi%2Ffiles%2F1"
		inHTML = "https://collabora.example:9980/cool.html?&amp;WOPISrc=https%3A%2F%2Fwopi.example%3A8443%2Fwopi%2Ffiles%2F1"
		origin = "https://collabora.example:9980"
	)
	for name, tt := range map[string]struct {
		app    *apppb.OpenInAppURL
		want   []string
		refuse []string
	}{
		"post": {
			&apppb.OpenInAppURL{AppUrl: appURL, Method: http.MethodPost, FormParameters: map[string]string{"access_token": "wopi-token"}},
			[]string{`method="post" action="` + inHTML + `" target="app"`, `name="access_token" value="wopi-token"`, `.submit()`},
			[]string{` src="`},
		},
		"get": {
			&apppb.OpenInAppURL{AppUrl: appURL, Method: http.MethodGet},
			[]string{` src="` + inHTML + `"`},
			[]string{"<form", ".submit()"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			tt.app.Target = apppb.Target_TARGET_IFRAME
			gw := &ocmOpenGateway{
				perms:   &provider.ResourcePermissions{Stat: true},
				openRes: &apppb.OpenInAppResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, AppUrl: tt.app},
			}
			rec := postOCMOpen(t, gw, "/app/ocm-open", url.Values{"access_token": {"exchanged.jwt.token"}})
			if rec.Code != http.StatusOK || rec.Header().Get("Location") != "" {
				t.Fatalf("status = %d, location %q", rec.Code, rec.Header().Get("Location"))
			}
			body := rec.Body.String()
			if tt.app.Method == http.MethodPost {
				_, form, _ := strings.Cut(body, `<form id="launch"`)
				form, _, closed := strings.Cut(form, "</form>")
				if !closed || !strings.Contains(form, `<noscript><button type="submit">Open application</button></noscript>`) {
					t.Error("framed POST form lacks a manual submit button")
				}
			}
			for _, want := range append(tt.want, `<iframe name="app"`, "<title>a&lt;b&gt;.odt</title>",
				`style.cssText = "position: fixed;`,
				`allow="clipboard-read `+origin+`; clipboard-write `+origin+`"`) {
				if !strings.Contains(body, want) {
					t.Errorf("page misses %s: %s", want, body)
				}
			}
			for _, refuse := range append(tt.refuse, "exchanged.jwt.token", "<style", ` style="`) {
				if strings.Contains(body, refuse) {
					t.Errorf("page contains %s: %s", refuse, body)
				}
			}
			csp := rec.Header().Get("Content-Security-Policy")
			for _, want := range []string{"default-src 'none'", "frame-ancestors 'none'", "form-action " + origin + ";", "frame-src " + origin} {
				if !strings.Contains(csp, want) {
					t.Errorf("CSP misses %s: %q", want, csp)
				}
			}
			// The script only runs with the nonce the policy names.
			_, rest, _ := strings.Cut(body, `<script nonce="`)
			nonce, _, _ := strings.Cut(rest, `"`)
			if nonce == "" || !strings.Contains(csp, "script-src 'nonce-"+nonce+"'") {
				t.Errorf("script nonce %q is not in the CSP %q", nonce, csp)
			}
		})
	}
}

func TestHandleOCMOpenRefusesHTTPFramePOST(t *testing.T) {
	gw := &ocmOpenGateway{perms: &provider.ResourcePermissions{Stat: true}, openRes: okOpen()}
	gw.openRes.AppUrl.AppUrl = "http://collabora.example/edit"
	gw.openRes.AppUrl.Target = apppb.Target_TARGET_IFRAME
	rec := postOCMOpen(t, gw, "/app/ocm-open", url.Values{"access_token": {"exchanged.jwt.token"}})
	if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "<iframe") {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}
}

func TestHandleOCMOpenRedirectsGET(t *testing.T) {
	for name, tt := range map[string]struct {
		target apppb.Target
		appURL string
	}{
		"without frame target": {apppb.Target_TARGET_BLANK, "https://collabora.example/edit?x=1"},
		"HTTP frame":           {apppb.Target_TARGET_IFRAME, "http://collabora.example/edit?x=1"},
		"IPv6 frame":           {apppb.Target_TARGET_IFRAME, "https://[2001:db8::1]:9980/edit?path=a%2Fb"},
	} {
		t.Run(name, func(t *testing.T) {
			gw := &ocmOpenGateway{perms: &provider.ResourcePermissions{Stat: true}, openRes: okOpen()}
			gw.openRes.AppUrl = &apppb.OpenInAppURL{AppUrl: tt.appURL, Method: http.MethodGet, Target: tt.target}
			rec := postOCMOpen(t, gw, "/app/ocm-open", url.Values{"access_token": {"exchanged.jwt.token"}})
			if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != tt.appURL {
				t.Fatalf("status = %d, location %q", rec.Code, rec.Header().Get("Location"))
			}
		})
	}
}

func TestHandleOCMOpenRejectsInvalidRedirect(t *testing.T) {
	for name, tt := range map[string]struct {
		target apppb.Target
		method string
		appURL string
	}{
		"demo HTML":      {apppb.Target_TARGET_IFRAME, http.MethodGet, "<iframe src=https://demo.example/open/stor:res?view-mode=read&access-token=gateway-token />"},
		"relative path":  {apppb.Target_TARGET_IFRAME, http.MethodGet, "/edit"},
		"missing scheme": {apppb.Target_TARGET_IFRAME, http.MethodGet, "//app.example/edit"},
		"missing host":   {apppb.Target_TARGET_IFRAME, http.MethodGet, "https://:9980/edit"},
		"malformed URL":  {apppb.Target_TARGET_IFRAME, http.MethodGet, "https://[::1/edit"},
		"other scheme":   {apppb.Target_TARGET_IFRAME, http.MethodGet, "ftp://app.example/edit"},
		"unframed HTML":  {apppb.Target_TARGET_BLANK, http.MethodGet, "<iframe src=/edit />"},
		"other method":   {apppb.Target_TARGET_BLANK, http.MethodPut, "https://app.example/edit"},
	} {
		t.Run(name, func(t *testing.T) {
			gw := &ocmOpenGateway{perms: &provider.ResourcePermissions{Stat: true}, openRes: okOpen()}
			gw.openRes.AppUrl = &apppb.OpenInAppURL{AppUrl: tt.appURL, Method: tt.method, Target: tt.target}
			rec := postOCMOpen(t, gw, "/app/ocm-open", url.Values{"access_token": {"exchanged.jwt.token"}})
			if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
				t.Errorf("status = %d, want 400 without Location", rec.Code)
			}
			if strings.Contains(rec.Body.String(), "gateway-token") {
				t.Error("response contains the gateway token")
			}
		})
	}
}

func TestHandleOCMOpenRejectsBadRequests(t *testing.T) {
	good := url.Values{"access_token": {"exchanged.jwt.token"}}
	tests := []struct {
		name   string
		target string
		form   url.Values
		gw     *ocmOpenGateway
		want   int
	}{
		{"missing token", "/app/ocm-open", url.Values{}, &ocmOpenGateway{}, http.StatusUnauthorized},
		{"token refused", "/app/ocm-open", url.Values{"access_token": {"other"}}, &ocmOpenGateway{}, http.StatusUnauthorized},
		{"share removed", "/app/ocm-open", good, &ocmOpenGateway{authCode: rpc.Code_CODE_PERMISSION_DENIED}, http.StatusUnauthorized},
		{"webapp not offered", "/app/ocm-open", good, &ocmOpenGateway{authCode: rpc.Code_CODE_FAILED_PRECONDITION}, http.StatusForbidden},
		{"server fault", "/app/ocm-open", good, &ocmOpenGateway{authCode: rpc.Code_CODE_INTERNAL}, http.StatusInternalServerError},
		{"path traversal", "/app/ocm-open/a/../b", good, &ocmOpenGateway{perms: &provider.ResourcePermissions{Stat: true}}, http.StatusBadRequest},
		{"app not offered", "/app/ocm-open", good, &ocmOpenGateway{perms: &provider.ResourcePermissions{Stat: true}, openRes: &apppb.OpenInAppResponse{Status: &rpc.Status{Code: rpc.Code_CODE_PERMISSION_DENIED}}}, http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := postOCMOpen(t, tt.gw, tt.target, tt.form)
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d", rec.Code, tt.want)
			}
			if strings.Contains(rec.Body.String(), "exchanged.jwt.token") {
				t.Fatal("response leaks the access token")
			}
		})
	}
}

func TestHandleOCMOpenIgnoresTokenInQuery(t *testing.T) {
	gw := &ocmOpenGateway{perms: &provider.ResourcePermissions{Stat: true}, openRes: okOpen()}
	rec := postOCMOpen(t, gw, "/app/ocm-open?access_token=exchanged.jwt.token", url.Values{})
	if rec.Code != http.StatusUnauthorized || gw.open != nil {
		t.Fatalf("status = %d, open = %v", rec.Code, gw.open)
	}
}
