import crypto from 'crypto';
import pool from '../db/pool.js';

export async function authInterceptor(req, res) {
  const deviceId = req.headers['x-device-id'];
  const secret = req.headers['x-secret'];
  const timestamp = parseInt(req.headers['x-timestamp'], 10);

  if (!deviceId || !secret || !timestamp) {
    return res.unauthorized({ success: false, error: 'Missing authentication headers' });
  }

  // Replay protection (30s window)
  const now = Date.now();
  if (Math.abs(now - timestamp) > 30000) {
    return res.unauthorized({ success: false, error: 'Request expired' });
  }

  // Lookup device
  const result = await pool.query('SELECT hashed_secret FROM devices WHERE device_id = $1', [deviceId]);
  if (result.rows.length === 0) {
    return res.unauthorized({ success: false, error: 'Device not found' });
  }

  const { hashed_secret } = result.rows[0];

  // Verify secret
  const requestHash = crypto.createHash('sha256').update(secret).digest('hex');
  if (requestHash !== hashed_secret) {
    return res.unauthorized({ success: false, error: 'Invalid secret' });
  }

  // Attach deviceId to request for downstream handlers
  req.deviceId = deviceId;
}
