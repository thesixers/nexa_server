package ice

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"strings"
	"time"
)

const DefaultTTLSeconds = 3600

var DefaultSTUNURLs = []string{
	"stun:stun.l.google.com:19302",
	"stun:global.stun.twilio.com:3478",
}

type Server struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

type Response struct {
	ICEServers []Server `json:"ice_servers"`
	TTLSeconds int      `json:"ttl_seconds"`
}

type Provider struct {
	stunURLs     []string
	turnURLs     []string
	sharedSecret string
	ttl          time.Duration
}

func NewProvider(stunURLs, turnURLs []string, sharedSecret string, ttlSeconds int) *Provider {
	cleanedSTUN := cleanURLs(stunURLs)
	if len(cleanedSTUN) == 0 {
		cleanedSTUN = append([]string(nil), DefaultSTUNURLs...)
	}
	cleanedTURN := cleanURLs(turnURLs)
	if ttlSeconds <= 0 {
		ttlSeconds = DefaultTTLSeconds
	}
	return &Provider{
		stunURLs:     cleanedSTUN,
		turnURLs:     cleanedTURN,
		sharedSecret: strings.TrimSpace(sharedSecret),
		ttl:          time.Duration(ttlSeconds) * time.Second,
	}
}

func (p *Provider) TURNEnabled() bool {
	return len(p.turnURLs) > 0 && p.sharedSecret != ""
}

// Build generates STUN servers plus optional time-limited TURN REST API
// HMAC-SHA1 credentials (compatible with coturn's use-auth-secret).
func (p *Provider) Build(deviceID string, now time.Time) Response {
	servers := make([]Server, 0, 2)
	servers = append(servers, Server{
		URLs: append([]string(nil), p.stunURLs...),
	})

	if p.TURNEnabled() {
		expiry := now.UTC().Add(p.ttl).Unix()
		user := strings.TrimSpace(deviceID)
		if user == "" {
			user = "nexa"
		}
		username := fmt.Sprintf("%d:%s", expiry, user)
		mac := hmac.New(sha1.New, []byte(p.sharedSecret))
		_, _ = mac.Write([]byte(username))
		credential := base64.StdEncoding.EncodeToString(mac.Sum(nil))

		servers = append(servers, Server{
			URLs:       append([]string(nil), p.turnURLs...),
			Username:   username,
			Credential: credential,
		})
	}

	return Response{
		ICEServers: servers,
		TTLSeconds: int(p.ttl.Seconds()),
	}
}

func cleanURLs(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		trimmed := strings.TrimSpace(v)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
