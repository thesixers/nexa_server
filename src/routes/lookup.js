import pool from '../db/pool.js';
import { authInterceptor } from '../interceptors/auth.js';

export default function registerLookupRoutes(app) {
  
  // GET /lookup?numbers=+234...,+1... (Auth required)
  app.get('/lookup', { intercept: authInterceptor }, async (req, res) => {
    const queryNumbers = req.query.numbers;
    
    if (!queryNumbers) {
      return { results: {} };
    }

    const numbers = queryNumbers.split(',').map(n => n.trim());
    if (numbers.length === 0) return { results: {} };

    try {
      const result = await pool.query(
        'SELECT number, device_id FROM device_numbers WHERE number = ANY($1)',
        [numbers]
      );

      const dbMap = new Map();
      for (const row of result.rows) {
        dbMap.set(row.number, row.device_id);
      }

      const results = {};
      for (const number of numbers) {
        results[number] = dbMap.get(number) || null;
      }

      return { results };
    } catch (error) {
      return res.serverError(error);
    }
  });

}
