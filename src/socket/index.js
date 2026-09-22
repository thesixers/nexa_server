import pool from '../db/pool.js';

const onlineDevices = new Map();

export default function setupSocket(io) {
  io.on("connection", (socket) => {
    
    socket.on("register", ({ deviceId }) => {
      if (deviceId) {
        onlineDevices.set(deviceId, socket.id);
        socket.deviceId = deviceId; // attach to socket for cleanup
      }
    });

    socket.on("signal", async ({ to, from, signal, streamType }) => {
      const targetSocketId = onlineDevices.get(to);
      if (!targetSocketId) return; // Callee offline

      try {
        // Fetch caller's registered phone numbers
        const res = await pool.query('SELECT number FROM device_numbers WHERE device_id = $1', [from]);
        const callerPhones = res.rows.map(row => row.number);

        io.to(targetSocketId).emit("signal", {
          signal,
          Caller: { deviceId: from, phones: callerPhones, avatar: null },
          streamType,
        });
      } catch (error) {
        console.error("Signal DB Error:", error);
      }
    });

    socket.on("line_busy", ({ from, to }) => {
      const targetSocketId = onlineDevices.get(to);
      if (targetSocketId) {
        io.to(targetSocketId).emit("line_busy", { from });
      }
    });

    socket.on("call-rejected", ({ from, to }) => {
      const targetSocketId = onlineDevices.get(to);
      if (targetSocketId) {
        io.to(targetSocketId).emit("call-rejected", { from });
      }
    });

    socket.on("disconnect", () => {
      if (socket.deviceId) {
        onlineDevices.delete(socket.deviceId);
      }
    });
  });
}
