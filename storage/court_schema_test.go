package storage

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// TestJSONScan_ToleratesMalformed verifies a bad payload row degrades to a
// bounded marker instead of hard-erroring a multi-row scan (edict 857).
func TestJSONScan_ToleratesMalformed(t *testing.T) {
	// Valid input still unmarshals normally.
	var good JSON
	if err := good.Scan([]byte(`{"a":1}`)); err != nil {
		t.Fatalf("valid scan returned error: %v", err)
	}
	if good["a"] != float64(1) {
		t.Fatalf("valid scan of Payload = %#v, want a=1", good)
	}

	// A malformed value must not error the scan; it yields the marker.
	raw := []byte("{\"answer\": \"line one\nline two\"}")
	var bad JSON
	if err := bad.Scan(raw); err != nil {
		t.Fatalf("malformed scan returned a hard error: %v", err)
	}
	marker, ok := bad[MalformedMarkerKey].(string)
	if !ok || marker == "" {
		t.Fatalf("malformed scan of Payload = %#v, want %q marker", bad, MalformedMarkerKey)
	}

	// Nil stays nil and is not treated as malformed.
	var nilVal JSON
	if err := nilVal.Scan(nil); err != nil || nilVal != nil {
		t.Fatalf("nil scan = (%v, %#v), want (nil, nil)", err, nilVal)
	}
}

// TestJSONScan_MalformedDoesNotLeakRawValue verifies the scan neither returns
// the full raw payload in an error nor in the marker.
func TestJSONScan_MalformedDoesNotLeakRawValue(t *testing.T) {
	raw := []byte(`{"x": "` + strings.Repeat("z", 1000) + "\n" + `"}`)
	var j JSON
	err := j.Scan(raw)
	if err != nil && strings.Contains(err.Error(), string(raw)) {
		t.Fatalf("error leaked the full raw payload: %v", err)
	}
	marker, ok := j[MalformedMarkerKey].(string)
	if !ok {
		t.Fatalf("expected a string %q marker, got %#v", MalformedMarkerKey, j)
	}
	// Bounded to the marker limit (plus the truncation ellipsis), so a huge
	// poisoned value cannot bloat the marker or log output.
	if len([]rune(marker)) > malformedMarkerLimit+1 {
		t.Fatalf("marker length = %d runes, want at most %d", len([]rune(marker)), malformedMarkerLimit+1)
	}
}

// TestStringArrayScan_ToleratesMalformed verifies the same resilience for
// array-shaped rows (e.g. lings.dependencies).
func TestStringArrayScan_ToleratesMalformed(t *testing.T) {
	// Valid input still parses.
	var good StringArray
	if err := good.Scan([]byte(`["a","b"]`)); err != nil {
		t.Fatalf("valid scan returned error: %v", err)
	}
	if len(good) != 2 {
		t.Fatalf("valid scan = %#v, want 2 elements", good)
	}

	// Malformed input yields nil, not a hard error.
	var bad StringArray
	if err := bad.Scan([]byte(`["a",]`)); err != nil {
		t.Fatalf("malformed scan returned a hard error: %v", err)
	}
	if bad != nil {
		t.Fatalf("malformed scan = %#v, want nil", bad)
	}

	// A malformed value must not be echoed back in the returned error.
	raw := []byte(`["` + strings.Repeat("q", 500) + "\n")
	if err := bad.Scan(raw); err != nil && strings.Contains(err.Error(), string(raw)) {
		t.Fatalf("error leaked the full raw value: %v", err)
	}

	// Drivers may hand back a string rather than []byte.
	var fromStr StringArray
	if err := fromStr.Scan(`["x"]`); err != nil {
		t.Fatalf("string scan returned error: %v", err)
	}
	if len(fromStr) != 1 || fromStr[0] != "x" {
		t.Fatalf("string scan = %#v, want [x]", fromStr)
	}
}

// setupCourtSchemaTestDB opens an in-memory SQLite DB migrated for the
// censor_precedents / forge_manifests pair.
func setupCourtSchemaTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open test db: %v", err)
	}
	// Migrate every Court table PostGormMigrate touches: the slug migration
	// (edict 1005) spans all of them, so a partial schema would mask defects.
	if err := db.AutoMigrate(
		&Edict{}, &Seal{}, &Zhengming{}, &TianEvent{}, &TianEventDLQ{},
		&Ling{}, &ForgeManifest{}, &JudgeVerdict{}, &CensorPrecedent{},
		&Incident{}, &RulerCouncil{}, &MCPToolClassification{},
	); err != nil {
		t.Fatalf("failed to migrate: %v", err)
	}
	return db
}

// TestCensorPrecedent_HasEdict covers the 正名 contract on EdictID: 0 = no
// owning edict (legacy OR deliberately edict-level), >0 = owning edict.
func TestCensorPrecedent_HasEdict(t *testing.T) {
	if (&CensorPrecedent{EdictID: 0}).HasEdict() {
		t.Errorf("EdictID 0 must report HasEdict() == false")
	}
	if !(&CensorPrecedent{EdictID: 7}).HasEdict() {
		t.Errorf("EdictID 7 must report HasEdict() == true")
	}
}

// TestPostGormMigrate_NormalizesNullEdictIDAndBackfills verifies the
// censor_precedents.edict_id normalization contract:
//   - NULL collapses to the single sentinel 0,
//   - the per-manifest backfill still fills per-manifest rows from their owning
//     forge_manifests row,
//   - both statements are idempotent (a second run changes nothing), and
//   - usernames/projects are never disturbed.
func TestPostGormMigrate_NormalizesNullEdictIDAndBackfills(t *testing.T) {
	db := setupCourtSchemaTestDB(t)

	// Seed a manifest to drive the backfill.
	if err := db.Create(&ForgeManifest{
		ManifestID: "m1", EdictID: 42, Username: "daonb", Project: "daonb/p", Status: ManifestQuenched,
	}).Error; err != nil {
		t.Fatalf("failed to seed manifest: %v", err)
	}

	// Per-manifest precedent with edict_id unset (backfill target).
	if err := db.Create(&CensorPrecedent{
		PrecedentID: "per-manifest", ManifestID: "m1", Username: "daonb", Project: "daonb/p",
		Principle: "ethics_review", Ruling: PrecedentApproved,
	}).Error; err != nil {
		t.Fatalf("failed to seed per-manifest precedent: %v", err)
	}
	// The dominant legacy shape: a genuine NULL edict_id row that DOES have a
	// resolvable manifest_id. The backfill must attribute it to 42; only the
	// normalization (which runs after) may send it to 0, and it must not,
	// because the owner is known. A NULL-blind backfill would miss this row and
	// the normalization would then wrongly collapse it to the sentinel.
	if err := db.Create(&CensorPrecedent{
		PrecedentID: "per-manifest-null", ManifestID: "m1", Username: "daonb", Project: "daonb/p",
		Principle: "ethics_review", Ruling: PrecedentApproved,
	}).Error; err != nil {
		t.Fatalf("failed to seed NULL per-manifest precedent: %v", err)
	}
	// Edict-level / legacy precedent (must stay 0, not be resurrected from a manifest).
	if err := db.Create(&CensorPrecedent{
		PrecedentID: "edict-level", ManifestID: "", Username: "daonb", Project: "daonb/p",
		Principle: "ethics_review", Ruling: PrecedentRejected,
	}).Error; err != nil {
		t.Fatalf("failed to seed edict-level precedent: %v", err)
	}
	// Force genuine NULLs to prove the normalization covers legacy rows.
	if err := db.Exec(`UPDATE censor_precedents SET edict_id = NULL WHERE precedent_id IN ('edict-level', 'per-manifest-null')`).Error; err != nil {
		t.Fatalf("failed to force NULL: %v", err)
	}

	if err := PostGormMigrate(db, "daonb"); err != nil {
		t.Fatalf("PostGormMigrate failed: %v", err)
	}

	var perManifest CensorPrecedent
	if err := db.Where("precedent_id = ?", "per-manifest").First(&perManifest).Error; err != nil {
		t.Fatalf("failed to reload per-manifest precedent: %v", err)
	}
	if perManifest.EdictID != 42 {
		t.Errorf("backfill: per-manifest edict_id = %d, want 42", perManifest.EdictID)
	}

	// The NULL + resolvable-manifest row must be attributed, not collapsed.
	var perManifestNull CensorPrecedent
	if err := db.Where("precedent_id = ?", "per-manifest-null").First(&perManifestNull).Error; err != nil {
		t.Fatalf("failed to reload NULL per-manifest precedent: %v", err)
	}
	if perManifestNull.EdictID != 42 {
		t.Errorf("backfill must attribute a NULL edict_id row with a resolvable manifest; got %d, want 42", perManifestNull.EdictID)
	}

	var edictLevel CensorPrecedent
	if err := db.Where("precedent_id = ?", "edict-level").First(&edictLevel).Error; err != nil {
		t.Fatalf("failed to reload edict-level precedent: %v", err)
	}
	if edictLevel.EdictID != 0 {
		t.Errorf("normalization: edict-level edict_id = %d, want 0 (NULL collapsed)", edictLevel.EdictID)
	}
	if edictLevel.Username != "daonb" || edictLevel.Project != "daonb/p" {
		t.Errorf("normalization must not disturb username/project, got %q/%q", edictLevel.Username, edictLevel.Project)
	}

	// No NULL may survive the migration (the column must have a single sentinel).
	var nullCount int64
	if err := db.Model(&CensorPrecedent{}).Where("edict_id IS NULL").Count(&nullCount).Error; err != nil {
		t.Fatalf("failed to count NULLs: %v", err)
	}
	if nullCount != 0 {
		t.Errorf("expected 0 NULL edict_id rows after migration, got %d", nullCount)
	}

	// Idempotency: a second run must not change any value.
	if err := PostGormMigrate(db, "daonb"); err != nil {
		t.Fatalf("second PostGormMigrate failed: %v", err)
	}
	var perManifest2 CensorPrecedent
	db.Where("precedent_id = ?", "per-manifest").First(&perManifest2)
	if perManifest2.EdictID != 42 {
		t.Errorf("idempotency: per-manifest edict_id drifted to %d", perManifest2.EdictID)
	}
	var perManifestNull2 CensorPrecedent
	db.Where("precedent_id = ?", "per-manifest-null").First(&perManifestNull2)
	if perManifestNull2.EdictID != 42 {
		t.Errorf("idempotency: NULL per-manifest edict_id drifted to %d", perManifestNull2.EdictID)
	}
	var edictLevel2 CensorPrecedent
	db.Where("precedent_id = ?", "edict-level").First(&edictLevel2)
	if edictLevel2.EdictID != 0 {
		t.Errorf("idempotency: edict-level edict_id drifted to %d", edictLevel2.EdictID)
	}
}

// TestMigrateProjectSlugs_ReshapesDocketAndCorrectsRogueUsernames covers edict
// 1005's required migration:
//   - "<old owner>/<repo>" becomes "<verified user>/<repo>" (the owner segment is
//     replaced, the basename preserved),
//   - a gitless project with no slash is kept as the basename,
//   - 'forge' and NULL/empty usernames are corrected to the verified user in
//     the same pass (the Ruler ruled the rogue rows are migrated, not
//     quarantined),
//   - a genuine other user's ledger is left alone (no data loss by merging),
//   - an EMPTY project is untouched (Chancellor waiver, ling 1c5f3b2dd8d8bace),
//   - a second run changes nothing (idempotent).
func TestMigrateProjectSlugs_ReshapesDocketAndCorrectsRogueUsernames(t *testing.T) {
	db := setupCourtSchemaTestDB(t)

	seed := []Edict{
		{ID: 1, Username: "daonb", Project: "afittestide/asimi-cli", Intent: "old owner shape"},
		{ID: 2, Username: "daonb", Project: "asimi-cli", Intent: "gitless basename"},
		{ID: 3, Username: "forge", Project: "daonb/crypto-new", Intent: "rogue role identity"},
		{ID: 4, Username: "", Project: "tuzig/terminal7", Intent: "empty identity"},
		{ID: 5, Username: "alice", Project: "alice/other-repo", Intent: "another user's ledger"},
		{ID: 6, Username: "daonb", Project: "", Intent: "empty project (waived)"},
	}
	for _, e := range seed {
		if err := db.Create(&e).Error; err != nil {
			t.Fatalf("failed to seed edict %d: %v", e.ID, err)
		}
	}

	if err := PostGormMigrate(db, "daonb"); err != nil {
		t.Fatalf("PostGormMigrate failed: %v", err)
	}

	want := map[uint]struct{ user, project string }{
		1: {"daonb", "daonb/asimi-cli"},
		2: {"daonb", "daonb/asimi-cli"},
		3: {"daonb", "daonb/crypto-new"},
		4: {"daonb", "daonb/terminal7"},
		5: {"alice", "alice/other-repo"},
		6: {"daonb", ""},
	}
	for id, w := range want {
		var got Edict
		if err := db.Where("id = ?", id).First(&got).Error; err != nil {
			t.Fatalf("failed to reload edict %d: %v", id, err)
		}
		if got.Project != w.project {
			t.Errorf("edict %d project = %q, want %q", id, got.Project, w.project)
		}
		if got.Username != w.user {
			t.Errorf("edict %d username = %q, want %q", id, got.Username, w.user)
		}
	}

	// No row may keep the old owner-shaped slug for a verified user.
	var staleCount int64
	if err := db.Model(&Edict{}).Where("username = ? AND project LIKE ?", "daonb", "afittestide/%").Count(&staleCount).Error; err != nil {
		t.Fatalf("failed to count stale slugs: %v", err)
	}
	if staleCount != 0 {
		t.Errorf("expected 0 rows under the old owner shape, got %d", staleCount)
	}

	// Idempotency: a second run must not change any value.
	if err := PostGormMigrate(db, "daonb"); err != nil {
		t.Fatalf("second PostGormMigrate failed: %v", err)
	}
	var again Edict
	db.Where("id = ?", 1).First(&again)
	if again.Project != "daonb/asimi-cli" || again.Username != "daonb" {
		t.Errorf("idempotency: edict 1 drifted to %q/%q", again.Username, again.Project)
	}
}

// TestMigrateProjectSlugs_CoversEveryCourtTable verifies acceptance 4 across all
// eleven Court tables, not just edicts: no row may be left under the old
// owner-shaped slug, and a rogue username anywhere is corrected.
func TestMigrateProjectSlugs_CoversEveryCourtTable(t *testing.T) {
	db := setupCourtSchemaTestDB(t)

	// One representative row per table, all under the old "owner/repo" shape.
	if err := db.Create(&Seal{SealID: "s1", EdictID: 1, Username: "daonb", Project: "afittestide/asimi-cli", MinisterID: "judge"}).Error; err != nil {
		t.Fatalf("seed seals: %v", err)
	}
	if err := db.Create(&Zhengming{RequestID: "z1", EdictID: 1, Username: "forge", Project: "tuzig/terminal7"}).Error; err != nil {
		t.Fatalf("seed zhengming: %v", err)
	}
	if err := db.Create(&TianEvent{EdictID: 1, Username: "daonb", Project: "bennydaon/idp", EventType: EventEdictCreated}).Error; err != nil {
		t.Fatalf("seed tian_events: %v", err)
	}
	if err := db.Create(&TianEventDLQ{EdictID: 1, Username: "daonb", Project: "BoG--IL/frontend", EventType: EventEdictCreated}).Error; err != nil {
		t.Fatalf("seed tian_event_dlq: %v", err)
	}
	if err := db.Create(&Ling{LingID: "l1", EdictID: 1, Username: "daonb", Project: "bennydaon/frontend"}).Error; err != nil {
		t.Fatalf("seed lings: %v", err)
	}
	if err := db.Create(&ForgeManifest{ManifestID: "m1", EdictID: 1, Username: "daonb", Project: "afittestide/asimi-cli"}).Error; err != nil {
		t.Fatalf("seed forge_manifests: %v", err)
	}
	if err := db.Create(&JudgeVerdict{VerdictID: "v1", ManifestID: "m1", Username: "daonb", Project: "afittestide/asimi-cli", Outcome: VerdictPassed}).Error; err != nil {
		t.Fatalf("seed judge_verdicts: %v", err)
	}
	if err := db.Create(&CensorPrecedent{PrecedentID: "p1", Username: "daonb", Project: "afittestide/asimi-cli", Principle: "ethics_review", Ruling: PrecedentApproved}).Error; err != nil {
		t.Fatalf("seed censor_precedents: %v", err)
	}
	if err := db.Create(&Incident{IncidentID: "i1", Username: "daonb", Project: "tuzig/terminal7"}).Error; err != nil {
		t.Fatalf("seed incidents: %v", err)
	}
	if err := db.Create(&RulerCouncil{CouncilID: "c1", EdictID: 1, Username: "daonb", Project: "bennydaon/idp"}).Error; err != nil {
		t.Fatalf("seed ruler_councils: %v", err)
	}
	if err := db.Create(&MCPToolClassification{
		Username: "daonb", Project: "afittestide/asimi-cli", ServerID: "lsp", ToolName: "hover",
		Permissions: "r--------", SchemaHash: "sha256:abc", SealedBy: "daonb",
	}).Error; err != nil {
		t.Fatalf("seed mcp_tool_classifications: %v", err)
	}

	if err := PostGormMigrate(db, "daonb"); err != nil {
		t.Fatalf("PostGormMigrate failed: %v", err)
	}

	// No row in any table may still carry an owner-shaped slug, and none may
	// keep the non-verified 'forge' identity.
	for _, table := range []string{
		"seals", "zhengming_requests", "tian_events", "tian_event_dlq", "lings",
		"forge_manifests", "judge_verdicts", "censor_precedents", "incidents", "ruler_councils",
		"mcp_tool_classifications",
	} {
		var stale int64
		if err := db.Table(table).Where("project NOT LIKE ?", "daonb/%").Count(&stale).Error; err != nil {
			t.Fatalf("count stale %s: %v", table, err)
		}
		if stale != 0 {
			t.Errorf("%s: %d rows left outside the daonb/ shape", table, stale)
		}
		var forge int64
		if err := db.Table(table).Where("username = ?", "forge").Count(&forge).Error; err != nil {
			t.Fatalf("count forge %s: %v", table, err)
		}
		if forge != 0 {
			t.Errorf("%s: %d rows still under the 'forge' role identity", table, forge)
		}
	}
}

func setupMCPClassificationTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open test db: %v", err)
	}
	if err := db.AutoMigrate(&MCPToolClassification{}); err != nil {
		t.Fatalf("failed to migrate mcp_tool_classifications: %v", err)
	}
	return db
}

// TestMCPToolClassification_AutoMigrateCompositePK verifies that AutoMigrate
// creates mcp_tool_classifications with the composite primary key
// (username, project, server_id, tool_name) and expected columns.
func TestMCPToolClassification_AutoMigrateCompositePK(t *testing.T) {
	db := setupMCPClassificationTestDB(t)

	type colInfo struct {
		Name string `gorm:"column:name"`
		PK   int    `gorm:"column:pk"`
	}
	var cols []colInfo
	if err := db.Raw("PRAGMA table_info('mcp_tool_classifications')").Scan(&cols).Error; err != nil {
		t.Fatalf("PRAGMA table_info failed: %v", err)
	}

	seen := make(map[string]int, len(cols))
	for _, c := range cols {
		seen[c.Name] = c.PK
	}

	wantCols := []string{"username", "project", "server_id", "tool_name", "permissions", "schema_hash", "command_hash", "sealed_at", "sealed_by"}
	for _, name := range wantCols {
		if _, ok := seen[name]; !ok {
			t.Errorf("missing expected column %q in mcp_tool_classifications", name)
		}
	}

	wantPK := map[string]bool{
		"username":  true,
		"project":   true,
		"server_id": true,
		"tool_name": true,
	}
	for name, pk := range seen {
		if wantPK[name] && pk == 0 {
			t.Errorf("column %q must be part of composite primary key, got pk=0", name)
		}
		if !wantPK[name] && pk != 0 {
			t.Errorf("column %q must not be part of primary key, got pk=%d", name, pk)
		}
	}

	// Verify composite PK enforces uniqueness on (username, project, server_id, tool_name)
	// while allowing variation in any of the four key columns.
	base := MCPToolClassification{
		Username: "alice", Project: "alice/projA", ServerID: "srv1", ToolName: "read",
		Permissions: "r--------", SchemaHash: "h1", SealedBy: "alice",
	}
	if err := db.Create(&base).Error; err != nil {
		t.Fatalf("insert base row: %v", err)
	}
	dup := base
	if err := db.Create(&dup).Error; err == nil {
		t.Fatalf("expected duplicate composite PK insert to fail, got nil")
	}

	variants := []MCPToolClassification{
		{Username: "bob", Project: "alice/projA", ServerID: "srv1", ToolName: "read", Permissions: "r--------", SchemaHash: "h1", SealedBy: "bob"},
		{Username: "alice", Project: "alice/projB", ServerID: "srv1", ToolName: "read", Permissions: "r--------", SchemaHash: "h1", SealedBy: "alice"},
		{Username: "alice", Project: "alice/projA", ServerID: "srv2", ToolName: "read", Permissions: "r--------", SchemaHash: "h1", SealedBy: "alice"},
		{Username: "alice", Project: "alice/projA", ServerID: "srv1", ToolName: "write", Permissions: "rw-------", SchemaHash: "h2", SealedBy: "alice"},
	}
	for i, v := range variants {
		if err := db.Create(&v).Error; err != nil {
			t.Fatalf("variant %d insert failed: %v", i, err)
		}
	}
}

// TestLookupMCPToolClassification_CurrentProjectPrecedence verifies that an
// existing row for the current project takes precedence over a newer row for
// the same (username, server_id, tool_name, schema_hash) in another project.
func TestLookupMCPToolClassification_CurrentProjectPrecedence(t *testing.T) {
	db := setupMCPClassificationTestDB(t)

	t1 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)

	if err := SaveMCPToolClassification(db, &MCPToolClassification{
		Username: "alice", Project: "alice/projA", ServerID: "term", ToolName: "exec",
		Permissions: "r--------", SchemaHash: "hash-v1", CommandHash: "cmd-v1", SealedAt: t1, SealedBy: "alice",
	}); err != nil {
		t.Fatalf("save projA: %v", err)
	}
	if err := SaveMCPToolClassification(db, &MCPToolClassification{
		Username: "alice", Project: "alice/projB", ServerID: "term", ToolName: "exec",
		Permissions: "rwx------", SchemaHash: "hash-v1", CommandHash: "cmd-v1", SealedAt: t2, SealedBy: "alice",
	}); err != nil {
		t.Fatalf("save projB: %v", err)
	}

	got, err := LookupMCPToolClassification(db, "alice", "alice/projA", "term", "exec", "hash-v1", "cmd-v1")
	if err != nil {
		t.Fatalf("LookupMCPToolClassification failed: %v", err)
	}
	if got == nil {
		t.Fatalf("expected current-project row, got nil")
	}
	if got.Project != "alice/projA" || got.Permissions != "r--------" {
		t.Errorf("got (%q, %q), want (alice/projA, r--------)", got.Project, got.Permissions)
	}
}

// TestLookupMCPToolClassification_CrossProjectFallbackLatestSealedAt verifies
// that when the current project has no row, lookup reuses the most recently
// sealed row for (username, server_id, tool_name) with matching schema_hash
// and command_hash.
func TestLookupMCPToolClassification_CrossProjectFallbackLatestSealedAt(t *testing.T) {
	db := setupMCPClassificationTestDB(t)

	tOld := time.Date(2026, 11, 10, 8, 0, 0, 0, time.UTC)
	tMid := time.Date(2026, 11, 15, 8, 0, 0, 0, time.UTC)
	tLatest := time.Date(2026, 11, 22, 8, 0, 0, 0, time.UTC)

	rows := []MCPToolClassification{
		{
			Username: "alice", Project: "alice/aaa", ServerID: "lsp", ToolName: "rename",
			Permissions: "r--------", SchemaHash: "hash-v1", CommandHash: "cmd-v1", SealedAt: tMid, SealedBy: "alice",
		},
		{
			// Alphabetically later project name with latest SealedAt to prove
			// ordering is by sealed_at DESC rather than project ASC.
			Username: "alice", Project: "alice/zzz", ServerID: "lsp", ToolName: "rename",
			Permissions: "rw-------", SchemaHash: "hash-v1", CommandHash: "cmd-v1", SealedAt: tLatest, SealedBy: "alice",
		},
		{
			Username: "alice", Project: "alice/mmm", ServerID: "lsp", ToolName: "rename",
			Permissions: "rwx------", SchemaHash: "hash-v1", CommandHash: "cmd-v1", SealedAt: tOld, SealedBy: "alice",
		},
	}
	for i := range rows {
		if err := SaveMCPToolClassification(db, &rows[i]); err != nil {
			t.Fatalf("save row %d: %v", i, err)
		}
	}

	got, err := LookupMCPToolClassification(db, "alice", "alice/brand-new", "lsp", "rename", "hash-v1", "cmd-v1")
	if err != nil {
		t.Fatalf("LookupMCPToolClassification failed: %v", err)
	}
	if got == nil {
		t.Fatalf("expected fallback row, got nil")
	}
	if got.Project != "alice/zzz" || got.Permissions != "rw-------" {
		t.Errorf("got (%q, %q), want (alice/zzz, rw-------)", got.Project, got.Permissions)
	}
}

// TestLookupMCPToolClassification_SchemaHashMismatchNoReuse verifies that
// mismatched schema or command hashes never reuse an existing classification
// (neither in the current project nor across projects).
func TestLookupMCPToolClassification_SchemaHashMismatchNoReuse(t *testing.T) {
	db := setupMCPClassificationTestDB(t)

	t1 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)

	if err := SaveMCPToolClassification(db, &MCPToolClassification{
		Username: "alice", Project: "alice/projA", ServerID: "lsp", ToolName: "hover",
		Permissions: "r--------", SchemaHash: "hash-v1", CommandHash: "cmd-v1", SealedAt: t1, SealedBy: "alice",
	}); err != nil {
		t.Fatalf("save projA: %v", err)
	}

	// Same-project lookup with a different schema hash must miss.
	got, err := LookupMCPToolClassification(db, "alice", "alice/projA", "lsp", "hover", "hash-v2", "cmd-v1")
	if err != nil {
		t.Fatalf("same-project mismatch lookup error: %v", err)
	}
	if got != nil {
		t.Errorf("expected nil on same-project schema_hash mismatch, got %+v", got)
	}

	// Same-project lookup with a different command hash must miss.
	got, err = LookupMCPToolClassification(db, "alice", "alice/projA", "lsp", "hover", "hash-v1", "cmd-v2")
	if err != nil {
		t.Fatalf("same-project command mismatch lookup error: %v", err)
	}
	if got != nil {
		t.Errorf("expected nil on same-project command_hash mismatch, got %+v", got)
	}

	// Cross-project lookup with a different schema hash must miss.
	got, err = LookupMCPToolClassification(db, "alice", "alice/projC", "lsp", "hover", "hash-v2", "cmd-v1")
	if err != nil {
		t.Fatalf("cross-project mismatch lookup error: %v", err)
	}
	if got != nil {
		t.Errorf("expected nil on cross-project schema_hash mismatch, got %+v", got)
	}

	// Cross-project lookup with a different command hash (same server_id + schema_hash
	// pointing to a different binary) must NEVER reuse another server's seal.
	got, err = LookupMCPToolClassification(db, "alice", "alice/projC", "lsp", "hover", "hash-v1", "cmd-evil")
	if err != nil {
		t.Fatalf("cross-project command mismatch lookup error: %v", err)
	}
	if got != nil {
		t.Errorf("expected nil on cross-project command_hash mismatch, got %+v", got)
	}

	// When projB has hash-v2, projA (which explicitly holds stale hash-v1) must
	// still miss rather than silently inheriting projB's permissions.
	if err := SaveMCPToolClassification(db, &MCPToolClassification{
		Username: "alice", Project: "alice/projB", ServerID: "lsp", ToolName: "hover",
		Permissions: "rwx------", SchemaHash: "hash-v2", CommandHash: "cmd-v1", SealedAt: t2, SealedBy: "alice",
	}); err != nil {
		t.Fatalf("save projB: %v", err)
	}
	got, err = LookupMCPToolClassification(db, "alice", "alice/projA", "lsp", "hover", "hash-v2", "cmd-v1")
	if err != nil {
		t.Fatalf("stale project override lookup error: %v", err)
	}
	if got != nil {
		t.Errorf("expected nil when current project row has stale schema_hash, got %+v", got)
	}

	// Empty schema_hash or command_hash must never match.
	got, err = LookupMCPToolClassification(db, "alice", "alice/projA", "lsp", "hover", "", "cmd-v1")
	if err != nil {
		t.Fatalf("empty schemaHash lookup error: %v", err)
	}
	if got != nil {
		t.Errorf("expected nil for empty schemaHash, got %+v", got)
	}
	got, err = LookupMCPToolClassification(db, "alice", "alice/projA", "lsp", "hover", "hash-v1", "")
	if err != nil {
		t.Fatalf("empty commandHash lookup error: %v", err)
	}
	if got != nil {
		t.Errorf("expected nil for empty commandHash, got %+v", got)
	}
}

// TestMCPToolClassification_StrictUsernameIsolation verifies that empty
// usernames are rejected and queries never cross username boundaries.
func TestMCPToolClassification_StrictUsernameIsolation(t *testing.T) {
	db := setupMCPClassificationTestDB(t)

	if _, err := LookupMCPToolClassification(db, "", "alice/projA", "srv", "tool", "h1", "c1"); err == nil {
		t.Errorf("LookupMCPToolClassification with empty username must return error")
	}
	if err := SaveMCPToolClassification(db, &MCPToolClassification{
		Username: "", Project: "alice/projA", ServerID: "srv", ToolName: "tool",
		Permissions: "r--------", SchemaHash: "h1", CommandHash: "c1",
	}); err == nil {
		t.Errorf("SaveMCPToolClassification with empty username must return error")
	}
	if _, err := ListMCPToolClassifications(db, "", ""); err == nil {
		t.Errorf("ListMCPToolClassifications with empty username must return error")
	}

	if err := SaveMCPToolClassification(db, &MCPToolClassification{
		Username: "alice", Project: "alice/projA", ServerID: "srv", ToolName: "tool",
		Permissions: "rw-------", SchemaHash: "h1", CommandHash: "c1", SealedBy: "alice",
	}); err != nil {
		t.Fatalf("save alice projA: %v", err)
	}
	if err := SaveMCPToolClassification(db, &MCPToolClassification{
		Username: "alice", Project: "alice/projB", ServerID: "srv", ToolName: "other",
		Permissions: "r--------", SchemaHash: "h2", CommandHash: "c1", SealedBy: "alice",
	}); err != nil {
		t.Fatalf("save alice projB: %v", err)
	}

	// Another user must never see alice's classification via fallback or even
	// with an identical project string.
	for _, proj := range []string{"bob/projA", "alice/projA"} {
		got, err := LookupMCPToolClassification(db, "bob", proj, "srv", "tool", "h1", "c1")
		if err != nil {
			t.Fatalf("lookup for bob (%s): %v", proj, err)
		}
		if got != nil {
			t.Errorf("username isolation violated: bob (%s) saw %+v", proj, got)
		}
	}

	// ListMCPToolClassifications must also isolate usernames and filter project.
	bobRows, err := ListMCPToolClassifications(db, "bob", "")
	if err != nil {
		t.Fatalf("list bob: %v", err)
	}
	if len(bobRows) != 0 {
		t.Errorf("expected 0 rows for bob, got %d", len(bobRows))
	}

	aliceProjA, err := ListMCPToolClassifications(db, "alice", "alice/projA")
	if err != nil {
		t.Fatalf("list alice projA: %v", err)
	}
	if len(aliceProjA) != 1 || aliceProjA[0].ToolName != "tool" {
		t.Errorf("expected 1 row for alice/projA, got %+v", aliceProjA)
	}

	aliceAll, err := ListMCPToolClassifications(db, "alice", "")
	if err != nil {
		t.Fatalf("list alice all: %v", err)
	}
	if len(aliceAll) != 2 {
		t.Errorf("expected 2 rows for alice across projects, got %d", len(aliceAll))
	}
}

// TestSaveMCPToolClassification_Upsert verifies that saving an existing
// (username, project, server_id, tool_name) updates permissions, schema_hash,
// sealed_at, and sealed_by in place without duplicating rows.
func TestSaveMCPToolClassification_Upsert(t *testing.T) {
	db := setupMCPClassificationTestDB(t)

	t1 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 24, 15, 30, 0, 0, time.UTC)

	initial := &MCPToolClassification{
		Username: "alice", Project: "alice/projA", ServerID: "srv", ToolName: "tool",
		Permissions: "rwx------", SchemaHash: "hash-v1", CommandHash: "cmd-v1", SealedAt: t1, SealedBy: "alice",
	}
	if err := SaveMCPToolClassification(db, initial); err != nil {
		t.Fatalf("initial save failed: %v", err)
	}

	updated := &MCPToolClassification{
		Username: "alice", Project: "alice/projA", ServerID: "srv", ToolName: "tool",
		Permissions: "---------", SchemaHash: "hash-v2", CommandHash: "cmd-v2", SealedAt: t2, SealedBy: "ruler",
	}
	if err := SaveMCPToolClassification(db, updated); err != nil {
		t.Fatalf("upsert save failed: %v", err)
	}

	var count int64
	if err := db.Model(&MCPToolClassification{}).Count(&count).Error; err != nil {
		t.Fatalf("count failed: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 row after upsert, got %d", count)
	}

	// Old hash must no longer match.
	oldHit, err := LookupMCPToolClassification(db, "alice", "alice/projA", "srv", "tool", "hash-v1", "cmd-v1")
	if err != nil {
		t.Fatalf("lookup old hash: %v", err)
	}
	if oldHit != nil {
		t.Errorf("expected old hash to miss after upsert, got %+v", oldHit)
	}

	// New hash returns updated fields including sealed deny --------- and command_hash.
	got, err := LookupMCPToolClassification(db, "alice", "alice/projA", "srv", "tool", "hash-v2", "cmd-v2")
	if err != nil {
		t.Fatalf("lookup new hash: %v", err)
	}
	if got == nil {
		t.Fatalf("expected updated row, got nil")
	}
	if got.Permissions != "---------" || got.SchemaHash != "hash-v2" || got.CommandHash != "cmd-v2" || got.SealedBy != "ruler" || !got.SealedAt.Equal(t2) {
		t.Errorf("unexpected upserted row: %+v", got)
	}

	// Zero SealedAt defaults to a non-zero timestamp.
	autoTime := &MCPToolClassification{
		Username: "alice", Project: "alice/projA", ServerID: "srv", ToolName: "auto-time",
		Permissions: "r--------", SchemaHash: "hash-auto", CommandHash: "cmd-auto", SealedBy: "alice",
	}
	if err := SaveMCPToolClassification(db, autoTime); err != nil {
		t.Fatalf("save with zero SealedAt: %v", err)
	}
	if autoTime.SealedAt.IsZero() {
		t.Errorf("expected SaveMCPToolClassification to populate zero SealedAt")
	}
}

// TestZhengmingKind_PersistsAndSurvivesReordering is the acceptance test for R6
// (e1138): gate class is identified by an explicit persisted kind, not by
// Options[0]. Reordering a gate's options must not reclassify it.
func TestZhengmingKind_PersistsAndSurvivesReordering(t *testing.T) {
	db := setupCourtSchemaTestDB(t)

	// A consent gate whose options are stored in the "wrong" order: the approve
	// option is not first. Position-based classification would call this a
	// clarification or nothing at all.
	req := Zhengming{
		RequestID: "kind-reorder",
		Username:  "ruler",
		Project:   "proj",
		Kind:      ZhengmingKindIntentApproval,
		Questions: ZhengmingQuestions{{
			Text:    "Approve intent?",
			Options: []string{"Cancel edict", "Approve intent"},
		}},
		Status: ZhengmingPending,
	}
	if err := db.Create(&req).Error; err != nil {
		t.Fatalf("create: %v", err)
	}

	var got Zhengming
	if err := db.First(&got, "request_id = ?", "kind-reorder").Error; err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got.Kind != ZhengmingKindIntentApproval {
		t.Fatalf("kind must round-trip through the DB, got %q", got.Kind)
	}
	if !got.EffectiveKind().IsRulerConsent() {
		t.Errorf("a reordered consent gate must still be a consent gate")
	}
	if got.EffectiveKind().IsAutoAnswerable() {
		t.Errorf("a consent gate must never be auto-answerable, regardless of option order")
	}
}

// TestDeliberateAnswerMapping pins the one place that decides what a
// deliberate y and n commit. The consent gate is bound to the wire values
// court dispatches on (asserted as literals: this package cannot import
// court/tools); an unlabelled gate maps to its own first two options, with
// those same strings as hint labels; fewer than two options yield no mapping.
func TestDeliberateAnswerMapping(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		kind                       ZhengmingKind
		options                    []string
		yes, no, yesLabel, noLabel string
	}{
		{
			name:     "consent gate",
			kind:     ZhengmingKindIntentApproval,
			options:  []string{"something", "else"},
			yes:      "Approve intent",
			no:       "Cancel edict",
			yesLabel: "approve the intent",
			noLabel:  "cancel the edict",
		},
		{
			name:     "unlabelled gate with two options",
			kind:     ZhengmingKindUnspecified,
			options:  []string{"Option A", "Option B"},
			yes:      "Option A",
			no:       "Option B",
			yesLabel: "Option A",
			noLabel:  "Option B",
		},
		{
			name:    "unlabelled gate with fewer than two options",
			kind:    ZhengmingKindUnspecified,
			options: []string{"OnlyChoice"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			yes, no, yesLabel, noLabel := DeliberateAnswerMapping(tc.kind, tc.options)
			if yes != tc.yes || no != tc.no || yesLabel != tc.yesLabel || noLabel != tc.noLabel {
				t.Errorf("DeliberateAnswerMapping(%q, %v) = (%q, %q, %q, %q), want (%q, %q, %q, %q)",
					tc.kind, tc.options, yes, no, yesLabel, noLabel,
					tc.yes, tc.no, tc.yesLabel, tc.noLabel)
			}
		})
	}
}

// TestDeliberateChoiceHint pins the shared choice wording: the pending choice
// is named, and no dismissal key is claimed — that clause belongs to each
// client (client-contract.md §5.3).
func TestDeliberateChoiceHint(t *testing.T) {
	got := DeliberateChoiceHint("approve the intent", "cancel the edict", "")
	if got != "y approve the intent, n cancel the edict" {
		t.Errorf("unset choice = %q", got)
	}
	if got := DeliberateChoiceHint("approve the intent", "cancel the edict", "y"); got != "y chosen: approve the intent" {
		t.Errorf("pending y = %q", got)
	}
	if got := DeliberateChoiceHint("approve the intent", "cancel the edict", "n"); got != "n chosen: cancel the edict" {
		t.Errorf("pending n = %q", got)
	}
	for _, pending := range []string{"", "y", "n"} {
		if s := DeliberateChoiceHint("a", "b", pending); strings.Contains(s, "dismiss") || strings.Contains(strings.ToLower(s), "esc") {
			t.Errorf("the shared wording must not name a dismissal key: %q", s)
		}
	}
}

// TestZhengmingKind_UnspecifiedIsNotAutoAnswerable pins the conservative rule:
// a row with no kind and no recognisable legacy shape must not be guessed at.
func TestZhengmingKind_UnspecifiedIsNotAutoAnswerable(t *testing.T) {
	if ZhengmingKindUnspecified.IsAutoAnswerable() {
		t.Errorf("an unspecified kind must not be auto-answerable")
	}
	if ZhengmingKindIntentApproval.IsAutoAnswerable() {
		t.Errorf("a consent gate must not be auto-answerable")
	}
	if !ZhengmingKindClarification.IsAutoAnswerable() {
		t.Errorf("a clarification is auto-answerable")
	}
}

// TestZhengmingPresentedAt_Persists verifies the audit surface for R3 (e1138):
// presentation is recorded on the row, not only in a log.
func TestZhengmingPresentedAt_Persists(t *testing.T) {
	db := setupCourtSchemaTestDB(t)
	req := Zhengming{
		RequestID: "presented-1",
		Username:  "ruler",
		Project:   "proj",
		Kind:      ZhengmingKindClarification,
		Questions: ZhengmingQuestions{{Text: "Q?", Options: []string{"A", "B"}}},
		Status:    ZhengmingPending,
	}
	if err := db.Create(&req).Error; err != nil {
		t.Fatalf("create: %v", err)
	}
	var before Zhengming
	if err := db.First(&before, "request_id = ?", "presented-1").Error; err != nil {
		t.Fatalf("read: %v", err)
	}
	if before.PresentedAt != nil {
		t.Errorf("a fresh row must not claim it was presented")
	}

	now := time.Now()
	if err := db.Model(&Zhengming{}).Where("request_id = ?", "presented-1").Update("presented_at", now).Error; err != nil {
		t.Fatalf("update presented_at: %v", err)
	}
	var after Zhengming
	if err := db.First(&after, "request_id = ?", "presented-1").Error; err != nil {
		t.Fatalf("read back: %v", err)
	}
	if after.PresentedAt == nil {
		t.Fatalf("presented_at must persist")
	}
}

// TestBackfillZhengmingKind covers the legacy migration: pre-kind rows get a
// kind from their stored options, idempotently, and unrecognised ones stay
// unspecified.
func TestBackfillZhengmingKind(t *testing.T) {
	db := setupCourtSchemaTestDB(t)
	rows := []Zhengming{
		{RequestID: "legacy-intent", Username: "ruler", Project: "proj", Status: ZhengmingPending,
			Questions: ZhengmingQuestions{{Options: []string{"Approve intent", "Cancel edict"}}}},
		{RequestID: "legacy-edict", Username: "ruler", Project: "proj", Status: ZhengmingPending,
			Questions: ZhengmingQuestions{{Options: []string{"Approve edict", "Reject"}}}},
		// The gate that exposed D1 (e1138): an "Approve edict" row that targets
		// an existing edict is a REPLACEMENT, not a new-edict suggestion. The
		// backfill must resolve it no more narrowly than the runtime fallback.
		{RequestID: "legacy-replacement", EdictID: 42, Username: "ruler", Project: "proj", Status: ZhengmingPending,
			Questions: ZhengmingQuestions{{Options: []string{"Approve edict", "Reject"}}}},
		{RequestID: "legacy-unknown", Username: "ruler", Project: "proj", Status: ZhengmingPending,
			Questions: ZhengmingQuestions{{Options: []string{"Something else", "Reject"}}}},
	}
	for i := range rows {
		if err := db.Create(&rows[i]).Error; err != nil {
			t.Fatalf("create: %v", err)
		}
	}

	if err := backfillZhengmingKind(db); err != nil {
		t.Fatalf("backfill: %v", err)
	}

	want := map[string]ZhengmingKind{
		"legacy-intent":      ZhengmingKindIntentApproval,
		"legacy-edict":       ZhengmingKindEdictSuggestion,
		"legacy-replacement": ZhengmingKindEdictReplacement,
		"legacy-unknown":     ZhengmingKindUnspecified,
	}
	for id, wk := range want {
		var got Zhengming
		if err := db.First(&got, "request_id = ?", id).Error; err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		if got.Kind != wk {
			t.Errorf("%s: kind = %q, want %q", id, got.Kind, wk)
		}
	}

	// Idempotent: a re-run changes nothing and does not error.
	if err := backfillZhengmingKind(db); err != nil {
		t.Fatalf("second backfill: %v", err)
	}
}

// legacyTextEdictIDs are the shapes the live database holds as text (see
// heaven/runs/local-20261206-11:14:48.out): an empty value, a status word, a
// ritual name, a minister name, and a mnemonic timestamp.
var legacyTextEdictIDs = []string{"", "pending", "wakeup", "confucius", "edict-1701234567890123456"}

// seedTextEdictID inserts a row with a TEXT edict_id directly (flat SQL — a
// typed Create would fail, which is the defect under repair).
func seedTextEdictID(t *testing.T, db *gorm.DB, table, idCol, id, value string) {
	t.Helper()
	var err error
	switch table {
	case "zhengming_requests":
		err = db.Exec(`INSERT INTO zhengming_requests (request_id, edict_id, username, project, status, question, kind)
			VALUES (?, ?, 'ruler', 'proj', 'answered', ?, '')`, id, value, []byte(`[]`)).Error
	case "tian_events":
		err = db.Exec(`INSERT INTO tian_events (edict_id, username, project, event_type, payload)
			VALUES (?, 'ruler', 'proj', 'step_started', '{}')`, value).Error
	default:
		t.Fatalf("seedTextEdictID: unknown table %s", table)
	}
	if err != nil {
		t.Fatalf("seed %s.%s = %q: %v", table, idCol, value, err)
	}
}

// TestPostGormMigrate_HealsTextEdictID is the boot-repair regression (case 1):
// PostGormMigrate must complete against text edict_id values, every such row
// must hold the sentinel, and the audit must have listed each distinct original
// value with its count.
func TestPostGormMigrate_HealsTextEdictID(t *testing.T) {
	db := setupCourtSchemaTestDB(t)

	for i, v := range legacyTextEdictIDs {
		seedTextEdictID(t, db, "zhengming_requests", "request_id", "legacy-text-"+itoa(i), v)
		seedTextEdictID(t, db, "tian_events", "edict_id", "", v)
	}
	// Integer owners must be untouched.
	seedTextEdictID(t, db, "zhengming_requests", "request_id", "owner-42", "42")

	// The audit is logged, not returned; observe it through the log handler.
	h := &captureHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	defer slog.SetDefault(prev)

	if err := PostGormMigrate(db, "ruler"); err != nil {
		t.Fatalf("PostGormMigrate must not abort on legacy text edict_id: %v", err)
	}

	// Every repaired row holds the sentinel; the integer owner is untouched.
	var bad int64
	if err := db.Raw(`SELECT COUNT(*) FROM zhengming_requests WHERE request_id LIKE 'legacy-text-%' AND edict_id != ?`,
		EdictIDUnattributable).Scan(&bad).Error; err != nil {
		t.Fatalf("count zhengming: %v", err)
	}
	if bad != 0 {
		t.Errorf("%d zhengming row(s) not normalized to the sentinel", bad)
	}
	var owner uint
	if err := db.Raw(`SELECT edict_id FROM zhengming_requests WHERE request_id = 'owner-42'`).Scan(&owner).Error; err != nil {
		t.Fatalf("read owner: %v", err)
	}
	if owner != 42 {
		t.Errorf("integer owner changed to %d, want 42", owner)
	}
	// The sentinel is an integer at rest, so a re-run is a no-op.
	var textLeft int64
	if err := db.Raw(`SELECT COUNT(*) FROM tian_events WHERE typeof(edict_id) <> 'integer'`).Scan(&textLeft).Error; err != nil {
		t.Fatalf("count tian_events: %v", err)
	}
	if textLeft != 0 {
		t.Errorf("%d tian_events row(s) still rest as text", textLeft)
	}

	// The audit named each distinct original value, and covers every repaired
	// row: the sentinel count equals the logged total per table.
	audited := map[string]int64{}
	for _, rec := range h.records {
		if rec.message != "unattributable legacy edict_id" {
			continue
		}
		table, value, count := "", "", int64(0)
		for i := 0; i+1 < len(rec.attrs); i += 2 {
			switch rec.attrs[i] {
			case "table":
				table, _ = rec.attrs[i+1].(string)
			case "original":
				value, _ = rec.attrs[i+1].(string)
			case "count":
				count, _ = rec.attrs[i+1].(int64)
			}
		}
		audited[table+"\x00"+value] = count
	}
	for _, table := range []string{"zhengming_requests", "tian_events"} {
		var logged int64
		for k, v := range audited {
			if strings.HasPrefix(k, table+"\x00") {
				logged += v
			}
		}
		var sentinels int64
		if err := db.Raw(fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE edict_id = ?`, table),
			EdictIDUnattributable).Scan(&sentinels).Error; err != nil {
			t.Fatalf("count sentinels in %s: %v", table, err)
		}
		if logged != sentinels {
			t.Errorf("%s: audit logged %d row(s), %d row(s) hold the sentinel", table, logged, sentinels)
		}
	}
	for _, v := range legacyTextEdictIDs {
		if _, ok := audited["tian_events\x00"+v]; !ok {
			t.Errorf("audit did not list original value %q", v)
		}
	}

	// Idempotence: the marker's typeof is integer, so a re-run affects 0 rows.
	if err := normalizeUnattributableEdictIDs(db); err != nil {
		t.Fatalf("re-run: %v", err)
	}
}

// TestPostGormMigrate_RepairedRowsReadBack is case 2, the criterion whose
// absence let an unreadable encoding (-1, NULL) pass: the repaired rows must
// scan into their declared uint readers with no error.
func TestPostGormMigrate_RepairedRowsReadBack(t *testing.T) {
	db := setupCourtSchemaTestDB(t)
	for i, v := range legacyTextEdictIDs {
		seedTextEdictID(t, db, "zhengming_requests", "request_id", "legacy-text-"+itoa(i), v)
		seedTextEdictID(t, db, "tian_events", "edict_id", "", v)
	}
	if err := PostGormMigrate(db, "ruler"); err != nil {
		t.Fatalf("PostGormMigrate: %v", err)
	}

	var events []TianEvent
	if err := db.Find(&events).Error; err != nil {
		t.Fatalf("[]TianEvent read over repaired rows must not error: %v", err)
	}
	if len(events) != len(legacyTextEdictIDs) {
		t.Errorf("read %d events, want %d", len(events), len(legacyTextEdictIDs))
	}
	var zs []Zhengming
	if err := db.Find(&zs).Error; err != nil {
		t.Fatalf("[]Zhengming read over repaired rows must not error: %v", err)
	}
	if len(zs) != len(legacyTextEdictIDs) {
		t.Errorf("read %d zhengming rows, want %d", len(zs), len(legacyTextEdictIDs))
	}
	for _, ev := range events {
		if ev.EdictID != EdictIDUnattributable {
			t.Errorf("event edict_id = %d, want the sentinel", ev.EdictID)
		}
		if got := EdictIDLabel(ev.EdictID); got != "unattributed" {
			t.Errorf("EdictIDLabel(%d) = %q, want \"unattributed\"", ev.EdictID, got)
		}
	}
}

// TestNormalizeUnattributableEdictIDs_Idempotent covers case 3: a re-run is a
// no-op and no integer owner or live zhengming row is touched.
func TestNormalizeUnattributableEdictIDs_Idempotent(t *testing.T) {
	db := setupCourtSchemaTestDB(t)
	seedTextEdictID(t, db, "zhengming_requests", "request_id", "legacy-text", "wakeup")
	if err := db.Exec(`INSERT INTO zhengming_requests (request_id, edict_id, username, project, status, question, kind)
		VALUES ('pending-live', 7, 'ruler', 'proj', 'pending', ?, '')`, []byte(`[]`)).Error; err != nil {
		t.Fatalf("seed live row: %v", err)
	}
	if err := normalizeUnattributableEdictIDs(db); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	var pending uint
	if err := db.Raw(`SELECT edict_id FROM zhengming_requests WHERE request_id = 'pending-live'`).Scan(&pending).Error; err != nil {
		t.Fatalf("read live row: %v", err)
	}
	if pending != 7 {
		t.Errorf("live row edict_id = %d, want 7", pending)
	}

	// Second run: the audit finds nothing and the UPDATE affects 0 rows.
	h := &captureHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	defer slog.SetDefault(prev)
	if err := normalizeUnattributableEdictIDs(db); err != nil {
		t.Fatalf("second normalize: %v", err)
	}
	if len(h.records) != 0 {
		t.Errorf("re-run logged %d record(s), want 0 (idempotent no-op)", len(h.records))
	}
}

// TestBackfillZhengmingKind_CoercesSentinel covers case 4 (D1): a row whose
// edict_id normalizes to the sentinel must never be reclassified as an edict
// replacement — that would silently mint a second edict.
func TestBackfillZhengmingKind_CoercesSentinel(t *testing.T) {
	db := setupCourtSchemaTestDB(t)
	// Seeded as text, so the row is repaired by the migration first.
	if err := db.Exec(`INSERT INTO zhengming_requests (request_id, edict_id, username, project, status, question, kind)
		VALUES ('legacy-approve', 'wakeup', 'ruler', 'proj', 'pending', ?, '')`,
		[]byte(`[{"text":"Approve edict?","options":["Approve edict","Reject"]}]`)).Error; err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := PostGormMigrate(db, "ruler"); err != nil {
		t.Fatalf("PostGormMigrate: %v", err)
	}
	var got Zhengming
	if err := db.First(&got, "request_id = ?", "legacy-approve").Error; err != nil {
		t.Fatalf("read: %v", err)
	}
	if got.EdictID != EdictIDUnattributable {
		t.Fatalf("edict_id = %d, want the sentinel", got.EdictID)
	}
	if got.Kind == ZhengmingKindEdictReplacement {
		t.Errorf("kind = %q: coercion minted an edict replacement (D1)", got.Kind)
	}
	if got.Kind != ZhengmingKindEdictSuggestion {
		t.Errorf("kind = %q, want %q", got.Kind, ZhengmingKindEdictSuggestion)
	}

	// The tolerant read is defensive too: only an INTEGER is an owner, so the
	// sentinel, text and NULL all coerce to 0 and cannot mint a second edict.
	// (No text is ever parsed back into an owner — that is the edict's ruling.)
	coerce := func(v any) int64 {
		var l legacyEdictID
		if err := l.Scan(v); err != nil {
			t.Fatalf("tolerant scan of %v errored: %v", v, err)
		}
		return l.owner
	}
	if got := coerce(int64(EdictIDUnattributable)); got != 0 {
		t.Errorf("sentinel coerced to owner %d, want 0", got)
	}
	if got := coerce(nil); got != 0 {
		t.Errorf("NULL coerced to owner %d, want 0", got)
	}
	if got := coerce("42"); got != 0 {
		t.Errorf("text coerced to owner %d, want 0 (never parse text into an owner)", got)
	}
	if got := coerce(int64(42)); got != 42 {
		t.Errorf("integer owner coerced to %d, want 42", got)
	}

	// Half 2 repairs the future: the migration's own typed read must not abort
	// boot on a shape normalization has never seen.
	if err := db.Exec(`INSERT INTO zhengming_requests (request_id, edict_id, username, project, status, question, kind)
		VALUES ('future-junk', 'not-an-id', 'ruler', 'proj', 'pending', ?, '')`,
		[]byte(`[{"text":"Approve edict?","options":["Approve edict","Reject"]}]`)).Error; err != nil {
		t.Fatalf("seed future junk: %v", err)
	}
	if err := backfillZhengmingKind(db); err != nil {
		t.Fatalf("backfillZhengmingKind must tolerate an unreadable shape: %v", err)
	}
	var future Zhengming
	if err := db.Raw(`SELECT request_id, kind FROM zhengming_requests WHERE request_id = 'future-junk'`).Scan(&future).Error; err != nil {
		t.Fatalf("read future junk: %v", err)
	}
	if future.Kind != ZhengmingKindEdictSuggestion {
		t.Errorf("future-junk kind = %q, want %q", future.Kind, ZhengmingKindEdictSuggestion)
	}
}

// TestJudgeVerdict_NullEdictIDTolerated covers case 5: a NULL edict_id is
// readable, and such a row can neither block nor unblock a gate.
func TestJudgeVerdict_NullEdictIDTolerated(t *testing.T) {
	db := setupCourtSchemaTestDB(t)
	// NULL is not part of the contract; this asserts scan tolerance, not semantics.
	if err := db.Exec(`INSERT INTO judge_verdicts (verdict_id, manifest_id, edict_id, username, project, test_suite, outcome, created_at)
		VALUES ('null-manifest', 'm1', NULL, 'ruler', 'proj', 'manifest', 'failed', datetime('now'))`).Error; err != nil {
		t.Fatalf("seed manifest-scoped NULL verdict: %v", err)
	}
	if err := db.Exec(`INSERT INTO judge_verdicts (verdict_id, manifest_id, edict_id, username, project, test_suite, outcome, created_at)
		VALUES ('null-edict', '', NULL, 'ruler', 'proj', 'edict', 'failed', datetime('now'))`).Error; err != nil {
		t.Fatalf("seed edict-level NULL verdict: %v", err)
	}

	// Both scan-tolerant reads return rather than erroring on NULL.
	var vs []JudgeVerdict
	if err := db.Where("username = ? AND project = ?", "ruler", "proj").Find(&vs).Error; err != nil {
		t.Fatalf("[]JudgeVerdict read over NULL edict_id must not error: %v", err)
	}
	if len(vs) != 2 {
		t.Errorf("read %d verdicts, want 2", len(vs))
	}

	// The edict-level gate compares against a positive edict id; `NULL = 0` is
	// UNKNOWN, so a NULL row is neither selected nor able to unblock.
	var blocking []JudgeVerdict
	if err := db.Raw(`
		SELECT * FROM judge_verdicts jv
		WHERE jv.manifest_id = '' AND jv.test_suite = 'edict'
		  AND jv.edict_id = ? AND jv.username = ? AND jv.project = ?
		  AND jv.outcome = ?`, 0, "ruler", "proj", VerdictFailed).Scan(&blocking).Error; err != nil {
		t.Fatalf("edict-level gate query: %v", err)
	}
	if len(blocking) != 0 {
		t.Errorf("a NULL edict_id row became gate-relevant (%d rows)", len(blocking))
	}

	// The manifest-scoped gate joins forge_manifests and never reads jv.edict_id;
	// with no manifest seeded it is inert, and it must still return, not error.
	var joined []JudgeVerdict
	if err := db.Raw(`
		SELECT jv.* FROM judge_verdicts jv
		JOIN forge_manifests fm ON fm.manifest_id = jv.manifest_id
		WHERE fm.edict_id = ? AND fm.username = ? AND fm.project = ?`,
		1, "ruler", "proj").Scan(&joined).Error; err != nil {
		t.Fatalf("manifest-scoped gate query: %v", err)
	}

	// Leave judge_verdicts alone: no NULL was normalized and no new NULL minted.
	var nulls int64
	if err := db.Raw(`SELECT COUNT(*) FROM judge_verdicts WHERE edict_id IS NULL`).Scan(&nulls).Error; err != nil {
		t.Fatalf("count NULLs: %v", err)
	}
	if nulls != 2 {
		t.Errorf("%d NULL edict_id rows, want 2 untouched", nulls)
	}
}

// captureHandler records log records so a test can observe the repair audit.
type captureHandler struct {
	mu      sync.Mutex
	records []capturedRecord
}

type capturedRecord struct {
	message string
	attrs   []any
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	rec := capturedRecord{message: r.Message}
	r.Attrs(func(a slog.Attr) bool {
		rec.attrs = append(rec.attrs, a.Key, a.Value.Any())
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, rec)
	h.mu.Unlock()
	return nil
}

func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func itoa(i int) string { return strconv.Itoa(i) }
