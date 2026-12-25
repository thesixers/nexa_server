package auth

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultCertURL      = "https://www.googleapis.com/robot/v1/metadata/x509/securetoken@system.gserviceaccount.com"
	maxAuthAge          = 15 * time.Minute
	clockSkewTolerance  = 60 * time.Second
	defaultCertCacheTTL = time.Hour
)

var (
	ErrVerifierDisabled = errors.New("firebase auth verifier is not configured")
	ErrInvalidIDToken   = errors.New("invalid firebase id token")
	ErrMissingPhone     = errors.New("firebase id token missing phone_number claim")
	e164Regex           = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	maxAgeRegex         = regexp.MustCompile(`max-age=(\d+)`)
)

type VerifiedPhone struct {
	PhoneNumber string
	UID         string
	AuthTime    time.Time
}

type IDTokenVerifier interface {
	VerifyPhoneIDToken(ctx context.Context, idToken string, now time.Time) (VerifiedPhone, error)
}

type FirebaseVerifier struct {
	projectID  string
	certURL    string
	httpClient *http.Client

	mu         sync.RWMutex
	certs      map[string]*rsa.PublicKey
	certsUntil time.Time
}

func NewFirebaseVerifier(projectID string) *FirebaseVerifier {
	return &FirebaseVerifier{
		projectID:  strings.TrimSpace(projectID),
		certURL:    defaultCertURL,
		httpClient: &http.Client{Timeout: 8 * time.Second},
		certs:      make(map[string]*rsa.PublicKey),
	}
}

func NewFirebaseVerifierWithCertURL(projectID, certURL string, client *http.Client) *FirebaseVerifier {
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}
	return &FirebaseVerifier{
		projectID:  strings.TrimSpace(projectID),
		certURL:    certURL,
		httpClient: client,
		certs:      make(map[string]*rsa.PublicKey),
	}
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
}

type firebaseClaims struct {
	Iss         string `json:"iss"`
	Aud         string `json:"aud"`
	Sub         string `json:"sub"`
	Exp         int64  `json:"exp"`
	Iat         int64  `json:"iat"`
	AuthTime    int64  `json:"auth_time"`
	PhoneNumber string `json:"phone_number"`
}

func (v *FirebaseVerifier) VerifyPhoneIDToken(ctx context.Context, idToken string, now time.Time) (VerifiedPhone, error) {
	if v == nil || v.projectID == "" {
		return VerifiedPhone{}, ErrVerifierDisabled
	}

	parts := strings.Split(strings.TrimSpace(idToken), ".")
	if len(parts) != 3 {
		return VerifiedPhone{}, ErrInvalidIDToken
	}

	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return VerifiedPhone{}, ErrInvalidIDToken
	}
	var hdr jwtHeader
	if err := json.Unmarshal(headerBytes, &hdr); err != nil {
		return VerifiedPhone{}, ErrInvalidIDToken
	}
	if hdr.Alg != "RS256" || hdr.Kid == "" {
		return VerifiedPhone{}, ErrInvalidIDToken
	}

	pubKey, err := v.getPublicKey(ctx, hdr.Kid, now)
	if err != nil {
		return VerifiedPhone{}, err
	}

	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return VerifiedPhone{}, ErrInvalidIDToken
	}
	signedContent := parts[0] + "." + parts[1]
	digest := sha256.Sum256([]byte(signedContent))
	if err := rsa.VerifyPKCS1v15(pubKey, crypto.SHA256, digest[:], sigBytes); err != nil {
		return VerifiedPhone{}, ErrInvalidIDToken
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return VerifiedPhone{}, ErrInvalidIDToken
	}
	var claims firebaseClaims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return VerifiedPhone{}, ErrInvalidIDToken
	}

	wantIssuer := "https://securetoken.google.com/" + v.projectID
	if claims.Iss != wantIssuer || claims.Aud != v.projectID || strings.TrimSpace(claims.Sub) == "" {
		return VerifiedPhone{}, ErrInvalidIDToken
	}

	nowUnix := now.UTC().Unix()
	skew := int64(clockSkewTolerance.Seconds())
	if claims.Exp <= nowUnix-skew {
		return VerifiedPhone{}, ErrInvalidIDToken
	}
	if claims.Iat > nowUnix+skew {
		return VerifiedPhone{}, ErrInvalidIDToken
	}
	if claims.AuthTime <= 0 || claims.AuthTime > nowUnix+skew {
		return VerifiedPhone{}, ErrInvalidIDToken
	}
	authTime := time.Unix(claims.AuthTime, 0).UTC()
	if now.UTC().Sub(authTime) > maxAuthAge {
		return VerifiedPhone{}, ErrInvalidIDToken
	}

	phone := strings.TrimSpace(claims.PhoneNumber)
	if phone == "" || !e164Regex.MatchString(phone) {
		return VerifiedPhone{}, ErrMissingPhone
	}

	return VerifiedPhone{
		PhoneNumber: phone,
		UID:         claims.Sub,
		AuthTime:    authTime,
	}, nil
}

func (v *FirebaseVerifier) getPublicKey(ctx context.Context, kid string, now time.Time) (*rsa.PublicKey, error) {
	v.mu.RLock()
	if now.Before(v.certsUntil) {
		if key, ok := v.certs[kid]; ok {
			v.mu.RUnlock()
			return key, nil
		}
	}
	v.mu.RUnlock()

	if err := v.refreshCerts(ctx, now); err != nil {
		return nil, err
	}

	v.mu.RLock()
	key, ok := v.certs[kid]
	v.mu.RUnlock()
	if !ok {
		return nil, ErrInvalidIDToken
	}
	return key, nil
}

func (v *FirebaseVerifier) refreshCerts(ctx context.Context, now time.Time) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.certURL, nil)
	if err != nil {
		return fmt.Errorf("build certs request: %w", err)
	}
	resp, err := v.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetch firebase certs: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch firebase certs returned HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return fmt.Errorf("read firebase certs: %w", err)
	}

	var pemMap map[string]string
	if err := json.Unmarshal(body, &pemMap); err != nil {
		return fmt.Errorf("decode firebase certs: %w", err)
	}

	parsed := make(map[string]*rsa.PublicKey, len(pemMap))
	for kid, rawPEM := range pemMap {
		block, _ := pem.Decode([]byte(rawPEM))
		if block == nil {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			continue
		}
		if rsaKey, ok := cert.PublicKey.(*rsa.PublicKey); ok {
			parsed[kid] = rsaKey
		}
	}
	if len(parsed) == 0 {
		return fmt.Errorf("no valid RSA certificates found")
	}

	ttl := defaultCertCacheTTL
	if match := maxAgeRegex.FindStringSubmatch(resp.Header.Get("Cache-Control")); len(match) == 2 {
		if secs, err := strconv.Atoi(match[1]); err == nil && secs > 0 {
			ttl = time.Duration(secs) * time.Second
		}
	}

	v.mu.Lock()
	v.certs = parsed
	v.certsUntil = now.Add(ttl)
	v.mu.Unlock()
	return nil
}
