# Nexa Server (Go)

High-performance Go backend for **Nexa**, handling device identity registration, E.164 phone number lookup against **PostgreSQL**, and native **WebSocket** WebRTC signaling.

## Endpoints

- `GET /health` — Health + PostgreSQL readiness check
- `POST /device/register` — Register `device_id`, `hashed_secret` (SHA-256 hex), optional `fcm_token`, and stage initial SIM numbers (`ON CONFLICT DO NOTHING`, auto-reactivates inactive SIMs previously claimed by the same device)
- `GET /device/numbers` *(auth)* — Return the authenticated device's own claimed/unclaimed active/inactive number slots and `is_verified` status
- `POST /device/update-numbers` *(auth)* — Stage/reactivate detected SIMs and soft-flag removed SIMs as `sim_status='inactive'` (history preserved)
- `POST /device/push-token` *(auth)* — Save/refresh the device's FCM token
- `DELETE /device/number` *(auth)* — Soft-flag a number owned by the authenticated device as `inactive`
- `POST /verify/firebase` *(auth)* — Verify a Firebase Phone Auth RS256 ID token and claim/reclaim ownership in `staging` (supports `replace_number` when replacing an active slot at the 2-number limit)
- `GET /lookup?numbers=+234...,+1...` *(auth + verified)* — Batch lookup against `status='claimed' AND sim_status='active'` (`403` `verification_required` until device has >=1 active verified number)
- `GET /ice-servers` *(auth)* — Returns STUN servers plus time-limited HMAC-SHA1 TURN REST credentials (`Cache-Control: no-store`)
- `POST /call/reject` *(auth)* — Reject an incoming buffered call from notification actions without opening a WebSocket
- `GET /ws` *(auth)* — Native WebSocket signaling (`signal`, `claim_call`, `call-cancelled`, `line_busy`, `call-rejected`) with 30s pending-call buffer and high-priority FCM HTTP v1 wakeups

Requests work both at root (`/lookup`) and under `BASE_PATH` (`/nexa/lookup`, configurable via `BASE_PATH`).

## Authentication Headers

Protected REST routes and `/ws` require:
- `x-device-id`: Device ID
- `x-secret`: Raw device secret (verified in constant time against stored `SHA256(secret)`)
- `x-timestamp`: Unix epoch milliseconds (`±30s` replay protection window)

## Configuration (`.env`)

```env
PORT=3000
BASE_PATH=/nexa

PGUSER="genesix"
PGHOST="127.0.0.1"
PGPORT="5432"
PGDATABASE="nexa"
PGPASSWORD="your_password"
FIREBASE_SERVICE_ACCOUNT_PATH="/path/to/firebase-service-account.json"

# Optional STUN/TURN relay (must match coturn static-auth-secret)
STUN_URLS="stun:stun.l.google.com:19302,stun:global.stun.twilio.com:3478"
TURN_URLS="turn:turn.example.com:3478?transport=udp,turn:turn.example.com:3478?transport=tcp,turns:turn.example.com:5349?transport=tcp"
TURN_SHARED_SECRET="replace_with_long_random_secret"
TURN_TTL_SECONDS="3600"
# Optional override (defaults to project_id inside FIREBASE_SERVICE_ACCOUNT_PATH)
FIREBASE_PROJECT_ID=""
TRUST_PROXY="false"
```

(`DATABASE_URL` is also supported as an alternative to `PG*` variables. Set `TRUST_PROXY="true"` only behind a reverse proxy like Nginx/Caddy that overwrites `X-Forwarded-For`.)

## Deploying TURN (`coturn`)

1. Copy [deploy/coturn/turnserver.conf.example](deploy/coturn/turnserver.conf.example) to `deploy/coturn/turnserver.conf` and set `realm`, `external-ip`, TLS certs (optional for `turns://`), and `static-auth-secret`.
2. Open firewall ports: `3478/udp`, `3478/tcp`, `5349/tcp` (if TLS enabled), and `49152-65535/udp`.
3. Run `docker compose -f deploy/coturn/docker-compose.yml up -d`.
4. Set matching `TURN_URLS` and `TURN_SHARED_SECRET` in `.env` and restart `nexa-server`.

## Running & Testing

```bash
go test ./...
go run ./cmd/server
```
