import pool from '../db/pool.js';
import { authInterceptor } from '../interceptors/auth.js';

export default function registerDeviceRoutes(app) {
  
  // POST /device/register (No auth)
  app.post('/device/register', async (req, res) => {
    const { device_id, hashed_secret, numbers } = req.body;
    
    if (!device_id || !hashed_secret || !Array.isArray(numbers)) {
      return res.status(400).json({ success: false, error: 'Invalid body format' });
    }

    const client = await pool.connect();
    try {
      await client.query('BEGIN');
      
      // Upsert device
      await client.query(
        `INSERT INTO devices (device_id, hashed_secret)
         VALUES ($1, $2)
         ON CONFLICT (device_id) DO UPDATE SET hashed_secret = EXCLUDED.hashed_secret`,
        [device_id, hashed_secret]
      );

      // Upsert numbers (last-device-wins)
      for (const number of numbers) {
        await client.query(
          `INSERT INTO device_numbers (number, device_id)
           VALUES ($1, $2)
           ON CONFLICT (number) DO UPDATE SET device_id = EXCLUDED.device_id`,
          [number, device_id]
        );
      }

      await client.query('COMMIT');
      return { success: true };
    } catch (error) {
      await client.query('ROLLBACK');
      return res.serverError(error);
    } finally {
      client.release();
    }
  });

  // POST /device/update-numbers (Auth required)
  app.post('/device/update-numbers', { intercept: authInterceptor }, async (req, res) => {
    const { numbers } = req.body;
    const device_id = req.deviceId;

    if (!Array.isArray(numbers)) {
      return res.status(400).json({ success: false, error: 'Invalid body format: expected numbers array' });
    }

    const client = await pool.connect();
    try {
      await client.query('BEGIN');
      
      // Upsert the provided numbers to this device
      for (const number of numbers) {
        await client.query(
          `INSERT INTO device_numbers (number, device_id)
           VALUES ($1, $2)
           ON CONFLICT (number) DO UPDATE SET device_id = EXCLUDED.device_id`,
          [number, device_id]
        );
      }

      // Delete any numbers owned by this device that are not in the new list
      if (numbers.length > 0) {
        await client.query(
          `DELETE FROM device_numbers WHERE device_id = $1 AND number != ALL($2)`,
          [device_id, numbers]
        );
      } else {
        await client.query(`DELETE FROM device_numbers WHERE device_id = $1`, [device_id]);
      }

      await client.query('COMMIT');
      return { success: true };
    } catch (error) {
      await client.query('ROLLBACK');
      return res.serverError(error);
    } finally {
      client.release();
    }
  });

  // DELETE /device/number (Auth required)
  app.del('/device/number', { intercept: authInterceptor }, async (req, res) => {
    const { number } = req.body;
    const device_id = req.deviceId;

    if (!number) {
      return res.status(400).json({ success: false, error: 'Missing number in body' });
    }

    try {
      await pool.query(
        'DELETE FROM device_numbers WHERE number = $1 AND device_id = $2',
        [number, device_id]
      );
      return { success: true };
    } catch (error) {
      return res.serverError(error);
    }
  });
}
