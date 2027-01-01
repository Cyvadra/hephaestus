package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestLoginIssuesAndParsesJWT(t *testing.T) {
	svc := newTestService(t)
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }
	token, err := svc.Login("admin", now.UnixMilli(), "0123456789abcdef0123456789abcdef", loginDigest("password", now.UnixMilli(), "0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	claims, err := svc.Parse(token)
	if err != nil {
		t.Fatal(err)
	}
	if claims.Username != "admin" || claims.ExpiresAt != now.Add(TokenLifetime).Unix() {
		t.Fatalf("unexpected claims: %+v", claims)
	}
}

func TestLoginRejectsInvalidAndReplayedProof(t *testing.T) {
	svc := newTestService(t)
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }
	salt := "0123456789abcdef0123456789abcdef"
	digest := loginDigest("password", now.UnixMilli(), salt)
	if _, err := svc.Login("admin", now.UnixMilli(), salt, digest); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Login("admin", now.UnixMilli(), salt, digest); err != ErrInvalidCredentials {
		t.Fatalf("replay error = %v", err)
	}
	if _, err := svc.Login("admin", now.Add(LoginWindow+time.Millisecond).UnixMilli(), salt, digest); err != ErrInvalidCredentials {
		t.Fatalf("stale proof error = %v", err)
	}
	if _, err := svc.Login("admin", now.UnixMilli(), "UPPERCASE0123456789abcdef01234567", digest); err != ErrInvalidCredentials {
		t.Fatalf("bad salt error = %v", err)
	}
}

func TestLoginRejectsReplayOfFutureTimestamp(t *testing.T) {
	svc := newTestService(t)
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }
	salt := "0123456789abcdef0123456789abcdef"
	issuedAt := now.Add(LoginWindow)
	digest := loginDigest("password", issuedAt.UnixMilli(), salt)
	if _, err := svc.Login("admin", issuedAt.UnixMilli(), salt, digest); err != nil {
		t.Fatal(err)
	}
	for _, elapsed := range []time.Duration{LoginWindow + time.Second, 2 * LoginWindow} {
		svc.now = func() time.Time { return now.Add(elapsed) }
		if _, err := svc.Login("admin", issuedAt.UnixMilli(), salt, digest); err != ErrInvalidCredentials {
			t.Fatalf("replay after %s error = %v", elapsed, err)
		}
	}
}

func TestLoginRequiresProofOfWorkAfterExcessFailures(t *testing.T) {
	svc := newTestService(t)
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }
	for attempt := 0; attempt < FailureThreshold; attempt++ {
		salt := fmt.Sprintf("%032x", attempt+1)
		if _, _, err := svc.LoginWithProof("admin", now.UnixMilli(), salt, loginDigest("wrong", now.UnixMilli(), salt), ""); err != ErrInvalidCredentials {
			t.Fatalf("failed attempt %d error = %v", attempt+1, err)
		}
	}

	salt := "0123456789abcdef0123456789abcdef"
	digest := loginDigest("password", now.UnixMilli(), salt)
	if _, proof, err := svc.LoginWithProof("admin", now.UnixMilli(), salt, digest, ""); err != ErrProofRequired || proof == nil {
		t.Fatalf("challenge = %+v, error = %v", proof, err)
	} else {
		nonce := solveProof(t, *proof)
		if token, nextProof, err := svc.LoginWithProof("admin", now.UnixMilli(), salt, digest, nonce); err != nil || token == "" || nextProof != nil {
			t.Fatalf("solved login = %q, %+v, %v", token, nextProof, err)
		}
	}

	nextSalt := "abcdef0123456789abcdef0123456789"
	if token, proof, err := svc.LoginWithProof("admin", now.UnixMilli(), nextSalt, loginDigest("password", now.UnixMilli(), nextSalt), ""); err != nil || token == "" || proof != nil {
		t.Fatalf("login after reset = %q, %+v, %v", token, proof, err)
	}
}

func TestRefreshAndCookie(t *testing.T) {
	svc := newTestService(t)
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }
	token, err := svc.issue(now)
	if err != nil {
		t.Fatal(err)
	}
	refreshClaims, err := svc.Parse(token)
	if err != nil {
		t.Fatal(err)
	}
	refreshClaims.ExpiresAt = now.Add(RefreshThreshold).Unix()
	if token, refreshed, err := svc.RefreshIfNeeded(refreshClaims); err != nil || !refreshed || token == "" {
		t.Fatalf("refresh = %q, %t, %v", token, refreshed, err)
	}
	noRefreshClaims := *refreshClaims
	noRefreshClaims.ExpiresAt = now.Add(RefreshThreshold + time.Second).Unix()
	if _, refreshed, err := svc.RefreshIfNeeded(&noRefreshClaims); err != nil || refreshed {
		t.Fatalf("unexpected refresh: %t, %v", refreshed, err)
	}
	recorder := httptest.NewRecorder()
	svc.SetCookie(recorder, "token", false)
	if len(recorder.Result().Cookies()) != 1 || !recorder.Result().Cookies()[0].HttpOnly {
		t.Fatalf("unexpected response headers: %v", recorder.Header())
	}
}

func TestAuthenticateAcceptsCookieAfterServiceRestart(t *testing.T) {
	svc := newTestService(t)
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }
	token, err := svc.issue(now)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.AddCookie(&http.Cookie{Name: CookieName, Value: token})
	if _, err := svc.Authenticate(request); err != nil {
		t.Fatal(err)
	}
	restarted := newTestService(t)
	restarted.now = func() time.Time { return now }
	if _, err := restarted.Authenticate(request); err != nil {
		t.Fatalf("authenticate after restart: %v", err)
	}
}

func newTestService(t *testing.T) *Service {
	t.Helper()
	svc, err := New(Config{Username: "admin", Password: "password", Secret: "12345678901234567890123456789012"})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func loginDigest(password string, timestamp int64, salt string) string {
	digest := sha256.Sum256([]byte(password + fmt.Sprintf("%d", timestamp) + salt))
	return hex.EncodeToString(digest[:])
}

func solveProof(t *testing.T, proof ProofOfWork) string {
	t.Helper()
	for nonce := uint64(0); ; nonce++ {
		value := fmt.Sprintf("%x", nonce)
		digest := sha256.Sum256([]byte(proof.Challenge + ":" + value))
		if hasLeadingZeroBits(digest[:], proof.Difficulty) {
			return value
		}
	}
}
