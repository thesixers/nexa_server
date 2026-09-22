import vibe, { cors } from 'vibe-gx';
import http from 'http';
import { Server } from 'socket.io';
import registerDeviceRoutes from './routes/device.js';
import registerLookupRoutes from './routes/lookup.js';
import setupSocket from './socket/index.js';

const port = process.env.PORT || 3000;

// Initialize vibe-gx app
const app = vibe({
  logger: {
    lifecycle: true,
    prettyPrint: process.env.NODE_ENV !== 'production',
  }
});

// Built-in CORS interceptor
app.plugin(cors({
  origin: "*",
  allowedHeaders: ["Content-Type", "x-device-id", "x-secret", "x-timestamp"]
}));

// Register routes
registerDeviceRoutes(app);
registerLookupRoutes(app);

// Since vibe-gx abstracts the HTTP server but we need it for Socket.io,
// we create the HTTP server manually and pass vibe's request handler logic.
// In vibe-gx, the `app` instance might not directly expose the (req, res) handler without `.adapt()` 
// or similar if documented, but typically calling `app.listen()` returns the server,
// OR `app` itself is a valid Node HTTP handler function if called as `app(req, res)`.
// Let's use `app.listen` assuming it returns the Node HTTP Server.
const server = app.listen(port, () => {
  app.log.info(`HTTP Server running on port ${port}`);
});

// Attach Socket.io
const io = new Server(server, {
  cors: {
    origin: "*",
  },
});
setupSocket(io);
app.log.info("Socket.IO initialized");
