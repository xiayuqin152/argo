# Queue wire v2: bounded previews and full item reads

Incremental implementation contract, frozen on top of native handoff wire v1
(`a72e2704e9c1279ab809223364746543e54dda91`) and implementation
`748fc7207211a308f0aed41724b679aa03daeb34`. Native acceptance, unknown outcomes
and read-only restrictions keep their v1 meanings. Queue POST's current durable
attempt semantics are documented in the [queue API](api.md#queue-attempts).

## Opt-in preview responses

Append exactly one `bounded=1` to GET `/api/agents/{run}/queue` and to any
existing queue write: POST/PUT/DELETE queue, PUT/DELETE queue/{id},
POST queue/{id}/send, POST queue/flush, DELETE queue/{id}/native.
Other values or repeated `bounded` parameters return 400 before a write starts.
No `bounded` parameter preserves the existing complete response protocol.

The response keeps its existing queue or receipt shape. Its root adds
`bounded:true` and `byteLimit:8388608`; the complete encoded JSON body, including
its final newline, is **strictly smaller than 8,388,608 bytes**. This covers
all items, later items, the receipt's duplicate item, hold/note/errors and
optional metadata together. A queue preview also includes `ws` (current
workspace ID) and `identity` (the current authoritative terminal-agent identity,
with the existing run/engine/pid/start/started/session shape). In a receipt these
two fields are inside `queue`. Identity can have an empty session when the
current native binding is unavailable; clients must not infer a replacement.

All entries, order, IDs, target identities, native states, counts, timestamps,
submit/parked flags and action references remain intact. Preview text can be a
UTF-8 prefix ending in `…`; clients must not depend on a fixed prefix length.
Only these display strings may be shortened:

| Object carrying `truncatedFields` | Allowed field paths |
| --- | --- |
| Each item (including receipt `item` and `later` entries) | `text`, `source`, `deliveryUnknown`, `native.note`, `origin.label`, `origin.why`, `pasted.placeholder` |
| Queue view | `hold`, `notice`, `laterError`, `pastedOut.text` |
| Receipt | `note` |
| Error body | `error`, `detail` |

Each object's optional `truncatedFields:string[]` lists exactly the fields
actually shortened in that object, using the paths above. Absent means empty.
Nested display paths are listed on their owning item/queue, not on `native`,
`origin` or `pastedOut`. Unknown future markers mean the associated value is
incomplete; never use a preview to send or overwrite stored text. Full stored
strings are unchanged. Credential masking before a shortened prefix uses the
existing chat truncation helper. Error status and machine code are preserved.

The byte budget is checked after ordinary Go JSON escaping. If identity/action
structure alone cannot fit (corrupt or out-of-contract historical data), return
a small 500 error with `code:"queue_response_too_large"`, never drop entries or
shorten identity. This is a representation error; do not retry a write with a
new attempt. For queue POST, `X-Loom-Attempt` bindings ignore `bounded`:
replaying the same attempt and normalized request semantics in the same trusted
caller/run/workspace scope returns the original item ID and its durable receipt,
with the current queue view, without executing it again. Changed semantics return
409. A bounded outcome must not become an incomplete legacy response on
unbounded replay; the complete receipt stays on the host.

Example (only `text` shortened):

```json
{"delivered":false,"item":{"id":"q-example","text":"instruction…","submit":true,"created":"2026-11-16T00:00:00Z","native":{"state":"accepted","note":"Codex 已接收"},"truncatedFields":["text"]},"queue":{"run":"run-example","ws":"workspace-example","identity":{"run":"run-example","engine":"codex","pid":0,"start":"","started":"0001-01-01T00:00:00Z","session":"thread-example"},"state":"working","hold":"","items":[{"id":"q-example","text":"instruction…","submit":true,"created":"2026-11-16T00:00:00Z","native":{"state":"accepted","note":"Codex 已接收"},"truncatedFields":["text"]}],"later":[],"pending":0,"nativeHistory":1},"bounded":true,"byteLimit":8388608}
```

## Read one complete item

`GET /api/agents/{run}/queue/{id}` uses the same authentication, workspace and
private-run ownership rules as GET queue. It searches retained/pending `items`
and scheduled `later` by the original item ID. Moving a scheduled item into
`items` keeps that ID. This endpoint rejects the `bounded` parameter with 400:
requesting it is a full-text read, never a send, retry, cancellation, or queue edit.

```json
{"run":"run-example","ws":"workspace-example","identity":{"run":"run-example","engine":"codex","pid":0,"start":"","started":"0001-01-01T00:00:00Z","session":"thread-example"},"state":"working","ended":false,"later":false,"item":{"id":"q-example","text":"complete original instruction","submit":true,"created":"2026-11-16T00:00:00Z","native":{"state":"accepted","note":"Codex 已接收"}}}
```

`later:true` identifies a currently scheduled item. `identity` is the current
run binding; `item.target`, when present, stays the original item's binding.
Missing/removed/hidden/moved-away items return 404 (also after delivery); if the
scheduled store is unreadable and the ID is not found, return 409 with the cause.
The full-item read searches visible entries, not private attempt receipts:
replaying a completed/hidden/moved attempt can still include its item while this
GET returns 404. After a same-session move, read the same ID from the new run.
Neither read nor replay creates an actionable retry. A full response has no
`truncatedFields` and stays below 16,777,216 bytes for current admitted requests
(1 MiB request, 256 KiB text; native text 100 KiB, CLI diagnostics 4 KiB).
An out-of-contract item exceeding that response bound returns a small 500
`queue_item_too_large` error without truncating or changing the stored item.

## Client actions and late responses

Desktop queue calls opt into previews. Expand, copy and edit first read the
complete item by ID. A client binds this read to the captured host, workspace,
run, item ID, target and current identity, and discards late responses after
closing, switching host/workspace, refreshing/replacing the row, or changing
the item's revision, native/read-only status or scheduling class. Editing uses
only the fetched full text. Copy copies only fetched full text. Send, reorder,
withdraw and explicit hide continue to use IDs, never preview text.

Native rows offer view/copy and the existing explicit hide only; accepted,
unknown and unrecognized native states cannot be edited or sent. Preview/full
reads do not project chat. The original native transcript continues to supply
the real user message once through the existing transcript reader.
