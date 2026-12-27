package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/afittestide/asimi/storage"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// mockRequester captures the EdictKey passed to RequestZhengming
type mockRequester struct {
	capturedKey              storage.EdictKey
	capturedQuestions        storage.ZhengmingQuestions
	capturedCallerMinisterID string
	calls                    int
}

func (m *mockRequester) RequestZhengming(ctx context.Context, key storage.EdictKey, questions storage.ZhengmingQuestions, kind storage.ZhengmingKind, priority storage.ZhengmingPriority, callerMinisterID string) (string, error) {
	m.capturedKey = key
	m.capturedQuestions = questions
	m.capturedCallerMinisterID = callerMinisterID
	m.calls++
	return "req-123", nil
}

func TestAskRulerTool_KeyIncludesUsernameAndProject(t *testing.T) {
	mock := &mockRequester{}
	tool := AskRulerTool{
		MinisterID: "secretary",
		Requester:  mock,
		Username:   "daonb",
		Project:    "afittestide-asimi-cli",
	}

	input := `{
		"edict_id": 42,
		"questions": [{"text": "Which approach?", "options": ["A", "B"]}]
	}`

	_, err := tool.Call(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if mock.capturedKey.Username != "daonb" {
		t.Errorf("expected username 'daonb', got %q", mock.capturedKey.Username)
	}
	if mock.capturedKey.Project != "afittestide-asimi-cli" {
		t.Errorf("expected project 'afittestide-asimi-cli', got %q", mock.capturedKey.Project)
	}
	if mock.capturedKey.ID != 42 {
		t.Errorf("expected edict_id 42, got %d", mock.capturedKey.ID)
	}
}

func TestAskRulerTool_CallPassesMinisterIDAsCallerMinisterID(t *testing.T) {
	mock := &mockRequester{}
	tool := AskRulerTool{
		MinisterID: "chancellor",
		Requester:  mock,
		Username:   "daonb",
		Project:    "afittestide-asimi-cli",
	}

	input := `{
		"edict_id": 99,
		"questions": [{"text": "Approve?", "options": ["Yes", "No"]}]
	}`

	_, err := tool.Call(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if mock.capturedCallerMinisterID != "chancellor" {
		t.Errorf("expected callerMinisterID 'chancellor', got %q", mock.capturedCallerMinisterID)
	}
}

func TestAskRulerTool_CallPassesMinisterIDAsCallerMinisterID_ForDifferentMinisters(t *testing.T) {
	tests := []struct {
		ministerID string
	}{
		{"secretary"},
		{"chancellor"},
		{"war"},
		{"judge"},
		{"forge"},
	}

	for _, tt := range tests {
		t.Run(tt.ministerID, func(t *testing.T) {
			mock := &mockRequester{}
			tool := AskRulerTool{
				MinisterID: tt.ministerID,
				Requester:  mock,
				Username:   "daonb",
				Project:    "afittestide-asimi-cli",
			}

			input := `{
				"edict_id": 1,
				"questions": [{"text": "OK?", "options": ["Yes", "No"]}]
			}`

			_, err := tool.Call(context.Background(), input)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if mock.capturedCallerMinisterID != tt.ministerID {
				t.Errorf("expected callerMinisterID %q, got %q", tt.ministerID, mock.capturedCallerMinisterID)
			}
		})
	}
}

func setupSuggestEdictTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open test db: %v", err)
	}
	if err := db.AutoMigrate(&storage.Edict{}, &storage.Seal{}, &storage.Zhengming{}); err != nil {
		t.Fatalf("failed to migrate: %v", err)
	}
	return db
}

type mockDraftCreator struct {
	nextID    uint
	summary   string
	issueRef  string
	intent    string
	kind      string
	sessionID string
	called    int
}

func (m *mockDraftCreator) CreateDraftEdict(summary, issueRef, intent, kind, sessionID string) (*storage.Edict, error) {
	m.called++
	m.summary = summary
	m.issueRef = issueRef
	m.intent = intent
	m.kind = kind
	m.sessionID = sessionID
	if m.nextID == 0 {
		m.nextID = 42
	}
	return &storage.Edict{ID: m.nextID, Summary: summary, IssueRef: issueRef, Intent: intent, Kind: storage.EdictKind(kind), SessionID: sessionID}, nil
}

type mockDraftUpdater struct {
	edictID  uint
	intent   string
	summary  string
	issueRef string
	called   int
}

func (m *mockDraftUpdater) UpdateDraftEdict(edictID uint, intent, summary, issueRef string) error {
	m.called++
	m.edictID = edictID
	m.intent = intent
	m.summary = summary
	m.issueRef = issueRef
	return nil
}

func TestNewEdictTool_CreatesDraftEdict(t *testing.T) {
	db := setupSuggestEdictTestDB(t)
	drafts := &mockDraftCreator{nextID: 77}
	tool := NewEdictTool{
		Ctx: ToolContext{
			DB:         db,
			Username:   "sageuser",
			Project:    "myproject",
			MinisterID: "secretary",
		},
		Drafts: drafts,
	}

	input := `{
		"suggestion": "Create a new edict for something",
		"summary": "new edict",
		"kind": "strike",
		"evidence": "court/court.go:10",
		"issue_ref": "afittestide/asimi-cli#168"
	}`

	ctx := context.WithValue(context.Background(), SessionIDKey{}, "sess-123")
	out, err := tool.Call(ctx, input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if out != `{"status":"drafted","edict_id":77}` {
		t.Errorf("unexpected output: %s", out)
	}
	if drafts.called != 1 {
		t.Fatalf("expected DraftCreator called once, got %d", drafts.called)
	}
	if drafts.summary != "new edict" {
		t.Errorf("expected summary 'new edict', got %q", drafts.summary)
	}
	if drafts.issueRef != "afittestide/asimi-cli#168" {
		t.Errorf("expected issue_ref 'afittestide/asimi-cli#168', got %q", drafts.issueRef)
	}
	if drafts.sessionID != "sess-123" {
		t.Errorf("expected session_id 'sess-123', got %q", drafts.sessionID)
	}
	if !strings.Contains(drafts.intent, "Issue-Ref: afittestide/asimi-cli#168") {
		t.Errorf("expected Issue-Ref annotation in intent, got:\n%s", drafts.intent)
	}
	if !strings.Contains(drafts.intent, "court/court.go:10") {
		t.Errorf("expected evidence in intent, got:\n%s", drafts.intent)
	}
	if drafts.kind != "strike" {
		t.Errorf("expected kind 'strike' passed to CreateDraftEdict, got %q", drafts.kind)
	}
}

// TestNewEdictTool_KindIsRequiredAndStrict asserts creation is strict: a
// caller that supplies no kind, or a value that is neither strike nor castle,
// gets an error rather than a quiet strike.
func TestNewEdictTool_KindIsRequiredAndStrict(t *testing.T) {
	schema := (NewEdictTool{}).ParameterSchema()
	required, _ := schema["required"].([]string)
	if !containsString(required, "kind") {
		t.Fatalf("new_edict schema must list kind as required, got %v", required)
	}
	kindProp, _ := schema["properties"].(map[string]any)["kind"].(map[string]any)
	enum, _ := kindProp["enum"].([]string)
	if len(enum) != 2 || !containsString(enum, "strike") || !containsString(enum, "castle") {
		t.Fatalf("new_edict kind enum must be [strike castle], got %v", enum)
	}

	for _, tc := range []struct {
		name  string
		input string
	}{
		{"missing kind", `{"suggestion":"Do it","summary":"s"}`},
		{"empty kind", `{"suggestion":"Do it","summary":"s","kind":""}`},
		{"unknown kind", `{"suggestion":"Do it","summary":"s","kind":"siege"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			drafts := &mockDraftCreator{nextID: 9}
			tool := NewEdictTool{
				Ctx:    ToolContext{MinisterID: "secretary"},
				Drafts: drafts,
			}
			if _, err := tool.Call(context.Background(), tc.input); err == nil {
				t.Fatalf("expected an error for %s, got nil", tc.name)
			}
			if drafts.called != 0 {
				t.Fatalf("no draft may be created for %s, got %d calls", tc.name, drafts.called)
			}
		})
	}
}

func containsString(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

func TestReplaceEdictTool_PassesEdictIDInKey(t *testing.T) {
	db := setupSuggestEdictTestDB(t)

	// Create an existing intent-approved edict
	edict := storage.Edict{
		ID:       10,
		Username: "sageuser",
		Project:  "myproject",
		Intent:   "Original intent",
	}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("failed to create edict: %v", err)
	}
	if err := storage.NewSealService(db).GrantSeal(edict.Key(), "ruler", "intent", nil); err != nil {
		t.Fatalf("failed to grant ruler intent seal: %v", err)
	}

	mock := &mockRequester{}
	tool := ReplaceEdictTool{
		Ctx: ToolContext{
			DB:         db,
			Username:   "sageuser",
			Project:    "myproject",
			MinisterID: "chancellor",
		},
		Requester: mock,
	}

	input := `{
		"suggestion": "Add more tests",
		"summary": "improve test coverage",
		"edict_id": 10
	}`

	_, err := tool.Call(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if mock.capturedKey.ID != 10 {
		t.Errorf("expected edict_id 10 in key, got %d", mock.capturedKey.ID)
	}
	if mock.capturedKey.Username != "sageuser" {
		t.Errorf("expected username 'sageuser', got %q", mock.capturedKey.Username)
	}
	if mock.capturedKey.Project != "myproject" {
		t.Errorf("expected project 'myproject', got %q", mock.capturedKey.Project)
	}
	if mock.capturedCallerMinisterID != "chancellor" {
		t.Errorf("expected callerMinisterID 'chancellor', got %q", mock.capturedCallerMinisterID)
	}
}

func TestReplaceEdictTool_UpdatesDraftInPlace(t *testing.T) {
	db := setupSuggestEdictTestDB(t)

	// Draft edict: no (ruler, intent) seal
	edict := storage.Edict{
		ID:       11,
		Username: "sageuser",
		Project:  "myproject",
		Intent:   "Initial draft",
	}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("failed to create draft edict: %v", err)
	}

	mockReq := &mockRequester{}
	updater := &mockDraftUpdater{}
	tool := ReplaceEdictTool{
		Ctx: ToolContext{
			DB:         db,
			Username:   "sageuser",
			Project:    "myproject",
			MinisterID: "secretary",
		},
		Requester: mockReq,
		Drafts:    updater,
	}

	input := `{
		"suggestion": "Revised draft intent",
		"summary": "revised summary",
		"edict_id": 11
	}`

	out, err := tool.Call(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out != `{"status":"updated","edict_id":11}` {
		t.Errorf("unexpected output: %s", out)
	}
	if updater.called != 1 {
		t.Fatalf("expected DraftUpdater called once, got %d", updater.called)
	}
	if updater.edictID != 11 || updater.summary != "revised summary" || !strings.Contains(updater.intent, "Revised draft intent") {
		t.Errorf("unexpected updater args: %+v", updater)
	}
	if len(mockReq.capturedQuestions) != 0 {
		t.Errorf("draft replace must not raise Ruler Zhengming, got %d questions", len(mockReq.capturedQuestions))
	}

	// Large (>500 char) draft revision must bypass both $EDITOR and Ruler Zhengming.
	editorInvoked := false
	tool.NotifyFn = func() func(any) {
		return func(any) { editorInvoked = true }
	}
	largeInput, _ := json.Marshal(map[string]any{
		"suggestion": strings.Repeat("draft line\n", 60),
		"summary":    "large draft revision",
		"edict_id":   11,
	})
	out, err = tool.Call(context.Background(), string(largeInput))
	if err != nil {
		t.Fatalf("unexpected error on large draft update: %v", err)
	}
	if out != `{"status":"updated","edict_id":11}` {
		t.Errorf("unexpected output on large draft update: %s", out)
	}
	if editorInvoked {
		t.Error("draft replace must not invoke $EDITOR review")
	}
	if len(mockReq.capturedQuestions) != 0 {
		t.Errorf("large draft replace must not raise Ruler Zhengming, got %d questions", len(mockReq.capturedQuestions))
	}

	// Missing DraftUpdater on a draft target must fail loudly.
	noUpdaterTool := ReplaceEdictTool{Ctx: tool.Ctx, Requester: mockReq}
	if _, err := noUpdaterTool.Call(context.Background(), input); err == nil {
		t.Error("expected error when DraftUpdater is nil for draft target")
	}
}

func TestNewEdictTool_NilDraftCreatorReturnsError(t *testing.T) {
	tool := NewEdictTool{
		Ctx: ToolContext{Username: "sageuser", Project: "myproject", MinisterID: "secretary"},
	}
	_, err := tool.Call(context.Background(), `{"suggestion":"Draft body","summary":"summary","kind":"strike"}`)
	if err == nil {
		t.Fatal("expected error when DraftCreator is nil")
	}
}

func TestReplaceEdictTool_BlockedTargetStillRoutesThroughZhengming(t *testing.T) {
	db := setupSuggestEdictTestDB(t)
	edict := storage.Edict{ID: 12, Username: "sageuser", Project: "myproject", Intent: "Blocked intent"}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("create edict: %v", err)
	}
	if err := storage.NewSealService(db).GrantSeal(edict.Key(), "ruler", "intent", nil); err != nil {
		t.Fatalf("grant ruler intent: %v", err)
	}
	// Pending zhengming puts an intent-approved edict into EdictBlocked.
	if err := db.Create(&storage.Zhengming{
		RequestID: "zm-blocked-12",
		EdictID:   edict.ID,
		Username:  edict.Username,
		Project:   edict.Project,
		Status:    storage.ZhengmingPending,
		Priority:  storage.PriorityNormal,
	}).Error; err != nil {
		t.Fatalf("create zhengming: %v", err)
	}

	mockReq := &mockRequester{}
	updater := &mockDraftUpdater{}
	tool := ReplaceEdictTool{
		Ctx:       ToolContext{DB: db, Username: "sageuser", Project: "myproject", MinisterID: "secretary"},
		Requester: mockReq,
		Drafts:    updater,
	}
	_, err := tool.Call(context.Background(), `{"edict_id":12,"suggestion":"Replacement","summary":"replace blocked"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if updater.called != 0 {
		t.Errorf("blocked edict must not use draft in-place updater, called %d times", updater.called)
	}
	if mockReq.calls != 1 {
		t.Errorf("blocked edict must route through Ruler Zhengming, got %d calls", mockReq.calls)
	}
}

func TestReplaceEdictTool_NonexistentEdictReturnsError(t *testing.T) {
	db := setupSuggestEdictTestDB(t)
	mock := &mockRequester{}
	tool := ReplaceEdictTool{
		Ctx: ToolContext{
			DB:         db,
			Username:   "sageuser",
			Project:    "myproject",
			MinisterID: "chancellor",
		},
		Requester: mock,
	}

	input := `{
		"suggestion": "Refine something",
		"summary": "refinement",
		"edict_id": 999
	}`

	if _, err := tool.Call(context.Background(), input); err == nil {
		t.Fatal("expected error for nonexistent edict, got nil")
	}
	if mock.calls != 0 {
		t.Errorf("expected no zhengming raised for a nonexistent target, got %d calls", mock.calls)
	}
}

func TestReplaceEdictTool_WrongUserProjectReturnsError(t *testing.T) {
	db := setupSuggestEdictTestDB(t)

	// Create an edict belonging to a different user/project
	edict := storage.Edict{
		ID:       5,
		Username: "otheruser",
		Project:  "otherproject",
		Intent:   "Someone else's edict",
	}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("failed to create edict: %v", err)
	}

	mock := &mockRequester{}
	tool := ReplaceEdictTool{
		Ctx: ToolContext{
			DB:         db,
			Username:   "sageuser",
			Project:    "myproject",
			MinisterID: "chancellor",
		},
		Requester: mock,
	}

	input := fmt.Sprintf(`{
		"suggestion": "Refine edict",
		"summary": "refinement",
		"edict_id": %d
	}`, edict.ID)

	_, err := tool.Call(context.Background(), input)
	if err == nil {
		t.Fatal("expected error for edict belonging to different user/project, got nil")
	}
}

// TestReplaceEdictTool_RefusesCancelledTargetWithoutRaisingZhengming is the
// e873 Defect-5 guard: a cancelled edict must be refused at CALL time, before
// any zhengming is raised, so the Ruler's approval can never be consumed by a
// dead target (the observed failure: the gh #180 design approved against
// cancelled edict 180 and lost).
func TestReplaceEdictTool_RefusesCancelledTargetWithoutRaisingZhengming(t *testing.T) {
	db := setupSuggestEdictTestDB(t)
	cancelled := time.Date(2026, 4, 5, 12, 0, 0, 0, time.UTC)
	edict := storage.Edict{
		ID:          180,
		Username:    "sageuser",
		Project:     "myproject",
		Intent:      "A tombstone",
		CancelledAt: &cancelled,
	}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("failed to create edict: %v", err)
	}

	mock := &mockRequester{}
	tool := ReplaceEdictTool{
		Ctx: ToolContext{
			DB:         db,
			Username:   "sageuser",
			Project:    "myproject",
			MinisterID: "chancellor",
		},
		Requester: mock,
	}

	input := `{
		"suggestion": "The gh 180 mandate design",
		"summary": "trust dialog mandate chooser",
		"edict_id": 180
	}`

	_, err := tool.Call(context.Background(), input)
	if err == nil {
		t.Fatal("expected error for cancelled target, got nil")
	}
	if !strings.Contains(err.Error(), "cancelled") || !strings.Contains(err.Error(), "new_edict") {
		t.Errorf("error should name the state and instruct to use new_edict, got: %v", err)
	}
	if mock.calls != 0 {
		t.Errorf("no zhengming must be raised for a cancelled target, got %d calls", mock.calls)
	}
}

// TestReplaceEdictTool_RefusesSealedTargetWithoutRaisingZhengming: a
// ruler-sealed edict's intent is frozen history; refining it would silently
// invalidate a completed seal chain.
func TestReplaceEdictTool_RefusesSealedTargetWithoutRaisingZhengming(t *testing.T) {
	db := setupSuggestEdictTestDB(t)
	edict := storage.Edict{
		ID:       7,
		Username: "sageuser",
		Project:  "myproject",
		Intent:   "Sealed intent",
	}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("failed to create edict: %v", err)
	}
	if err := storage.NewSealService(db).GrantSeal(storage.EdictKey{ID: 7, Username: "sageuser", Project: "myproject"}, "ruler", "earth", nil); err != nil {
		t.Fatalf("failed to grant ruler seal: %v", err)
	}

	mock := &mockRequester{}
	tool := ReplaceEdictTool{
		Ctx: ToolContext{
			DB:         db,
			Username:   "sageuser",
			Project:    "myproject",
			MinisterID: "chancellor",
		},
		Requester: mock,
	}

	input := `{
		"suggestion": "Rewrite the sealed intent",
		"summary": "rewrite",
		"edict_id": 7
	}`

	_, err := tool.Call(context.Background(), input)
	if err == nil {
		t.Fatal("expected error for sealed target, got nil")
	}
	if !strings.Contains(err.Error(), "sealed") || !strings.Contains(err.Error(), "new_edict") {
		t.Errorf("error should name the state and instruct to use new_edict, got: %v", err)
	}
	if mock.calls != 0 {
		t.Errorf("no zhengming must be raised for a sealed target, got %d calls", mock.calls)
	}
}

// TestEdictToolDescriptionsStateContract verifies new_edict describes draft
// creation through the Chancellor and replace_edict describes both draft
// in-place updates and the Ruler Zhengming / ruler_modified loop.
func TestEdictToolDescriptionsStateRulerModifiedContract(t *testing.T) {
	newDesc := (NewEdictTool{}).Description()
	if !strings.Contains(newDesc, "draft") || !strings.Contains(newDesc, "Chancellor") {
		t.Errorf("new_edict description must mention draft and Chancellor, got:\n%s", newDesc)
	}

	replaceDesc := (ReplaceEdictTool{}).Description()
	if !strings.Contains(replaceDesc, "ruler_modified") {
		t.Errorf("replace_edict description must mention ruler_modified, got:\n%s", replaceDesc)
	}
	if !strings.Contains(replaceDesc, "nothing was saved") {
		t.Errorf("replace_edict description must state nothing was saved on ruler_modified, got:\n%s", replaceDesc)
	}
	if !strings.Contains(replaceDesc, "Zhengming") {
		t.Errorf("replace_edict description must state the zhengming (async request) nature, got:\n%s", replaceDesc)
	}
	if !strings.Contains(replaceDesc, "draft") {
		t.Errorf("replace_edict description must mention draft in-place updates, got:\n%s", replaceDesc)
	}
}

// TestNewEdictOpensNoEditor is the acceptance test for R4 (e1146): creating an
// edict opens NO editor, for any payload length and with or without a host
// notify seam. The Ruler reviews an intent once, at the consent gate, on the
// text the Chancellor approved — a review here lands on a draft the Chancellor
// is about to rewrite and taught the Ruler to stop reading the editor.
func TestNewEdictOpensNoEditor(t *testing.T) {
	// A payload well past the old 500-character threshold, so a surviving
	// threshold cannot pass this test by accident.
	long := strings.Repeat("A requirement line the Chancellor will rewrite.\n", 40)

	for _, tc := range []struct {
		name   string
		tool   NewEdictTool
		seam   bool
		schema bool
	}{
		{name: "no notify seam, short payload"},
		{name: "no notify seam, long payload", seam: false},
		{name: "registered tool with a notify seam", seam: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			drafts := &mockDraftCreator{nextID: 88}
			opened := 0
			notify := func() func(any) {
				return func(msg any) {
					if _, ok := msg.(EditorRequest); ok {
						opened++
					}
				}
			}

			tool := tc.tool
			tool.Ctx = ToolContext{MinisterID: "secretary"}
			tool.Drafts = drafts

			// The registered tool is what production dispatches; if it ever
			// regrows an editor seam, this asserts the seam is never used.
			if tc.seam {
				r := NewToolRegistry()
				RegisterBuiltinTools(r, ToolRegistrationOpts{
					Ctx:          testCtx(),
					DraftCreator: drafts,
					NotifyFn:     notify,
				})
				entry, ok := r.Get("new_edict")
				if !ok {
					t.Fatal("new_edict must be registered")
				}
				registered, ok := entry.Tool.(NewEdictTool)
				if !ok {
					t.Fatalf("new_edict is %T, want NewEdictTool", entry.Tool)
				}
				tool = registered
			}

			suggestion := "short idea"
			if strings.Contains(tc.name, "long") || tc.seam {
				suggestion = long
			}
			input, _ := json.Marshal(map[string]any{
				"suggestion":       suggestion,
				"summary":          "short",
				"kind":             "strike",
				"review_in_editor": true, // a stale caller must be ignored, not honoured
			})
			out, err := tool.Call(context.Background(), string(input))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if opened != 0 {
				t.Fatalf("new_edict must open no editor, got %d EditorRequests", opened)
			}
			if drafts.called != 1 {
				t.Fatalf("the draft must be created immediately, got %d creates", drafts.called)
			}
			if !strings.Contains(out, `"status":"drafted"`) {
				t.Fatalf("expected a drafted status, got %s", out)
			}
			if strings.Contains(out, "ruler_modified") {
				t.Fatalf("new_edict must no longer report a review outcome, got %s", out)
			}
		})
	}
}

// TestNewEdictSchemaOffersNoReview asserts no dead parameter or field is left
// behind (R4, e1146): the schema must not offer a review the tool never
// performs, and the struct must not keep the editor seam or the fallback writer
// that only a review needed.
func TestNewEdictSchemaOffersNoReview(t *testing.T) {
	props, ok := (NewEdictTool{}).ParameterSchema()["properties"].(map[string]any)
	if !ok {
		t.Fatal("new_edict schema must declare properties")
	}
	if _, found := props["review_in_editor"]; found {
		t.Fatal("new_edict must not offer review_in_editor: the tool opens no editor")
	}
	if strings.Contains((NewEdictTool{}).Description(), "review_in_editor") {
		t.Error("new_edict's description must not promise a review pass")
	}

	// A dead field is a dead parameter one refactor away from being used again.
	typ := reflect.TypeOf(NewEdictTool{})
	for _, dead := range []string{"NotifyFn", "ReviewOut"} {
		if _, found := typ.FieldByName(dead); found {
			t.Errorf("new_edict must not keep the %s field: it exists only to open an editor", dead)
		}
	}
}

// TestReplaceEdictDraftAppliesWithoutEditor is the acceptance test for R4's
// second half (e1146): the drafting loop's draft path applies the Secretary's
// revision and opens NO editor, so a drafting round raises exactly one review
// and it is the consent gate. An explicit review_in_editor from a stale caller
// is ignored, not honoured.
func TestReplaceEdictDraftAppliesWithoutEditor(t *testing.T) {
	drafts := &mockDraftUpdater{}
	ctx, id := setupDraftEdictCtx(t)
	opened := 0
	tool := ReplaceEdictTool{
		Ctx:    ctx,
		Drafts: drafts,
		NotifyFn: func() func(any) {
			return func(msg any) {
				if _, ok := msg.(EditorRequest); ok {
					opened++
				}
			}
		},
	}
	input, _ := json.Marshal(map[string]any{
		"edict_id": id, "suggestion": "the Secretary's revision", "summary": "s",
		"review_in_editor": true,
	})
	result, err := tool.Call(context.Background(), string(input))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if opened != 0 {
		t.Fatalf("replace_edict's draft path must open no editor, got %d EditorRequests", opened)
	}
	if drafts.called != 1 {
		t.Fatalf("the draft must be updated once, got %d", drafts.called)
	}
	if !strings.Contains(result, `"status":"updated"`) {
		t.Fatalf("expected an updated status, got %s", result)
	}
	if strings.Contains(result, "review_in_editor") {
		t.Fatalf("the result must not carry a review contract the draft path no longer has: %s", result)
	}
}

// TestReplaceEdictNonDraftReviewKept asserts the out-of-scope path is intact:
// a large non-draft replacement still gets its $EDITOR review pass.
func TestReplaceEdictNonDraftReviewKept(t *testing.T) {
	requester := &reviewRequester{}
	ctx, id := setupApprovedEdictCtx(t)
	opened := 0
	tool := ReplaceEdictTool{
		Ctx:       ctx,
		Requester: requester,
		NotifyFn: func() func(any) {
			return func(msg any) {
				req, ok := msg.(EditorRequest)
				if !ok {
					return
				}
				opened++
				req.ResultChan <- EditorResult{Outcome: EditorUnchanged}
			}
		},
	}
	input, _ := json.Marshal(map[string]any{
		"edict_id": id, "suggestion": strings.Repeat("long replacement text. ", 40), "summary": "s",
	})
	if _, err := tool.Call(context.Background(), string(input)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if opened != 1 {
		t.Fatalf("the non-draft path's review is out of e1146's scope and must survive, got %d reviews", opened)
	}
	if len(requester.asked) != 1 {
		t.Fatalf("expected one zhengming request after the review, got %d", len(requester.asked))
	}
}
