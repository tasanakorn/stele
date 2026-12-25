# PRD-028 — Statusline telemetry: throttled session quota/cost publish to the stylos mesh

- **Status:** Implemented v0.21.0
- **Target version:** workspace v0.21.0 (minor — additive, no migration)
- **Scope:** `apps/steop/cmd_statusline.go` (throttle gate + telemetry emit on the render path), `apps/steop/internal/client/` (new `telemetry.go` RPC), `apps/steop/internal/store/` (throttle timestamp via the existing storage KV), `apps/stele/crates/stele-server/src/steop_api.rs` (new `steop.telemetry` handler + router state struct), `apps/stele/crates/stele-server/src/stylos_module.rs` (telemetry publish key + helper), `docs/stele/http-api.md`, `docs/steop/DESIGN.md`, `docs/README.md`, lock-step version bumps (`apps/stele/Cargo.toml`, `apps/steop/version.go`, `plugins/stele/.claude-plugin/plugin.json`, `plugins/steop/.claude-plugin/plugin.json`)
- **Author:** Tasanakorn (design) + Claude Code (PRD authoring)

> **Builds on [PRD-022](prd-022-stylos-in-stele-server.md) (v0.17.0) and [PRD-027](prd-027-postal-mailbox.md) (v0.20.0).** PRD-022 embedded a long-lived zenoh peer inside stele-server under `stylos/{realm}/stele/{instance}/*` and published a `heartbeat` leaf; PRD-027 added the `mailbox/*` queryables on that same session. This PRD adds one more **publish-only** leaf — `telemetry/{session_id}` — fed by a new `steop.telemetry` REST RPC, so the steop Go client (which has no zenoh) can place session quota/cost telemetry onto the mesh through the host's existing node.

> **Implementation status (v0.21.0).** Landed as specified. The `steop_api` router now carries a `SteopState { db, stylos }` (the six existing handlers moved to it mechanically); `steop.telemetry` validates `session_id` as a UUID and calls `StylosStatusSource::publish_telemetry`, which `put`s the verbatim body under `…/telemetry/{session_id}` with `CongestionControl::Drop`. The statusline emits after rendering, gated by a per-session `telemetry:last_publish` timestamp in `steop_storage_session` (10 s), via `client.Telemetry` on a 500 ms context timeout. (The throttle was 30 s up to steop v0.22.1 and is 10 s since v0.22.2, for fresher quota/cost; it is a single constant.) One deviation from §4.3: the request omits `instance` — the server's own `instance` is authoritative for the key, so a client-supplied value would be redundant and potentially wrong. Verified by curl smoke test (204 on valid UUID + live mesh, 400 on bad/missing `session_id`, 501 when `stylos` is absent); `steop.notify` still returns its prior code, confirming the state refactor is behaviour-preserving. **Pending validation:** a mesh subscriber actually reading the `telemetry/*` values (no consumer ships in this PRD — §2).

---

## 1. Goals

1. **Publish per-session telemetry to the stylos mesh.** Each statusline render carries quota (`rate_limits.five_hour` + `seven_day`), `cost`, `context_window`, and session identity. This PRD lands that snapshot on the mesh at `stylos/{realm}/stele/{instance}/telemetry/{session_id}`, sourced from the **statusline** payload — the only Claude Code surface that delivers `rate_limits` and `cost` at all.
2. **The server publishes on behalf of the client.** steop POSTs a new `steop.telemetry` RPC; stele-server `put`s to the mesh using its existing per-host zenoh session. The Go binary never opens a zenoh peer — identity, transport, and lifecycle are inherited from the node that already runs heartbeat + mailbox.
3. **Throttle at the origin.** The statusline fires after every assistant message (debounced ~300 ms); a render-frequency publish would flood the mesh. A local gate collapses publishes to **at most one per 10 s per session**.
4. **Never delay rendering.** Telemetry is best-effort and off the critical path: it fires only when the throttle gate passes, uses a tight timeout, and swallows every error. A down server or disabled mesh leaves the statusline output byte-for-byte unchanged.

## 2. Non-goals

- **No consumer in this PRD.** This is publish-only — nothing subscribes to `telemetry/*` yet, exactly as `heartbeat` shipped (PRD-022) before its listener arrived (PRD-027 §4.9). Aggregation, dashboards, and a `stele telemetry` CLI are deferred.
- **No new persistence.** The telemetry snapshot is an ephemeral zenoh `put` (last-value, `CongestionControl::Drop`); neither end writes it to SQLite. The **only** new persisted state is the per-session throttle timestamp in steop's local store.
- **No Stop-hook trigger.** The turn-end `Stop` hook is the intuitive place, but its `HookInput` carries no quota/cost fields (§3.1). The data lives only on the statusline payload, so the publish originates there.
- **No statusline output change.** Line 1 / line 2 rendering is untouched; telemetry is a side-effect, not a new segment.
- **No stylos crate changes.** Reuses `session.put(...)` on the existing `stylos::open_session` peer (pinned tag v0.2.1). `github.com/tasanakorn/stylos` is untouched.
- **No new auth/ACL/TLS.** Inherits the PRD-022/PRD-023 transport posture. The RPC carries no identity beyond the payload it forwards.

## 3. Background & Motivation

### 3.1 Current state

- **The statusline already parses everything we want, then throws it away.** Claude Code pipes a session-metadata JSON object to `steop statusline` on stdin after each assistant message, debounced ~300 ms (`docs/claude-code-integration.md` §4). It is decoded into `Session` (`apps/steop/cmd_statusline_line1.go:20-54`): `Model`, `Workspace`, `ContextWindow{UsedPercentage, ContextWindowSize}`, `RateLimits{FiveHour, SevenDay}` each `{UsedPercentage, ResetsAt}`, and `Cost{TotalCostUSD}`. The struct is used purely to render two ANSI lines (`formatStatuslineLine1`) and is then discarded when the process exits.
- **`rate_limits` and `cost` exist nowhere else.** Per the field-availability table (`docs/claude-code-integration.md` §4): `rate_limits` is delivered only on Pro/Max plans after the first API response; `cost` only on API-billed plans. Neither is present in any hook's stdin payload.
- **The turn-end hook is data-blind.** `HandleStop` (`apps/steop/internal/hooks/stop.go`) fires `steop.notify` and clears phase state, but its `HookInput` (`internal/hooks/input.go:9-31`) has no token/quota/cost fields.
- **The mesh is live and one node per host.** stele-server opens a zenoh session (PRD-022) and publishes `stylos/{realm}/stele/{instance}/heartbeat` via `session.put(key, bytes).encoding(APPLICATION_OCTET_STREAM).congestion_control(Drop)` (`stylos_module.rs:241-262`). `StylosStatusSource` (`stylos_module.rs:56-65`) owns `session: Arc<zenoh::Session>`, `realm`, and `instance` — the three things a telemetry `put` needs.
- **The steop RPC router holds only the DB.** `steop_api::router(pool)` builds with `.with_state(db)` (`steop_api.rs:16-27`); none of its handlers can reach the zenoh session. The session is reachable only from `AppState.stylos: Option<Arc<StylosStatusSource>>` in the **other** router (`api.rs:19`), assembled at `main.rs:122` from a shared `Arc<RwLock<Option<Arc<StylosStatusSource>>>>` (`main.rs:32`).
- **steop is HTTP-only.** The Go client (`internal/client/client.go`) is a thin `net/http` JSON-RPC caller (`c.rpc("steop.<method>", ...)`); it has no zenoh dependency and must not gain one.

### 3.2 Why publish from the statusline, not the Stop hook

The natural mental model is "emit telemetry when the turn ends." But turn-end is the `Stop` hook, and `Stop` never sees quota or cost — only the statusline payload does (§3.1). Rather than reconstruct quota from the transcript (the JSONL has per-message token `usage` but **not** the plan-level `rate_limits` windows, which are server-computed), the publish originates where the data is already parsed. The cost is that the statusline fires far more often than once per turn; §4.2's throttle absorbs that.

**Alternative considered:** have the statusline cache `rate_limits`/`cost` into the local store on each render, and let the `Stop` hook read the cache and publish. Rejected: it splits one concern across two processes and a DB round-trip for no benefit — the statusline already holds fresh data and already runs at turn boundaries (and between them), so a throttle on the statusline path covers turn-end without the hand-off.

### 3.3 Why the server publishes on behalf of the client

steop has no zenoh peer and should not grow one — opening a transient session per render is prohibitively slow, and a long-lived one duplicates the node the host already runs. stele-server, by contrast, holds a warm mesh session with a stable `instance` identity. A thin `steop.telemetry` RPC lets steop hand the snapshot to that node over the loopback REST surface it already uses for `steop.notify`, and the node places it on the mesh under the same identity as its heartbeat and mailbox. One peer per host, one identity, one lifecycle.

## 4. Design

### 4.1 End-to-end flow

```
Claude Code ──stdin JSON──▶ steop statusline (render path)
                               │  1. render line1/line2 (unchanged, always)
                               │  2. throttle gate (§4.2): pass at most 1/10s/session
                               │  3. POST /api/v1/steop/steop.telemetry  (tight timeout, §4.6)
                               ▼
                          stele-server steop_api
                               │  4. steop.telemetry handler (§4.3)
                               ▼
                          zenoh session.put (§4.5)
                               ▼
            stylos/{realm}/stele/{instance}/telemetry/{session_id}
```

The render (step 1) is unconditional and synchronous. Steps 2–3 are a best-effort tail: a closed throttle gate or any failure short-circuits without touching stdout.

### 4.2 Throttle gate at the origin

The statusline persists a per-session "last published" Unix timestamp in steop's local store via the existing storage KV (`internal/store`, the same surface PRD-005 uses), keyed `telemetry:last_publish` under the session's identity. On each render:

1. `OpenIfExists` the local DB. If absent (`db == nil`), **skip** publishing — never cold-create the DB for telemetry alone (mirrors the statusline status path, `cmd_statusline.go:127`).
2. Read `telemetry:last_publish`. If `now - last < 10s`, skip.
3. Otherwise publish (§4.3), and on a successful POST write `telemetry:last_publish = now`.

The gate is per-session (keyed under the resolved identity), so concurrent sessions on one host throttle independently. 10 s is a constant (`telemetryThrottle`), chosen so a busy session emits ~6/min — fresh enough to track quota burn, still cheap on the mesh.

**Alternative considered:** a process-global file-mtime gate (one timestamp for the whole host). Rejected: it would let one chatty session starve another's telemetry, and the store already keys cleanly by session.

### 4.3 The `steop.telemetry` RPC

A new method on the existing steop REST surface, alongside `steop.notify`:

```
POST /api/v1/steop/steop.telemetry
```

**Request body** — the statusline `Session` payload forwarded with minimal preprocessing, plus the resolved identity steop already knows:

```json
{
  "session_id":   "8d7f…-…-…-…-…",
  "host":         "vm-01",
  "instance":     "vm-01",
  "project_dir":  "/projects/project_a",
  "model":        "claude-opus-4-8",
  "phase":        "execute",
  "mode":         "flow",
  "context_window": { "used_percentage": 8.0, "context_window_size": 200000 },
  "cost":           { "total_cost_usd": 0.01234 },
  "rate_limits": {
    "five_hour": { "used_percentage": 23.5, "resets_at": 1738425600 },
    "seven_day": { "used_percentage": 41.2, "resets_at": 1738857600 }
  }
}
```

`context_window`, `cost`, and `rate_limits` are forwarded **verbatim** as `serde_json::Value` (no per-field re-modelling) so the server stays agnostic to statusline schema drift — "all statusline, minimal preprocessing." steop fills `session_id`/`host`/`instance`/`project_dir`/`phase`/`mode` from the data it already resolves for rendering and identity. Absent optional sections (free plan, pre-first-response) are simply omitted.

**Reply:** `204 No Content` on a successful `put`; `501 Not Implemented` when the mesh is disabled (§4.7); `500` on a `put` error. steop ignores the status either way (§4.6).

**Alternative considered:** define a fully-typed Rust `TelemetryReq` mirroring every statusline field. Rejected: it couples the server to Claude Code's statusline schema (which adds fields across CLI versions) for no gain — the server only routes the blob, it never reads inside `cost`/`rate_limits`.

### 4.4 Threading the stylos session into the steop router

`steop_api::router` changes from `State<DbPool>` to a small state struct so the new handler can reach the session:

```rust
#[derive(Clone)]
pub struct SteopState {
    pub db: DbPool,
    #[cfg(feature = "stylos")]
    pub stylos: Option<Arc<crate::stylos_module::StylosStatusSource>>,
}
```

`router(...)` gains the stylos argument; `main.rs:128` passes the same `Arc<StylosStatusSource>` snapshot already handed to `AppState.stylos` (`main.rs:122`). The six existing handlers switch from `State<DbPool>` to `State<SteopState>` and read `state.db` — a mechanical signature change, no behavioural change.

**Alternative considered:** mount a second one-route router for telemetry with its own `with_state(stylos)`. Rejected: it fractures the steop surface across two routers nested at the same path and duplicates CORS/wiring; one state struct is the smaller change.

### 4.5 Publishing to the mesh

The handler builds the key and `put`s, reusing the heartbeat convention (`stylos_module.rs:251-255`):

- **Key:** `stylos/{realm}/stele/{instance}/telemetry/{session_id}` — `realm` and `instance` from `StylosStatusSource`; `session_id` from the request body, validated against the canonical 8-4-4-4-12 UUID grammar (reject → `400`) so it is always a safe single key segment.
- **Payload:** the request body re-serialized as JSON.
- **Encoding:** `Encoding::APPLICATION_JSON`.
- **Congestion control:** `CongestionControl::Drop` — telemetry is droppable; never block the session on a slow link.

A per-session key leaf (rather than a single per-instance `telemetry` key) keeps concurrent sessions on one host from clobbering each other's snapshot, and lets a future subscriber wildcard `…/telemetry/*` to see every live session on a node.

**Alternative considered:** one key `…/telemetry` with `session_id` only in the body (last-writer-wins). Rejected: two active sessions on a host would overwrite each other every render, making the mesh value useless for anything but "some session on this host."

### 4.6 Non-blocking & failure posture

Telemetry must never regress statusline latency. On the Go side:

- The publish runs **after** both lines are formatted and only when the throttle gate passes — most renders skip it entirely.
- The POST uses a dedicated short timeout (`telemetryTimeout`, ~500 ms) rather than the client's default 10 s, so a hung server can't stall a render.
- Every error — DB-absent, marshal, transport, non-2xx — is swallowed (debug-logged at most). There is no retry; the next render that clears the gate is the retry.

On the Rust side the handler is gated so the mesh-disabled case is a fast `501`, not a panic, and a `put` error is a logged `500`.

### 4.7 Feature gating

The handler is gated on the **`stylos`** feature (on by default in both `desktop` and `headless`), **not** `desktop` like `notify_handler`. Telemetry is a mesh operation, so it must work on headless Linux/Docker nodes. When `stylos` is compiled out, or compiled in but the session failed to start (`state.stylos == None`, e.g. `--no-stylos`), the route returns `501` and steop no-ops.

## 5. Changes by Component

| Component | File | Change |
| --------- | ---- | ------ |
| steop statusline | `apps/steop/cmd_statusline.go` | After rendering, run the throttle gate (§4.2) and call the telemetry client; assemble the request from the parsed `Session` + resolved identity |
| steop client | `apps/steop/internal/client/telemetry.go` (new) | `TelemetryRequest` struct + `func (c *Client) Telemetry(req) error` → `c.rpc("steop.telemetry", req, nil)` with a short per-call timeout |
| steop store | `apps/steop/internal/store/` | Reuse storage KV for `telemetry:last_publish` read/write keyed by session identity (no schema change) |
| stele-server RPC | `crates/stele-server/src/steop_api.rs` | New `SteopState` struct; `router` takes the stylos handle; `steop.telemetry` route + `telemetry_handler`; six existing handlers move to `State<SteopState>` |
| stele-server mesh | `crates/stele-server/src/stylos_module.rs` | `pub async fn publish_telemetry(status, session_id, body)` building the `telemetry/{session_id}` key + `put` (or an inline equivalent in the handler) |
| stele-server wiring | `crates/stele-server/src/main.rs` | Pass the `StylosStatusSource` snapshot into `steop_api::router(...)` at the `.nest("/api/v1/steop", …)` call |
| docs | `docs/stele/http-api.md`, `docs/steop/DESIGN.md` | Document `steop.telemetry` request/reply + the `telemetry/{session_id}` mesh leaf |
| version | `apps/stele/Cargo.toml`, `apps/steop/version.go`, both `plugin.json` | Lock-step bump to v0.21.0 |

## 6. Edge Cases

- **Free plan / pre-first-response:** `rate_limits` and/or `cost` absent from the statusline payload → omitted from the request; the `put` carries whatever is present. Never a failure.
- **Mesh disabled (`--no-stylos`, or headless without the feature):** route returns `501`; steop swallows it; rendering unaffected.
- **Local DB absent:** `OpenIfExists` returns nil → skip publish (no cold-create), matching the existing statusline status branch.
- **Malformed / non-UUID `session_id`:** handler rejects with `400`; steop swallows. Guards against an unsafe key segment.
- **Server offline / slow:** POST fails within `telemetryTimeout` (~500 ms); no retry; next gate-clearing render re-attempts.
- **Concurrent sessions on one host:** independent throttle keys and independent `telemetry/{session_id}` leaves — no interference.
- **`resets_at` semantics:** forwarded as the raw Unix epoch from Claude Code; the server does not parse or interpret it.

## 7. Testing

- Configure `steop statusline`, drive one assistant message → **verify:** line1/line2 render identically to pre-change output (telemetry is invisible to stdout).
- After a render with `rate_limits` present, query the mesh (`stele stylos` peer or `zenoh` GET on `stylos/{realm}/stele/*/telemetry/*`) → **verify:** a JSON value exists at `…/telemetry/{session_id}` with `rate_limits.five_hour.used_percentage`, `cost.total_cost_usd`, and `context_window` matching the rendered values.
- Trigger two renders <10 s apart for the same session, count `steop.telemetry` POSTs (server log) → **verify:** exactly one publish; the second is gated.
- Trigger renders for two sessions on one host → **verify:** two distinct `…/telemetry/{session_id}` keys, neither clobbering the other.
- Run with `--no-stylos` → **verify:** `steop.telemetry` returns `501`, statusline still renders, no error surfaces to the user.
- Stop stele-server, drive a render → **verify:** render completes within normal latency (POST times out at ~500 ms, swallowed); no stderr noise.
- POST `steop.telemetry` with a non-UUID `session_id` (curl) → **verify:** `400`, no `put` issued.
