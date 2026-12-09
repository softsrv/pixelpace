# Race architecture

[Repository package map](../CLAUDE.md#key-packages) · [Domain glossary](../CONTEXT.md)

## Room and race lifecycle

```mermaid
flowchart TD
    Multi[Multiplayer room created] --> Waiting[waiting]
    Waiting -->|Guests toggle Ready; participants can leave| Waiting
    Waiting -->|Last participant leaves| Dissolved[dissolved]
    Waiting -->|Host starts with 2–8 participants and all guests Ready| Counting[counting_down]
    Solo[Solo time trial or warmup created] --> Counting
    Counting --> Equipment[Wait for equipment; drop unready racers at timeout]
    Equipment -->|No racers remain| Dissolved
    Equipment -->|Racers remain| Countdown[Reassign host if needed; schedule and wait out countdown]
    Counting -->|Reset multiplayer countdown| Waiting
    Counting -->|Reset solo countdown| Dissolved
    Countdown -->|Room still counting_down; create race| Progress[in_progress]
    Progress -->|Seed participants| Racing[Participant: racing]
    Racing -->|Distance target reached at settlement| Finisher[Participant: finished]
    Racing -->|Distance race: stale or unfinished at settlement| DNF[Participant: dnf]
    Racing -->|Warmup clock expires| Finisher
    Progress -->|Finalize race and room| Finished[finished]
```

**Lobby readiness** is a guest's Ready flag, not a signal from connected equipment. In `waiting`, participants can toggle readiness, the host can kick a non-Ready guest, and if the host leaves, a random remaining participant becomes host. An empty lobby dissolves. Resetting a multiplayer countdown clears the scheduled start and equipment readiness; solo activities have no lobby to return to. See [`RoomService`](../internal/app/room_service.go) and [lobby operations](../internal/app/room_lobby.go).

**Equipment readiness comes first.** `RaceService.Begin` waits for equipment readiness (up to 60 seconds by default) while the room is already `counting_down`. It removes unready racers and dissolves the room if none are left. With a remaining roster, it replaces a dropped host if needed, sets `RaceStartsAt`, and waits for the scheduled countdown (10 seconds by default). It then claims the room's transition to `in_progress` and creates the race and its `racing` participants in one transaction. See [`RaceService`](../internal/app/race_service.go) and the [race queries](../db/queries/races.sql).

**Settlement.** `RaceService.Run` normally polls once per second. In a distance race (multiplayer or time trial), the run loop finalizes when every participant has already settled, has a sample at or beyond the target, or is stale. Stale means more than 30 seconds by default since the latest sample, or since race start if no sample has arrived. Reaching the target gives a finisher their target-sample time; a stale racer below target can be marked DNF before final settlement, and a racer still short of the target at finalization is marked DNF. DNF does not delete telemetry. A warmup ends at its scheduled duration, not at a distance target or staleness threshold. It records the full duration for finishers and never marks anyone DNF. Finalization moves both race and room to finished; when the run loop finalizes, it commits before publishing the `finished` event.
