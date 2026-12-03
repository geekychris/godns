# cloudstack plugin

Serves cloud-stack's service registry as DNS. Configuration and deployment are
described in the top-level README.

## Records

Given zone `lab.hitorro.com` and service `web`:

- `A`/`AAAA web.svc.lab.hitorro.com`: healthy instances whose address is of that
  family, in smooth weighted round-robin order (weight <= 0 counts as 1).
  All are returned, capped at 8.
- `SRV _<app>._<transport>.web.svc.lab.hitorro.com`: per healthy instance, priority 0,
  weight = instance weight, port, target `<instance-id>.web.svc.lab.hitorro.com`
  (instance ID lowercased, characters outside `[a-z0-9-]` become `-`; falls back to the
  address). The target resolves (A/AAAA) to just that instance and is also in the
  additional section. An instance's `proto` decides what it answers: `tcp`/`udp`
  match any `_<app>` label on that transport; any other value (e.g. `http`)
  matches `_http._tcp`; empty means TCP, any app.
- `TXT web.svc.lab.hitorro.com`: `url=<url>` and `kind=<kind>`.
- Unknown service: NXDOMAIN. Known service with nothing to return: NOERROR, empty.
- Service names must be a single DNS label.

## Feed schema (ASSUMED)

The cloud-stack side is not part of this repository, so the wire format below is
an assumption. All decoding is in `decodeEvent` (`model.go`) and transport is
behind the `Feed` interface (`feed.go`), so adapting to the real schema is local.

`GET {url}/v1/registry/watch?revision=N` with `Authorization: Bearer <token>`,
response `200` streamed as NDJSON, one event per line:

```json
{"revision": 12, "type": "snapshot", "services": [ {SERVICE}, ... ]}
{"revision": 13, "type": "upsert",   "service": {SERVICE}}
{"revision": 14, "type": "delete",   "service": {"name": "web"}}
{"type": "resync"}
{"type": "ping"}
```

```json
SERVICE = {"name": "web", "kind": "http", "url": "http://web.lan:8080",
           "instances": [{"id": "web-1", "address": "10.0.0.5", "port": 8080,
                          "proto": "http", "weight": 1, "healthy": true}]}
```

Contract the plugin relies on:

- `revision=0` (or a revision the server cannot resume from) must yield a `snapshot`
  event first; a snapshot replaces the whole registry.
- `upsert`/`delete` revisions are contiguous. Any other revision than last+1 makes
  the plugin reconnect with `revision=0` (full resync). Replays of old revisions are ignored.
- `resync` makes the plugin do the same. `ping` is optional; unknown types are ignored.
- Malformed lines are skipped. Non-200 responses (401, 5xx) are errors and retried with
  jittered exponential backoff (1s to 30s).
- If the stream is completely silent for `max_staleness/2` the plugin reconnects
  (resuming from its revision), so pings are advisable on quiet registries.

## Staleness

Data counts as current while a stream is open. After a disconnect the last known
registry is served for `max_staleness`, measured from the moment contact was lost
(failed retries do not extend it); then `Lookup` returns `ErrStale` and the
server answers SERVFAIL. Before the first snapshot the plugin also returns `ErrStale`.
