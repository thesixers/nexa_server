CREATE TABLE IF NOT EXISTS devices (
  device_id   TEXT PRIMARY KEY,
  hashed_secret TEXT NOT NULL,
  created_at  TIMESTAMPTZ DEFAULT now()
);

CREATE TABLE IF NOT EXISTS device_numbers (
  number      TEXT PRIMARY KEY,   -- E.164, globally unique (last-device-wins)
  device_id   TEXT NOT NULL REFERENCES devices(device_id) ON DELETE CASCADE,
  registered_at TIMESTAMPTZ DEFAULT now()
);
