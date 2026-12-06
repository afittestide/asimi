package tools

import (
	"context"
	"encoding/json"
	"fmt"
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
	sessionID string
	called    int
}

func (m *mockDraftCreator) CreateDraftEdict(summary, issueRef, intent, sessionID string) (*storage.Edict, error) {
	m.called++
	m.summary = summary
	m.issueRef = issueRef
	m.intent = intent
	m.sessionID = sessionID
	if m.nextID == 0 {
		m.nextID = 42
	}
	return &storage.Edict{ID: m.nextID, Summary: summary, IssueRef: issueRef, Intent: intent, SessionID: sessionID}, nil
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
	_, err := tool.Call(context.Background(), `{"suggestion":"Draft body","summary":"summary"}`)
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

// TestNewEdictHonoursReviewInEditorForShortDoc is the acceptance test for R7
// (e1138): when review_in_editor is set, a document under 500 characters is
// still sent for review. The threshold must be bypassed, not merely lowered.
func TestNewEdictHonoursReviewInEditorForShortDoc(t *testing.T) {
	drafts := &mockDraftCreator{nextID: 88}
	var reviewed string
	tool := NewEdictTool{
		Ctx:    ToolContext{MinisterID: "secretary"},
		Drafts: drafts,
		NotifyFn: func() func(any) {
			return func(msg any) {
				req, ok := msg.(EditorRequest)
				if !ok {
					return
				}
				reviewed = req.Content
				// The Ruler edits the short document and saves.
				req.ResultChan <- EditorResult{Outcome: EditorModified, Content: req.Content + " (reviewed)"}
			}
		},
	}

	input := `{"suggestion":"short idea","summary":"short","review_in_editor":true}`
	out, err := tool.Call(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if reviewed == "" {
		t.Fatalf("a document under 500 chars with review_in_editor=true must be sent for review")
	}

	var res struct {
		Status   string `json:"status"`
		Modified string `json:"modified"`
		Diff     string `json:"diff"`
		Next     string `json:"next"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("parse result: %v (raw %s)", err, out)
	}
	if res.Status != "ruler_modified" {
		t.Fatalf("expected ruler_modified, got %q", res.Status)
	}
	// Nothing was created: the modification applies nothing.
	if drafts.called != 0 {
		t.Errorf("a modified review must create ZERO edicts, got %d", drafts.called)
	}
	// The re-call contract is stated explicitly.
	if !strings.Contains(res.Next, "without review_in_editor") {
		t.Errorf("the result must state the re-call contract, got %q", res.Next)
	}
	if !strings.Contains(res.Modified, "(reviewed)") {
		t.Errorf("the modified text must be carried back, got %q", res.Modified)
	}
}

// TestNewEdictNilNotifyPrintsDocument is the acceptance test for R7's silence
// rule: a nil notify is not consent and not a review. The document is printed in
// full before proceeding, rather than skipped silently.
func TestNewEdictNilNotifyPrintsDocument(t *testing.T) {
	drafts := &mockDraftCreator{nextID: 9}
	var out strings.Builder
	tool := NewEdictTool{
		Ctx:       ToolContext{MinisterID: "secretary"},
		Drafts:    drafts,
		NotifyFn:  nil, // no seam
		ReviewOut: &out,
	}

	doc := "a short but explicitly reviewed idea"
	input, _ := json.Marshal(map[string]any{
		"suggestion":       doc,
		"summary":          "short",
		"review_in_editor": true,
	})
	if _, err := tool.Call(context.Background(), string(input)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(out.String(), doc) {
		t.Errorf("a nil notify must print the document, got: %q", out.String())
	}
	// With no editor, the tool proceeds to create the draft (the review was
	// shown, not silently dropped).
	if drafts.called != 1 {
		t.Errorf("expected the draft to be created after printing, got %d", drafts.called)
	}
}

// TestRegisteredNewEdictCarriesNotifySeam is the acceptance test for R7's
// "wire the seam" rule: the registered new_edict tool actually carries the
// NotifyFn. An unwired seam relocates the silence.
func TestRegisteredNewEdictCarriesNotifySeam(t *testing.T) {
	r := NewToolRegistry()
	notify := func() func(any) { return func(any) {} }
	RegisterBuiltinTools(r, ToolRegistrationOpts{
		Ctx:          testCtx(),
		DraftCreator: &mockDraftCreator{},
		NotifyFn:     notify,
	})

	entry, ok := r.Get("new_edict")
	if !ok {
		t.Fatal("new_edict must be registered")
	}
	tool, ok := entry.Tool.(NewEdictTool)
	if !ok {
		t.Fatalf("new_edict is %T, want NewEdictTool", entry.Tool)
	}
	if tool.NotifyFn == nil {
		t.Fatal("the registered new_edict must carry the notify seam, not a nil one")
	}
	if tool.NotifyFn() == nil {
		t.Fatal("the registered notify seam must resolve to a function")
	}
}

// TestRegisteredReplaceEdictCarriesNotifySeam closes the same hole for the other
// edict tool: replace_edict's $EDITOR review is unreachable unless the
// registered tool carries the seam. A seam wired for one tool and not the other
// relocates the silence (R7, e1138).
func TestRegisteredReplaceEdictCarriesNotifySeam(t *testing.T) {
	r := NewToolRegistry()
	notify := func() func(any) { return func(any) {} }
	RegisterBuiltinTools(r, ToolRegistrationOpts{
		Ctx:                testCtx(),
		DraftCreator:       &mockDraftCreator{},
		DraftUpdater:       &mockDraftUpdater{},
		ZhengmingRequester: &mockRequester{},
		NotifyFn:           notify,
	})

	entry, ok := r.Get("replace_edict")
	if !ok {
		t.Fatal("replace_edict must be registered")
	}
	tool, ok := entry.Tool.(ReplaceEdictTool)
	if !ok {
		t.Fatalf("replace_edict is %T, want ReplaceEdictTool", entry.Tool)
	}
	if tool.NotifyFn == nil {
		t.Fatal("the registered replace_edict must carry the notify seam")
	}
	if tool.NotifyFn() == nil {
		t.Fatal("the registered replace_edict notify seam must resolve to a function")
	}
}

// TestNewEdictEditorReviewPrintsWhenNoEditorAvailable pins the third clause of
// R8 (e1138): where the editor genuinely cannot be opened, the document is
// printed in full before proceeding — for new_edict's own path, not only for
// replace_edict's shared helper.
func TestNewEdictEditorReviewPrintsWhenNoEditorAvailable(t *testing.T) {
	drafts := &mockDraftCreator{nextID: 11}
	var out strings.Builder
	tool := NewEdictTool{
		Ctx:       ToolContext{MinisterID: "secretary"},
		Drafts:    drafts,
		NotifyFn:  nil, // no editor seam at all
		ReviewOut: &out,
	}
	input, _ := json.Marshal(map[string]any{
		"suggestion":       "an idea that must be shown, not silently accepted",
		"summary":          "shown",
		"review_in_editor": true,
	})
	if _, err := tool.Call(context.Background(), string(input)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out.String(), "an idea that must be shown") {
		t.Fatalf("the document must be printed when no editor can be opened, got %q", out.String())
	}
	if drafts.called != 1 {
		t.Fatalf("after showing the document the draft proceeds, got %d creates", drafts.called)
	}
}

// TestNewEdictDiscardCreatesNothing is the acceptance test for BLOCKING 2
// (e1138): a deliberate discard of the reviewed document is not consent. On
// reviewRejected, new_edict must create ZERO edicts and return status
// "rejected" — mirroring propose.go, not the old fall-through that created the
// very edict the Ruler discarded.
func TestNewEdictDiscardCreatesNothing(t *testing.T) {
	drafts := &mockDraftCreator{nextID: 99}
	tool := NewEdictTool{
		Ctx:    ToolContext{MinisterID: "secretary"},
		Drafts: drafts,
		NotifyFn: func() func(any) {
			return func(msg any) {
				req, ok := msg.(EditorRequest)
				if !ok {
					return
				}
				req.ResultChan <- EditorResult{Outcome: EditorDiscarded}
			}
		},
	}

	input := `{"suggestion":"an idea","summary":"idea","review_in_editor":true}`
	out, err := tool.Call(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var res struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("parse result: %v (raw %s)", err, out)
	}
	if res.Status != "rejected" {
		t.Fatalf("a deliberate discard must return status rejected, got %q", res.Status)
	}
	if drafts.called != 0 {
		t.Fatalf("a deliberate discard must create ZERO edicts, got %d", drafts.called)
	}
}
