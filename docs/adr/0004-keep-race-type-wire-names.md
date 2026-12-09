# Keep race-type wire names when renaming the domain term to Preset

Use **Preset** in the domain and UI, but keep these HTTP identifiers unchanged:

| Identifier | Wire role |
| --- | --- |
| `race_type_id` | Form field for the selected Preset, for example when creating a room, changing its Preset, or using quick match. |
| `race_type` | Query parameter for selecting the Preset on the leaderboard. |
| `POST /rooms/{id}/race-type` | Route for changing a room's Preset. |

The rename is a terminology change, not an HTTP contract change. Keeping these names lets callers outside the newly deployed app keep working: bookmarked `/leaderboard?race_type=…` links still select the Preset, and forms opened before a deploy can still submit their existing field names and URLs afterward.
