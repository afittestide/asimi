// Package archive is the Court's durable-record contract (edict 838).
//
// The archive holds Intent and Heaven records (plus today's session, workflow
// and history rows). Earth stays git and is never archived: where a record
// needs Earth it names the commit (earth_ref).
//
// The contract is the generated protobuf service in archive/v1. There is ONE
// source of truth and no wrapper layer: the generated gRPC stub already
// satisfies ArchiveClient, and LocalArchiveClient satisfies it in-process over
// today's ./storage code. A follow-up edict dials a remote team archive through
// the same interface.
//
// The name is ArchiveClient, never MandateClient. "Mandate" already means
// exactly one thing in this tree — the session's granted host authority, owned
// by the client PID (internal/config/mandate.go, court/mandate.go, edict 1036,
// gh #180). An archive archives records; it does not hold keys and does not
// perform world actions.
//
// v1 stability discipline: proto field numbers are permanent, and the
// tolerant-read guarantees recorded in archive/v1/archive.proto are part of the
// published contract. A third-party implementation MUST reproduce them, because
// consumers rely on them.
package archive

import (
	archivev1 "github.com/afittestide/asimi/archive/v1"
)

// ArchiveClient is the archive contract. The generated gRPC stub already
// satisfies it; LocalArchiveClient satisfies it in-process.
type ArchiveClient = archivev1.ArchiveServiceClient
