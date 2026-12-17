CREATE TABLE IF NOT EXISTS devices (
  device_id      TEXT PRIMARY KEY,
  hashed_secret  TEXT NOT NULL,
  fcm_token      TEXT,
  fcm_updated_at TIMESTAMPTZ,
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE devices ADD COLUMN IF NOT EXISTS fcm_token TEXT;
ALTER TABLE devices ADD COLUMN IF NOT EXISTS fcm_updated_at TIMESTAMPTZ;

CREATE TABLE IF NOT EXISTS device_numbers (
  number        TEXT PRIMARY KEY,
  device_id     TEXT NOT NULL REFERENCES devices(device_id) ON DELETE CASCADE,
  registered_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_device_numbers_device_id ON device_numbers(device_id);
