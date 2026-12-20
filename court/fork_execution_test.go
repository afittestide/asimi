package court

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/afittestide/asimi/internal/repo"
	"github.com/afittestide/asimi/storage"
)

func ek(id uint) storage.EdictKey {
	return storage.EdictKey{ID: id, Username: "testuser", Project: "testproject"}
}

// TestExecuteForkStep_Parallel tests parallel fork execution
func TestExecuteForkStep_Parallel(t *testing.T) {
	db := setupRitualTestDB(t)

	ritual := &RitualDef{
		Name: "fork-parallel-test",
		Steps: []RitualStep{
			{
				Name:     "prepare",
				Minister: "war",
				Task:     "prepare work units",
			},
			{
				Name: "process-all",
				Fork: &ForkDef{
					Over:      "work_units",
					BatchSize: 2,
				},
				Work: []RitualStep{
					{Name: "process", Minister: "forge", Act: "process {{ .item }}"},
				},
			},
		},
	}

	registry := NewRitualRegistry()
	registry.Register(ritual)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	strategistM := &ritualTestMinister{
		MinisterBase: MinisterBase{logger: slog.Default()},
		id:           "war",
		tasksCh:      make(chan *Task, 1),
		result:       "work units prepared",
	}
	go strategistM.Run(ctx)
	forgeM := &ritualTestMinister{
		MinisterBase: MinisterBase{logger: slog.Default()},
		id:           "forge",
		tasksCh:      make(chan *Task, 10),
		result:       "processed",
	}
	go forgeM.Run(ctx)

	court := &Court{
		ministers: map[string]Minister{"war": strategistM, "forge": forgeM},
		logger:    slog.Default(),
	}

	runner := NewRitualRunner(registry, court.GetMinister, court.PublishEvent, db, nil, nil, repo.RepoInfo{})

	exec, err := runner.Start(ctx, "fork-parallel-test", ek(1), nil, nil)
	if err != nil {
		t.Fatalf("Failed to start ritual: %v", err)
	}

	// Inject work units into context
	exec.Data = storage.JSON{
		"work_units": []interface{}{"file1.go", "file2.go", "file3.go"},
	}

	err = runner.Run(ctx, exec)
	if err != nil {
		t.Fatalf("Ritual run failed: %v", err)
	}

	if exec.State != RitualStateCompleted {
		t.Errorf("Expected state 'completed', got %s", exec.State)
	}

	// Verify all items were processed via fork results
	forkData, ok := exec.Data["fork"].(map[string]interface{})
	if !ok {
		t.Fatal("expected fork data in exec.Data")
	}
	out, ok := forkData["out"].([]ForkResult)
	if !ok {
		t.Fatal("expected fork out results")
	}
	if len(out) != 3 {
		t.Errorf("Expected 3 fork results, got %d", len(out))
	}
}

// TestExecuteForkStep_Sequential tests sequential fork execution
func TestExecuteForkStep_Sequential(t *testing.T) {
	db := setupRitualTestDB(t)

	ritual := &RitualDef{
		Name: "fork-sequential-test",
		Steps: []RitualStep{
			{
				Name: "process-all",
				Fork: &ForkDef{
					Over:      "items",
					BatchSize: 1,
				},
				Work: []RitualStep{
					{Name: "process", Minister: "forge", Act: "process {{ .item }}"},
				},
			},
		},
	}

	registry := NewRitualRegistry()
	registry.Register(ritual)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	forgeM := &ritualTestMinister{
		MinisterBase: MinisterBase{logger: slog.Default()},
		id:           "forge",
		tasksCh:      make(chan *Task, 10),
		result:       "done",
	}
	go forgeM.Run(ctx)

	court := &Court{
		ministers: map[string]Minister{"forge": forgeM},
		logger:    slog.Default(),
	}

	runner := NewRitualRunner(registry, court.GetMinister, court.PublishEvent, db, nil, nil, repo.RepoInfo{})

	exec, err := runner.Start(ctx, "fork-sequential-test", ek(2), nil, nil)
	if err != nil {
		t.Fatalf("Failed to start ritual: %v", err)
	}

	exec.Data = storage.JSON{
		"items": []interface{}{"first", "second", "third"},
	}

	err = runner.Run(ctx, exec)
	if err != nil {
		t.Fatalf("Ritual run failed: %v", err)
	}

	// Verify all 3 items were processed via fork results
	forkData, ok := exec.Data["fork"].(map[string]interface{})
	if !ok {
		t.Fatal("expected fork data in exec.Data")
	}
	out, ok := forkData["out"].([]ForkResult)
	if !ok {
		t.Fatal("expected fork out results")
	}
	if len(out) != 3 {
		t.Errorf("Expected 3 items processed, got %d", len(out))
	}

	// Verify sequential: with BatchSize=1, items run one at a time
	// Each result should have the correct item
	items := map[string]bool{}
	for _, r := range out {
		items[fmt.Sprintf("%v", r.Item)] = true
	}
	for _, expected := range []string{"first", "second", "third"} {
		if !items[expected] {
			t.Errorf("Expected item %q in results", expected)
		}
	}
}

// TestExecuteForkStep_WithLimit tests fork execution with limit
func TestExecuteForkStep_WithLimit(t *testing.T) {
	db := setupRitualTestDB(t)

	ritual := &RitualDef{
		Name: "fork-limit-test",
		Steps: []RitualStep{
			{
				Name: "process-all",
				Fork: &ForkDef{
					Over:      "items",
					BatchSize: 1,
					Limit:     "2",
				},
				Work: []RitualStep{
					{Name: "process", Minister: "forge", Act: "process {{ .item }}"},
				},
			},
		},
	}

	registry := NewRitualRegistry()
	registry.Register(ritual)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	forgeM := &ritualTestMinister{
		MinisterBase: MinisterBase{logger: slog.Default()},
		id:           "forge",
		tasksCh:      make(chan *Task, 10),
		result:       "done",
	}
	go forgeM.Run(ctx)

	court := &Court{
		ministers: map[string]Minister{"forge": forgeM},
		logger:    slog.Default(),
	}

	runner := NewRitualRunner(registry, court.GetMinister, court.PublishEvent, db, nil, nil, repo.RepoInfo{})

	exec, err := runner.Start(ctx, "fork-limit-test", ek(3), nil, nil)
	if err != nil {
		t.Fatalf("Failed to start ritual: %v", err)
	}

	exec.Data = storage.JSON{
		"items": []interface{}{"one", "two", "three", "four", "five"},
	}

	err = runner.Run(ctx, exec)
	if err != nil {
		t.Fatalf("Ritual run failed: %v", err)
	}

	// Verify only 2 items were processed (limit)
	forkData, ok := exec.Data["fork"].(map[string]interface{})
	if !ok {
		t.Fatal("expected fork data in exec.Data")
	}
	out, ok := forkData["out"].([]ForkResult)
	if !ok {
		t.Fatal("expected fork out results")
	}
	if len(out) != 2 {
		t.Errorf("Expected 2 items processed (limit), got %d", len(out))
	}
}

// TestGetForkWorkUnits tests retrieving work units from context
func TestGetForkWorkUnits(t *testing.T) {
	db := setupRitualTestDB(t)
	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, nil, repo.RepoInfo{})

	tests := []struct {
		name      string
		execData  storage.JSON
		over      string
		wantCount int
		wantErr   bool
	}{
		{
			name: "from exec.Data",
			execData: storage.JSON{
				"files": []interface{}{"a.go", "b.go"},
			},
			over:      "files",
			wantCount: 2,
			wantErr:   false,
		},
		{
			name: "from step_results",
			execData: storage.JSON{
				"step_results": map[string]interface{}{
					"output": []interface{}{"x", "y", "z"},
				},
			},
			over:      "output",
			wantCount: 3,
			wantErr:   false,
		},
		{
			name:      "key not found",
			execData:  storage.JSON{},
			over:      "missing",
			wantCount: 0,
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exec := &RitualExecution{
				ID:         "test-exec",
				RitualName: "test",
				Data:       tt.execData,
			}

			units, err := runner.getForkWorkUnits(exec, tt.over)
			if (err != nil) != tt.wantErr {
				t.Errorf("getForkWorkUnits() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if len(units) != tt.wantCount {
				t.Errorf("expected %d work units, got %d", tt.wantCount, len(units))
			}
		})
	}
}

// TestToInterfaceSlice tests conversion of various slice types
func TestToInterfaceSlice(t *testing.T) {
	db := setupRitualTestDB(t)
	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, nil, repo.RepoInfo{})

	tests := []struct {
		name    string
		input   interface{}
		wantLen int
		wantErr bool
	}{
		{
			name:    "interface slice",
			input:   []interface{}{"a", "b", "c"},
			wantLen: 3,
			wantErr: false,
		},
		{
			name:    "map slice",
			input:   []map[string]interface{}{{"key": "val1"}, {"key": "val2"}},
			wantLen: 2,
			wantErr: false,
		},
		{
			name:    "string slice via json",
			input:   []string{"x", "y"},
			wantLen: 2,
			wantErr: false,
		},
		{
			name:    "int slice via json",
			input:   []int{1, 2, 3, 4},
			wantLen: 4,
			wantErr: false,
		},
		{
			name:    "newline separated string",
			input:   "tests/A/a.py\ntests/A/b.py\ntests/A/c.py\n",
			wantLen: 3,
			wantErr: false,
		},
		{
			name:    "space separated string",
			input:   "a.py b.py c.py",
			wantLen: 3,
			wantErr: false,
		},
		{
			name:    "quoted path with space",
			input:   "'a b.py'",
			wantLen: 1,
			wantErr: false,
		},
		{
			name:    "json array of objects",
			input:   `[{"file":"a.go","errors":["e1"]},{"file":"b.go","errors":[]}]`,
			wantLen: 2,
			wantErr: false,
		},
		{
			name:    "empty string",
			input:   "",
			wantLen: 0,
			wantErr: false,
		},
		{
			name:    "whitespace only string",
			input:   "   \n\t ",
			wantLen: 0,
			wantErr: false,
		},
		{
			name:    "non-array json string falls back to xargs",
			input:   "{}",
			wantLen: 1,
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := runner.toInterfaceSlice(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("toInterfaceSlice() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if len(result) != tt.wantLen {
				t.Errorf("expected %d items, got %d", tt.wantLen, len(result))
			}
		})
	}
}

// TestToInterfaceSlice_StringValues pins the exact decomposition of string work
// units — order, quoting and JSON object shape — not just the item count.
func TestToInterfaceSlice_StringValues(t *testing.T) {
	db := setupRitualTestDB(t)
	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, nil, repo.RepoInfo{})

	got, err := runner.toInterfaceSlice("tests/A/a.py\ntests/A/b.py\n")
	if err != nil {
		t.Fatalf("toInterfaceSlice() error = %v", err)
	}
	if len(got) != 2 || got[0] != "tests/A/a.py" || got[1] != "tests/A/b.py" {
		t.Errorf("newline split = %v, want [tests/A/a.py tests/A/b.py]", got)
	}

	got, err = runner.toInterfaceSlice("'a b.py'")
	if err != nil {
		t.Fatalf("toInterfaceSlice() error = %v", err)
	}
	if len(got) != 1 || got[0] != "a b.py" {
		t.Errorf("quoted split = %v, want [a b.py]", got)
	}

	got, err = runner.toInterfaceSlice(`[{"file":"a.go","errors":["e1"]}]`)
	if err != nil {
		t.Fatalf("toInterfaceSlice() error = %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("json split len = %d, want 1", len(got))
	}
	m, ok := got[0].(map[string]interface{})
	if !ok || m["file"] != "a.go" {
		t.Errorf("json split = %#v, want map with file=a.go", got[0])
	}
}

// TestSplitXargsArgs covers the POSIX xargs tokenization rules directly.
func TestSplitXargsArgs(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{"blanks collapse", "a   b\t\tc", []string{"a", "b", "c"}},
		{"leading trailing blanks", "  a b  ", []string{"a", "b"}},
		{"single quotes group blanks", "'a b' c", []string{"a b", "c"}},
		{"double quotes group blanks", `"a b" c`, []string{"a b", "c"}},
		{"backslash escapes space", `a\ b c`, []string{"a b", "c"}},
		{"backslash newline continues", "a\\\nb", []string{"ab"}},
		// Inside double quotes a backslash escapes the next character, so an
		// escaped quote does not close the run and the backslash is dropped.
		{"double quoted escaped quote", `"a\"b" c`, []string{`a"b`, "c"}},
		{"double quoted escaped backslash", `"a\\b" c`, []string{`a\b`, "c"}},
		{"empty input", "", nil},
		{"whitespace only", " \n\t", nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := splitXargsArgs(tt.input)
			if len(got) != len(tt.want) {
				t.Fatalf("splitXargsArgs(%q) = %v, want %v", tt.input, got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("splitXargsArgs(%q)[%d] = %q, want %q", tt.input, i, got[i], tt.want[i])
				}
			}
		})
	}
}

// TestExecuteForkItem tests single fork item execution with multi-step work
func TestExecuteForkItem(t *testing.T) {
	db := setupRitualTestDB(t)

	ritual := &RitualDef{
		Name: "fork-item-test",
		Steps: []RitualStep{
			{
				Name: "process",
				Fork: &ForkDef{
					Over:      "items",
					BatchSize: 1,
				},
				Work: []RitualStep{
					{Name: "step1", Minister: "forge", Act: "work on {{ .item }}"},
					{Name: "step2", Minister: "judge", Act: "verify {{ .item }}"},
				},
			},
		},
	}

	registry := NewRitualRegistry()
	registry.Register(ritual)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	forgeM := &ritualTestMinister{
		MinisterBase: MinisterBase{logger: slog.Default()},
		id:           "forge",
		tasksCh:      make(chan *Task, 1),
		result:       "forge done",
	}
	go forgeM.Run(ctx)
	judgeM := &ritualTestMinister{
		MinisterBase: MinisterBase{logger: slog.Default()},
		id:           "judge",
		tasksCh:      make(chan *Task, 1),
		result:       "judge done",
	}
	go judgeM.Run(ctx)

	court := &Court{
		ministers: map[string]Minister{"forge": forgeM, "judge": judgeM},
		logger:    slog.Default(),
	}

	runner := NewRitualRunner(registry, court.GetMinister, court.PublishEvent, db, nil, nil, repo.RepoInfo{})

	exec, err := runner.Start(ctx, "fork-item-test", ek(4), nil, nil)
	if err != nil {
		t.Fatalf("Failed to start ritual: %v", err)
	}

	exec.Data = storage.JSON{
		"items": []interface{}{"item1"},
	}

	err = runner.Run(ctx, exec)
	if err != nil {
		t.Fatalf("Ritual run failed: %v", err)
	}

	// Verify fork results stored
	forkData, ok := exec.Data["fork"].(map[string]interface{})
	if !ok {
		t.Fatal("expected fork data in exec.Data")
	}

	out, ok := forkData["out"].([]ForkResult)
	if !ok {
		t.Fatal("expected fork out results")
	}

	if len(out) != 1 {
		t.Errorf("expected 1 successful fork result, got %d", len(out))
	}
}

// TestExecuteForkStep_FailureHandling tests fork execution with failures
func TestExecuteForkStep_FailureHandling(t *testing.T) {
	db := setupRitualTestDB(t)

	ritual := &RitualDef{
		Name: "fork-failure-test",
		Steps: []RitualStep{
			{
				Name: "process-all",
				Fork: &ForkDef{
					Over:      "items",
					BatchSize: 1,
				},
				Work: []RitualStep{
					{Name: "process", Minister: "forge", Act: "process {{ .item }}"},
				},
			},
		},
	}

	registry := NewRitualRegistry()
	registry.Register(ritual)

	// Minister that fails with an error
	forgeM := &ritualTestMinister{
		MinisterBase: MinisterBase{logger: slog.Default()},
		id:           "forge",
		tasksCh:      make(chan *Task, 10),
		result:       "success",
		err:          fmt.Errorf("processing failed"),
	}

	ctx, cancel := context.WithCancel(context.Background())
	go forgeM.Run(ctx)
	defer cancel()

	court := &Court{
		ministers: map[string]Minister{"forge": forgeM},
		logger:    slog.Default(),
	}

	runner := NewRitualRunner(registry, court.GetMinister, court.PublishEvent, db, nil, nil, repo.RepoInfo{})

	exec, err := runner.Start(ctx, "fork-failure-test", ek(5), nil, nil)
	if err != nil {
		t.Fatalf("Failed to start ritual: %v", err)
	}

	exec.Data = storage.JSON{
		"items": []interface{}{"item1", "item2", "item3"},
	}

	err = runner.Run(ctx, exec)
	if err != nil {
		t.Fatalf("Ritual run failed: %v", err)
	}

	// Verify fork results include failures (all items fail because the model returns an error)
	forkData, ok := exec.Data["fork"].(map[string]interface{})
	if !ok {
		t.Fatal("expected fork data in exec.Data")
	}

	errs, ok := forkData["err"].([]ForkResult)
	if !ok {
		t.Fatal("expected fork err results")
	}

	if len(errs) != 3 {
		t.Errorf("expected 3 failed results, got %d", len(errs))
	}
}

// TestExecuteForkStep_Notification tests that fork steps send proper notifications
func TestExecuteForkStep_Notification(t *testing.T) {
	db := setupRitualTestDB(t)

	ritual := &RitualDef{
		Name: "fork-notify-test",
		Steps: []RitualStep{
			{
				Name: "process-all",
				Fork: &ForkDef{
					Over:      "items",
					BatchSize: 1,
				},
				Work: []RitualStep{
					{Name: "process", Minister: "forge", Act: "process {{ .item }}"},
				},
			},
		},
	}

	registry := NewRitualRegistry()
	registry.Register(ritual)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	forgeM := &ritualTestMinister{
		MinisterBase: MinisterBase{logger: slog.Default()},
		id:           "forge",
		tasksCh:      make(chan *Task, 10),
		result:       "done",
	}
	go forgeM.Run(ctx)

	court := &Court{
		ministers: map[string]Minister{"forge": forgeM},
		logger:    slog.Default(),
	}

	runner := NewRitualRunner(registry, court.GetMinister, court.PublishEvent, db, nil, nil, repo.RepoInfo{})

	var messages []RitualStepMsg
	notify := func(msg any) {
		if stepMsg, ok := msg.(RitualStepMsg); ok {
			messages = append(messages, stepMsg)
		}
	}

	exec, err := runner.Start(ctx, "fork-notify-test", ek(6), nil, notify)
	if err != nil {
		t.Fatalf("Failed to start ritual: %v", err)
	}

	exec.Data = storage.JSON{
		"items": []interface{}{"item1", "item2"},
	}

	err = runner.Run(ctx, exec)
	if err != nil {
		t.Fatalf("Ritual run failed: %v", err)
	}

	// Verify fork notifications
	var forkStarted, forkCompleted int
	var forkItemMsgs []RitualStepMsg
	for _, msg := range messages {
		if msg.StepName == "process-all" {
			switch msg.Status {
			case "started":
				forkStarted++
				if !strings.Contains(msg.Message, "fork over") {
					t.Error("expected fork started message to mention 'fork over'")
				}
			case "completed":
				forkCompleted++
				if !strings.Contains(msg.Message, "Fork completed") {
					t.Error("expected fork completed message to contain summary")
				}
			}
		}
		if msg.ForkItem != "" {
			forkItemMsgs = append(forkItemMsgs, msg)
		}
	}

	if forkStarted != 1 {
		t.Errorf("expected 1 fork started notification, got %d", forkStarted)
	}
	// Allow for 1 or 2 completed notifications (one per step execution context)
	if forkCompleted < 1 {
		t.Errorf("expected at least 1 fork completed notification, got %d", forkCompleted)
	}

	// Verify ForkItem is populated on fork work step messages and that
	// StepIndex/TotalSteps reflect the work step's position within the fork.
	if len(forkItemMsgs) == 0 {
		t.Error("expected at least one notification with ForkItem set")
	}
	for _, msg := range forkItemMsgs {
		if msg.ForkItem != "1/2" && msg.ForkItem != "2/2" {
			t.Errorf("expected ForkItem to be '1/2' or '2/2', got %q", msg.ForkItem)
		}
		if msg.TotalSteps != 1 {
			t.Errorf("expected TotalSteps to be 1 within single-work-step fork, got %d", msg.TotalSteps)
		}
		if msg.StepIndex != 0 {
			t.Errorf("expected StepIndex to be 0 within single-work-step fork, got %d", msg.StepIndex)
		}
	}
	// Verify all expected ForkItem values are present
	seen := map[string]bool{}
	for _, msg := range forkItemMsgs {
		seen[msg.ForkItem] = true
	}
	if !seen["1/2"] {
		t.Error("expected ForkItem '1/2' in notifications")
	}
	if !seen["2/2"] {
		t.Error("expected ForkItem '2/2' in notifications")
	}
}

// TestExecuteForkStep_TemplateExpansion tests template expansion in fork work steps
func TestExecuteForkStep_TemplateExpansion(t *testing.T) {
	db := setupRitualTestDB(t)

	ritual := &RitualDef{
		Name: "fork-template-test",
		Steps: []RitualStep{
			{
				Name: "process-all",
				Fork: &ForkDef{
					Over:      "files",
					BatchSize: 1,
				},
				Work: []RitualStep{
					{Name: "fix", Minister: "forge", Act: "Fix {{ .item }}"},
				},
			},
		},
	}

	registry := NewRitualRegistry()
	registry.Register(ritual)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	forgeM := &ritualTestMinister{
		MinisterBase: MinisterBase{logger: slog.Default()},
		id:           "forge",
		tasksCh:      make(chan *Task, 10),
		result:       "fixed",
	}
	go forgeM.Run(ctx)

	court := &Court{
		ministers: map[string]Minister{"forge": forgeM},
		logger:    slog.Default(),
	}

	runner := NewRitualRunner(registry, court.GetMinister, court.PublishEvent, db, nil, nil, repo.RepoInfo{})

	exec, err := runner.Start(ctx, "fork-template-test", ek(7), nil, nil)
	if err != nil {
		t.Fatalf("Failed to start ritual: %v", err)
	}

	exec.Data = storage.JSON{
		"files": []interface{}{"main.go", "utils.go"},
	}

	err = runner.Run(ctx, exec)
	if err != nil {
		t.Fatalf("Ritual run failed: %v", err)
	}

	// Verify all items processed
	forkData, ok := exec.Data["fork"].(map[string]interface{})
	if !ok {
		t.Fatal("expected fork data in exec.Data")
	}
	out, ok := forkData["out"].([]ForkResult)
	if !ok {
		t.Fatal("expected fork out results")
	}

	if len(out) != 2 {
		t.Errorf("expected 2 work items, got %d", len(out))
	}

	// Verify each item was processed (items are in the fork results)
	items := map[string]bool{}
	for _, r := range out {
		items[fmt.Sprintf("%v", r.Item)] = true
	}
	if !items["main.go"] {
		t.Error("expected template expansion for main.go")
	}
	if !items["utils.go"] {
		t.Error("expected template expansion for utils.go")
	}
}

// TestExecuteForkStep_Cancelation tests fork execution cancellation
func TestExecuteForkStep_Cancelation(t *testing.T) {
	db := setupRitualTestDB(t)

	ritual := &RitualDef{
		Name: "fork-cancel-test",
		Steps: []RitualStep{
			{
				Name: "process-all",
				Fork: &ForkDef{
					Over:      "items",
					BatchSize: 1,
				},
				Work: []RitualStep{
					{Name: "process", Minister: "forge", Act: "process {{ .item }}"},
				},
			},
		},
	}

	registry := NewRitualRegistry()
	registry.Register(ritual)

	ctx, cancel := context.WithCancel(context.Background())

	// Minister that returns context.Canceled error
	forgeM := &ritualTestMinister{
		MinisterBase: MinisterBase{logger: slog.Default()},
		id:           "forge",
		tasksCh:      make(chan *Task, 10),
		result:       "done",
		err:          context.Canceled,
	}
	go forgeM.Run(ctx)

	court := &Court{
		ministers: map[string]Minister{"forge": forgeM},
		logger:    slog.Default(),
	}

	runner := NewRitualRunner(registry, court.GetMinister, court.PublishEvent, db, nil, nil, repo.RepoInfo{})

	exec, err := runner.Start(ctx, "fork-cancel-test", ek(8), nil, nil)
	if err != nil {
		t.Fatalf("Failed to start ritual: %v", err)
	}

	exec.Data = storage.JSON{
		"items": []interface{}{"item1", "item2", "item3", "item4", "item5"},
	}

	// Cancel immediately
	cancel()

	// Run will be cancelled
	_ = runner.Run(ctx, exec)

	// Verify fork results show errors (cancelled)
	forkData, ok := exec.Data["fork"].(map[string]interface{})
	if !ok {
		// Fork may not have started at all if cancelled fast enough
		return
	}
	out, _ := forkData["out"].([]ForkResult)
	if len(out) >= 5 {
		t.Errorf("expected cancellation to stop processing, but all %d items succeeded", len(out))
	}
}

// TestForkStepStates_IsolatesItemState is the invariant test for edict 900:
// a fork item's step states must not alias the parent's backing array, and
// each item's Session must be reset so it cannot be shared across concurrent
// goroutines.
func TestForkStepStates_IsolatesItemState(t *testing.T) {
	parent := []RitualStepState{
		{Name: "step1", Message: "parent-1", Session: &Session{ID: "shared"}},
		{Name: "step2", Message: "parent-2", Session: &Session{ID: "shared"}},
	}

	item := forkStepStates(parent)

	// The copy must not alias the parent backing array.
	if &item[0] == &parent[0] {
		t.Fatal("forkStepStates returned a slice aliasing the parent backing array")
	}

	// Mutating the copy must leave the parent untouched.
	item[0].Message = "item-mutated"
	item[0].Status = "completed"
	if parent[0].Message != "parent-1" || parent[0].Status != "" {
		t.Errorf("mutating fork state leaked into parent: %+v", parent[0])
	}

	// Sessions must never be shared with concurrent items.
	for i := range item {
		if item[i].Session != nil {
			t.Errorf("item[%d].Session = %p, want nil (sessions must be item-private)", i, item[i].Session)
		}
	}

	// Non-session fields are copied verbatim.
	if item[1].Name != "step2" || item[1].Message != "parent-2" {
		t.Errorf("forkStepStates did not preserve non-session fields: %+v", item[1])
	}
}

// TestForkStepStates_NilSafe verifies forkStepStates handles an empty parent
// (a ritual step with no prior states) without panicking.
func TestForkStepStates_NilSafe(t *testing.T) {
	if got := forkStepStates(nil); len(got) != 0 {
		t.Errorf("forkStepStates(nil) = %v, want empty", got)
	}
	if got := forkStepStates([]RitualStepState{}); len(got) != 0 {
		t.Errorf("forkStepStates(empty) = %v, want empty", got)
	}
}

// TestSaveExecution_ForkItemNoOp verifies the invariant that a fork item never
// persists: saveExecution is a no-op whenever forkItem is set, so sibling
// goroutines cannot db.Save shared rows concurrently.
func TestSaveExecution_ForkItemNoOp(t *testing.T) {
	db := setupRitualTestDB(t)

	exec := &RitualExecution{
		ID:         "fork-exec-1",
		RitualName: "fork-noop",
		EdictID:    900,
		Username:   "testuser",
		Project:    "testproject",
		forkItem:   true,
		stepStates: []RitualStepState{{Name: "step1"}},
	}

	runner := NewRitualRunner(NewRitualRegistry(), nil, nil, db, nil, slog.Default(), repo.RepoInfo{})
	runner.saveExecution(exec)

	var count int64
	if err := db.Model(&RitualExecution{}).Where("id = ?", exec.ID).Count(&count).Error; err != nil {
		t.Fatalf("count executions: %v", err)
	}
	if count != 0 {
		t.Errorf("fork item persisted %d execution row(s); want 0", count)
	}

	var stateCount int64
	if err := db.Model(&RitualStepState{}).Where("execution_id = ?", exec.ID).Count(&stateCount).Error; err != nil {
		t.Fatalf("count step states: %v", err)
	}
	if stateCount != 0 {
		t.Errorf("fork item persisted %d step state row(s); want 0", stateCount)
	}
}

// TestSaveExecution_SnapshotsLiveState verifies that persistence does not write
// gorm's generated columns back into the live execution/step-state structs.
// Those writes would race with concurrent readers (edict 900).
func TestSaveExecution_SnapshotsLiveState(t *testing.T) {
	db := setupRitualTestDB(t)

	exec := &RitualExecution{
		ID:         "snapshot-exec-1",
		RitualName: "snapshot",
		EdictID:    900,
		Username:   "testuser",
		Project:    "testproject",
		stepStates: []RitualStepState{{ExecutionID: "snapshot-exec-1", Name: "step1"}},
	}

	runner := NewRitualRunner(NewRitualRegistry(), nil, nil, db, nil, slog.Default(), repo.RepoInfo{})
	runner.saveExecution(exec)

	// A fresh row gets an auto-increment id from the DB. That id must live on
	// the persisted row, not be written into the live struct by Save.
	if exec.stepStates[0].ID != 0 {
		t.Errorf("saveExecution wrote generated id %d into live step state", exec.stepStates[0].ID)
	}

	var stored RitualStepState
	if err := db.Where("execution_id = ?", exec.ID).First(&stored).Error; err != nil {
		t.Fatalf("persisted step state not found: %v", err)
	}
	if stored.ID == 0 {
		t.Error("persisted step state has no generated id")
	}
}

// TestRaceGate_FailsClosed guards the permanent gate wired by edict 900. It is
// a static check, not a test of the race detector itself: it asserts the
// justfile wiring is such that `just test` propagates a `just test-race`
// failure. Without `set -e`, test-race is a non-final command and its non-zero
// exit would be swallowed — the exact silent regression this edict prevents.
//
// Per edict 1014 the gate is now the CI branch of the `test:` recipe: the dev
// path deliberately skips `-race` to stay the fast inner loop, so the guard
// asserts the race invocation sits inside a branch on CI. Asserting over the
// whole file would be vacuous now — the string survives even if the dev path
// never reaches it.
func TestRaceGate_FailsClosed(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(root, "Justfile"))
	if err != nil {
		t.Fatalf("read Justfile: %v", err)
	}
	content := string(data)

	// The race gate must live in the `test` recipe's CI branch...
	testRecipe := recipeBody(content, "test:")
	if testRecipe == "" {
		t.Fatal("could not extract `test` recipe body from Justfile")
	}
	if !strings.Contains(testRecipe, "${CI") {
		t.Fatal("`test` recipe does not branch on the CI env var")
	}
	if !strings.Contains(testRecipe, "just test-race") {
		t.Fatal("`test` recipe CI branch does not invoke `just test-race`")
	}

	// The race recipe must actually enable the race detector.
	raceRecipe := recipeBody(content, "test-race")
	if raceRecipe == "" {
		t.Fatal("could not extract `test-race` recipe body from Justfile")
	}
	if !strings.Contains(raceRecipe, "-race") {
		t.Fatal("`test-race` recipe does not pass -race to go test")
	}
}

// TestPruneBranches_SafetyInvariants guards the most destructive recipe in the
// Justfile: `prune-branches` deletes branches and worktrees. Like
// TestRaceGate_FailsClosed it is a static check — it reads the recipe body and
// asserts the safety properties the Chancellor's seal requires, so a later edit
// cannot silently weaken them. The runtime behaviour is exercised by the recipe
// author's scratch tests; these invariants are the durable lock.
//
// The shim (.agents/sandbox/bashrc) forbids -D/--force; `git branch -d` is
// legal and re-checks the merge. A squash-subsumed branch is not an ancestor of
// the default branch (SquashMergeToDefault rebases first), so it is retired via
// `git update-ref -d` — the same plumbing worktree.Remove uses — only after the
// identical-tree proof. A dirty worktree is skipped, never forced.
func TestPruneBranches_SafetyInvariants(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(root, "Justfile"))
	if err != nil {
		t.Fatalf("read Justfile: %v", err)
	}

	body := recipeBody(string(data), "prune-branches:")
	if body == "" {
		t.Fatal("could not extract `prune-branches:` recipe body from Justfile")
	}

	// Scope: only the Court's own asimi/* branches may be swept.
	if !strings.Contains(body, `--list 'asimi/*'`) {
		t.Error("`prune-branches` must scope its sweep to --list 'asimi/*' so the ruler's named branches are never touched")
	}

	// Branch deletion must be the merge-checking `-d`, never the forcing `-D`.
	if !strings.Contains(body, "git branch -d") {
		t.Error("`prune-branches` must delete ancestry-merged branches with `git branch -d` (re-checks the merge)")
	}
	if strings.Contains(body, "branch -D") || strings.Contains(body, "-D \"") {
		t.Error("`prune-branches` must never use `git branch -D` (Li 礼 forbids it)")
	}
	// No force flags anywhere in the body.
	for _, forbidden := range []string{"--force", "--hard", "--no-verify", "--overwrite-ignore"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("`prune-branches` must not use %s (Li 礼 forbids it)", forbidden)
		}
	}

	// The current branch must be skipped: removing the checked-out branch's
	// worktree is not a valid operation.
	if !strings.Contains(body, `[ "${branch}" = "${current}" ] && continue`) {
		t.Error("`prune-branches` must skip the currently checked-out branch")
	}

	// A dirty worktree must be skipped (message + continue), not forced.
	if !strings.Contains(body, "SKIP ${branch}") {
		t.Error("`prune-branches` must SKIP a worktree it cannot remove cleanly instead of forcing")
	}

	// The squash-subsumed case must be handled: a content-equality check via
	// merge-tree, and retirement via update-ref (branch -d would refuse it).
	if !strings.Contains(body, "git merge-tree --write-tree") {
		t.Error("`prune-branches` must detect squash-subsumed branches with `git merge-tree --write-tree` (ancestry alone misses them)")
	}
	if !strings.Contains(body, "git update-ref -d") {
		t.Error("`prune-branches` must retire squash-subsumed branches with `git update-ref -d` (not a forcing branch flag)")
	}

	// Worktree removal must precede branch deletion so a refusal leaves no
	// half-pruned edict.
	if wt, br := strings.Index(body, "git worktree remove"), strings.Index(body, "git branch -d"); wt < 0 || br < 0 || wt > br {
		t.Error("`prune-branches` must remove the worktree before deleting its branch")
	}
}

// TestStopSandbox_SafetyInvariants guards `stop-sandbox`, which stops and
// removes every sandbox container of this project — including ones a live
// daemon still holds. Like TestPruneBranches_SafetyInvariants it is a static
// check over the recipe body, but it asserts the SHAPE of the guards rather
// than the recipe's incidental variable names: the assignments are expanded
// against a sample project so the invariants read on meaning (the label, the
// anchored container-name form, the failure flag). The recipe is interim only:
// the structural remedy for the zombie leak is letter 0008's reaping PID 1.
func TestStopSandbox_SafetyInvariants(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(root, "Justfile"))
	if err != nil {
		t.Fatalf("read Justfile: %v", err)
	}

	body := recipeBody(string(data), "stop-sandbox:")
	if body == "" {
		t.Fatal("could not extract `stop-sandbox` recipe body from Justfile")
	}

	// The recipe must be host-only: inside the sandbox the user is root, so
	// project_name resolves as root/<repo> and matches nothing.
	headerFound := false
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "stop-sandbox:") {
			headerFound = true
			if !strings.Contains(line, "host-only") {
				t.Error("`stop-sandbox` must depend on host-only (project_name is user-scoped on the host)")
			}
			break
		}
	}
	if !headerFound {
		t.Fatal("no `stop-sandbox:` recipe header in Justfile")
	}

	lines := strings.Split(body, "\n")
	trims := make([]string, len(lines))
	for i, l := range lines {
		trims[i] = strings.TrimSpace(l)
	}

	// Expand the shell assignments against a sample project (project_name is
	// sanitized per segment, so daonb/asimi slugs to daonb-asimi). This is what
	// lets the assertions pin meaning instead of spelling.
	const sampleProject = "daonb/asimi"
	assigns := map[string]string{}
	for _, l := range trims {
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		name, rhs, ok := strings.Cut(l, "=")
		if !ok || name == "" || strings.ContainsAny(name, " \t$[(") {
			continue
		}
		assigns[name] = strings.Trim(rhs, `"`)
	}
	// expand resolves `${name}` and `${name//\//-}` against the recipe's
	// assignments. Each assignment is expanded once and memoized: expanding
	// afresh for every referencing name is exponential in the chain length.
	memo := map[string]string{}
	expanding := map[string]bool{}
	var expand func(string) string
	expand = func(s string) string {
		s = strings.ReplaceAll(s, "{{project_name}}", sampleProject)
		for name := range assigns {
			plain := "${" + name + "}"
			dash := "${" + name + "//\\//-}"
			if !strings.Contains(s, plain) && !strings.Contains(s, dash) {
				continue
			}
			val, ok := memo[name]
			if !ok {
				if expanding[name] {
					continue // self-referential assignment: leave the reference
				}
				expanding[name] = true
				val = expand(assigns[name])
				delete(expanding, name)
				memo[name] = val
			}
			s = strings.ReplaceAll(s, dash, strings.ReplaceAll(val, "/", "-"))
			s = strings.ReplaceAll(s, plain, val)
		}
		return s
	}
	expanded := map[string]string{}
	for name := range assigns {
		expanded[name] = expand(assigns[name])
	}

	// Invariant: scoping by the asimi.project label for THIS project's slug.
	labelVar := ""
	for name, val := range expanded {
		if val == "asimi.project=daonb-asimi" {
			labelVar = name
		}
	}
	if labelVar == "" {
		t.Error("`stop-sandbox` must scope by the `asimi.project=<slug>` label of this project (for project daonb/asimi that is asimi.project=daonb-asimi)")
	}

	// Invariant: the name fallback is anchored to the identifier form the
	// runner mints (`asimi-shell-<slug>-<numeric id>` or `-e<digits>`), so a
	// sibling project whose slug merely extends ours is rejected.
	regexVar := ""
	for name, val := range expanded {
		if strings.HasPrefix(val, "^") && strings.HasSuffix(val, "$") {
			regexVar = name
		}
	}
	if regexVar == "" {
		t.Error("`stop-sandbox` must anchor the container-name match at both ends (a ^...$ regex)")
	} else if re, err := regexp.Compile(expanded[regexVar]); err != nil {
		t.Errorf("the container-name regex %q does not compile: %v", expanded[regexVar], err)
	} else {
		for _, name := range []string{"asimi-shell-daonb-asimi-1", "asimi-shell-daonb-asimi-e12"} {
			if !re.MatchString(name) {
				t.Errorf("the container-name regex %q must match the runner's container name %q", expanded[regexVar], name)
			}
		}
		for _, name := range []string{
			"asimi-shell-daonb-asimi-cli-e1", // sibling project daonb/asimi-cli
			"asimi-shell-daonb-asimi-cli-3",
			"asimi-shell-daonb-asimi-",  // no identifier
			"asimi-shell-daonb-asimi-e", // identifier is not digits
			"asimi-shell-daonb-asimi-x",
			"asimi-shell-daonb-asimi-12x",
		} {
			if re.MatchString(name) {
				t.Errorf("the container-name regex %q must NOT match %q (the remainder after the prefix must be an identifier, not a foreign project name)", expanded[regexVar], name)
			}
		}
	}

	// Two separate `$(podman ps ...)` assignments, each listing ALL containers
	// (a stopped container still holds its writable layer and volumes), each in
	// its own command substitution so `set -e` sees a dead podman.
	psVars := []string{}
	psRHS := map[string]string{}
	for _, l := range trims {
		name, rhs, ok := strings.Cut(l, "=")
		if !ok || !strings.HasPrefix(rhs, `"$(podman ps`) {
			continue
		}
		psVars = append(psVars, name)
		psRHS[name] = rhs
		all := false
		for _, f := range strings.Fields(rhs) {
			if f == "-a" || f == "--all" {
				all = true
			}
		}
		if !all {
			t.Errorf("the podman listing assigned to %s must pass -a/--all: a stopped container still holds its volumes", name)
		}
	}
	if len(psVars) != 2 {
		t.Errorf("`stop-sandbox` must run its two listings in two separate `$(podman ps` assignments, found %d; with two commands in one $() set -e does not see the first failure and a dead podman is misread as \"no containers\"", len(psVars))
	}

	// Invariant (a): the label query selects this project by its slug label.
	// Invariant (b): the name fallback is constrained to containers with NO
	// asimi.project label, so a labeled foreign container can never enter
	// through the name path.
	labelQuery, nameQuery := "", ""
	for _, name := range psVars {
		rhs := psRHS[name]
		if labelVar != "" && strings.Contains(rhs, "label=") && strings.Contains(rhs, "${"+labelVar+"}") {
			labelQuery = name
		}
		if strings.Contains(rhs, "label!") && strings.Contains(rhs, "asimi.project") {
			nameQuery = name
		}
	}
	if labelQuery == "" {
		t.Error("`stop-sandbox` must select this project's containers with a positive asimi.project label filter")
	}
	if nameQuery == "" {
		t.Error("`stop-sandbox` must constrain the name-prefix fallback to containers with no asimi.project label (a negated label! filter)")
	} else {
		if labelVar != "" && strings.Contains(psRHS[nameQuery], "label=${"+labelVar+"}") {
			t.Error("the name fallback must not also admit labeled containers: a labeled foreign container would enter")
		}
		if regexVar != "" && !strings.Contains(psRHS[nameQuery], "${"+regexVar+"}") {
			t.Error("the name fallback must apply the anchored identifier regex to the container name")
		}
	}

	// The id list is assembled from the two query results only, on a line that
	// runs no podman of its own (a further podman there would hide its failure
	// from set -e).
	idsVar := ""
	for _, l := range trims {
		name, rhs, ok := strings.Cut(l, "=")
		if !ok || name == "" || strings.ContainsAny(name, " \t$[(") {
			continue
		}
		if strings.Contains(rhs, "podman") || len(psVars) != 2 {
			continue
		}
		if strings.Contains(rhs, "${"+psVars[0]+"}") && strings.Contains(rhs, "${"+psVars[1]+"}") {
			idsVar = name
		}
	}
	if idsVar == "" {
		t.Error("`stop-sandbox` must assemble the id list from the two query results on a line that contains no `podman`")
	}

	// Stop before removing, and remove with --volumes so the container's
	// anonymous volumes go with it.
	stopIdx, rmIdx := -1, -1
	for i, l := range trims {
		if strings.Contains(l, "podman stop") && stopIdx < 0 {
			stopIdx = i
		}
		if strings.Contains(l, "podman rm") && rmIdx < 0 {
			rmIdx = i
		}
	}
	if stopIdx < 0 || rmIdx < 0 || stopIdx > rmIdx {
		t.Fatal("`stop-sandbox` must `podman stop` a container before removing it")
	}
	if !strings.Contains(trims[rmIdx], "--volumes") {
		t.Error("`stop-sandbox` must remove with --volumes so the anonymous volumes go with the container")
	}

	// A failed podman must never be swallowed.
	if strings.Contains(body, "|| true") || strings.Contains(body, "|| :") {
		t.Error("`stop-sandbox` must never swallow a failed podman call")
	}

	// Failed-stop policy: the failure is recorded in the failure flag, the
	// removal is still attempted for that container (the stop's branch closes
	// before the removal), and the sweep continues to the rest.
	blockEnd := func(from int) int {
		for i := from; i < len(trims); i++ {
			if trims[i] == "fi" {
				return i
			}
		}
		return -1
	}
	flagIn := func(from, to int) string {
		flag := ""
		if to < 0 {
			return flag
		}
		for _, l := range trims[from:to] {
			if name, val, ok := strings.Cut(l, "="); ok && val == "1" && name != "" {
				flag = name
			}
		}
		return flag
	}
	stopEnd := blockEnd(stopIdx)
	if stopEnd < 0 || stopEnd > rmIdx {
		t.Error("the removal must be attempted even when `podman stop` fails: the stop failure branch must close before `podman rm`")
	}
	if !strings.HasPrefix(trims[stopIdx], "if !") && !strings.Contains(trims[stopIdx], "||") {
		t.Error("`stop-sandbox` must record a failed `podman stop` instead of ignoring it")
	}
	stopFlag := flagIn(stopIdx, stopEnd)
	if stopFlag == "" {
		t.Error("a failed `podman stop` must be recorded in the failure flag")
	}
	rmEnd := blockEnd(rmIdx)
	rmFlag := flagIn(rmIdx, rmEnd)
	if rmFlag == "" {
		t.Error("a failed removal must be recorded in the failure flag, never swallowed")
	}
	if stopFlag != "" && rmFlag != "" && stopFlag != rmFlag {
		t.Errorf("stop and removal failures must share one failure flag (%q vs %q)", stopFlag, rmFlag)
	}

	// Non-zero exit at the end when the failure flag is set.
	exitIdx := -1
	for i, l := range trims {
		if l == "exit 1" {
			exitIdx = i
		}
	}
	if exitIdx < 0 {
		t.Error("`stop-sandbox` must exit non-zero when any stop or removal fails")
	} else if rmFlag != "" {
		checked := false
		for _, l := range trims[:exitIdx] {
			if strings.HasPrefix(l, "if ") && strings.Contains(l, rmFlag) && !strings.HasPrefix(l, "if !") {
				checked = true
			}
		}
		if !checked {
			t.Errorf("the failure flag %q must be tested before `exit 1`", rmFlag)
		}
	}

	// The loop iterates the resolved id list, never a re-queried selection.
	if idsVar != "" && !strings.Contains(body, `done <<<"${`+idsVar+`}"`) {
		t.Error("`stop-sandbox` must iterate the resolved id list with `done <<<\"${...}\"`, never a re-queried or globbed selection")
	}

	// An empty selection prints a message and exits 0.
	emptyIdx := -1
	for i, l := range trims {
		if strings.HasPrefix(l, "if [") && strings.Contains(l, "-z") && idsVar != "" && strings.Contains(l, "${"+idsVar+"}") {
			emptyIdx = i
			break
		}
	}
	if emptyIdx < 0 {
		t.Error("`stop-sandbox` must branch on an empty selection")
	} else {
		sawMsg, sawExit0 := false, false
		for _, l := range trims[emptyIdx+1:] {
			if l == "fi" {
				break
			}
			if msg, ok := strings.CutPrefix(l, "echo "); ok && strings.Trim(msg, `"'`) != "" {
				sawMsg = true
			}
			if l == "exit 0" {
				sawExit0 = true
			}
		}
		if !sawMsg {
			t.Error("an empty selection must print a message")
		}
		if !sawExit0 {
			t.Error("an empty selection must exit 0")
		}
	}
}

// recipeBody returns the indented body of the recipe whose header line starts
// with header (e.g. "test:" or "test-race"). It stops at the next unindented,
// non-blank line.
func recipeBody(justfile, header string) string {
	lines := strings.Split(justfile, "\n")
	start := -1
	for i, line := range lines {
		if strings.HasPrefix(line, header) && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			start = i + 1
			break
		}
	}
	if start < 0 {
		return ""
	}
	var body []string
	for _, line := range lines[start:] {
		if line == "" {
			body = append(body, line)
			continue
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			break
		}
		body = append(body, line)
	}
	return strings.Join(body, "\n")
}

// TestExecuteForkStep_BashGivenString is the end-to-end regression for edict
// 1000: a bash `given:` stores its stdout as a string, and `fork: {over: ...}`
// must iterate that string. Two newline-separated paths must produce two fork
// results.
func TestExecuteForkStep_BashGivenString(t *testing.T) {
	db := setupRitualTestDB(t)

	ritual := &RitualDef{
		Name: "fork-bash-string-test",
		Steps: []RitualStep{
			{
				Name: "process-all",
				Given: []string{
					"!printf 'a\\nb\\n'  # units",
				},
				Fork: &ForkDef{
					Over:      "units",
					BatchSize: 1,
				},
				Work: []RitualStep{
					{Name: "process", Minister: "forge", Act: "process {{ .item }}"},
				},
			},
		},
	}

	registry := NewRitualRegistry()
	registry.Register(ritual)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	forgeM := &ritualTestMinister{
		MinisterBase: MinisterBase{logger: slog.Default()},
		id:           "forge",
		tasksCh:      make(chan *Task, 10),
		result:       "done",
	}
	go forgeM.Run(ctx)

	court := &Court{
		ministers: map[string]Minister{"forge": forgeM},
		logger:    slog.Default(),
	}

	mockRunner := &mockCmdRunner{output: "a\nb\n", exitCode: "0"}
	runner := NewRitualRunner(registry, court.GetMinister, court.PublishEvent, db, mockRunner, nil, repo.RepoInfo{})

	exec, err := runner.Start(ctx, "fork-bash-string-test", ek(9), nil, nil)
	if err != nil {
		t.Fatalf("Failed to start ritual: %v", err)
	}

	if err := runner.Run(ctx, exec); err != nil {
		t.Fatalf("Ritual run failed: %v", err)
	}

	forkData, ok := exec.Data["fork"].(map[string]interface{})
	if !ok {
		t.Fatal("expected fork data in exec.Data")
	}
	out, ok := forkData["out"].([]ForkResult)
	if !ok {
		t.Fatal("expected fork out results")
	}
	if len(out) != 2 {
		t.Fatalf("expected 2 fork results from bash string, got %d", len(out))
	}
	items := map[string]bool{}
	for _, res := range out {
		items[fmt.Sprintf("%v", res.Item)] = true
	}
	if !items["a"] || !items["b"] {
		t.Errorf("expected items a and b, got %v", items)
	}
}

// TestExecuteForkStep_EmptyBashGivenString covers acceptance criterion 1's
// empty case end-to-end: a bash `given:` that prints nothing yields a string
// that decomposes to zero work units, so the fork must complete successfully
// with zero results rather than erroring. This exercises the zero-work-unit
// branch of executeForkDAG (court/ritual.go).
func TestExecuteForkStep_EmptyBashGivenString(t *testing.T) {
	db := setupRitualTestDB(t)

	ritual := &RitualDef{
		Name: "fork-empty-string-test",
		Steps: []RitualStep{
			{
				Name:  "process-all",
				Given: []string{"!true  # units"},
				Fork: &ForkDef{
					Over:      "units",
					BatchSize: 1,
				},
				Work: []RitualStep{
					{Name: "process", Minister: "forge", Act: "process {{ .item }}"},
				},
			},
		},
	}

	registry := NewRitualRegistry()
	registry.Register(ritual)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	forgeM := &ritualTestMinister{
		MinisterBase: MinisterBase{logger: slog.Default()},
		id:           "forge",
		tasksCh:      make(chan *Task, 10),
		result:       "done",
	}
	go forgeM.Run(ctx)

	court := &Court{
		ministers: map[string]Minister{"forge": forgeM},
		logger:    slog.Default(),
	}

	// The given step succeeds but emits no output, so the string is empty.
	mockRunner := &mockCmdRunner{output: "", exitCode: "0"}
	runner := NewRitualRunner(registry, court.GetMinister, court.PublishEvent, db, mockRunner, nil, repo.RepoInfo{})

	exec, err := runner.Start(ctx, "fork-empty-string-test", ek(9), nil, nil)
	if err != nil {
		t.Fatalf("Failed to start ritual: %v", err)
	}

	if err := runner.Run(ctx, exec); err != nil {
		t.Fatalf("Ritual run with zero work units must not fail: %v", err)
	}

	forkData, ok := exec.Data["fork"].(map[string]interface{})
	if !ok {
		t.Fatal("expected fork data in exec.Data")
	}
	out, ok := forkData["out"].([]ForkResult)
	if !ok {
		t.Fatal("expected fork out results")
	}
	if len(out) != 0 {
		t.Fatalf("expected 0 fork results from an empty string, got %d", len(out))
	}
}

// mockCallCountRunner implements runners.Runner for fork tests
