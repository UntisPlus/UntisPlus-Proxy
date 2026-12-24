package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"untis-proxy/internal/session"
	"untis-proxy/internal/store"
	"untis-proxy/internal/untis"
)

// fakeUntis implements the handful of upstream endpoints the keyLogin path
// touches so the login can be exercised without a real WebUntis server.
type fakeUntis struct {
	mu             sync.Mutex
	loginAuth      map[string]any // decoded auth block sent to getUserData2017
	rejectKey      string         // if set, logins presenting the OTP for this key fail
	appSecret      string         // result returned by getAppSharedSecret
	appSecretError int            // optional upstream error returned by getAppSharedSecret
}

func (f *fakeUntis) handler() http.Handler {
	host := ""
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/WebUntis/jsonrpc_intern.do"):
			var req struct {
				Method string `json:"method"`
				Params []struct {
					Auth map[string]any `json:"auth"`
				} `json:"params"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			f.mu.Lock()
			if len(req.Params) > 0 {
				f.loginAuth = req.Params[0].Auth
			}
			reject := ""
			if f.rejectKey != "" {
				reject = f.rejectKey
			}
			secret := f.appSecret
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Set-Cookie", "JSESSIONID=fakesid; Path=/")
			if req.Method == "getAppSharedSecret" {
				if f.appSecretError != 0 {
					_, _ = fmt.Fprintf(w, `{"id":"upstream","error":{"code":%d}}`, f.appSecretError)
					return
				}
				b, _ := json.Marshal(map[string]any{"id": "upstream", "jsonrpc": "2.0", "result": secret})
				_, _ = w.Write(b)
				return
			}
			if reject != "" {
				auth := map[string]any{}
				if len(req.Params) > 0 {
					auth = req.Params[0].Auth
				}
				if currentKeyMatches(reject, fmt.Sprint(auth["otp"])) {
					_, _ = w.Write([]byte(`{"error":{"code":-8998,"message":"invalid secret"},"id":"upstream"}`))
					return
				}
			}
			_, _ = w.Write([]byte(`{"id":"upstream","jsonrpc":"2.0","result":{}}`))
		case strings.HasPrefix(r.URL.Path, "/WebUntis/jsonrpc.do"):
			w.WriteHeader(http.StatusOK)
		default:
			// /api/app/config and /api/daytimetable/config: leave info zeroed
			http.Error(w, "no", http.StatusNotFound)
		}
		_ = host
	})
}

func newFakeProxy(t *testing.T, f *fakeUntis) (*Proxy, *store.Store, string) {
	t.Helper()
	srv := httptest.NewTLSServer(f.handler())
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "https://")

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	_ = st.SetDefaultSchool("testschool")

	cl := untis.New(untis.Config{Server: host, School: "testschool", HTTPClient: srv.Client()})
	p := New(st, cl, session.NewManager(5*time.Minute), Options{School: "testschool"})
	return p, st, host
}

func loginBody(t *testing.T, user, otp string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"id": "t", "jsonrpc": "2.0", "method": "getUserData2017",
		"params": []any{map[string]any{
			"auth": map[string]any{
				"user": user, "otp": otp, "clientTime": time.Now().UnixMilli(),
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestKeyLoginPastedSecret exercises the password fallback: pasting the base32
// shared secret in the otp field must (a) derive a valid TOTP for the upstream
// login, (b) keep the pasted secret local, and (c) persist it so
// the account is replayable afterwards — mirroring the getAppSharedSecret path.
func TestKeyLoginPastedSecret(t *testing.T) {
	freezeUpstreamTOTP(t)
	f := &fakeUntis{}
	p, st, _ := newFakeProxy(t, f)
	secret := "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"

	req := httptest.NewRequest(http.MethodPost, "/WebUntis/jsonrpc_intern.do?m=getUserData2017&school=testschool", strings.NewReader(loginBody(t, "newkid", secret)))
	rec := httptest.NewRecorder()
	p.handleJSONRPCIntern(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d, body %s", rec.Code, rec.Body.String())
	}
	sid := findCookie(rec, "JSESSIONID")
	if sid == "" {
		t.Fatal("expected a proxy session cookie (JSESSIONID) after login")
	}

	f.mu.Lock()
	auth := f.loginAuth
	f.mu.Unlock()
	if got := auth["otp"]; got != untis.TOTP(secret) {
		t.Errorf("upstream otp = %v, want derived TOTP %s (secret must be turned into a live code)", got, untis.TOTP(secret))
	}
	if _, sent := auth["key"]; sent {
		t.Error("sent a reusable key upstream")
	}

	stored, _ := st.GetSecret("newkid")
	if stored != secret {
		t.Errorf("stored secret = %q, want %q (account becomes replayable)", stored, secret)
	}
	u, _ := st.GetUser("newkid")
	if u == nil || u.Password != secret {
		t.Errorf("user row password = %v, want %q", u, secret)
	}
}

func TestBrowserLoginRejectsCrossOriginRequest(t *testing.T) {
	f := &fakeUntis{}
	p, _, _ := newFakeProxy(t, f)
	req := httptest.NewRequest(http.MethodPost, "/WebUntis/jsonrpc_intern.do?m=getUserData2017", strings.NewReader(loginBody(t, "someone", "123456")))
	req.Header.Set("Origin", "https://attacker.example")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	p.handleJSONRPCIntern(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin login status=%d body=%s; want 403", rec.Code, rec.Body.String())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.loginAuth) != 0 {
		t.Fatalf("cross-origin login reached upstream: %v", f.loginAuth)
	}
}

// TestKeyLoginPastedSecretRejectedDoesNotClobber proves a stale/foreign pasted
// secret that the real server rejects leaves a previously stored key intact.
func TestKeyLoginPastedSecretRejectedDoesNotClobber(t *testing.T) {
	f := &fakeUntis{rejectKey: "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"}
	p, st, _ := newFakeProxy(t, f)
	good := "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"
	if err := st.UpsertSecret("evan", good); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/WebUntis/jsonrpc_intern.do?m=getUserData2017&school=testschool", strings.NewReader(loginBody(t, "evan", f.rejectKey)))
	rec := httptest.NewRecorder()
	p.handleJSONRPCIntern(rec, req)

	if rec.Code != http.StatusBadGateway && rec.Code != http.StatusOK {
		t.Fatalf("unexpected login status %d", rec.Code)
	}
	stored, _ := st.GetSecret("evan")
	if stored != good {
		t.Errorf("stored secret = %q, want the original %q (failed paste must not clobber)", stored, good)
	}
	u, _ := st.GetUser("evan")
	if u != nil && u.Password != good {
		t.Errorf("user row password = %q, want original %q", u.Password, good)
	}
}

// TestKeyLoginLiveOTPUnchanged verifies a real 6-digit OTP does not trigger the
// secret fallback (upstream receives it verbatim, no replay key forced).
func TestKeyLoginLiveOTPUnchanged(t *testing.T) {
	f := &fakeUntis{}
	p, _, _ := newFakeProxy(t, f)
	otp := "246810" // all chars in base32 range but length 6 → never a secret

	req := httptest.NewRequest(http.MethodPost, "/WebUntis/jsonrpc_intern.do?m=getUserData2017&school=testschool", strings.NewReader(loginBody(t, "evan", otp)))
	rec := httptest.NewRecorder()
	p.handleJSONRPCIntern(rec, req)

	f.mu.Lock()
	auth := f.loginAuth
	f.mu.Unlock()
	if got := auth["otp"]; got != otp {
		t.Errorf("upstream otp = %v, want verbatim %q", got, otp)
	}
	if got := auth["key"]; got != nil && got != "" {
		t.Errorf("upstream key = %v, want empty (no stored secret, no paste)", got)
	}
}

func TestAndroidKeyLoginPreservesNumericOTP(t *testing.T) {
	f := &fakeUntis{}
	p, st, _ := newFakeProxy(t, f)
	body := internBody("getUserData2017", map[string]any{"auth": map[string]any{
		"user": "android-user", "otp": 12345,
	}})
	rec := internReq(t, p, "getUserData2017", "", body)
	f.mu.Lock()
	got := f.loginAuth["otp"]
	f.mu.Unlock()
	if got != float64(12345) {
		t.Fatalf("expected a numeric upstream OTP, got %T", got)
	}
	// A one-time code without a reusable credential must be blocked (-8520)
	// so the app is forced to sign in again with a password or app key.
	if findCookie(rec, "JSESSIONID") != "" || errCode(t, rec) != -8520 {
		t.Fatalf("OTP-only login should be refused with -8520: %s", rec.Body.String())
	}
	if key, password, err := st.SchoolCredential("testschool", "android-user"); err != nil || key != "" || password != "" {
		t.Fatal("a one-time code registered reusable credentials")
	}
	if u, _ := st.GetUserInSchool("testschool", "android-user"); u != nil {
		t.Fatal("a one-time code created a half-enrolled account")
	}
}

func TestAppLoginWithExplicitKeyEnrolsReusableCredential(t *testing.T) {
	const user = "app-enrollment-test"
	const secret = "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"
	f := &fakeUntis{}
	p, st, _ := newFakeProxy(t, f)
	login := func(key string, wantSession bool) {
		t.Helper()
		now := time.Now()
		code, err := strconv.Atoi(untis.TOTPAt(secret, now))
		if err != nil {
			t.Fatal("could not generate a synthetic test code")
		}
		auth := map[string]any{"user": user, "otp": code, "clientTime": now.UnixMilli()}
		if key != "" {
			auth["key"] = key
		}
		rec := internReq(t, p, "getUserData2017", "", internBody("getUserData2017", map[string]any{"auth": auth}))
		if !wantSession {
			if findCookie(rec, "JSESSIONID") != "" || errCode(t, rec) != -8520 {
				t.Fatalf("OTP-only login should be refused with -8520: %s", rec.Body.String())
			}
			return
		}
		if findCookie(rec, "JSESSIONID") == "" {
			t.Fatalf("expected a login session: %s", rec.Body.String())
		}
		f.mu.Lock()
		_, leaked := f.loginAuth["key"]
		f.mu.Unlock()
		if leaked {
			t.Fatal("the reusable key was forwarded upstream")
		}
	}
	assertStatus := func(want string) {
		t.Helper()
		key, password, err := st.SchoolCredential("testschool", user)
		if err != nil || key != want || password != "" {
			t.Fatal("unexpected saved credential status")
		}
		u, err := st.GetUserInSchool("testschool", user)
		if err != nil || (u == nil) != (want == "") || (u != nil && (u.Method != "key" || (u.Password != "") != (want != ""))) {
			t.Fatal("account row does not agree with enrolled credential")
		}
	}

	login("", false)
	assertStatus("")
	login(secret, true)
	assertStatus(secret)
	login("", true)
	assertStatus(secret)
}

func TestGetAppSharedSecretStoresKeyAndPassword(t *testing.T) {
	f := &fakeUntis{appSecret: "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"}
	p, st, _ := newFakeProxy(t, f)

	body, _ := json.Marshal(map[string]any{
		"id": "t", "jsonrpc": "2.0", "method": "getAppSharedSecret",
		"params": []any{map[string]any{"userName": "newkid", "password": "correct horse battery"}},
	})
	req := httptest.NewRequest(http.MethodPost, "/WebUntis/jsonrpc_intern.do?m=getAppSharedSecret&school=testschool", strings.NewReader(string(body)))
	rec := httptest.NewRecorder()
	p.handleJSONRPCIntern(rec, req)

	key, password := "", ""
	key, password, _ = st.GetCredential("newkid")
	if key != f.appSecret {
		t.Errorf("stored key = %q, want %q", key, f.appSecret)
	}
	if password != "correct horse battery" {
		t.Errorf("stored password = %q, want the account password", password)
	}
}

func TestBetterUntisEnrolsVerifiedKeyFromPasswordField(t *testing.T) {
	const key = "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"
	for _, tc := range []struct {
		name, rejectKey string
		upstreamError   int
		wantKey         bool
	}{
		{name: "app key accepted", upstreamError: -8998, wantKey: true},
		{name: "incorrect key", rejectKey: key, upstreamError: -8504},
		{name: "second factor requested", upstreamError: -8519},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeUntis{appSecretError: tc.upstreamError, rejectKey: tc.rejectKey}
			p, st, _ := newFakeProxy(t, f)
			const username = "app-key-user"
			body := internBody("getAppSharedSecret", map[string]any{"userName": username, "password": key})
			rec := internReq(t, p, "getAppSharedSecret", "", body)
			saved, password, err := st.SchoolCredential("testschool", username)
			if err != nil || password != "" || (saved != "") != tc.wantKey {
				t.Fatal("unexpected reusable credential status after enrollment")
			}
			if !tc.wantKey {
				if errCode(t, rec) != tc.upstreamError {
					t.Fatalf("lost the original upstream error: %s", rec.Body.String())
				}
				return
			}
			if saved != key || errCode(t, rec) != 0 || rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("verified app key was not returned and saved")
			}
			otp, err := strconv.Atoi(untis.TOTPAt(key, time.Now()))
			if err != nil {
				t.Fatal(err)
			}
			auth := map[string]any{"user": username, "otp": otp}
			login := internReq(t, p, "getUserData2017", "", internBody("getUserData2017", map[string]any{"auth": auth}))
			u, err := st.GetUserInSchool("testschool", username)
			if findCookie(login, "JSESSIONID") == "" || err != nil || u == nil || u.Method != "key" || u.Password != key {
				t.Fatal("BetterUntis OTP login did not pick up the enrolled key")
			}
		})
	}
}

// A pasted value with no successful upstream enrollment must never become a local credential.
func TestGetAppSharedSecretRejectedPasteIsNotStored(t *testing.T) {
	secret := "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"
	f := &fakeUntis{rejectKey: secret} // upstream returns no result for this pasted value
	p, st, _ := newFakeProxy(t, f)

	body, _ := json.Marshal(map[string]any{
		"id": "t", "jsonrpc": "2.0", "method": "getAppSharedSecret",
		"params": []any{map[string]any{"userName": "newkid", "password": secret}},
	})
	req := httptest.NewRequest(http.MethodPost, "/WebUntis/jsonrpc_intern.do?m=getAppSharedSecret&school=testschool", strings.NewReader(string(body)))
	rec := httptest.NewRecorder()
	p.handleJSONRPCIntern(rec, req)

	key, password, _ := st.GetCredential("newkid")
	if key != "" {
		t.Errorf("rejected pasted secret was stored: %q", key)
	}
	if password != "" {
		t.Errorf("stored password = %q, want empty (the secret is not a password)", password)
	}
}

func findCookie(rec *httptest.ResponseRecorder, name string) string {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}
