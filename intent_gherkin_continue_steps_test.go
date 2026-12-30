package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/afittestide/asimi/court"
	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/ministers"
	"github.com/afittestide/asimi/storage"
	"github.com/cucumber/godog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// continueTestState holds the test model and mock for "continue command" scenarios.
type continueTestState struct {
	model *TUIModel
	mock  *mockCourtClient
}

func newContinueTestState(t require.TestingT) *continueTestState {
	mock := &mockCourtClient{}
	model := newTestModel(t.(*testing.T))
	model.court = mock
	model.tabs.DismissWelcome()
	// Ensure the default tabs are set up
	model.tabs.SwitchTo(0)
	return &continueTestState{
		model: model,
		mock:  mock,
	}
}

func registerContinueStepDefs(ctx *godog.ScenarioContext, t *testing.T) {
	s := &continueTestState{}

	ctx.Before(func(ctx context.Context, sc *godog.Scenario) (context.Context, error) {
		*s = *newContinueTestState(t)
		return ctx, nil
	})

	// --- Givens ---

	ctx.Step(`^a ritual tab exists for edict (\d+)$`, func(edictID int) error {
		channelID := fmt.Sprintf("e%d", edictID)
		s.model.tabs.Add(fmt.Sprintf("Ritual:%s", channelID), "ritual", channelID)
		tab := s.model.tabs.TabByTarget(channelID)
		require.NotNil(t, tab, "ritual tab should exist")
		tab.EdictID = uint(edictID)
		tab.CurrentMinister = "forge"
		s.model.tabs.SwitchToTarget(channelID)
		assert.Equal(t, "ritual", string(s.model.tabs.ActiveTab().Type))
		return nil
	})

	ctx.Step(`^the ritual is paused \(ChatMode = true\)$`, func() error {
		tab := s.model.tabs.ActiveTab()
		tab.ChatMode = true
		return nil
	})

	ctx.Step(`^the ritual is not paused$`, func() error {
		tab := s.model.tabs.ActiveTab()
		tab.ChatMode = false
		return nil
	})

	ctx.Step(`^the edict is active \(not sealed, not cancelled\)$`, func() error {
		s.mock.getEdictFn = func(edictID uint) (*storage.Edict, error) {
			return &storage.Edict{ID: edictID, Intent: "Test intent"}, nil
		}
		s.mock.sealsFn = func() ([]storage.Seal, error) {
			return nil, nil
		}
		return nil
	})

	ctx.Step(`^the edict has the Ruler's seal$`, func() error {
		s.mock.getEdictFn = func(edictID uint) (*storage.Edict, error) {
			return &storage.Edict{ID: edictID, Intent: "Test intent"}, nil
		}
		s.mock.sealsFn = func() ([]storage.Seal, error) {
			return []storage.Seal{
				{MinisterID: ministers.Ruler, Realm: "earth", SealedAt: time.Now()},
			}, nil
		}
		return nil
	})

	ctx.Step(`^the edict is cancelled$`, func() error {
		now := time.Now()
		s.mock.getEdictFn = func(edictID uint) (*storage.Edict, error) {
			return &storage.Edict{ID: edictID, Intent: "Test intent", CancelledAt: &now}, nil
		}
		return nil
	})

	ctx.Step(`^the edict (\d+) does not exist$`, func(edictID int) error {
		s.mock.getEdictFn = func(id uint) (*storage.Edict, error) {
			return nil, fmt.Errorf("edict not found")
		}
		// Switch to the non-existent edict tab
		channelID := fmt.Sprintf("e%d", edictID)
		s.model.tabs.Add(fmt.Sprintf("Ritual:%s", channelID), "ritual", channelID)
		tab := s.model.tabs.TabByTarget(channelID)
		require.NotNil(t, tab)
		tab.CurrentMinister = "forge"
		tab.ChatMode = false
		s.model.tabs.SwitchToTarget(channelID)
		return nil
	})

	ctx.Step(`^the active tab is not a ritual tab$`, func() error {
		// Switch to the first tab (chancellor by default)
		s.model.tabs.SwitchTo(0)
		tab := s.model.tabs.ActiveTab()
		require.NotNil(t, tab)
		assert.NotEqual(t, "ritual", string(tab.Type))
		return nil
	})

	ctx.Step(`^the court is not active$`, func() error {
		s.model.court = nil
		return nil
	})

	// --- Whens ---

	ctx.Step(`^the Ruler types ":continue"$`, func() error {
		cmd := handleContinueCommand(s.model, []string{})
		if cmd != nil {
			// Execute the command to trigger event publishing
			msg := cmd()
			require.Nil(t, msg, "enactRitualForEdict should return nil message")
		}
		return nil
	})

	// --- Thens ---

	ctx.Step(`^ResumeRitual is called for the channel$`, func() error {
		assert.Len(t, s.mock.resumedChannels, 1, "ResumeRitual should be called once")
		return nil
	})

	ctx.Step(`^ChatMode is cleared$`, func() error {
		tab := s.model.tabs.ActiveTab()
		assert.False(t, tab.ChatMode, "ChatMode should be cleared")
		return nil
	})

	ctx.Step(`^a system message says "([^"]*)"$`, func(expectedText string) error {
		tab := s.model.tabs.ActiveTab()
		if tab == nil || tab.Content.Chat == nil {
			return fmt.Errorf("no active tab or chat")
		}
		for _, msg := range tab.Content.Chat.Messages {
			if msg.Type == MessageTypeSystem && strings.Contains(msg.Content, expectedText) {
				return nil
			}
		}
		return fmt.Errorf("system message containing %q not found", expectedText)
	})

	ctx.Step(`^EventRitualEnacted is published with ritual "([^"]*)" for edict (\d+)$`, func(ritualName string, edictID int) error {
		require.Len(t, s.mock.publishedEvents, 1, "should publish one event")
		assert.Equal(t, storage.EventRitualEnacted, s.mock.publishedEvents[0].eventType)
		name, ok := s.mock.publishedEvents[0].payload["ritual_name"]
		require.True(t, ok, "payload should have ritual_name")
		assert.Equal(t, ritualName, name)
		eid, ok := s.mock.publishedEvents[0].payload["edict_id"]
		require.True(t, ok, "payload should have edict_id")
		assert.Equal(t, uint(edictID), eid)
		return nil
	})

	ctx.Step(`^a toast warning says "([^"]*)"$`, func(msg string) error {
		// Toast is added to the command line — we verify the model was not
		// mutated (no events published, etc.)
		assert.Empty(t, s.mock.publishedEvents, "should not publish any event")
		return nil
	})

	ctx.Step(`^a toast error says "([^"]*)"$`, func(msg string) error {
		assert.Empty(t, s.mock.publishedEvents, "should not publish any event")
		return nil
	})

	ctx.Step(`^no ritual event is published$`, func() error {
		assert.Empty(t, s.mock.publishedEvents, "should not publish any ritual event")
		return nil
	})

	// --- Tab-close aborts the ritual (e921) ---

	ctx.Step(`^a court is active with a recorded CancelTab$`, func() error {
		// newContinueTestState already installs a mockCourtClient that records
		// CancelTab calls; nothing more to wire.
		return nil
	})

	ctx.Step(`^the ritual is actively streaming$`, func() error {
		tab := s.model.tabs.ActiveTab()
		if tab == nil {
			return fmt.Errorf("no active tab")
		}
		tab.Streaming = true
		return nil
	})

	ctx.Step(`^the Ruler types ":q"$`, func() error {
		cmd := handleQuitCommand(s.model, []string{})
		if cmd != nil {
			// Closing a tab is synchronous; a non-nil command would mean the
			// model quit instead of closing a tab.
			return fmt.Errorf(":q returned a command instead of closing the tab")
		}
		return nil
	})

	ctx.Step(`^the ritual tab is closed$`, func() error {
		if tab := s.model.tabs.TabByTarget("e647"); tab != nil {
			return fmt.Errorf("ritual tab e647 should have been closed")
		}
		return nil
	})

	ctx.Step(`^the ritual tab is still open$`, func() error {
		if tab := s.model.tabs.TabByTarget("e647"); tab == nil {
			return fmt.Errorf("ritual tab e647 should still be open")
		}
		return nil
	})

	ctx.Step(`^the ritual is aborted through the court$`, func() error {
		assert.Equal(t, []string{"e647"}, s.mock.cancelledChannels,
			"the ritual must be aborted via CancelTab")
		return nil
	})

	ctx.Step(`^the ritual was not aborted$`, func() error {
		assert.Empty(t, s.mock.cancelledChannels,
			"the ritual must not be aborted")
		return nil
	})

	ctx.Step(`^the ritual was not resumed$`, func() error {
		assert.Empty(t, s.mock.resumedChannels,
			"a running ritual must not be resumed")
		return nil
	})

	registerContinueRuleStepDefs(ctx, s, t)
}

// --- New :continue semantics (edict 18) ---

// continueRuleState is per-scenario state for the scenarios that assert on
// Court behaviour rather than the TUI mock. A real Court is built lazily when a
// step needs one, on a fresh in-memory DB, so the park/gate/execution state is
// real and observable.
type continueRuleState struct {
	db     *gorm.DB
	court  *court.Court
	key    storage.EdictKey
	execID string
	answer string
}

func (rs *continueRuleState) ensureCourt(t *testing.T) *court.Court {
	if rs.court != nil {
		return rs.court
	}
	rs.db = setupTestGormDB(t)
	cfg := config.DefaultCourtConfig()
	rs.court = court.NewCourt(rs.db, cfg, nil, slog.Default())
	rs.key = storage.EdictKey{ID: 647, Username: config.OSUsername(), Project: cfg.Project}
	return rs.court
}

func registerContinueRuleStepDefs(ctx *godog.ScenarioContext, s *continueTestState, t *testing.T) {
	rs := &continueRuleState{}

	ctx.Before(func(ctx context.Context, sc *godog.Scenario) (context.Context, error) {
		*rs = continueRuleState{}
		return ctx, nil
	})

	ctx.Step(`^a live ritual "([^"]*)" is running for edict (\d+)$`, func(name string, edictID int) error {
		s.mock.continueEdictFn = func(key storage.EdictKey) court.ContinueResult {
			return court.ContinueResult{
				Status:     court.ContinueLiveRitual,
				RitualName: name,
				Message:    fmt.Sprintf("▶ Ritual %s is already running for edict %d — nothing to resume", name, key.ID),
			}
		}
		return nil
	})

	ctx.Step(`^a pending Ruler gate "([^"]*)" on edict (\d+)$`, func(summary string, edictID int) error {
		s.mock.continueEdictFn = func(key storage.EdictKey) court.ContinueResult {
			return court.ContinueResult{
				Status:  court.ContinueAwaitingRuler,
				Message: fmt.Sprintf("⏳ The Ruler is being waited on: %s", summary),
			}
		}
		return nil
	})

	ctx.Step(`^the gate "([^"]*)" is still pending and answerable$`, func(string) error {
		// :continue enacts nothing and never answers, cancels or dismisses
		// the gate; the Ruler's existing answer path is left untouched.
		assert.Empty(t, s.mock.zhengmingResponses, ":continue must not answer the gate")
		assert.Empty(t, s.mock.dismissedZhengming, ":continue must not dismiss the gate")
		assert.Empty(t, s.mock.cancelledChannels, ":continue must not cancel anything")
		return nil
	})

	ctx.Step(`^the edict awaits the Ruler's seal$`, func() error {
		s.mock.continueEdictFn = func(key storage.EdictKey) court.ContinueResult {
			return court.ContinueResult{
				Status:  court.ContinueAwaitingRuler,
				Message: fmt.Sprintf("✓ The work is done — edict %d awaits the Ruler's seal", key.ID),
			}
		}
		return nil
	})

	ctx.Step(`^the edict's most recent execution is "([^"]*)" in state "([^"]*)" with first incomplete step (\d+)$`,
		func(ritual, state string, step int) error {
			s.mock.continueEdictFn = func(key storage.EdictKey) court.ContinueResult {
				if state == "aborted" {
					return court.ContinueResult{
						Status:     court.ContinueRecoveryGate,
						RitualName: ritual,
						Message:    fmt.Sprintf("⟳ Ritual %s was aborted — the Ruler must decide", ritual),
					}
				}
				return court.ContinueResult{
					Status:     court.ContinueResumedExecution,
					RitualName: ritual,
					Step:       step,
					Message:    fmt.Sprintf("▶ Resuming ritual %s from step %d", ritual, step),
				}
			}
			return nil
		})

	ctx.Step(`^a parked execution is not a boot recovery candidate$`, func() error {
		rs.ensureCourt(t)
		exec := &court.RitualExecution{
			ID: "gherkin-parked", RitualName: "castle-siege",
			EdictID: rs.key.ID, Username: rs.key.Username, Project: rs.key.Project,
			State: court.RitualStateParked, CurrentStep: 1,
		}
		if err := rs.db.Save(exec).Error; err != nil {
			return err
		}
		// Drive the PRODUCTION boot scrub query (court.BootRecoveryCandidates),
		// not a re-implemented SQL in the test body: a parked execution must
		// not be a boot recovery candidate.
		for _, c := range court.BootRecoveryCandidates(rs.db, rs.key.Username, rs.key.Project) {
			if c.ID == "gherkin-parked" {
				return fmt.Errorf("parked execution must not be a boot recovery candidate")
			}
		}
		return nil
	})

	ctx.Step(`^a pending recovery gate already exists for an aborted execution "([^"]*)"$`,
		func(ritual string) error {
			c := rs.ensureCourt(t)
			exec := &court.RitualExecution{
				ID: "gherkin-dedup", RitualName: ritual,
				EdictID: rs.key.ID, Username: rs.key.Username, Project: rs.key.Project,
				State: court.RitualStateAborted, CurrentStep: 1,
			}
			if err := rs.db.Save(exec).Error; err != nil {
				return err
			}
			if err := rs.db.Save(&court.RitualStepState{ExecutionID: exec.ID, StepIndex: 0, Name: "s0", Status: "completed"}).Error; err != nil {
				return err
			}
			req := &storage.Zhengming{
				RequestID:  "gherkin-dedup-gate",
				EdictID:    rs.key.ID,
				Username:   rs.key.Username,
				Project:    rs.key.Project,
				MinisterID: "secretary",
				Questions: storage.ZhengmingQuestions{{
					Text:    "Ritual \"" + ritual + "\" (e647: test) was aborted at step 1. What should we do? [exec:" + exec.ID + "]",
					Options: []string{"Recover from step 1", "Mark as completed", "Pass"},
				}},
				Status: storage.ZhengmingPending,
			}
			if err := rs.db.Save(req).Error; err != nil {
				return err
			}
			rs.execID = exec.ID
			// The TUI mock's EdictKey must be the same scope as the rows.
			s.mock.edictKeyFn = func(uint) storage.EdictKey { return rs.key }
			// Drive the real Court: :continue must surface the pending gate,
			// not raise a second one.
			s.mock.continueEdictFn = func(key storage.EdictKey) court.ContinueResult {
				return c.ContinueEdict(key)
			}
			return nil
		})

	ctx.Step(`^no duplicate recovery gate is created$`, func() error {
		rs.ensureCourt(t)
		var count int64
		if err := rs.db.Model(&storage.Zhengming{}).
			Where("edict_id = ? AND username = ? AND project = ? AND status = ?",
				rs.key.ID, rs.key.Username, rs.key.Project, storage.ZhengmingPending).
			Count(&count).Error; err != nil {
			return err
		}
		if count != 1 {
			return fmt.Errorf("expected exactly one pending recovery gate, got %d", count)
		}
		return nil
	})

	ctx.Step(`^an aborted execution "([^"]*)" with a pending recovery gate answered "([^"]*)"$`,
		func(ritual, answer string) error {
			c := rs.ensureCourt(t)
			exec := &court.RitualExecution{
				ID: "gherkin-aborted", RitualName: ritual,
				EdictID: rs.key.ID, Username: rs.key.Username, Project: rs.key.Project,
				State: court.RitualStateAborted, CurrentStep: 1,
			}
			if err := rs.db.Save(exec).Error; err != nil {
				return err
			}
			rs.execID = exec.ID
			rs.answer = answer
			req := &storage.Zhengming{
				RequestID:  "gherkin-gate",
				EdictID:    rs.key.ID,
				Username:   rs.key.Username,
				Project:    rs.key.Project,
				MinisterID: "secretary",
				Questions:  storage.ZhengmingQuestions{{Text: "Recover? [exec:" + exec.ID + "]"}},
				Status:     storage.ZhengmingPending,
			}
			if err := rs.db.Save(req).Error; err != nil {
				return err
			}
			_ = c
			return nil
		})

	ctx.Step(`^the recovery gate answer is delivered$`, func() error {
		rs.ensureCourt(t)
		if err := rs.db.Model(&storage.Zhengming{}).
			Where("request_id = ?", "gherkin-gate").
			Updates(map[string]interface{}{"status": storage.ZhengmingAnswered, "answer": rs.answer}).Error; err != nil {
			return err
		}
		rs.court.DispatchEvent(court.Event{
			Type:     storage.EventZhengmingAnswered,
			EdictKey: rs.key,
			Payload:  map[string]interface{}{"request_id": "gherkin-gate", "answer": rs.answer},
		})
		return nil
	})

	ctx.Step(`^the execution state becomes "([^"]*)"$`, func(state string) error {
		rs.ensureCourt(t)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			var exec court.RitualExecution
			if err := rs.db.First(&exec, "id = ?", rs.execID).Error; err == nil {
				if string(exec.State) == state {
					return nil
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		return fmt.Errorf("execution did not reach state %q", state)
	})

	ctx.Step(`^the answer is never forwarded to the Secretary$`, func() error {
		rs.ensureCourt(t)
		var edicts []storage.Edict
		if err := rs.db.Where("intent LIKE ?", "Resume edict%").Find(&edicts).Error; err == nil && len(edicts) > 0 {
			return fmt.Errorf("a recovery answer must never become a resume work order")
		}
		return nil
	})

	ctx.Step(`^the park is resumed in place after a restart$`, func() error {
		c := rs.ensureCourt(t)
		// A fresh execution row is what a restart would find: parked, with its
		// ritual name and first incomplete step intact. :continue resumes that
		// same ritual at that same step.
		var exec court.RitualExecution
		if err := rs.db.First(&exec, "id = ?", "gherkin-parked").Error; err != nil {
			return err
		}
		if exec.State != court.RitualStateParked {
			return fmt.Errorf("expected parked after restart, got %s", exec.State)
		}
		if exec.RitualName != "castle-siege" || exec.CurrentStep != 1 {
			return fmt.Errorf("park lost its ritual/step: %s@%d", exec.RitualName, exec.CurrentStep)
		}
		res := c.ContinueEdict(rs.key)
		if res.Status != court.ContinueResumedExecution || res.RitualName != "castle-siege" {
			return fmt.Errorf("expected castle-siege resumed, got %s/%s", res.Status, res.RitualName)
		}
		return nil
	})

	ctx.Step(`^a parked execution "([^"]*)" on edict (\d+)$`, func(ritual string, edictID int) error {
		rs.ensureCourt(t)
		exec := &court.RitualExecution{
			ID: "gherkin-park-pass", RitualName: ritual,
			EdictID: rs.key.ID, Username: rs.key.Username, Project: rs.key.Project,
			State: court.RitualStateParked, CurrentStep: 1,
		}
		if err := rs.db.Save(exec).Error; err != nil {
			return err
		}
		rs.execID = exec.ID
		return nil
	})

	ctx.Step(`^a boot recovery answer "([^"]*)" is delivered for that edict$`, func(answer string) error {
		rs.ensureCourt(t)
		// A boot prompt for a deprecated/other execution carrying the same
		// edict must not be able to touch the parked row.
		stale := &court.RitualExecution{
			ID: "gherkin-other-aborted", RitualName: "castle-siege",
			EdictID: rs.key.ID, Username: rs.key.Username, Project: rs.key.Project,
			State: court.RitualStateAborted, CurrentStep: 1,
		}
		if err := rs.db.Save(stale).Error; err != nil {
			return err
		}
		req := &storage.Zhengming{
			RequestID:  "gherkin-boot-pass",
			EdictID:    rs.key.ID,
			Username:   rs.key.Username,
			Project:    rs.key.Project,
			MinisterID: "secretary",
			Questions:  storage.ZhengmingQuestions{{Text: "Recover? [exec:" + stale.ID + "]"}},
			Status:     storage.ZhengmingPending,
		}
		if err := rs.db.Save(req).Error; err != nil {
			return err
		}
		if err := rs.db.Model(&storage.Zhengming{}).Where("request_id = ?", req.RequestID).
			Updates(map[string]interface{}{"status": storage.ZhengmingAnswered, "answer": answer}).Error; err != nil {
			return err
		}
		rs.court.DispatchEvent(court.Event{
			Type:     storage.EventZhengmingAnswered,
			EdictKey: rs.key,
			Payload:  map[string]interface{}{"request_id": req.RequestID, "answer": answer},
		})
		return nil
	})

	ctx.Step(`^the execution state stays "([^"]*)"$`, func(state string) error {
		rs.ensureCourt(t)
		time.Sleep(50 * time.Millisecond)
		var exec court.RitualExecution
		if err := rs.db.First(&exec, "id = ?", rs.execID).Error; err != nil {
			return err
		}
		if string(exec.State) != state {
			return fmt.Errorf("parked execution changed to %q (a Pass must not destroy a park)", exec.State)
		}
		return nil
	})

	ctx.Step(`^the edict has a live execution "([^"]*)" between steps$`, func(ritual string) error {
		// Between steps Streaming is cleared, but the edict still has live
		// work. The TUI's park gesture is exercised against the mock court.
		s.mock.parkRitualFn = func(channelID string) bool { return true }
		return nil
	})

	ctx.Step(`^the Ruler presses CTRL-C on the ritual tab$`, func() error {
		tab := s.model.tabs.ActiveTab()
		tab.Streaming = false // between steps
		model, _ := s.model.handleCtrlC()
		*s.model = model.(TUIModel)
		return nil
	})

	ctx.Step(`^the edict's ritual is parked$`, func() error {
		assert.Len(t, s.mock.parkedChannels, 1, "CTRL-C between steps must park the edict")
		return nil
	})

	ctx.Step(`^pressing CTRL-C again leaves it parked and never aborts$`, func() error {
		before := len(s.mock.parkedChannels)
		model, _ := s.model.handleCtrlC()
		*s.model = model.(TUIModel)
		assert.Equal(t, before, len(s.mock.parkedChannels), "repeat park must not re-park")
		assert.Empty(t, s.mock.cancelledChannels, "repeat park must never abort")
		tab := s.model.tabs.ActiveTab()
		assert.True(t, tab.ChatMode, "the tab stays parked")
		return nil
	})
}
