package rpc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/afittestide/asimi/court"
	courtmcp "github.com/afittestide/asimi/court/mcp"
	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/courtapi"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/afittestide/asimi/internal/wire"
	"github.com/afittestide/asimi/storage"
	"github.com/maximhq/bifrost/core/schemas"
)

// fakeCourt embeds courtapi.Client so any method the test
// doesn't stub panics at runtime (reaching the nil embedded interface).
// Only the methods exercised by TestCourtRPCLoopback are defined.
type fakeCourt struct {
	courtapi.Client

	mu               sync.Mutex
	hasIDs           map[string]bool
	resetLog         []string
	edicts           map[uint]*storage.Edict
	seals            map[uint][]storage.Seal
	sealNotes        map[uint]string
	intentSeals      map[uint]string
	fallback         bool
	cancels          []string
	clears           []string
	pauses           []string
	resumes          []string
	parks            []string
	unpauses         []string
	continueKeys     []storage.EdictKey
	ensuredWorktrees []uint   // edict IDs passed to EnsureEdictWorktree
	messages         []string // "target/role/content"
	ctxFiles         []string // "target/path/content"
	rollbacks        []string // "target/snapshot"
	zhengAns         []string // "reqID/answer"
	sessions         map[string]court.SessionState
	compacted        []string // "target/prompt"
	shellCmds        []runners.Input
	events           []struct {
		Key       storage.EdictKey
		EventType storage.CourtEvent
		Payload   storage.JSON
	}
	prompts  []string // "target/message"
	restored []string // "tabType/N"
	listed   []string // providers passed to ListModels

	// Seam request: the Court-side answer the trust dialog reads (edict 1036).
	seams    []config.Seam
	seamsErr error
	mandates []config.Selections

	// MCP status snapshot returned by fakeCourt.MCPStatus.
	mcpStatus    []court.MCPServerStatus
	mcpStatusErr error
}

func newFakeCourt() *fakeCourt {
	return &fakeCourt{
		hasIDs:      map[string]bool{},
		edicts:      map[uint]*storage.Edict{},
		seals:       map[uint][]storage.Seal{},
		sealNotes:   map[uint]string{},
		intentSeals: map[uint]string{},
		sessions:    map[string]court.SessionState{},
	}
}

func (f *fakeCourt) HasMinister(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hasIDs[id]
}

func (f *fakeCourt) ResetMinisterSession(id string, channelID ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resetLog = append(f.resetLog, id)
}

func (f *fakeCourt) EdictKey(edictID uint) storage.EdictKey {
	return storage.EdictKey{ID: edictID, Username: "alice", Project: "asimi"}
}

func (f *fakeCourt) CourtEdictKey() storage.EdictKey {
	return storage.EdictKey{ID: 0, Username: "alice", Project: "asimi"}
}

func (f *fakeCourt) CreateEdict(issueRef, intent, sessionID string) (*storage.Edict, error) {
	return f.makeEdict(issueRef, intent)
}

func (f *fakeCourt) CreateEdictSilent(issueRef, intent, sessionID string) (*storage.Edict, error) {
	return f.makeEdict(issueRef, intent)
}

func (f *fakeCourt) CancelEdict(edictID uint) error {
	return nil
}

func (f *fakeCourt) AppendToIntent(edictID uint, clarification string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if e, ok := f.edicts[edictID]; ok {
		e.Intent += "\n\n---\n**Clarification:**\n" + clarification
	}
	return nil
}

func (f *fakeCourt) SetIntent(edictID uint, intent string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if e, ok := f.edicts[edictID]; ok {
		e.Intent = intent
	}
	return nil
}

func (f *fakeCourt) makeEdict(issueRef, intent string) (*storage.Edict, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := uint(len(f.edicts) + 1)
	e := &storage.Edict{ID: id, Username: "alice", Project: "asimi", IssueRef: issueRef, Intent: intent}
	f.edicts[id] = e
	return e, nil
}

func (f *fakeCourt) GetEdict(edictID uint) (*storage.Edict, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.edicts[edictID]
	if !ok {
		return nil, errors.New("edict not found")
	}
	return e, nil
}

func (f *fakeCourt) GrantRulerSeal(edictID uint, notes string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.edicts[edictID]; !ok {
		return errors.New("edict not found")
	}
	f.sealNotes[edictID] = notes
	return nil
}

func (f *fakeCourt) GrantIntentSeal(edictID uint, ministerID string, metadata storage.JSON) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.edicts[edictID]; !ok {
		return errors.New("edict not found")
	}
	f.intentSeals[edictID] = ministerID
	return nil
}

func (f *fakeCourt) ListActiveEdicts() ([]storage.ActiveEdict, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]storage.ActiveEdict, 0, len(f.edicts))
	for _, e := range f.edicts {
		out = append(out, storage.ActiveEdict{Edict: *e})
	}
	return out, nil
}

func (f *fakeCourt) HandleZhengmingResponse(ctx context.Context, requestID, answer string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.zhengAns = append(f.zhengAns, requestID+"/"+answer)
	return nil
}

func (f *fakeCourt) CancelZhengming(requestID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancels = append(f.cancels, requestID)
}

func (f *fakeCourt) AllowRunnerFallback(allow bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fallback = allow
}

func (f *fakeCourt) AddSessionMessage(target, role, content string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages = append(f.messages, target+"/"+role+"/"+content)
	return nil
}

func (f *fakeCourt) ClearSessionHistory(target string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clears = append(f.clears, target)
	return nil
}

func (f *fakeCourt) RollbackSession(target string, snap int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rollbacks = append(f.rollbacks, target)
	return nil
}

func (f *fakeCourt) AddSessionContextFile(target, path, content string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ctxFiles = append(f.ctxFiles, target+"/"+path+"/"+content)
	return nil
}

func (f *fakeCourt) CompactSession(ctx context.Context, target, prompt string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.compacted = append(f.compacted, target+"/"+prompt)
	return "summary for " + target, nil
}

func (f *fakeCourt) SessionState(target string) court.SessionState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessions[target]
}

func (f *fakeCourt) GetSessionExport(target string) (*court.SessionExport, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	state, ok := f.sessions[target]
	if !ok {
		return nil, fmt.Errorf("no session for tab %q", target)
	}
	return &court.SessionExport{
		ID:             state.ChannelID,
		ContextFiles:   state.ContextFiles,
		AssistantLabel: "Chancellor",
	}, nil
}

func (f *fakeCourt) GetEdictSeals(key storage.EdictKey) ([]storage.Seal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seals[key.ID], nil
}

func (f *fakeCourt) PublishEvent(key storage.EdictKey, et storage.CourtEvent, payload storage.JSON) uint {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, struct {
		Key       storage.EdictKey
		EventType storage.CourtEvent
		Payload   storage.JSON
	}{key, et, payload})
	return uint(len(f.events))
}

func (f *fakeCourt) RunShellCommand(ctx context.Context, in runners.Input) (runners.Output, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shellCmds = append(f.shellCmds, in)
	return runners.Output{Output: "ran: " + in.Command, ExitCode: "0"}, nil
}

func (f *fakeCourt) SubmitPrompt(target string, p *court.Prompt) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prompts = append(f.prompts, target+"/"+p.Message)
	return nil
}

func (f *fakeCourt) RestoreMinisterSession(tabType string, msgs []schemas.ChatMessage, channelID ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restored = append(f.restored, tabType+"/"+intString(len(msgs)))
	return nil
}

func (f *fakeCourt) TakeSnapshot() court.Snapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return court.Snapshot{
		TakenAt: time.Unix(1700000000, 0),
		Rituals: []court.RitualEntry{{RitualName: "swift-strike", EdictID: 9, State: "running", CurrentStep: 1, TotalSteps: 3}},
	}
}

func (f *fakeCourt) EnsureEdictWorktree(_ context.Context, edictID uint) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensuredWorktrees = append(f.ensuredWorktrees, edictID)
	return filepath.Join(".agents", "worktrees", fmt.Sprintf("e%d", edictID)), nil
}

func (f *fakeCourt) ListModels(provider string) (*schemas.BifrostListModelsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listed = append(f.listed, provider)
	name := provider + " display"
	ctx := 128000
	prompt := "0.005"
	resp := &schemas.BifrostListModelsResponse{
		Data: []schemas.Model{{
			ID:            provider + "-model",
			Name:          &name,
			ContextLength: &ctx,
			Pricing:       &schemas.Pricing{Prompt: &prompt},
		}},
		NextPageToken: "tok",
	}
	resp.ExtraFields.Provider = schemas.OpenAI
	resp.ExtraFields.RequestType = schemas.ListModelsRequest
	return resp, nil
}

func (f *fakeCourt) CancelTab(channelID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancels = append(f.cancels, "tab:"+channelID)
}

func (f *fakeCourt) ApproximateContextSize(provider, model string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if provider == "openai" && model == "gpt-4o" {
		return 128000
	}
	return 0
}

func (f *fakeCourt) PauseRitual(channelID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pauses = append(f.pauses, channelID)
	return true
}

func (f *fakeCourt) ResumeRitual(channelID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumes = append(f.resumes, channelID)
	return true
}

func (f *fakeCourt) ParkRitual(channelID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.parks = append(f.parks, channelID)
	return true
}

func (f *fakeCourt) UnpauseRitual(channelID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unpauses = append(f.unpauses, channelID)
	return true
}

func (f *fakeCourt) ContinueEdict(key storage.EdictKey) court.ContinueResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.continueKeys = append(f.continueKeys, key)
	return court.ContinueResult{
		Status:     court.ContinueResumedExecution,
		RitualName: "castle-siege",
		Step:       2,
		Message:    "resuming castle-siege from step 2",
	}
}

func (f *fakeCourt) CancellableStreamCtx(_ string) context.Context {
	return context.Background()
}

// SessionSeams returns the seam request the committed config recorded, or the
// read failure the test injected. An empty (nil) seam list with a nil error is
// the honest "no extra host assets requested" answer (edict 1036).
func (f *fakeCourt) SessionSeams() ([]config.Seam, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seams, f.seamsErr
}

// ApplyMandate records the Ruler's answer so the wire test can assert the
// selections arrived intact rather than merely that the call returned.
func (f *fakeCourt) ApplyMandate(sel config.Selections) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mandates = append(f.mandates, sel)
	return nil
}

func (f *fakeCourt) MCPStatus() ([]court.MCPServerStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mcpStatus, f.mcpStatusErr
}

func intString(n int) string {
	switch n {
	case 0:
		return "0"
	case 1:
		return "1"
	case 2:
		return "2"
	case 3:
		return "3"
	default:
		return "many"
	}
}

// TestCourtRPCLoopback exercises the wire-safe subset of the
// Court RPC surface end-to-end over net.Pipe.
func TestCourtRPCLoopback(t *testing.T) {
	impl := newFakeCourt()
	impl.hasIDs["secretary"] = true
	impl.hasIDs["chancellor"] = true

	pa, pb := net.Pipe()
	server := New(pa, Options{})
	clientConn := New(pb, Options{})

	RegisterCourtHandlers(server, impl)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = server.Serve() }()
	go func() { defer wg.Done(); _ = clientConn.Serve() }()
	defer func() {
		_ = clientConn.Close()
		_ = server.Close()
		wg.Wait()
	}()

	client := NewCourtClient(clientConn)

	if !client.HasMinister("secretary") {
		t.Error("HasMinister(chancellor) = false")
	}
	if client.HasMinister("unknown") {
		t.Error("HasMinister(unknown) = true")
	}

	client.ResetMinisterSession("chancellor")
	impl.mu.Lock()
	if got := impl.resetLog; len(got) != 1 || got[0] != "chancellor" {
		t.Errorf("resetLog = %v", got)
	}
	impl.mu.Unlock()

	if k := client.EdictKey(42); k.ID != 42 || k.Username != "alice" {
		t.Errorf("EdictKey = %+v", k)
	}
	if k := client.CourtEdictKey(); k.ID != 0 {
		t.Errorf("CourtEdictKey = %+v", k)
	}

	e, err := client.CreateEdict("#7", "add feature", "")
	if err != nil {
		t.Fatalf("CreateEdict: %v", err)
	}
	if e.Intent != "add feature" || e.ID == 0 {
		t.Errorf("edict = %+v", e)
	}

	got, err := client.GetEdict(e.ID)
	if err != nil {
		t.Fatalf("GetEdict: %v", err)
	}
	if got.Intent != "add feature" {
		t.Errorf("got = %+v", got)
	}

	if _, err := client.GetEdict(99); err == nil {
		t.Error("GetEdict(99): want error")
	}

	// CancelEdict round-trip.
	if err := client.CancelEdict(e.ID); err != nil {
		t.Fatalf("CancelEdict: %v", err)
	}
	impl.mu.Lock()
	if len(impl.edicts) == 0 || impl.edicts[e.ID] == nil {
		t.Errorf("edict %d should still exist after cancel", e.ID)
	}
	impl.mu.Unlock()

	// AppendToIntent round-trip.
	if err := client.AppendToIntent(e.ID, "additional context"); err != nil {
		t.Fatalf("AppendToIntent: %v", err)
	}
	impl.mu.Lock()
	if ed := impl.edicts[e.ID]; ed != nil {
		if !strings.Contains(ed.Intent, "additional context") {
			t.Errorf("intent after AppendToIntent = %q", ed.Intent)
		}
	}
	impl.mu.Unlock()

	// SetIntent round-trip — should replace, not append.
	if err := client.SetIntent(e.ID, "brand new intent"); err != nil {
		t.Fatalf("SetIntent: %v", err)
	}
	impl.mu.Lock()
	if ed := impl.edicts[e.ID]; ed != nil {
		if ed.Intent != "brand new intent" {
			t.Errorf("intent after SetIntent = %q, want %q", ed.Intent, "brand new intent")
		}
	}
	impl.mu.Unlock()

	if err := client.GrantRulerSeal(e.ID, "looks good"); err != nil {
		t.Fatalf("GrantRulerSeal: %v", err)
	}
	impl.mu.Lock()
	if impl.sealNotes[e.ID] != "looks good" {
		t.Errorf("sealNotes[%d] = %q", e.ID, impl.sealNotes[e.ID])
	}
	impl.mu.Unlock()

	active, err := client.ListActiveEdicts()
	if err != nil {
		t.Fatalf("ListActiveEdicts: %v", err)
	}
	if len(active) != 1 || active[0].ID != e.ID {
		t.Errorf("active = %+v", active)
	}

	client.CancelZhengming("req-1")
	impl.mu.Lock()
	if len(impl.cancels) != 1 || impl.cancels[0] != "req-1" {
		t.Errorf("cancels = %v", impl.cancels)
	}
	impl.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := client.HandleZhengmingResponse(ctx, "req-2", "yes"); err != nil {
		t.Fatalf("HandleZhengmingResponse: %v", err)
	}
	impl.mu.Lock()
	if len(impl.zhengAns) != 1 || impl.zhengAns[0] != "req-2/yes" {
		t.Errorf("zhengAns = %v", impl.zhengAns)
	}
	impl.mu.Unlock()

	client.AllowRunnerFallback(true)
	impl.mu.Lock()
	if !impl.fallback {
		t.Error("AllowRunnerFallback not applied")
	}
	impl.mu.Unlock()

	if err := client.ClearSessionHistory("ruling"); err != nil {
		t.Fatalf("ClearSessionHistory: %v", err)
	}
	if err := client.RollbackSession("ruling", 5); err != nil {
		t.Fatalf("RollbackSession: %v", err)
	}
	if err := client.AddSessionMessage("ruling", "human", "hi"); err != nil {
		t.Fatalf("AddSessionMessage: %v", err)
	}
	impl.mu.Lock()
	if len(impl.clears) != 1 || impl.clears[0] != "ruling" {
		t.Errorf("clears = %v", impl.clears)
	}
	if len(impl.rollbacks) != 1 {
		t.Errorf("rollbacks = %v", impl.rollbacks)
	}
	if len(impl.messages) != 1 || impl.messages[0] != "ruling/human/hi" {
		t.Errorf("messages = %v", impl.messages)
	}
	impl.mu.Unlock()

	// AddSessionContextFile, CompactSession, SessionState, GetEdictSeals,
	// PublishEvent, RunShellCommand, SubmitPrompt, RestoreMinisterSession.

	if err := client.AddSessionContextFile("ruling", "a.go", "package x"); err != nil {
		t.Fatalf("AddSessionContextFile: %v", err)
	}
	impl.mu.Lock()
	if len(impl.ctxFiles) != 1 || impl.ctxFiles[0] != "ruling/a.go/package x" {
		t.Errorf("ctxFiles = %v", impl.ctxFiles)
	}
	impl.mu.Unlock()

	summary, err := client.CompactSession(ctx, "ruling", "summarise")
	if err != nil {
		t.Fatalf("CompactSession: %v", err)
	}
	if summary != "summary for ruling" {
		t.Errorf("summary = %q", summary)
	}

	impl.mu.Lock()
	impl.sessions["ruling"] = court.SessionState{
		Exists:              true,
		ChannelID:           "ruling",
		MessageCount:        3,
		MessageSnapshot:     2,
		ContextUsagePercent: 0.42,
		ContextInfo:         court.ContextInfo{Model: "claude", TotalTokens: 200000, UsedTokens: 42000},
		ContextFiles:        map[string]string{"a.go": "package x"},
	}
	impl.mu.Unlock()
	state := client.SessionState("ruling")
	if !state.Exists || state.ChannelID != "ruling" || state.MessageCount != 3 ||
		state.ContextInfo.Model != "claude" || state.ContextInfo.UsedTokens != 42000 ||
		state.ContextFiles["a.go"] != "package x" {
		t.Errorf("SessionState round-trip: %+v", state)
	}

	// GetSessionExport round-trip: the assistant label must survive msgpack.
	exp, err := client.GetSessionExport("ruling")
	if err != nil {
		t.Fatalf("GetSessionExport: %v", err)
	}
	if exp.AssistantLabel != "Chancellor" {
		t.Errorf("assistant_label after msgpack round-trip = %q, want %q", exp.AssistantLabel, "Chancellor")
	}
	if exp.GetAssistantLabel() != "Chancellor" {
		t.Errorf("GetAssistantLabel() = %q, want %q", exp.GetAssistantLabel(), "Chancellor")
	}

	// PublishEvent + GetEdictSeals.
	payload := storage.JSON{"note": "shipping"}
	id := client.PublishEvent(storage.EdictKey{ID: 9, Username: "alice", Project: "asimi"}, storage.EventEdictCreated, payload)
	if id == 0 {
		t.Error("PublishEvent: zero ID")
	}
	impl.mu.Lock()
	if len(impl.events) != 1 || impl.events[0].EventType != storage.EventEdictCreated || impl.events[0].Payload["note"] != "shipping" {
		t.Errorf("events = %+v", impl.events)
	}
	impl.seals[9] = []storage.Seal{{SealID: "s1", EdictID: 9, MinisterID: "judge"}}
	impl.mu.Unlock()
	seals, err := client.GetEdictSeals(storage.EdictKey{ID: 9})
	if err != nil {
		t.Fatalf("GetEdictSeals: %v", err)
	}
	if len(seals) != 1 || seals[0].MinisterID != "judge" {
		t.Errorf("seals = %+v", seals)
	}

	// RunShellCommand.
	out, err := client.RunShellCommand(ctx, runners.Input{Command: "echo hi", Description: "test"})
	if err != nil {
		t.Fatalf("RunShellCommand: %v", err)
	}
	if out.Output != "ran: echo hi" || out.ExitCode != "0" {
		t.Errorf("RunShellCommand out = %+v", out)
	}

	// SubmitPrompt (ctx should be rebuilt server-side).
	if err := client.SubmitPrompt("secretary", &court.Prompt{
		Message:      "hello shogun",
		EdictKey:     storage.EdictKey{ID: 42},
		ChannelID:    "ruling",
		ContextFiles: map[string]string{"x.md": "hi"},
	}); err != nil {
		t.Fatalf("SubmitPrompt: %v", err)
	}
	impl.mu.Lock()
	if len(impl.prompts) != 1 || impl.prompts[0] != "secretary/hello shogun" {
		t.Errorf("prompts = %v", impl.prompts)
	}
	impl.mu.Unlock()

	// RestoreMinisterSession.
	msgs := []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser}, {Role: schemas.ChatMessageRoleAssistant}}
	if err := client.RestoreMinisterSession("ruling", msgs); err != nil {
		t.Fatalf("RestoreMinisterSession: %v", err)
	}
	impl.mu.Lock()
	if len(impl.restored) != 1 || impl.restored[0] != "ruling/2" {
		t.Errorf("restored = %v", impl.restored)
	}
	impl.mu.Unlock()

	// TakeSnapshot.
	snap := client.TakeSnapshot()
	if len(snap.Rituals) != 1 || snap.Rituals[0].RitualName != "swift-strike" || snap.Rituals[0].CurrentStep != 1 {
		t.Errorf("snapshot rituals = %+v", snap.Rituals)
	}

	// CancelTab.
	client.CancelTab("ruling")
	impl.mu.Lock()
	// Previous cancels[0] was "req-1" from CancelZhengming; CancelTab appends "tab:ruling".
	sawCancelTab := false
	for _, c := range impl.cancels {
		if c == "tab:ruling" {
			sawCancelTab = true
			break
		}
	}
	if !sawCancelTab {
		t.Errorf("CancelTab not recorded: %v", impl.cancels)
	}
	impl.mu.Unlock()

	// PauseRitual / ResumeRitual round-trip.
	if !client.PauseRitual("e633") {
		t.Error("PauseRitual(e633) = false")
	}
	impl.mu.Lock()
	if len(impl.pauses) != 1 || impl.pauses[0] != "e633" {
		t.Errorf("pauses = %v", impl.pauses)
	}
	impl.mu.Unlock()

	if !client.ResumeRitual("e633") {
		t.Error("ResumeRitual(e633) = false")
	}
	impl.mu.Lock()
	if len(impl.resumes) != 1 || impl.resumes[0] != "e633" {
		t.Errorf("resumes = %v", impl.resumes)
	}
	impl.mu.Unlock()

	// ParkRitual / UnpauseRitual round-trip: the park gesture and the abort
	// path's unpause are distinct methods on the wire.
	if !client.ParkRitual("e633") {
		t.Error("ParkRitual(e633) = false")
	}
	impl.mu.Lock()
	if len(impl.parks) != 1 || impl.parks[0] != "e633" {
		t.Errorf("parks = %v", impl.parks)
	}
	impl.mu.Unlock()

	if !client.UnpauseRitual("e633") {
		t.Error("UnpauseRitual(e633) = false")
	}
	impl.mu.Lock()
	if len(impl.unpauses) != 1 || impl.unpauses[0] != "e633" {
		t.Errorf("unpauses = %v", impl.unpauses)
	}
	impl.mu.Unlock()

	// ContinueEdict round-trip: the key crosses the wire and the Court's
	// ContinueResult (status, ritual name, step, message) comes back intact.
	res := client.ContinueEdict(storage.EdictKey{ID: 633, Username: "alice", Project: "asimi"})
	if res.Status != court.ContinueResumedExecution || res.RitualName != "castle-siege" ||
		res.Step != 2 || res.Message != "resuming castle-siege from step 2" {
		t.Errorf("ContinueEdict round-trip = %+v", res)
	}
	impl.mu.Lock()
	if len(impl.continueKeys) != 1 || impl.continueKeys[0].ID != 633 {
		t.Errorf("continueKeys = %v", impl.continueKeys)
	}
	impl.mu.Unlock()

	// ListModels round-trip: the response must cross the wire intact,
	// including the pointer fields and ExtraFields that bifrost uses in
	// practice (the edict flagged codec-carryability as the risk).
	resp, err := client.ListModels("openai")
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(resp.Data) != 1 || resp.Data[0].ID != "openai-model" {
		t.Errorf("ListModels response = %+v", resp)
	}
	if resp.Data[0].Name == nil || *resp.Data[0].Name != "openai display" {
		t.Errorf("ListModels Name = %v", resp.Data[0].Name)
	}
	if resp.Data[0].ContextLength == nil || *resp.Data[0].ContextLength != 128000 {
		t.Errorf("ListModels ContextLength = %v", resp.Data[0].ContextLength)
	}
	if resp.Data[0].Pricing == nil || resp.Data[0].Pricing.Prompt == nil || *resp.Data[0].Pricing.Prompt != "0.005" {
		t.Errorf("ListModels Pricing = %+v", resp.Data[0].Pricing)
	}
	if resp.NextPageToken != "tok" {
		t.Errorf("ListModels NextPageToken = %q", resp.NextPageToken)
	}
	if resp.ExtraFields.Provider != schemas.OpenAI || resp.ExtraFields.RequestType != schemas.ListModelsRequest {
		t.Errorf("ListModels ExtraFields = %+v", resp.ExtraFields)
	}
	impl.mu.Lock()
	if len(impl.listed) != 1 || impl.listed[0] != "openai" {
		t.Errorf("listed providers = %v", impl.listed)
	}
	impl.mu.Unlock()
}

// TestLoopbackCourtListModelsReachesWire asserts LoopbackCourt.ListModels
// goes through the RPC surface rather than the in-process Local court.
func TestLoopbackCourtListModelsReachesWire(t *testing.T) {
	impl := newFakeCourt()

	pa, pb := net.Pipe()
	server := New(pa, Options{})
	clientConn := New(pb, Options{})
	RegisterCourtHandlers(server, impl)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = server.Serve() }()
	go func() { defer wg.Done(); _ = clientConn.Serve() }()
	defer func() {
		_ = clientConn.Close()
		_ = server.Close()
		wg.Wait()
	}()

	var localCalls []string
	local := &listModelsOnlyCourt{
		fakeCourt: newFakeCourt(),
		onList:    func(p string) { localCalls = append(localCalls, p) },
	}
	lb := NewLoopbackCourt(clientConn, local)

	resp, err := lb.ListModels("anthropic")
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(resp.Data) != 1 || resp.Data[0].ID != "anthropic-model" {
		t.Errorf("response = %+v", resp)
	}

	impl.mu.Lock()
	serverCalls := len(impl.listed)
	impl.mu.Unlock()
	if serverCalls != 1 {
		t.Errorf("server-side ListModels calls = %d, want 1", serverCalls)
	}
	if len(localCalls) != 0 {
		t.Errorf("Local.ListModels was called %v; want wire path", localCalls)
	}
}

// listModelsOnlyCourt records calls to Local.ListModels so the test can
// detect an accidental in-process fallback.
type listModelsOnlyCourt struct {
	*fakeCourt
	onList func(string)
}

func (c *listModelsOnlyCourt) ListModels(provider string) (*schemas.BifrostListModelsResponse, error) {
	c.onList(provider)
	return c.fakeCourt.ListModels(provider)
}

// TestLoopbackCourtListModelsLocalFallback pins the retained fallback:
// a LoopbackCourt with no CourtClient (nil embed) must serve through
// Local, and with neither must error rather than panic.
func TestLoopbackCourtListModelsLocalFallback(t *testing.T) {
	var localCalls []string
	local := &listModelsOnlyCourt{
		fakeCourt: newFakeCourt(),
		onList:    func(p string) { localCalls = append(localCalls, p) },
	}
	lb := &LoopbackCourt{Local: local} // no CourtClient

	resp, err := lb.ListModels("ollama")
	if err != nil {
		t.Fatalf("ListModels (local fallback): %v", err)
	}
	if len(resp.Data) != 1 || resp.Data[0].ID != "ollama-model" {
		t.Errorf("response = %+v", resp)
	}
	if len(localCalls) != 1 || localCalls[0] != "ollama" {
		t.Errorf("localCalls = %v", localCalls)
	}

	empty := &LoopbackCourt{}
	if _, err := empty.ListModels("openai"); err == nil {
		t.Error("ListModels with no client and no local: want error, got nil")
	}
}

// TestCourtClientListModelsServerErrorPropagates asserts a server-side
// failure reaches the caller intact, rather than being swallowed by the
// wire layer.
func TestCourtClientListModelsServerErrorPropagates(t *testing.T) {
	impl := &erroringListModelsCourt{fakeCourt: newFakeCourt()}

	pa, pb := net.Pipe()
	server := New(pa, Options{})
	clientConn := New(pb, Options{})
	RegisterCourtHandlers(server, impl)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = server.Serve() }()
	go func() { defer wg.Done(); _ = clientConn.Serve() }()
	defer func() {
		_ = clientConn.Close()
		_ = server.Close()
		wg.Wait()
	}()

	client := NewCourtClient(clientConn)
	if _, err := client.ListModels("openai"); err == nil {
		t.Fatal("ListModels: want server error, got nil")
	} else if !strings.Contains(err.Error(), "LLM client not initialized") {
		t.Errorf("ListModels error = %v, want wrapped server error", err)
	}
}

type erroringListModelsCourt struct {
	*fakeCourt
}

func (c *erroringListModelsCourt) ListModels(string) (*schemas.BifrostListModelsResponse, error) {
	return nil, errors.New("LLM client not initialized")
}

// TestMethodListModelsRegistered guards against a refactor silently
// dropping the method from the RPC surface.
func TestMethodListModelsRegistered(t *testing.T) {
	impl := newFakeCourt()

	pa, pb := net.Pipe()
	server := New(pa, Options{})
	clientConn := New(pb, Options{})
	RegisterCourtHandlers(server, impl)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = server.Serve() }()
	go func() { defer wg.Done(); _ = clientConn.Serve() }()
	defer func() {
		_ = clientConn.Close()
		_ = server.Close()
		wg.Wait()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	raw, err := clientConn.Call(ctx, MethodListModels, ListModelsParams{Provider: "openai"})
	if err != nil {
		t.Fatalf("MethodListModels not served: %v", err)
	}
	var r ListModelsResult
	if err := wire.Decode(raw, &r); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if r.Response == nil || len(r.Response.Data) != 1 {
		t.Errorf("result = %+v", r)
	}
}

// TestApproximateContextSizeRoundTrip verifies the registry helper crosses the
// wire intact, mirroring the MethodListModels test.
func TestApproximateContextSizeRoundTrip(t *testing.T) {
	impl := newFakeCourt()

	pa, pb := net.Pipe()
	server := New(pa, Options{})
	clientConn := New(pb, Options{})
	RegisterCourtHandlers(server, impl)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = server.Serve() }()
	go func() { defer wg.Done(); _ = clientConn.Serve() }()
	defer func() {
		_ = clientConn.Close()
		_ = server.Close()
		wg.Wait()
	}()

	client := NewCourtClient(clientConn)
	if got := client.ApproximateContextSize("openai", "gpt-4o"); got != 128000 {
		t.Errorf("ApproximateContextSize = %d, want 128000", got)
	}
	if got := client.ApproximateContextSize("openai", "unknown"); got != 0 {
		t.Errorf("ApproximateContextSize(unknown) = %d, want 0", got)
	}
}

// TestMethodApproximateContextSizeRegistered guards against a refactor silently
// dropping the method from the RPC surface.
func TestMethodApproximateContextSizeRegistered(t *testing.T) {
	impl := newFakeCourt()

	pa, pb := net.Pipe()
	server := New(pa, Options{})
	clientConn := New(pb, Options{})
	RegisterCourtHandlers(server, impl)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = server.Serve() }()
	go func() { defer wg.Done(); _ = clientConn.Serve() }()
	defer func() {
		_ = clientConn.Close()
		_ = server.Close()
		wg.Wait()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	raw, err := clientConn.Call(ctx, MethodApproximateContextSize, ApproximateContextSizeParams{Provider: "openai", Model: "gpt-4o"})
	if err != nil {
		t.Fatalf("MethodApproximateContextSize not served: %v", err)
	}
	var r ApproximateContextSizeResult
	if err := wire.Decode(raw, &r); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if r.Size != 128000 {
		t.Errorf("result = %+v", r)
	}
}

// TestLoopbackCourtApproximateContextSizeReachesWire asserts LoopbackCourt's
// registry lookup goes through the RPC surface rather than the in-process
// Local court, so the TUI never links the registry directly.
func TestLoopbackCourtApproximateContextSizeReachesWire(t *testing.T) {
	impl := newFakeCourt()

	pa, pb := net.Pipe()
	server := New(pa, Options{})
	clientConn := New(pb, Options{})
	RegisterCourtHandlers(server, impl)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = server.Serve() }()
	go func() { defer wg.Done(); _ = clientConn.Serve() }()
	defer func() {
		_ = clientConn.Close()
		_ = server.Close()
		wg.Wait()
	}()

	// A local court that would return a different value: reaching it would
	// prove the wire path was bypassed.
	local := &approxTrackingCourt{fakeCourt: newFakeCourt(), size: 4242}
	lb := NewLoopbackCourt(clientConn, local)

	if got := lb.ApproximateContextSize("openai", "gpt-4o"); got != 128000 {
		t.Errorf("ApproximateContextSize = %d, want 128000 (wire path)", got)
	}
	if len(local.calls) != 0 {
		t.Errorf("Local.ApproximateContextSize was called %v; want wire path", local.calls)
	}
}

// approxTrackingCourt records calls to Local.ApproximateContextSize so a test
// can detect an accidental in-process fallback.
type approxTrackingCourt struct {
	*fakeCourt
	size  int
	calls []string
}

func (c *approxTrackingCourt) ApproximateContextSize(provider, model string) int {
	c.calls = append(c.calls, provider+":"+model)
	return c.size
}

// TestLoopbackCourtApproximateContextSizeLocalFallback pins the retained
// fallback: a LoopbackCourt with no CourtClient (nil embed) must serve through
// Local, and with neither must return 0 rather than panic.
func TestLoopbackCourtApproximateContextSizeLocalFallback(t *testing.T) {
	local := &approxTrackingCourt{fakeCourt: newFakeCourt(), size: 4242}
	lb := &LoopbackCourt{Local: local} // no CourtClient

	if got := lb.ApproximateContextSize("openai", "gpt-4o"); got != 4242 {
		t.Errorf("ApproximateContextSize (local fallback) = %d, want 4242", got)
	}
	if len(local.calls) != 1 || local.calls[0] != "openai:gpt-4o" {
		t.Errorf("local.calls = %v", local.calls)
	}

	empty := &LoopbackCourt{}
	if got := empty.ApproximateContextSize("openai", "gpt-4o"); got != 0 {
		t.Errorf("ApproximateContextSize with no client and no local = %d, want 0", got)
	}
}

// startSeamPair wires a fake Court to a CourtClient over net.Pipe and returns
// the typed client plus a cleanup that closes both ends.
func startSeamPair(t *testing.T, impl *fakeCourt) (*CourtClient, func()) {
	t.Helper()

	pa, pb := net.Pipe()
	server := New(pa, Options{})
	clientConn := New(pb, Options{})
	RegisterCourtHandlers(server, impl)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = server.Serve() }()
	go func() { defer wg.Done(); _ = clientConn.Serve() }()

	return NewCourtClient(clientConn), func() {
		_ = clientConn.Close()
		_ = server.Close()
		wg.Wait()
	}
}

// TestCourtClient_SessionSeams_EmptyIsNotAnError pins the distinction ling
// 4158031f exists for: a successful read that yields no seams comes back as
// (nil, nil), while a read that never reached the Court comes back with an
// error. Collapsing the two was the defect — it made a broken RPC look exactly
// like "the repository requested nothing" (edict 1036).
func TestCourtClient_SessionSeams_EmptyIsNotAnError(t *testing.T) {
	impl := newFakeCourt()
	client, stop := startSeamPair(t, impl)
	defer stop()

	seams, err := client.SessionSeams()
	if err != nil {
		t.Fatalf("an empty successful answer is not a read failure: %v", err)
	}
	if len(seams) != 0 {
		t.Fatalf("seams = %d, want none to grant", len(seams))
	}
}

// TestCourtClient_SessionSeams_ReturnsTheRequestedAssets proves the concrete
// seams survive the wire intact, so the dialog lists the real request instead
// of a truncated one.
func TestCourtClient_SessionSeams_ReturnsTheRequestedAssets(t *testing.T) {
	impl := newFakeCourt()
	impl.seams = []config.Seam{
		{Kind: config.SeamMount, Label: "/home/u/.config/gcloud", Mount: config.Mount{
			Source: "/home/u/.config/gcloud", Destination: "/root/.config/gcloud", ReadOnly: true,
		}},
		{Kind: config.SeamEnv, Label: "GOOGLE_APPLICATION_CREDENTIALS", EnvName: "GOOGLE_APPLICATION_CREDENTIALS"},
	}
	client, stop := startSeamPair(t, impl)
	defer stop()

	seams, err := client.SessionSeams()
	if err != nil {
		t.Fatalf("SessionSeams: %v", err)
	}
	if len(seams) != 2 {
		t.Fatalf("seams = %d, want the mount and the env var", len(seams))
	}
	if seams[0].Kind != config.SeamMount || seams[0].Mount.Source != "/home/u/.config/gcloud" {
		t.Errorf("mount seam = %+v, want the requested gcloud mount", seams[0])
	}
	if !seams[0].Mount.ReadOnly {
		t.Error("the requested read-only default must survive the wire")
	}
	if seams[1].Kind != config.SeamEnv || seams[1].EnvName != "GOOGLE_APPLICATION_CREDENTIALS" {
		t.Errorf("env seam = %+v, want the requested env var", seams[1])
	}
}

// TestCourtClient_SessionSeams_ReadFailureIsReported is the negative half: the
// Court cannot answer, so the client must return an error. An empty slice here
// is exactly the lie that produced the Ruler's empty trust dialog.
func TestCourtClient_SessionSeams_ReadFailureIsReported(t *testing.T) {
	impl := newFakeCourt()
	impl.seamsErr = errors.New("config read failed")
	client, stop := startSeamPair(t, impl)
	defer stop()

	seams, err := client.SessionSeams()
	if err == nil {
		t.Fatal("a Court that cannot answer must not look like an empty request")
	}
	if !strings.Contains(err.Error(), "config read failed") {
		t.Errorf("err = %v, want the Court-side cause to reach the caller", err)
	}
	if len(seams) != 0 {
		t.Errorf("seams = %v, want nothing to grant after a failed read", seams)
	}
}

// TestCourtClient_SessionSeams_UnknownMethodIsNotAnEmptyRequest covers the
// unregistered-handler case the daemon race produced. It must surface as a
// CodeUnknownMethod wire error — the exact code loadTrustSeams retries — not as
// a nil seam list (edict 1036).
func TestCourtClient_SessionSeams_UnknownMethodIsNotAnEmptyRequest(t *testing.T) {
	pa, pb := net.Pipe()
	server := New(pa, Options{})
	clientConn := New(pb, Options{})
	// Deliberately register nothing: this is the pre-handshake daemon state.

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = server.Serve() }()
	go func() { defer wg.Done(); _ = clientConn.Serve() }()
	defer func() {
		_ = clientConn.Close()
		_ = server.Close()
		wg.Wait()
	}()

	seams, err := NewCourtClient(clientConn).SessionSeams()
	if err == nil {
		t.Fatal("an unregistered method must not read as an empty request")
	}
	if len(seams) != 0 {
		t.Errorf("seams = %v, want nothing to grant", seams)
	}
	var we *wire.Error
	if !errors.As(err, &we) {
		t.Fatalf("err = %T (%v), want an inspectable *wire.Error for retry classification", err, err)
	}
	if we.Code != wire.CodeUnknownMethod {
		t.Errorf("code = %d, want CodeUnknownMethod (%d): loadTrustSeams retries exactly this code",
			we.Code, wire.CodeUnknownMethod)
	}
}

// TestCourtClient_ApplyMandate_ReachesTheCourt proves the Ruler's answer crosses
// the wire rather than being silently dropped — the failure mode where a grant
// was applied to nothing and the repository request stayed in force.
func TestCourtClient_ApplyMandate_ReachesTheCourt(t *testing.T) {
	impl := newFakeCourt()
	client, stop := startSeamPair(t, impl)
	defer stop()

	sel := config.Selections{
		Mounts: map[string]bool{"/home/u/.config/gcloud": false},
		Env:    map[string]bool{"GOOGLE_APPLICATION_CREDENTIALS": true},
	}
	if err := client.ApplyMandate(sel); err != nil {
		t.Fatalf("ApplyMandate: %v", err)
	}

	impl.mu.Lock()
	defer impl.mu.Unlock()
	if len(impl.mandates) != 1 {
		t.Fatalf("court received %d mandates, want the Ruler's answer", len(impl.mandates))
	}
	got := impl.mandates[0]
	if got.Mounts["/home/u/.config/gcloud"] != false {
		t.Errorf("mount answer = %v, want the named mount granted read-only", got.Mounts)
	}
	if !got.Env["GOOGLE_APPLICATION_CREDENTIALS"] {
		t.Errorf("env answer = %v, want the named env var granted", got.Env)
	}
	if got.AllowAll {
		t.Error("an explicit per-seam selection must not arrive as Allow all")
	}
}

// TestCourtClient_MCPStatus_RoundTrip verifies that MCP server connection
// status and per-tool classification status (state, permissions, schema hash,
// registered flag, command, and error) round-trip cleanly over msgpack RPC.
func TestCourtClient_MCPStatus_RoundTrip(t *testing.T) {
	want := []court.MCPServerStatus{
		{
			ID:      "term",
			Name:    "Headless Terminal",
			State:   "connected",
			Command: []string{"/usr/local/bin/term-mcp", "--headless"},
			Tools: []court.MCPToolStatus{
				{
					Name:           "read_screen",
					RegisteredName: "term-read_screen",
					Description:    "Read current terminal buffer",
					State:          courtmcp.ToolStatePreclassified,
					Permissions:    "r--------",
					SchemaHash:     "sha256-read",
					Registered:     true,
				},
				{
					Name:           "run_cmd",
					RegisteredName: "term-run_cmd",
					Description:    "Execute shell command in terminal",
					State:          courtmcp.ToolStateSealed,
					Permissions:    "r-x------",
					SchemaHash:     "sha256-run",
					Registered:     true,
				},
				{
					Name:           "wipe_disk",
					RegisteredName: "term-wipe_disk",
					Description:    "Destructive operation",
					State:          courtmcp.ToolStateSealed,
					Permissions:    "---------",
					SchemaHash:     "sha256-wipe",
					Registered:     false,
				},
				{
					Name:        "send_keys",
					Description: "Send keystrokes to PTY",
					State:       courtmcp.ToolStateProposed,
					Permissions: "rw-------",
					SchemaHash:  "sha256-keys",
					Registered:  false,
				},
				{
					Name:        "resize",
					Description: "Resize terminal dimensions",
					State:       courtmcp.ToolStateUnclassified,
					SchemaHash:  "sha256-resize",
					Registered:  false,
				},
			},
		},
		{
			ID:      "broken",
			Name:    "Broken Envoy",
			State:   "error",
			Command: []string{"/nonexistent/mcp"},
			Error:   "exec: /nonexistent/mcp: no such file or directory",
		},
	}

	impl := newFakeCourt()
	impl.mcpStatus = want
	client, stop := startSeamPair(t, impl)
	defer stop()

	got, err := client.MCPStatus()
	if err != nil {
		t.Fatalf("MCPStatus: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("MCPStatus round-trip mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
}

// TestCourtClient_MCPStatus_Empty verifies an empty MCP server list round-trips
// without error.
func TestCourtClient_MCPStatus_Empty(t *testing.T) {
	impl := newFakeCourt()
	client, stop := startSeamPair(t, impl)
	defer stop()

	got, err := client.MCPStatus()
	if err != nil {
		t.Fatalf("MCPStatus: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("MCPStatus = %+v, want empty", got)
	}
}

// TestCourtClient_MCPStatus_ErrorPropagates verifies a server-side MCPStatus
// error propagates over the wire intact.
func TestCourtClient_MCPStatus_ErrorPropagates(t *testing.T) {
	impl := newFakeCourt()
	impl.mcpStatusErr = errors.New("mcp bridge failed to start")
	client, stop := startSeamPair(t, impl)
	defer stop()

	got, err := client.MCPStatus()
	if err == nil {
		t.Fatal("MCPStatus: want error, got nil")
	}
	if !strings.Contains(err.Error(), "mcp bridge failed to start") {
		t.Errorf("err = %v, want server error message", err)
	}
	if len(got) != 0 {
		t.Errorf("got = %+v, want empty on error", got)
	}
}

// TestMethodMCPStatusRegistered guards against a refactor dropping MethodMCPStatus
// from the Court RPC handler table.
func TestMethodMCPStatusRegistered(t *testing.T) {
	impl := newFakeCourt()
	impl.mcpStatus = []court.MCPServerStatus{
		{ID: "lsp", State: "connected"},
	}

	pa, pb := net.Pipe()
	server := New(pa, Options{})
	clientConn := New(pb, Options{})
	RegisterCourtHandlers(server, impl)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = server.Serve() }()
	go func() { defer wg.Done(); _ = clientConn.Serve() }()
	defer func() {
		_ = clientConn.Close()
		_ = server.Close()
		wg.Wait()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	raw, err := clientConn.Call(ctx, MethodMCPStatus, nil)
	if err != nil {
		t.Fatalf("MethodMCPStatus not served: %v", err)
	}
	var r MCPStatusResult
	if err := wire.Decode(raw, &r); err != nil {
		t.Fatalf("decode MCPStatusResult: %v", err)
	}
	if len(r.Servers) != 1 || r.Servers[0].ID != "lsp" || r.Servers[0].State != "connected" {
		t.Errorf("result = %+v", r)
	}
}

// TestLoopbackCourt_MCPStatus_ReachesWire verifies LoopbackCourt inherits
// MCPStatus via CourtClient and serves it over the wire rather than Local.
func TestLoopbackCourt_MCPStatus_ReachesWire(t *testing.T) {
	impl := newFakeCourt()
	impl.mcpStatus = []court.MCPServerStatus{
		{
			ID:    "wire-srv",
			State: "connected",
			Tools: []court.MCPToolStatus{
				{Name: "inspect", State: courtmcp.ToolStateSealed, Permissions: "r--------", Registered: true},
			},
		},
	}

	pa, pb := net.Pipe()
	server := New(pa, Options{})
	clientConn := New(pb, Options{})
	RegisterCourtHandlers(server, impl)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = server.Serve() }()
	go func() { defer wg.Done(); _ = clientConn.Serve() }()
	defer func() {
		_ = clientConn.Close()
		_ = server.Close()
		wg.Wait()
	}()

	local := newFakeCourt()
	local.mcpStatus = []court.MCPServerStatus{{ID: "local-srv", State: "disconnected"}}
	lb := NewLoopbackCourt(clientConn, local)

	got, err := lb.MCPStatus()
	if err != nil {
		t.Fatalf("LoopbackCourt.MCPStatus: %v", err)
	}
	if len(got) != 1 || got[0].ID != "wire-srv" {
		t.Fatalf("got = %+v, want wire-srv over RPC", got)
	}
}

// TestReconnectingClient_MCPStatus verifies ReconnectingClient delegates
// MCPStatus over the wire and returns ErrClosed when disconnected.
func TestReconnectingClient_MCPStatus(t *testing.T) {
	empty := &ReconnectingClient{}
	if _, err := empty.MCPStatus(); !errors.Is(err, ErrClosed) {
		t.Fatalf("nil client err = %v, want ErrClosed", err)
	}

	impl := newFakeCourt()
	impl.mcpStatus = []court.MCPServerStatus{
		{
			ID:    "term",
			State: "connected",
			Tools: []court.MCPToolStatus{
				{
					Name:           "exec",
					RegisteredName: "term-exec",
					State:          courtmcp.ToolStateSealed,
					Permissions:    "r-x------",
					Registered:     true,
				},
			},
		},
	}
	client, stop := startSeamPair(t, impl)
	defer stop()

	rc := NewReconnectingClient(nil, nil)
	rc.mu.Lock()
	rc.conn = client.conn
	rc.client = client
	rc.mu.Unlock()

	got, err := rc.MCPStatus()
	if err != nil {
		t.Fatalf("ReconnectingClient.MCPStatus: %v", err)
	}
	if !reflect.DeepEqual(got, impl.mcpStatus) {
		t.Fatalf("ReconnectingClient.MCPStatus = %+v, want %+v", got, impl.mcpStatus)
	}
}

// TestMethodEnsureEdictWorktreeRegistered pins the RPC surface for `:switch`:
// the daemon must serve MethodEnsureEdictWorktree and return the worktree's
// project-root-relative path to the client. Guards against a refactor silently
// dropping the method from RegisterCourtHandlers.
func TestMethodEnsureEdictWorktreeRegistered(t *testing.T) {
	impl := newFakeCourt()
	client, stop := startSeamPair(t, impl)
	defer stop()

	rel, err := client.EnsureEdictWorktree(context.Background(), 952)
	if err != nil {
		t.Fatalf("EnsureEdictWorktree: %v", err)
	}
	if rel != filepath.Join(".agents", "worktrees", "e952") {
		t.Errorf("worktree rel = %q, want %q", rel, filepath.Join(".agents", "worktrees", "e952"))
	}
	impl.mu.Lock()
	defer impl.mu.Unlock()
	if len(impl.ensuredWorktrees) != 1 || impl.ensuredWorktrees[0] != 952 {
		t.Errorf("server-side ensured worktrees = %v, want [952]", impl.ensuredWorktrees)
	}
}

// TestEnsureEdictWorktreeServerErrorPropagates asserts a host mutation failure
// reaches the client intact instead of being swallowed by the wire layer.
func TestEnsureEdictWorktreeServerErrorPropagates(t *testing.T) {
	impl := &erroringWorktreeCourt{fakeCourt: newFakeCourt()}

	pa, pb := net.Pipe()
	server := New(pa, Options{})
	clientConn := New(pb, Options{})
	RegisterCourtHandlers(server, impl)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = server.Serve() }()
	go func() { defer wg.Done(); _ = clientConn.Serve() }()
	defer func() {
		_ = clientConn.Close()
		_ = server.Close()
		wg.Wait()
	}()

	client := NewCourtClient(clientConn)
	if _, err := client.EnsureEdictWorktree(context.Background(), 952); err == nil {
		t.Fatal("EnsureEdictWorktree: want server error, got nil")
	} else if !strings.Contains(err.Error(), "git worktree add failed") {
		t.Errorf("EnsureEdictWorktree error = %v, want wrapped server error", err)
	}
}

// erroringWorktreeCourt wraps fakeCourt with a failing EnsureEdictWorktree so
// the wire layer's error propagation can be observed.
type erroringWorktreeCourt struct {
	*fakeCourt
}

func (c *erroringWorktreeCourt) EnsureEdictWorktree(context.Context, uint) (string, error) {
	return "", errors.New("git worktree add failed")
}
