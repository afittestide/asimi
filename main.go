// Asimi - AI coding agent governed by a 幕府 of six ministers and a sage
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"runtime/trace"
	"strings"
	"time"

	courtmcp "github.com/afittestide/asimi/court/mcp"
	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/daemon"
	"github.com/afittestide/asimi/internal/utils"
	"github.com/alecthomas/kong"
	tea "github.com/charmbracelet/bubbletea"
	isatty "github.com/mattn/go-isatty"
	"go.uber.org/fx"
	lumberjack "gopkg.in/natefinch/lumberjack.v2"
)

var program *tea.Program

// cliOptions configure kong's parse of the CLI. Enabling hyphen-prefixed
// parameters lets a flag consume a value that begins with '-', so a task
// prompt starting with a dash (`-p '- do X'`) parses as a value instead of
// being mistaken for a flag and aborting with exit code 80.
var cliOptions = []kong.Option{kong.WithHyphenPrefixedParameters(true)}

// logBaseName names the log file (without extension). Default suits the TUI;
// runDaemonMode overrides it so daemon and TUI write to separate files and
// don't interleave when both run with --debug in the same cwd.
var logBaseName = "asimi"

// runHeadlessMode is a variable so tests can stub the headless run and
// exercise the runHeadless wiring without booting a real headless session.
var runHeadlessMode = runHeadlessModeImpl

var cli struct {
	Version         bool   `help:"Print version information"`
	Prompt          string `short:"p" help:"Prompt to send to the agent"`
	Debug           bool   `help:"Enable debug logging (shortcut for --log-level=debug)"`
	LogLevel        string `help:"Log verbosity: debug|info|warn|error (default info); --debug is a shortcut for --log-level=debug"`
	NoCleanup       bool   `help:"Don't remove container on exit (for debugging)"`
	Handsoff        bool   `help:"Auto-answer zhengming and YESNO prompts (hands-off mode)"`
	MaxTurns        int    `help:"Override max conversation turns (benchmark control)"`
	Model           string `help:"Override the LLM model (overrides config file and ASIMI_MODEL, for harness-driven runs)"`
	Provider        string `help:"Override the LLM provider (overrides config file and ASIMI_PROVIDER)"`
	ReasoningEffort string `help:"Overrides the LLM reasoning effort (low|medium|high), overrides config file and ASIMI_REASONING_EFFORT)"`
	IsolatedHost    bool   `help:"Run shell commands on host without podman sandbox or approval gates (for already-isolated environments)"`
	Event           string `help:"Webhook delivery JSON from the online service ({provider, event_type, delivery_id, received_at, payload}) driving an event-driven headless run"`
	CPUProfile      string `help:"Write CPU profile to file"`
	MemProfile      string `help:"Write memory profile to file"`
	Trace           string `help:"Write execution trace to file"`
	ProfileExitMs   int    `help:"Exit after N milliseconds (for profiling startup)"`
	Atif            bool   `help:"Enable ATIF trajectory recording (agent name: asimi)"`
}

// logLevel resolves the effective slog level from --log-level and --debug.
// --debug forces debug. An empty --log-level defaults to info. An
// unrecognized value is a hard error: a silently-ignored level is the same
// class of manufactured false state the court forbids (cf. e1024).
func logLevel() (slog.Level, error) {
	if cli.Debug {
		return slog.LevelDebug, nil
	}
	switch cli.LogLevel {
	case "":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("invalid --log-level %q: want debug|info|warn|error", cli.LogLevel)
	}
}

// debugLogging reports whether the effective configuration is debug-level:
// --debug (the shortcut) or --log-level=debug. This is the predicate for the
// debug-only location and file-open behavior; it is not the verbosity lookup.
func debugLogging() bool {
	return cli.Debug || cli.LogLevel == "debug"
}

// logDir returns the directory for the log file, following this scenario
// model:
//
//	| Scenario         | ASIMI_HOME | --debug | Log dir                 |
//	| Normal user      | unset      | unset   | ~/.local/share/asimi    |
//	| Hands-on debug   | unset      | set     | . (cwd)                 |
//	| Harbor/sandboxed | set        | either  | $ASIMI_HOME             |
//
// $ASIMI_HOME being set is the environment's signal that "cwd is not a
// place to write" (e.g. Harbor, where cwd may be read-only); when set,
// --debug controls verbosity only, not location. Returns "" when no
// directory can be resolved.
func logDir() string {
	if home := os.Getenv("ASIMI_HOME"); home != "" {
		return home
	}
	if debugLogging() {
		return "."
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(homeDir, ".local", "share", "asimi")
}

// These two functions are the Ling-2 feature. printDebugAnnouncement is the
// production emit path (os.Stdout seam for tests); debugLogAnnouncement builds
// the string. If either copy-paste registers only one, the build breaks —
// deliberately: the pair must land together.
func printDebugAnnouncement(w io.Writer) {
	fmt.Fprintln(w, debugLogAnnouncement())
}

// debugLogAnnouncement returns the harness-visible line announced on stdout
// in headless --debug runs. On resolution failure it marks the path as
// unresolved instead.
func debugLogAnnouncement() string {
	dir := logDir()
	line := "Running in debug mode, log file at "
	if dir == "" {
		return line + "(unresolved; logging to stderr)"
	}
	abs, err := filepath.Abs(filepath.Join(dir, logBaseName+".log"))
	if err != nil {
		return line + "(unresolved; logging to stderr)"
	}
	return line + abs
}

// runHeadless wires up non-interactive mode: initialize the logger first,
// then (in debug mode) announce the resolved log path on stdout so captured
// transcripts name it, then execute the prompt or the event (cli.Event).
// stdout is a parameter so the ordering and the announcement are
// unit-testable without a terminal.
func runHeadless(stdout io.Writer, startTime time.Time) int {
	initLogger()
	if cli.Debug {
		printDebugAnnouncement(stdout)
		slog.Debug("[TIMING] initLogger() completed", "duration", time.Since(startTime))
	}
	return runHeadlessMode()
}

func initLogger() {
	dir := logDir()
	if dir == "" {
		slog.Warn("could not resolve log directory; logging to stderr")
		return
	}

	logPath := filepath.Join(dir, logBaseName+".log")
	if err := os.MkdirAll(dir, 0755); err != nil {
		// A read-only $HOME (e.g. Harbor --isolated-host) must not abort
		// startup: fall back to the default stderr logger instead.
		slog.Warn("failed to create log directory; logging to stderr", "dir", dir, "error", err)
		return
	}

	level, err := logLevel()
	if err != nil {
		// main() rejects invalid levels before logging starts; defensive only.
		level = slog.LevelInfo
	}
	var w io.Writer = &lumberjack.Logger{
		Filename:   logPath,
		MaxSize:    10, // megabytes
		MaxBackups: 3,
		MaxAge:     28, // days
		Compress:   true,
	}
	if debugLogging() {
		f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if err != nil {
			slog.Warn("failed to open log file; logging to stderr", "path", logPath, "error", err)
			return
		}
		w = f
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})))
}

func runInteractiveMode() error {
	startTime := time.Now()

	// Check if we are running in a terminal (skip check if profiling with auto-exit)
	if cli.ProfileExitMs == 0 && !isatty.IsTerminal(os.Stdout.Fd()) && !isatty.IsTerminal(os.Stdin.Fd()) {
		fmt.Println("This program requires a terminal to run.")
		fmt.Println("Please run it in a terminal emulator.")
		return nil
	}

	if cli.Debug {
		slog.Debug("[TIMING] Terminal check completed", "duration", time.Since(startTime))
	}

	fmt.Printf("Asimi %s loading...\n", utils.AsimiVersion)

	var tuiModel *TUIModel
	var fxOptions []fx.Option

	// Always silence the fx logger — its PROVIDE/RUNNING output is noise,
	// even in debug mode. We use slog for all application logging.
	fxOptions = append(fxOptions, fx.NopLogger)

	// Add core providers
	fxOptions = append(fxOptions,
		fx.Provide(
			ProvideLogger,
			ProvideRepoInfo,
			ProvideConfig,
			ProvideStorage,
			ProvideGormDB,
			ProvideScheduler,
			ProvideShellRunner,
			ProvidePromptHistory,
			ProvideCommandHistory,
			ProvideSessionHistory,
			ProvideTUIModel,
			StartTUI,
			ProvideCourt,
		),
		fx.Populate(&tuiModel),
	)

	// Create fx app with all providers
	app := fx.New(fxOptions...)

	// Start the fx app (runs OnStart hooks for async initialization)
	ctx := context.Background()
	if err := app.Start(ctx); err != nil {
		return fmt.Errorf("failed to start fx app: %w", err)
	}
	// Wire modes. Precedence:
	//   ASIMI_DAEMON_SOCKET=/path — connect to a specific running daemon
	//   ASIMI_LOOPBACK=1          — in-process net.Pipe loopback (testing)
	//   default                   — autostart daemon (spawn if needed)
	var onProgramReady func(*tea.Program)
	if sock := os.Getenv("ASIMI_DAEMON_SOCKET"); sock != "" {
		hook, err := installDaemonSocket(ctx, tuiModel, sock)
		if err != nil {
			return fmt.Errorf("daemon socket: %w", err)
		}
		onProgramReady = hook
	} else if os.Getenv("ASIMI_LOOPBACK") != "" {
		hook, err := installRPCLoopback(ctx, tuiModel)
		if err != nil {
			return fmt.Errorf("loopback: %w", err)
		}
		onProgramReady = hook
	} else {
		hook, err := installDaemonAutostart(ctx, tuiModel)
		if err != nil {
			return fmt.Errorf("daemon autostart: %w", err)
		}
		onProgramReady = hook
	}

	tuiProgram := tea.NewProgram(tuiModel, tea.WithAltScreen(), tea.WithMouseCellMotion())
	if onProgramReady != nil {
		onProgramReady(tuiProgram)
	}

	subCtx, cancelSub := context.WithCancel(ctx)
	defer cancelSub()
	events := tuiModel.court.Subscribe(subCtx)
	go func() {
		for {
			select {
			case <-subCtx.Done():
				return
			case msg := <-events:
				tuiProgram.Send(msg)
			}
		}
	}()
	defer app.Stop(ctx)

	slog.Debug("[TIMING] fx app initialized", "duration", time.Since(startTime))

	// Check for updates with visual feedback before TUI enters alt-screen
	fmt.Print("Checking for Updates...")
	type updateResult struct {
		hasUpdate bool
	}
	resultCh := make(chan updateResult, 1)
	updateCtx, updateCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer updateCancel()
	go func() {
		hasUpdate := AutoCheckForUpdates(updateCtx, utils.AsimiVersion)
		resultCh <- updateResult{hasUpdate: hasUpdate}
	}()

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	var updateAvailable bool
checkLoop:
	for {
		select {
		case res := <-resultCh:
			updateAvailable = res.hasUpdate
			break checkLoop
		case <-ticker.C:
			fmt.Print(".")
		case <-updateCtx.Done():
			slog.Debug("pre-TUI update check timed out")
			break checkLoop
		}
	}

	// Clear the line
	fmt.Print("\r" + strings.Repeat(" ", 40) + "\r")

	if updateAvailable {
		tuiModel.updateAvailable = true
	}

	// If profile-exit-ms is set, schedule an exit after that duration
	if cli.ProfileExitMs > 0 {
		go func() {
			time.Sleep(time.Duration(cli.ProfileExitMs) * time.Millisecond)
			if cli.Debug {
				slog.Debug("[TIMING] Auto-exiting after N ms for profiling", "ms", cli.ProfileExitMs)
			}
			program.Send(tea.Quit())
		}()
	}

	// fire an event to get the court going
	// to avoid race condition where health check runs before model is ready
	_, runErr := tuiProgram.Run()

	if runErr != nil {
		return fmt.Errorf("alas, there's been an error: %w", runErr)
	}

	slog.Debug("[TIMING] Total Run() time", "duration", time.Since(startTime))
	return nil
}

type errMsg struct{ err error }

// llmInitSuccessMsg is sent when LLM initialization completes
// successfully. The bifrost client lives daemon-side now; callers use
// it only as a "we're ready, paint the provider" signal.
//
// fromSwitch marks the message as coming from a mid-session model switch
// (via switchModel) rather than a genuine boot. The handler must not
// re-fire court_started for a model switch: that lifecycle event seeds
// new-tab greetings and persists tian_events rows, both of which should
// happen exactly once per process, not on every model change.
type llmInitSuccessMsg struct {
	fromSwitch bool
}

// llmInitErrorMsg is sent when LLM initialization fails
type llmInitErrorMsg struct {
	err error
}

// compactCompleteMsg is sent when conversation compaction completes successfully
type compactCompleteMsg struct {
	summary string
}

// compactErrorMsg is sent when conversation compaction fails
type compactErrorMsg struct {
	err error
}

// updateAvailableMsg is sent when a newer version is available
type updateAvailableMsg struct{}

// validateConfigs checks user and project TOML configs before FX DI
// starts. A broken config produces an unreadable FX dependency-chain
// error; catching it here gives the user a clean diagnostic.
func validateConfigs() error {
	_, userCfgPath, _ := config.UserConfigPath()
	if err := config.ValidateConfigFile(userCfgPath); err != nil {
		return err
	}
	if projectRoot, err := os.Getwd(); err == nil {
		projectCfgPath := filepath.Join(projectRoot, ".agents", "asimi.conf")
		if err := config.ValidateConfigFile(projectCfgPath); err != nil {
			return err
		}
	}
	return nil
}

func main() {
	// `asimi mcp-relay` is the sandboxed MCP stdio child (edict 1166). BiFrost's
	// transport spawns it in place of a configured server; it execs that server
	// inside the Court's sandbox container and forwards stdio. It dispatches
	// before config validation and the TUI: its only input is
	// ASIMI_MCP_RELAY_TARGET on the environment, and a config error in whatever
	// directory it was spawned from must not kill the relay.
	if len(os.Args) > 1 && os.Args[1] == courtmcp.RelaySubcommand {
		if err := courtmcp.RunRelayFromEnv(context.Background()); err != nil {
			fmt.Fprintln(os.Stderr, "asimi mcp-relay:", err)
			os.Exit(1)
		}
		return
	}

	// Validate configs before any dispatch so the user sees clean
	// TOML errors instead of FX dependency-chain noise. Do this
	// once here — both the TUI and the daemon need it.
	if err := validateConfigs(); err != nil {
		fmt.Fprintln(os.Stderr, "asimi:", err)
		os.Exit(1)
	}

	// Subcommand dispatch. A proper kong refactor can come later;
	// today a leading `daemon` arg is enough to branch cleanly.
	if len(os.Args) > 1 && os.Args[1] == "daemon" {
		os.Args = append(os.Args[:1], os.Args[2:]...)
		kong.Parse(&cli, cliOptions...)
		if _, err := logLevel(); err != nil {
			fmt.Fprintln(os.Stderr, "asimi:", err)
			os.Exit(1)
		}
		if err := daemon.Run(initDaemonShared); err != nil {
			fmt.Fprintln(os.Stderr, "daemon:", err)
			os.Exit(1)
		}
		return
	}

	startTime := time.Now()
	kong.Parse(&cli, cliOptions...)

	// Reject an invalid --log-level before doing anything else: a
	// silently-ignored level would be manufactured false state.
	if _, err := logLevel(); err != nil {
		fmt.Fprintln(os.Stderr, "asimi:", err)
		os.Exit(1)
	}

	// Handle --version flag
	if cli.Version {
		fmt.Printf("Asimi CLI v%s\n", utils.AsimiVersion)
		os.Exit(0)
	}

	// Start profiling if requested
	if cli.CPUProfile != "" {
		f, err := os.Create(cli.CPUProfile)
		if err != nil {
			slog.Error("Could not create CPU profile", "error", err)
			os.Exit(1)
		}
		defer f.Close()
		if err := pprof.StartCPUProfile(f); err != nil {
			slog.Error("Could not start CPU profile", "error", err)
			os.Exit(1)
		}
		defer pprof.StopCPUProfile()
		slog.Error("CPU profiling enabled", "file", cli.CPUProfile)
	}

	if cli.Trace != "" {
		f, err := os.Create(cli.Trace)
		if err != nil {
			slog.Error("Could not create trace file", "error", err)
			os.Exit(1)
		}
		defer f.Close()
		if err := trace.Start(f); err != nil {
			slog.Error("Could not start trace", "error", err)
			os.Exit(1)
		}
		defer trace.Stop()
		slog.Info("Execution tracing enabled", "writing to", cli.Trace)
	}

	// Log startup timing
	if cli.Debug {
		slog.Debug("[TIMING] main() started", "time", startTime)
	}

	// Determine if we should run in non-interactive mode:
	// 1. Explicit -p flag: asimi -p "prompt here"
	// 2. --event flag: event-driven headless mode
	// 3. Non-interactive stdin (pipe/redirect): echo "prompt" | asimi
	isStdinTerminal := isatty.IsTerminal(os.Stdin.Fd())
	mode, arg := selectEntryMode(cli.Prompt, cli.Event, isStdinTerminal, os.Stdin)
	switch mode {
	case entryHeadlessPrompt:
		cli.Prompt = arg
		os.Exit(runHeadless(os.Stdout, startTime))
	case entryHeadlessEvent:
		cli.Event = arg
		os.Exit(runHeadless(os.Stdout, startTime))
	}

	// Interactive mode
	if err := runInteractiveMode(); err != nil {
		fmt.Printf("Error: %v\n", err)
		os.Exit(1)
	}

	// Write memory profile if requested
	if cli.MemProfile != "" {
		f, err := os.Create(cli.MemProfile)
		if err != nil {
			slog.Error("Could not create memory profile", "error", err)
			os.Exit(1)
		}
		defer f.Close()
		runtime.GC() // get up-to-date statistics
		if err := pprof.WriteHeapProfile(f); err != nil {
			slog.Error("Could not write memory profile", "error", err)
			os.Exit(1)
		}
		slog.Info("Memory profile written", "file", cli.MemProfile)
	}

	slog.Debug("[TIMING] Total execution time", "duration", time.Since(startTime))
}

type entryMode int

const (
	entryInteractive entryMode = iota
	entryHeadlessPrompt
	entryHeadlessEvent
)

// selectEntryMode chooses between prompt headless mode, event headless mode,
// piped-stdin headless mode, and interactive TUI. Explicit -p takes precedence
// over --event, and --event is checked before reading non-TTY stdin so an
// open stdin pipe (e.g. in containers) never blocks.
func selectEntryMode(promptArg, eventJSON string, isStdinTerminal bool, stdin io.Reader) (entryMode, string) {
	if promptArg != "" {
		return entryHeadlessPrompt, promptArg
	}
	if eventJSON != "" {
		return entryHeadlessEvent, eventJSON
	}
	if !isStdinTerminal {
		var builder strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := stdin.Read(buf)
			if n > 0 {
				builder.Write(buf[:n])
			}
			if err != nil {
				break
			}
		}
		if prompt := strings.TrimSpace(builder.String()); prompt != "" {
			return entryHeadlessPrompt, prompt
		}
	}
	return entryInteractive, ""
}

// atifAgentName returns the agent name for ATIF trajectory recording.
// Returns "asimi" when --atif is set, empty string otherwise.
func atifAgentName() string {
	if cli.Atif {
		return "asimi"
	}
	return ""
}
