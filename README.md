# Nexa Server (Go)

High-performance Go backend for **Nexa**, handling device identity registration, E.164 phone number lookup against **PostgreSQL**, and native **WebSocket** WebRTC signaling.

## Endpoints

- `GET /health` — Health + PostgreSQL readiness check
- `POST /device/register` — Register `device_id`, `hashed_secret` (SHA-256 hex), `numbers[]`, and optional `fcm_token` (last-device-wins)
- `POST /device/update-numbers` *(auth)* — Replace active numbers for the authenticated device
- `POST /device/push-token` *(auth)* — Save/refresh the device's FCM token
- `DELETE /device/number` *(auth)* — Remove a number owned by the authenticated device
- `GET /lookup?numbers=+234...,+1...` *(auth)* — Batch lookup returning `{ "results": { "+234...": "device_id", "+1...": null } }`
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
```

(`DATABASE_URL` is also supported as an alternative to `PG*` variables.)

## Running & Testing

```bash
go test ./...
go run ./cmd/server
```
