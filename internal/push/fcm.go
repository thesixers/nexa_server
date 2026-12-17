package push

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

var ErrTokenUnregistered = errors.New("fcm token unregistered")

type IncomingCallPush struct {
	CallID         string
	CallerDeviceID string
	CallerPhone    string
	StreamType     string
}

type Sender interface {
	SendIncomingCall(ctx context.Context, token string, call IncomingCallPush) error
	SendCallCancelled(ctx context.Context, token, callID, callerDeviceID string) error
}

type NoopSender struct {
	logger *slog.Logger
}

func NewNoopSender(logger *slog.Logger) *NoopSender {
	return &NoopSender{logger: logger}
}

func (n *NoopSender) SendIncomingCall(_ context.Context, _ string, call IncomingCallPush) error {
	if n.logger != nil {
		n.logger.Warn("FCM disabled (no service account); skipping incoming_call push", "call_id", call.CallID)
	}
	return nil
}

func (n *NoopSender) SendCallCancelled(_ context.Context, _ string, callID, _ string) error {
	if n.logger != nil {
		n.logger.Warn("FCM disabled (no service account); skipping call_cancelled push", "call_id", callID)
	}
	return nil
}

type serviceAccount struct {
	ProjectID   string `json:"project_id"`
	PrivateKey  string `json:"private_key"`
	ClientEmail string `json:"client_email"`
	TokenURI    string `json:"token_uri"`
}

// FCMv1Sender sends high-priority data-only pushes directly over Firebase HTTP v1
// using a service-account JSON key and standard-library RS256 OAuth2 tokens.
type FCMv1Sender struct {
	projectID   string
	clientEmail string
	tokenURI    string
	privateKey  *rsa.PrivateKey
	httpClient  *http.Client

	mu          sync.Mutex
	accessToken string
	tokenExpiry time.Time
}

func NewFCMv1SenderFromFile(path string) (*FCMv1Sender, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read service account: %w", err)
	}
	var sa serviceAccount
	if err := json.Unmarshal(raw, &sa); err != nil {
		return nil, fmt.Errorf("parse service account: %w", err)
	}
	if sa.ProjectID == "" || sa.ClientEmail == "" || sa.PrivateKey == "" {
		return nil, errors.New("service account JSON missing project_id, client_email, or private_key")
	}
	if sa.TokenURI == "" {
		sa.TokenURI = "https://oauth2.googleapis.com/token"
	}

	key, err := parseRSAPrivateKey(sa.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("parse private key: %w", err)
	}

	return &FCMv1Sender{
		projectID:   sa.ProjectID,
		clientEmail: sa.ClientEmail,
		tokenURI:    sa.TokenURI,
		privateKey:  key,
		httpClient:  &http.Client{Timeout: 8 * time.Second},
	}, nil
}

func (f *FCMv1Sender) SendIncomingCall(ctx context.Context, token string, call IncomingCallPush) error {
	return f.sendDataMessage(ctx, token, map[string]string{
		"type":           "incoming_call",
		"callId":         call.CallID,
		"callerDeviceId": call.CallerDeviceID,
		"callerPhone":    call.CallerPhone,
		"streamType":     call.StreamType,
	})
}

func (f *FCMv1Sender) SendCallCancelled(ctx context.Context, token, callID, callerDeviceID string) error {
	return f.sendDataMessage(ctx, token, map[string]string{
		"type":           "call_cancelled",
		"callId":         callID,
		"callerDeviceId": callerDeviceID,
	})
}

func (f *FCMv1Sender) sendDataMessage(ctx context.Context, deviceToken string, data map[string]string) error {
	if strings.TrimSpace(deviceToken) == "" {
		return nil
	}

	bearer, err := f.getAccessToken(ctx)
	if err != nil {
		return err
	}

	payload := map[string]any{
		"message": map[string]any{
			"token": deviceToken,
			"data":  data,
			"android": map[string]any{
				"priority": "HIGH",
				"ttl":      "30s",
			},
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	endpoint := fmt.Sprintf("https://fcm.googleapis.com/v1/projects/%s/messages:send", f.projectID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := f.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode == http.StatusNotFound || strings.Contains(string(respBytes), "UNREGISTERED") {
		return ErrTokenUnregistered
	}
	return fmt.Errorf("fcm send status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
}

func (f *FCMv1Sender) getAccessToken(ctx context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.accessToken != "" && time.Now().Add(2*time.Minute).Before(f.tokenExpiry) {
		return f.accessToken, nil
	}

	jwtToken, err := f.buildSignedJWT(time.Now())
	if err != nil {
		return "", err
	}

	form := url.Values{}
	form.Set("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer")
	form.Set("assertion", jwtToken)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.tokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := f.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("oauth token exchange status %d: %s", resp.StatusCode, string(errBody))
	}

	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return "", err
	}
	if parsed.AccessToken == "" {
		return "", errors.New("empty access_token in oauth response")
	}

	f.accessToken = parsed.AccessToken
	f.tokenExpiry = time.Now().Add(time.Duration(parsed.ExpiresIn) * time.Second)
	return f.accessToken, nil
}

func (f *FCMv1Sender) buildSignedJWT(now time.Time) (string, error) {
	headerBytes, _ := json.Marshal(map[string]string{
		"alg": "RS256",
		"typ": "JWT",
	})
	claimsBytes, _ := json.Marshal(map[string]any{
		"iss":   f.clientEmail,
		"scope": "https://www.googleapis.com/auth/firebase.messaging",
		"aud":   f.tokenURI,
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
	})

	unsigned := base64.RawURLEncoding.EncodeToString(headerBytes) + "." +
		base64.RawURLEncoding.EncodeToString(claimsBytes)

	digest := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.privateKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}

	return unsigned + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func parseRSAPrivateKey(pemText string) (*rsa.PrivateKey, error) {
	normalized := strings.ReplaceAll(pemText, `\n`, "\n")
	block, _ := pem.Decode([]byte(normalized))
	if block == nil {
		return nil, errors.New("invalid PEM block")
	}

	if pkcs8, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if rsaKey, ok := pkcs8.(*rsa.PrivateKey); ok {
			return rsaKey, nil
		}
		return nil, errors.New("PKCS8 key is not RSA")
	}
	return x509.ParsePKCS1PrivateKey(block.Bytes)
}
