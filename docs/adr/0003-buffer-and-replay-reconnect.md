# Reconnect via client-side buffer-and-replay, not a server-side pause/grace-period

Typical multiplayer designs pause a match, or hold a live "waiting to reconnect" state, when a player's connection drops. We rejected that here because rowing is a continuous physical activity: a racer mid-stroke on a physical machine has no reason to stop and fix their device, and a Race can't meaningfully pause for a real-time physical action anyway.

Instead, a dropped Connection never pauses the Race. The browser buffers Telemetry Samples locally and flushes the remaining samples one per WebSocket frame on reconnect, preserving their original elapsed time and `sampled_at`. It removes the submitted prefix after local socket sends, not after any server acknowledgement or persistence. The server does not buffer or replay missed events. A second tab/device attempting to join the same Race on the same server instance while a Connection is already active is rejected, not allowed to take over.
