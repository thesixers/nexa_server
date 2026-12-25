package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func signTestJWT(t *testing.T, key *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	hdrBytes, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": kid})
	payBytes, _ := json.Marshal(claims)
	signed := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." + base64.RawURLEncoding.EncodeToString(payBytes)
	digest := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func makeCertPEM(t *testing.T, key *rsa.PrivateKey) string {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "firebase-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestFirebaseVerifierAcceptsValidAndRejectsBadTokens(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	certPEM := makeCertPEM(t, key)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-1": certPEM})
	}))
	defer ts.Close()

	verifier := NewFirebaseVerifierWithCertURL("nexaforcalls", ts.URL, ts.Client())
	now := time.Unix(1_700_000_000, 0).UTC()

	valid := signTestJWT(t, key, "kid-1", map[string]any{
		"iss":          "https://securetoken.google.com/nexaforcalls",
		"aud":          "nexaforcalls",
		"sub":          "uid_abc",
		"iat":          now.Unix() - 10,
		"auth_time":    now.Unix() - 10,
		"exp":          now.Unix() + 3600,
		"phone_number": "+2348005550100",
	})
	got, err := verifier.VerifyPhoneIDToken(context.Background(), valid, now)
	if err != nil || got.PhoneNumber != "+2348005550100" || got.UID != "uid_abc" {
		t.Fatalf("expected valid token, got=%+v err=%v", got, err)
	}

	wrongAud := signTestJWT(t, key, "kid-1", map[string]any{
		"iss":          "https://securetoken.google.com/other",
		"aud":          "other",
		"sub":          "uid_abc",
		"iat":          now.Unix() - 10,
		"auth_time":    now.Unix() - 10,
		"exp":          now.Unix() + 3600,
		"phone_number": "+2348005550100",
	})
	if _, err := verifier.VerifyPhoneIDToken(context.Background(), wrongAud, now); !errors.Is(err, ErrInvalidIDToken) {
		t.Fatalf("expected ErrInvalidIDToken for wrong aud, got %v", err)
	}

	expired := signTestJWT(t, key, "kid-1", map[string]any{
		"iss":          "https://securetoken.google.com/nexaforcalls",
		"aud":          "nexaforcalls",
		"sub":          "uid_abc",
		"iat":          now.Unix() - 4000,
		"auth_time":    now.Unix() - 100,
		"exp":          now.Unix() - 120,
		"phone_number": "+2348005550100",
	})
	if _, err := verifier.VerifyPhoneIDToken(context.Background(), expired, now); !errors.Is(err, ErrInvalidIDToken) {
		t.Fatalf("expected ErrInvalidIDToken for expired token, got %v", err)
	}

	noPhone := signTestJWT(t, key, "kid-1", map[string]any{
		"iss":       "https://securetoken.google.com/nexaforcalls",
		"aud":       "nexaforcalls",
		"sub":       "uid_abc",
		"iat":       now.Unix() - 10,
		"auth_time": now.Unix() - 10,
		"exp":       now.Unix() + 3600,
	})
	if _, err := verifier.VerifyPhoneIDToken(context.Background(), noPhone, now); !errors.Is(err, ErrMissingPhone) {
		t.Fatalf("expected ErrMissingPhone, got %v", err)
	}
}
