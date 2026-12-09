# Race architecture

[Repository package map](../CLAUDE.md#key-packages) · [Domain glossary](../CONTEXT.md)

## Room and race lifecycle

```mermaid
flowchart TD
    Multi[Multiplayer room created] --> Waiting[waiting]
    Waiting -->|Toggle Ready or leave with others remaining| Waiting
    Waiting -->|Last participant leaves| Dissolved[dissolved]
    Waiting -->|Host starts with 2–8 participants and all guests Ready| Counting[counting_down]
    Solo[Solo time trial or warmup created] --> Counting
    Counting --> Equipment[Wait for equipment and drop unready racers at timeout]
    Equipment -->|No racers remain| Dissolved
    Equipment -->|Racers remain| Countdown[Reassign host if needed, then wait out scheduled countdown]
    Counting -->|Reset multiplayer countdown| Waiting
    Counting -->|Reset solo countdown| Dissolved
    Countdown -->|Create race if still counting_down| Progress[in_progress]
    Progress -->|Seed participants| Racing[Participant: racing]
    Racing -->|Distance target reached at settlement| Finisher[Participant: finished]
    Racing -->|Distance race: stale or unfinished at settlement| DNF[Participant: dnf]
    Racing -->|Warmup clock expires| Finisher
    Progress -->|Finalize race and room| Finished[finished]
```

**Lobby readiness** is a guest's Ready flag, not a signal from connected equipment. In `waiting`, participants can toggle readiness, the host can kick a non-Ready guest, and if the host leaves, the earliest-joined remaining participant becomes host (`GetRemainingRoomParticipant` orders by `joined_at`, then `id`). An empty lobby dissolves. Resetting a multiplayer countdown clears the scheduled start and equipment readiness; solo activities have no lobby to return to. See [`RoomService`](../internal/app/room_service.go) and [lobby operations](../internal/app/room_lobby.go).

**Equipment readiness comes first.** `RaceService.Begin` waits for equipment readiness (up to 60 seconds by default) while the room is already `counting_down`. It removes unready racers and dissolves the room if none are left. With a remaining roster, it makes the earliest-joined remaining participant host if the host was dropped, sets `RaceStartsAt`, and waits for the scheduled countdown (10 seconds by default). It then claims the room's transition to `in_progress` and creates the race and its `racing` participants in one transaction. See [`RaceService`](../internal/app/race_service.go) and the [race queries](../db/queries/races.sql).

**Settlement.** `RaceService.Run` normally polls once per second. In a distance race (multiplayer or time trial), the run loop finalizes when every participant has already settled, has a sample at or beyond the target, or is stale. Stale means more than 30 seconds by default since the latest sample, or since race start if no sample has arrived. Reaching the target gives a finisher their target-sample time; a stale racer below target can be marked DNF before final settlement, and a racer still short of the target at finalization is marked DNF. DNF does not delete telemetry. A warmup ends at its scheduled duration, not at a distance target or staleness threshold. It records the full duration for finishers and never marks anyone DNF. Finalization moves both race and room to finished; when the run loop finalizes, it commits before publishing the `finished` event.

## Telemetry path

```mermaid
flowchart LR
    PM5[PM5 via Web Bluetooth] --> Browser[Race page: decode and timestamp sample]
    Mock[Dev mock PM5] --> Browser
    Browser --> Buffer[Browser sample buffer]
    Buffer -->|One sample per frame while open| Socket[Authenticated WebSocket on instance A]
    Buffer -->|Socket closed: retain unsent frames| Reconnect[Browser reconnects with backoff]
    Reconnect -->|On open: flush with original timestamps| Buffer
    Socket --> Ingest[RaceService.Ingest]
    Ingest -->|Commit sample| DB[(Postgres)]
    Ingest -->|After commit: publish| Valkey["Valkey: race:&lt;id&gt;"]
    Valkey --> Local[Write pump on instance A]
    Valkey --> Remote[Write pump on instance B]
    Local --> LocalRacer[Connected racer]
    Remote --> RemoteRacer[Connected racer on another instance]
```

1. **Browser.** [`app.js`](../web/static/js/app.js) decodes PM5 notifications from Web Bluetooth or the dev mock, then creates and timestamps samples. [`race.mjs`](../web/static/js/race.mjs) starts and stops the race stream. The client uses the page's host and connects to `GET /races/{id}/ws` over `ws` or `wss`.
2. **WebSocket.** The [handler](../internal/http/handlers/race_ws.go) rejects authenticated nonparticipants with 403 and duplicate active connections for the same race and racer on that instance with 409. After accepting the upgrade it subscribes to the race channel, then sends the roster as the first frame before starting the read and write pumps. The read pump sends a sample without a message type to `Ingest` and a `monitor` frame to `RecordMonitor`. Race ID and user identity come from the connection, not the payload. An `Ingest` error closes the socket with 1011.
3. **Storage and fan-out.** `Ingest` locks the race, drops samples once it's finished, and otherwise inserts with the original client `sampled_at`. It commits before publishing, so a broadcast failure does not undo an insert. The [Valkey broadcaster](../internal/realtime/valkey.go) publishes to `race:<id>`; each connection subscribes through its own instance and the write pump forwards the subscribed events to the browser. Valkey's Go adapter forwards through an unbuffered channel; the [test fake](../internal/realtime/fake.go) has a 16-slot buffer per subscriber and drops messages when full.

See [ADR 0001: WebSocket telemetry](adr/0001-websocket-for-race-telemetry.md) and [ADR 0002: distributed broadcast](adr/0002-distributed-broadcast-from-day-one.md).

### Reconnect

The race keeps running when a connection drops. The browser keeps collecting samples in its in-memory buffer, which has no application-level cap. The reconnect delay starts at 1 second, doubles up to 30 seconds, and resets when the socket opens. On open the browser submits the buffered samples in order, one per frame, with their original `sampled_at` values.

If a flush is interrupted, the browser removes only the prefix whose `WebSocket.send()` calls returned without throwing, retaining the rest for the next flush. Removal means local submission, not server acknowledgement or persistence. Neither the app server nor Valkey replays missed events; replay here means only the browser submitting its remaining samples. See [ADR 0003: reconnect](adr/0003-buffer-and-replay-reconnect.md) and the [Connection entry in the domain glossary](../CONTEXT.md).

## Concept2 result posting

When Concept2 integration is configured, distance-race settlement enqueues one Logbook post per eligible finisher in the same transaction that finishes the race. An eligible finisher has a Concept2 connection with auto-post enabled; unconnected racers and DNF participants are excluded. Warmups never enqueue results. The `finished` broadcast happens after commit: it is neither a trigger for enqueue nor a sign that a Logbook post succeeded.

[`cmd/app`](../cmd/app/main.go) starts [`Concept2Service.RunPoster`](../internal/app/concept2_service.go) when the integration is enabled. It checks for due posts immediately and then every 30 seconds, leasing pending rows according to the [Concept2 queries](../db/queries/concept2.sql). Transient failures, such as rate limiting or a Logbook server error, are rescheduled with capped exponential backoff; permanent failures are marked failed. A connection flagged as needing authorization again is still eligible at enqueue time, but its pending posts aren't claimed until the user reconnects. Turning auto-post off deletes the user's pending posts in the same statement ([`SetConcept2AutoPost`](../db/queries/concept2.sql)), and so does disconnecting; posted and failed rows are kept. Turning auto-post back on never back-posts: only races finalized afterwards are queued. The poster re-checks each claimed post just before sending, so a post deleted after its claim is not sent.
