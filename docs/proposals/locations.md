# Manual machine locations

[Machine records](../architecture/data-architecture.md) already carry the
location fields. The map reads the IP lookup and can display an override.
The proposed change is to let an operator set or clear it.

## Proposed commands

```
POST /api/v1/inference-nodes/set-location
POST /api/v1/control-plane-nodes/set-location
permission: inference-nodes:write

{"inference_node_id": "...", "location_mode": "manual",
 "latitude": 47.37, "longitude": 8.54}
{"inference_node_id": "...", "location_mode": "automatic"}
```

- `manual` needs both coordinates and stores them; `automatic` clears them.
- IP geolocation keeps running in `manual` mode, so switching back answers at once.
- On the page: "Set location" in the marker's menu, with coordinates typed or a
  click on the map; "Use location from IP address" goes back to `automatic`.
- Every change is audited with the key it was made with.
