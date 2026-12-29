# Bulk import

Read this before: changing `POST /api/v1/bulk-import` (`internal/handler/bulkimport.go`), the single-transaction writer `writeBatch` (`internal/handler/batchwrite.go`), or the change-request merge that uses it.

Bulk import brings records an adopter already models elsewhere (another source of truth, a CMDB, a spreadsheet) into orbital in bulk: plan, preview, then write all of it or none of it. How to call it: [`api-cheatsheet.md`](../api-cheatsheet.md) § Bulk import.

## Settled Decisions

Agreed with the maintainer 2026-12-29 and 2026-12-30.

- **An import obeys the write gate**, like every other write. It writes directly unless an enabled approval policy covers the namespace and types; then a direct confirm is refused `403 APPROVAL_REQUIRED` and `?propose=true` opens one change request instead. `propose=true` also works with no policy. Bypass roles still bypass, recorded as privileged. With change control off, imports write directly. *(NetBox, Diode and Infrahub make review opt-in rather than forcing it on import.)*
- **Existing records are matched by natural key first** and keep their stored orbId, whatever its shape. Only a record with no match gets an id built from `orbIdPattern:`. The natural key is the fields the pattern interpolates, excluding `{type}`; `{edge.field}` matches through the link; with several patterns, the first whose fields the record carries applies; an `external` pattern requires the caller's orbId. *(Infrahub object files match by human-friendly id.)*
- **An import creates and updates; it never deletes.** A record, field or list member missing from the file is left alone; `null` clears a field (RFC 7386). A list link only gains members. *(NetBox: "only the columns present are modified"; Infrahub: "previously loaded objects are not deleted".)*
- **All or nothing.** A plan with any refused record cannot be confirmed, and the write is one transaction. *(NetBox's import is one database transaction; Terraform stops on plan errors.)*
- **Confirm recomputes the plan; no plan is saved.** A record that moved since the dry run is caught by the write's version guard. *(Neither NetBox Branching nor Infrahub holds a merge to an earlier preview.)*
- **One namespace per import, at most 5,000 records.** Change requests and approval policies are per namespace; the cap bounds blast radius and review size. The request body limit (`ORBITAL_MAX_REQUEST_BODY`, 10 MB) also applies, and the UI states and checks both.
- **A natural key matching two stored records refuses that record**, naming both orbIds.
- **Input:** JSON (`{namespace, records}`), a `text/csv` body with `?namespace=`, or `multipart/form-data` (`namespace` + `file`, JSON or CSV), which is what the UI sends. CSV: one record per row, a `type` column (or `?type=`), dotted link columns (`rack.name`), an empty cell is a missing field. No CLI.
- **The write is one DQL upsert**, guarded by the versions the plan read. Measured on the local stack (2,500 creates + 2,500 updates): one transaction per record took 9–18 s and stopped half-written on a conflict; GraphQL batched per type took 1.4 s but silently overwrote a concurrent edit without advancing its `version`; one DQL upsert took 0.4 s, wrote nothing on a bad value, and detected the concurrent edit.
- **Change-request merge uses the same writer** when the request has no delete, so such a merge is one transaction. A request with a delete keeps the per-item merge.
- **Confirm and merge are synchronous.**
- **The namespace decides where a record belongs.** A created record that leaves out a required `DataCenter` link is linked to the namespace's data center, stored or created in the same file. With no data center, or more than one, the row must name it. An update never gains a default link.
- **A namespace that does not exist is created with the records**, in the same transaction and under the same guard, so a refused or failed import leaves no namespace behind. The plan says so (`createsNamespace`). A merge of a change request for a new namespace creates it too. A new name follows the namespace convention ([`DGRAPH.md`](DGRAPH.md) § ConfigItem interface); existing namespaces are not held to it.
- **One data center per namespace is enforced here**, as the UI's create flow enforces it: creating a `DataCenter` in a namespace that holds one, stored or earlier in the file, is refused. Lift both together if a namespace ever holds several.
- **UI: Operations → Bulk Import, `dev` role** — the same as the API, backup and restore. Not `admin`: approval policies list `admin` as a bypass role by default, so an admin-only import would skip review. Pick a namespace (or type a new one) and a file, Preview, then Import — or Propose when `plan.approvalPolicy` is set. The page carries a seed example (a data center, a rack, a server) that imports as-is into a new namespace; `TestBulkImport_ThePageExampleImportsAsIs` posts the page's own text.
- **Planned, not built: `/graphql` creates build their orbId with the same function** — accept-or-build: a blank `orbId` gets the built id, a mismatch is `400` naming the expected id, a natural-key collision is `409` naming the existing orbId, an `external` type keeps the caller's. *(`kubectl create` refuses an existing object; `apply` creates or updates.)* Tracked in [`backlog.md`](../planning/backlog.md).

## The plan

| Each record is | When |
|---|---|
| `create` | No natural-key match; carries the built orbId |
| `update` | One match and a field differs; carries each changed field's before and after |
| `unchanged` | One match, nothing differs; not written |
| `refused` | Missing natural-key field; two stored matches; a supplied orbId differs from the built or stored one; a link resolves to nothing or into another namespace; a value fails type, enum or required checks; a second data center. Carries the reason |

| Confirm, when | Result |
|---|---|
| Any record refused | `422`, nothing written, the plan returned |
| Nothing to create or update | `200`, nothing written, no change request |
| No policy covers it | One transaction |
| A policy covers it, no `propose` | `403 APPROVAL_REQUIRED`, unless the role may bypass |
| `propose=true` | `201`, one change request; with change control off, `400` |
| A record changed since it was read | `409`, nothing written |
| A new namespace name breaks the convention | `400`, before planning |

Dry run needs `readonly`; confirm needs `dev`.

## The writer

`writeBatch` turns flat create/update/clear items into one DQL upsert, and sits behind the same gate and audit as `writeToDGraph`: two DGraph dialects, one chokepoint ([`audit-model.md`](../audit-model.md)).

- **One guard over one mutation block.** The query selects every updated record still at its planned `version` and every created orbId that already exists; one `@if` needs all of the first and none of the second. DGraph applies `@if` per block ([`DGRAPH.md`](DGRAPH.md) § One mutation is one transaction). ⚠️ **A false guard still answers `Success` with nothing written** — the writer checks the count queries and returns `409`.
- **The namespace's node** is a second mutation block whose condition is the records' guard plus "no `Namespace` named this". Without the records' guard, a refused batch would still create the namespace.
- ⚠️ **DQL does not maintain `@hasInverse`.** The writer writes both ends of every link, removes the target's old edge when a single link moves, and clears the far end when a link is cleared.
- **Predicates are named by the declaring type** (`ConfigItem.namespace`, `KubernetesCluster.dataCenter`), resolved from DQL's `schema {}`, not guessed from the concrete type.
- **Stamps** as GraphQL writes them: `version` (1, or planned + 1), `createdBy`/`createdAt`, `updatedBy`/`updatedAt`, `dgraph.type`.
- **Audit: one event per record**, bulk-inserted after the commit, shaped as the GraphQL mutation that would write that record so `changes` reads it like any other write. A created namespace rides in the event of the data center created with it (else the first record) as `addNamespace` — the UI create flow's shape — because audit resources are orbIds and a `Namespace` has none.

## Gotchas

- **HTMX responses are always `200`.** HTMX does not swap an error status, so the HX branch returns the error as a fragment. A refusal that never reaches the handler (the body limit's `413`) is shown by `orbital.js` on `htmx:responseError`.
- **The preview table is a DataTable wired on `htmx:afterSettle`**, about 20 ms after the swap; a headless check must wait for `.dt-container`.
- **The preview partial is parsed at startup.** Template hot reload does not pick up `bulk-import-plan.gohtml`; restart.

## Not in scope

Deletes or syncing to match a source; choosing between sources field by field (an adapter that merges sources decides); discovery (a scanner produces a file — `orb scan` becomes one producer); changing an existing record's orbId. Follow-ups: a summary-first change-request review page (a large proposed import is hard to review until it ships), deletes in the single-transaction merge, cross-namespace change requests (backlog).

## References

- NetBox bulk import: https://netboxlabs.com/docs/netbox/getting-started/populating-data/ — one transaction: `BulkImportView` in https://github.com/netbox-community/netbox/blob/main/netbox/netbox/views/generic/bulk_views.py
- NetBox Branching, syncing and merging: https://netboxlabs.com/docs/extensions/branching/using-branches/syncing-merging/
- Infrahub object files: https://docs.infrahub.app/python-sdk/topics/object_file · merge: https://docs.infrahub.app/branches/merge
- Kubernetes dry-run requests: https://kubernetes.io/docs/reference/using-api/api-concepts/#dry-run
- Terraform plan: https://developer.hashicorp.com/terraform/cli/commands/plan
- RFC 7386, JSON Merge Patch: https://www.rfc-editor.org/rfc/rfc7386
- Kubernetes namespace names (RFC 1123 label): https://kubernetes.io/docs/concepts/overview/working-with-objects/names/#dns-label-names
- Dgraph, GraphQL mutations are one transaction each: https://discuss.dgraph.io/t/transactions-in-graphql/6861
