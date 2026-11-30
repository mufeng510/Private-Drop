package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"
	"private-drop/internal/api"
	"private-drop/internal/file"
	"private-drop/internal/testutil"
	"private-drop/internal/util"
)

func newServer(t *testing.T) (http.Handler, *api.Server) {
	t.Helper()
	d, cfg := testutil.NewDB(t)
	srv := api.New(d, cfg)
	return srv.Handler(), srv
}

func doReq(h http.Handler, method, path, body, token, remote string) *httptest.ResponseRecorder {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if remote != "" {
		r.RemoteAddr = remote
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// doReqMFA issues an authenticated request that also carries the admin
// secondary-verification token, for endpoints behind withMFA.
func doReqMFA(h http.Handler, method, path, body, token, mfa, remote string) *httptest.ResponseRecorder {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if mfa != "" {
		r.Header.Set("X-MFA-Token", mfa)
	}
	if remote != "" {
		r.RemoteAddr = remote
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func initAdminWithMFA(t *testing.T, h http.Handler) (string, string) {
	t.Helper()
	w := doReq(h, http.MethodPost, "/api/auth/init",
		`{"username":"admin","password":"strongpassword","deviceName":"Test PC"}`, "", "127.0.0.1:1234")
	if w.Code != 200 {
		t.Fatalf("init failed: %d %s", w.Code, w.Body.String())
	}
	var res struct {
		Token    string `json:"token"`
		MFAToken string `json:"mfaToken"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || res.Token == "" || res.MFAToken == "" {
		t.Fatalf("init response: %s err=%v", w.Body.String(), err)
	}
	return res.Token, res.MFAToken
}

func initAdmin(t *testing.T, h http.Handler) string {
	t.Helper()
	token, _ := initAdminWithMFA(t, h)
	return token
}

func TestUnauthenticatedAccessBlocked(t *testing.T) {
	h, _ := newServer(t)
	for _, path := range []string{"/api/messages", "/api/files", "/api/devices", "/api/settings", "/api/notifications"} {
		w := doReq(h, http.MethodGet, path, "", "", "127.0.0.1:1234")
		if w.Code != http.StatusUnauthorized {
			t.Errorf("GET %s unauthenticated = %d, want 401", path, w.Code)
		}
	}
}

func TestInitProxyHeaderFromUntrustedPeerBlocked(t *testing.T) {
	h, _ := newServer(t)
	// A public client through Cloudflare Tunnel has a private immediate peer
	// but carries proxy headers. Without TRUSTED_PROXY_CIDRS we must fail closed.
	r := httptest.NewRequest(http.MethodPost, "/api/auth/init",
		strings.NewReader(`{"username":"admin","password":"strongpassword"}`))
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("X-Forwarded-For", "203.0.113.9")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("proxied init from untrusted peer should be 403, got %d %s", w.Code, w.Body.String())
	}
	// A plain LAN request still works.
	if token := initAdmin(t, h); token == "" {
		t.Fatal("LAN init should still succeed")
	}
}

func TestInitLANOnlyAndOnce(t *testing.T) {
	h, _ := newServer(t)

	// Remote (public) client cannot initialize.
	w := doReq(h, http.MethodPost, "/api/auth/init",
		`{"username":"admin","password":"strongpassword"}`, "", "8.8.8.8:1234")
	if w.Code != http.StatusForbidden {
		t.Fatalf("remote init should be 403, got %d %s", w.Code, w.Body.String())
	}

	token := initAdmin(t, h)

	// Entry is permanently closed after initialization, even from LAN.
	w = doReq(h, http.MethodPost, "/api/auth/init",
		`{"username":"other","password":"strongpassword"}`, "", "127.0.0.1:1234")
	if w.Code != http.StatusConflict {
		t.Fatalf("second init should be 409, got %d %s", w.Code, w.Body.String())
	}

	w = doReq(h, http.MethodGet, "/api/messages", "", token, "127.0.0.1:1234")
	if w.Code != http.StatusOK {
		t.Fatalf("authenticated messages = %d %s", w.Code, w.Body.String())
	}
}

func TestDownloadRequiresAuth(t *testing.T) {
	h, _ := newServer(t)
	// The download route must reject unauthenticated callers before touching storage.
	w := doReq(h, http.MethodGet, "/api/files/nonexistent/download", "", "", "127.0.0.1:1234")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated download = %d, want 401", w.Code)
	}
}

func TestDownloadAuthenticatedServesBytes(t *testing.T) {
	d, cfg := testutil.NewDB(t)
	srv := api.New(d, cfg)
	h := srv.Handler()
	token := initAdmin(t, h)

	payload := []byte("secret file content")
	sha := util.SHA256Hex(payload)
	files := file.New(d, cfg)
	entity, err := files.StoreEntity(context.Background(), bytes.NewReader(payload), sha)
	if err != nil {
		t.Fatalf("store entity: %v", err)
	}
	att, err := files.CreateAttachment(context.Background(), entity, "secret.txt", "text/plain", sha, int64(len(payload)), 0, 0)
	if err != nil {
		t.Fatalf("create attachment: %v", err)
	}

	w := doReq(h, http.MethodGet, "/api/files/"+att.ID+"/download", "", token, "127.0.0.1:1234")
	if w.Code != http.StatusOK {
		t.Fatalf("authenticated download = %d %s", w.Code, w.Body.String())
	}
	if !bytes.Equal(w.Body.Bytes(), payload) {
		t.Fatalf("download body = %q", w.Body.String())
	}
}

func TestMFAGateOnSettings(t *testing.T) {
	h, _ := newServer(t)
	token := initAdmin(t, h)
	w := doReq(h, http.MethodGet, "/api/settings", "", token, "127.0.0.1:1234")
	if w.Code != http.StatusForbidden {
		t.Fatalf("settings without mfa = %d, want 403", w.Code)
	}
}

func TestMeReportsMFAValidity(t *testing.T) {
	h, _ := newServer(t)
	// Init issues a bootstrap MFA grant to the first device.
	w := doReq(h, http.MethodPost, "/api/auth/init",
		`{"username":"admin","password":"strongpassword","deviceName":"Test PC"}`, "", "127.0.0.1:1234")
	if w.Code != http.StatusOK {
		t.Fatalf("init failed: %d %s", w.Code, w.Body.String())
	}
	var init struct {
		Token    string `json:"token"`
		MFAToken string `json:"mfaToken"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &init); err != nil || init.Token == "" || init.MFAToken == "" {
		t.Fatalf("init response: %s err=%v", w.Body.String(), err)
	}

	meWithMFA := func(token, mfa string) bool {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		if mfa != "" {
			r.Header.Set("X-MFA-Token", mfa)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("me = %d %s", rec.Code, rec.Body.String())
		}
		var body struct {
			MFAValid bool `json:"mfaValid"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("me response: %s err=%v", rec.Body.String(), err)
		}
		return body.MFAValid
	}

	if meWithMFA(init.Token, "") {
		t.Fatal("me without an MFA token must report mfaValid=false")
	}
	if !meWithMFA(init.Token, init.MFAToken) {
		t.Fatal("me with a valid MFA token must report mfaValid=true")
	}
	if meWithMFA(init.Token, "bogus-token") {
		t.Fatal("me with an invalid MFA token must report mfaValid=false")
	}

	// Logging out revokes the device's MFA grants. After a fresh login the old
	// stored token must be reported as invalid so the client drops back to the
	// verification gate instead of showing an admin UI that cannot call APIs.
	w = doReq(h, http.MethodPost, "/api/auth/logout", "", init.Token, "127.0.0.1:1234")
	if w.Code != http.StatusOK {
		t.Fatalf("logout = %d %s", w.Code, w.Body.String())
	}
	w = doReq(h, http.MethodPost, "/api/auth/login",
		`{"username":"admin","password":"strongpassword"}`, "", "127.0.0.1:1234")
	if w.Code != http.StatusOK {
		t.Fatalf("re-login = %d %s", w.Code, w.Body.String())
	}
	var relogin struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &relogin); err != nil || relogin.Token == "" {
		t.Fatalf("re-login response: %s err=%v", w.Body.String(), err)
	}
	if meWithMFA(relogin.Token, init.MFAToken) {
		t.Fatal("a stored MFA token must be invalid after a logout/re-login")
	}
}

func TestAdminActionsRequireMFAAfterPasswordOnlyLogin(t *testing.T) {
	h, _ := newServer(t)
	authed := func(method, path, body, token, mfa string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		if mfa != "" {
			r.Header.Set("X-MFA-Token", mfa)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	initResp := doReq(h, http.MethodPost, "/api/auth/init",
		`{"username":"admin","password":"strongpassword","deviceName":"Test PC"}`, "", "127.0.0.1:1234")
	if initResp.Code != http.StatusOK {
		t.Fatalf("init = %d %s", initResp.Code, initResp.Body.String())
	}
	var init struct {
		Token    string `json:"token"`
		MFAToken string `json:"mfaToken"`
	}
	if err := json.Unmarshal(initResp.Body.Bytes(), &init); err != nil || init.Token == "" || init.MFAToken == "" {
		t.Fatalf("init response: %s err=%v", initResp.Body.String(), err)
	}

	// Bootstrap grant allows enrolling the first factor.
	w := authed(http.MethodPost, "/api/auth/totp/setup", "", init.Token, init.MFAToken)
	if w.Code != http.StatusOK {
		t.Fatalf("totp setup with bootstrap grant = %d %s", w.Code, w.Body.String())
	}
	var setup struct {
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &setup); err != nil || setup.Secret == "" {
		t.Fatalf("totp setup response: %s err=%v", w.Body.String(), err)
	}
	code, err := totp.GenerateCode(setup.Secret, time.Now())
	if err != nil {
		t.Fatalf("generate code: %v", err)
	}
	w = authed(http.MethodPost, "/api/auth/totp/enable", `{"code":"`+code+`"}`, init.Token, init.MFAToken)
	if w.Code != http.StatusOK {
		t.Fatalf("totp enable = %d %s", w.Code, w.Body.String())
	}

	// Password-only login yields a usable session but no admin grant, and the
	// enrollment + admin data endpoints must not be reachable with it.
	loginResp := doReq(h, http.MethodPost, "/api/auth/login",
		`{"username":"admin","password":"strongpassword"}`, "", "127.0.0.1:1234")
	if loginResp.Code != http.StatusOK {
		t.Fatalf("login = %d %s", loginResp.Code, loginResp.Body.String())
	}
	var login struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(loginResp.Body.Bytes(), &login); err != nil || login.Token == "" {
		t.Fatalf("login response: %s err=%v", loginResp.Body.String(), err)
	}
	for _, path := range []string{
		"/api/auth/totp/setup", "/api/logs", "/api/audit",
		"/api/storage/stats", "/api/system/info", "/api/system/diagnose",
	} {
		method := http.MethodGet
		if path == "/api/auth/totp/setup" {
			method = http.MethodPost
		}
		if got := authed(method, path, "", login.Token, ""); got.Code != http.StatusForbidden {
			t.Errorf("%s without MFA = %d, want 403", path, got.Code)
		}
	}

	// Completing secondary verification restores admin access, including the
	// ability to add or replace factors.
	code, err = totp.GenerateCode(setup.Secret, time.Now())
	if err != nil {
		t.Fatalf("generate code: %v", err)
	}
	w = authed(http.MethodPost, "/api/auth/mfa/verify", `{"type":"totp","code":"`+code+`"}`, login.Token, "")
	if w.Code != http.StatusOK {
		t.Fatalf("mfa verify = %d %s", w.Code, w.Body.String())
	}
	var verified struct {
		MFAToken string `json:"mfaToken"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &verified); err != nil || verified.MFAToken == "" {
		t.Fatalf("mfa verify response: %s err=%v", w.Body.String(), err)
	}
	if got := authed(http.MethodPost, "/api/auth/totp/setup", "", login.Token, verified.MFAToken); got.Code != http.StatusOK {
		t.Fatalf("totp setup with real grant = %d %s", got.Code, got.Body.String())
	}
	if got := authed(http.MethodGet, "/api/logs", "", login.Token, verified.MFAToken); got.Code != http.StatusOK {
		t.Fatalf("logs with real grant = %d %s", got.Code, got.Body.String())
	}
}

func TestLoginSucceedsWithoutTOTPCodeWhenTOTPEnabled(t *testing.T) {
	h, _ := newServer(t)
	w := doReq(h, http.MethodPost, "/api/auth/init",
		`{"username":"admin","password":"strongpassword","deviceName":"Test PC"}`, "", "127.0.0.1:1234")
	if w.Code != http.StatusOK {
		t.Fatalf("init = %d %s", w.Code, w.Body.String())
	}
	var init struct {
		Token    string `json:"token"`
		MFAToken string `json:"mfaToken"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &init); err != nil || init.Token == "" || init.MFAToken == "" {
		t.Fatalf("init response: %s err=%v", w.Body.String(), err)
	}

	authed := func(method, path, body, token, mfa string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		if mfa != "" {
			r.Header.Set("X-MFA-Token", mfa)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	// Enroll TOTP through the admin endpoints.
	w = authed(http.MethodPost, "/api/auth/totp/setup", "", init.Token, init.MFAToken)
	if w.Code != http.StatusOK {
		t.Fatalf("totp setup = %d %s", w.Code, w.Body.String())
	}
	var setup struct {
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &setup); err != nil || setup.Secret == "" {
		t.Fatalf("totp setup response: %s err=%v", w.Body.String(), err)
	}
	code, err := totp.GenerateCode(setup.Secret, time.Now())
	if err != nil {
		t.Fatalf("generate TOTP code: %v", err)
	}
	w = authed(http.MethodPost, "/api/auth/totp/enable", `{"code":"`+code+`"}`, init.Token, init.MFAToken)
	if w.Code != http.StatusOK {
		t.Fatalf("totp enable = %d %s", w.Code, w.Body.String())
	}

	// No TOTP code at login: password alone still yields a usable session.
	w = doReq(h, http.MethodPost, "/api/auth/login",
		`{"username":"admin","password":"strongpassword"}`, "", "127.0.0.1:1234")
	if w.Code != http.StatusOK {
		t.Fatalf("login without totp = %d %s", w.Code, w.Body.String())
	}
	var login struct {
		Token       string `json:"token"`
		MFARequired string `json:"mfaRequired"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &login); err != nil || login.Token == "" {
		t.Fatalf("login response: %s err=%v", w.Body.String(), err)
	}
	if login.MFARequired != "" {
		t.Fatalf("login must not demand a second factor: %+v", login)
	}

	w = authed(http.MethodGet, "/api/auth/me", "", login.Token, "")
	if w.Code != http.StatusOK {
		t.Fatalf("me = %d %s", w.Code, w.Body.String())
	}
	var me struct {
		User struct {
			HasTOTP bool `json:"hasTotp"`
		} `json:"user"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &me); err != nil || !me.User.HasTOTP {
		t.Fatalf("me should report hasTotp=true: %s err=%v", w.Body.String(), err)
	}

	// The admin MFA gate is unchanged: the same session cannot read settings
	// without completing secondary verification.
	w = authed(http.MethodGet, "/api/settings", "", login.Token, "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("settings without MFA = %d, want 403", w.Code)
	}
}
