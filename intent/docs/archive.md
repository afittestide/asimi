# The Archive

The archive is the Court's durable record store: it holds Intent and Heaven
records, plus today's session, workflow and history rows. **Earth stays git** —
it is never archived; a record that needs Earth names the commit (`earth_ref`).

## The contract

`archive/v1/archive.proto` (package `asimi.archive.v1`) defines
`ArchiveService`. Generated code — `archive/v1/archive.pb.go` and
`archive/v1/archive_grpc.pb.go` — is **committed**: this repo builds offline
from `vendor/`. Regenerate with `just proto`; the toolchain
(`protoc`, `protoc-gen-go`, `protoc-gen-go-grpc`) comes from `just bootstrap`.

`archive.ArchiveClient` is the contract:

```go
// ArchiveClient is the archive contract. The generated gRPC stub already
// satisfies it; LocalArchiveClient satisfies it in-process.
type ArchiveClient = archivev1.ArchiveServiceClient
```

One source of truth, no wrapper layer. `LocalArchiveClient` serves the same
interface over today's `./storage` code:

```go
type LocalArchiveClient struct {
    db   *storage.DB // raw-SQLite half: sessions, workflows, history, repos
    gorm *gorm.DB    // GORM half: seal chain, court schema
}
```

The dependency stays one-way: `archive` → `storage`. `storage` never learns
about `archive`, so `./storage` remains importable on its own during migration.

## Naming

The client is **`ArchiveClient`**. It is never `MandateClient`: a mandate is the
session's granted host authority, owned by the client PID (edict 1036, gh #180),
and "Mandate" has exactly that one meaning. An archive archives records; it
holds no keys and performs no world actions. Wielding granted authority is a
mandate grant *strategy* (brokering), not a second concept.

## Wire mapping

Each RPC is a mechanical transmutation of an exported `./storage` symbol — a
port, not a redesign:

| storage | proto |
|---|---|
| `EdictKey` | `message EdictKey { uint32 id; string username; string project; }` |
| `JSON` (`map[string]any`) | `string <name>_json` — the boundary marshals |
| `StringArray` | `repeated string` |
| `time.Time` | `google.protobuf.Timestamp` |
| `*time.Time` (nullable) | field with **presence**: omitted, never zeroed |

Status types (`EdictStatus`, `LingStatus`, `ZhengmingKind`, …) cross as `string`.
They are string types in `./storage`; proto enums would be a redesign.

## Tolerant reads are contract

A malformed JSON row degrades to the bounded `__malformed__` marker (edict 857)
and a legacy junk `edict_id` coerces to the unattributable marker (edict 1153).
One poisoned row must never fail an RPC. This is a **published contract term**,
not an implementation detail: a third-party archive must reproduce it because
consumers rely on it.

## v1 stability

Proto field numbers are permanent: add, never renumber or reuse. The
tolerant-read guarantees above ship as part of v1 for the same reason.

## The seam

`Court` gains an `archive ArchiveClient` field, constructed in `Court.Start`
from the storage handles it already holds (one pool — SQLite must not be opened
twice for one file). `Court.GetZhengming` is the pilot read that routes through
it. The remaining `./storage` import sites migrate in the follow-up edict that
completes "replace `./storage`".

There is no gRPC server process in this tree: the local implementation is
in-process, and the remote Archive server is the follow-up edict's subject.
