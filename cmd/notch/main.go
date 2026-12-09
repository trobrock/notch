package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/trobrock/notch/internal/agent"
	"github.com/trobrock/notch/internal/config"
	"github.com/trobrock/notch/internal/credentials"
	"github.com/trobrock/notch/internal/extension"
	"github.com/trobrock/notch/internal/extpkg"
	"github.com/trobrock/notch/internal/herdr"
	"github.com/trobrock/notch/internal/luaext"
	"github.com/trobrock/notch/internal/mcp"
	"github.com/trobrock/notch/internal/mcpoauth"
	"github.com/trobrock/notch/internal/model"
	"github.com/trobrock/notch/internal/modelregistry"
	"github.com/trobrock/notch/internal/oauth"
	"github.com/trobrock/notch/internal/officialext"
	"github.com/trobrock/notch/internal/pricing"
	"github.com/trobrock/notch/internal/provider/anthropic"
	"github.com/trobrock/notch/internal/provider/claudeagent"
	"github.com/trobrock/notch/internal/provider/codex"
	"github.com/trobrock/notch/internal/provider/openai"
	"github.com/trobrock/notch/internal/provider/openrouter"
	"github.com/trobrock/notch/internal/providerauth"
	"github.com/trobrock/notch/internal/resources"
	notchrpc "github.com/trobrock/notch/internal/rpc"
	"github.com/trobrock/notch/internal/session"
	"github.com/trobrock/notch/internal/tools"
	"github.com/trobrock/notch/internal/tui"
	"github.com/trobrock/notch/internal/ui"
	"github.com/trobrock/notch/internal/upgrade"
	"github.com/trobrock/notch/internal/workspace"
	"golang.org/x/term"
)

var (
	version   = "dev"
	commit    = "unknown"
	buildDate = "unknown"
)

const notchUsage = `Usage: notch [OPTIONS] [PROMPT]
       notch COMMAND [ARGS]

Commands:
  version              show detailed version and build information
  upgrade              check for or install a Notch release
  models               list available provider models
  login PROVIDER       authenticate with a provider
  logout PROVIDER      remove a stored provider credential
  auth                 inspect or import provider credentials
  mcp                   manage MCP authentication and status
  extensions            manage extension packages

Run 'notch COMMAND --help' for command-specific help.`

const delegationProviderPolicy = "When using subagents, stay on the currently selected provider by default. Use a different provider only when the user explicitly requests it or has explicitly configured a provider-qualified delegation model. If the user requests a model that is unavailable on the current provider without naming another provider, ask before trying another provider; never silently fall back across providers. During software development, actively consider whether a configured specialist role would improve discovery, design, implementation, QA, or review. Delegate only when that added value exceeds the startup and integration cost. When delegating software work, set the matching role instead of leaving it blank so its configured instructions and model are applied."

type options struct {
	provider, modelName, thinking, profile, routingSnapshot, prompt, systemPrompt, systemPromptFile, delegationInstructionsFile, mcpConfig, resumeSession, mode, toolAllow, toolExclude string
	settingSources                                                                                                                                                                      string
	maxTurns                                                                                                                                                                            int
	maxCostUSD                                                                                                                                                                          float64
	idleTimeout                                                                                                                                                                         time.Duration
	printMode, continueSession, resumeSpecified, noSession, jsonOutput, noTUI, init, showVersion, rpcMode                                                                               bool
	showEffectiveSettings, acknowledgeProfileChange                                                                                                                                     bool
	noTools, noBuiltinTools, noExtensions, noResources                                                                                                                                  bool
	safe, trustWorkspace                                                                                                                                                                bool
}

type optionalStringFlag struct {
	value     *string
	specified *bool
}

func (f *optionalStringFlag) String() string {
	if f == nil || f.value == nil {
		return ""
	}
	return *f.value
}
func (f *optionalStringFlag) Set(value string) error {
	*f.value = value
	*f.specified = true
	return nil
}

func normalizeResumeArgs(args []string) []string {
	result := append([]string(nil), args...)
	for i, arg := range result {
		if (arg == "--resume" || arg == "-r") && (i+1 == len(result) || strings.HasPrefix(result[i+1], "-")) {
			result[i] += "="
		}
	}
	return result
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "notch:", err)
		os.Exit(processExitCode(err))
	}
}

func processExitCode(err error) int {
	if errors.Is(err, agent.ErrMaxTurns) || errors.Is(err, agent.ErrMaxCost) {
		return 2
	}
	return 1
}

func newRootFlagSet(opts *options) *flag.FlagSet {
	flags := flag.NewFlagSet("notch", flag.ContinueOnError)
	resume := optionalStringFlag{value: &opts.resumeSession, specified: &opts.resumeSpecified}
	flags.StringVar(&opts.provider, "provider", "", "provider: openai-codex, claude-agent, anthropic-claude-code, opencode-go, openrouter, anthropic, or openai")
	flags.StringVar(&opts.profile, "profile", "", "global routing profile name")
	flags.StringVar(&opts.routingSnapshot, "routing-snapshot", "", "inherited non-secret routing snapshot (child processes)")
	flags.BoolVar(&opts.showEffectiveSettings, "show-effective-settings", false, "print resolved non-secret settings as JSON and exit")
	flags.BoolVar(&opts.acknowledgeProfileChange, "acknowledge-profile-change", false, "deprecated; session resume always uses current settings")
	flags.StringVar(&opts.modelName, "model", "", "model ID")
	flags.StringVar(&opts.modelName, "m", "", "model ID (shorthand)")
	flags.StringVar(&opts.thinking, "thinking", "", "reasoning effort: off, minimal, low, medium, high, or xhigh")
	flags.IntVar(&opts.maxTurns, "max-turns", 0, "maximum model turns per run (0 is unlimited)")
	flags.Float64Var(&opts.maxCostUSD, "max-cost-usd", 0, "maximum cumulative run cost in USD (0 is unlimited)")
	flags.DurationVar(&opts.idleTimeout, "idle-timeout", 0, "cancel a run after no provider or tool events for this duration")
	flags.StringVar(&opts.settingSources, "setting-sources", "user,project", "configuration/resource sources: user, project, user,project, or none")
	flags.BoolVar(&opts.printMode, "print", false, "non-interactive mode: process prompt and exit")
	flags.BoolVar(&opts.printMode, "p", false, "non-interactive mode (shorthand)")
	flags.StringVar(&opts.systemPrompt, "system-prompt", "", "override the configured system prompt")
	flags.StringVar(&opts.systemPromptFile, "system-prompt-file", "", "read the system prompt override from a file")
	flags.StringVar(&opts.delegationInstructionsFile, "delegation-instructions-file", "", "append trusted delegation instructions after project guidance")
	flags.StringVar(&opts.mcpConfig, "mcp-config", "", "path to MCP JSON config")
	flags.BoolVar(&opts.continueSession, "continue", false, "continue the latest session for this working directory")
	flags.Var(&resume, "resume", "select a recent session; pass an ID, prefix, filename, or path to resume directly")
	flags.Var(&resume, "r", "resume a session (shorthand)")
	flags.BoolVar(&opts.noSession, "no-session", false, "do not save a session")
	flags.BoolVar(&opts.jsonOutput, "json", false, "emit JSONL events")
	flags.BoolVar(&opts.noTUI, "no-tui", false, "use the line-oriented interface")
	flags.StringVar(&opts.mode, "mode", "", "run mode: rpc")
	flags.BoolVar(&opts.rpcMode, "rpc", false, "run Pi-compatible JSONL RPC mode")
	flags.StringVar(&opts.toolAllow, "tools", "", "strict comma-separated tool allowlist")
	flags.StringVar(&opts.toolAllow, "t", "", "tool allowlist (shorthand)")
	flags.StringVar(&opts.toolExclude, "exclude-tools", "", "comma-separated tools to disable")
	flags.StringVar(&opts.toolExclude, "xt", "", "excluded tools (shorthand)")
	flags.BoolVar(&opts.noTools, "no-tools", false, "disable all model tools")
	flags.BoolVar(&opts.noTools, "nt", false, "disable all tools (shorthand)")
	flags.BoolVar(&opts.noBuiltinTools, "no-builtin-tools", false, "disable built-in tools")
	flags.BoolVar(&opts.noBuiltinTools, "nbt", false, "disable built-in tools (shorthand)")
	flags.BoolVar(&opts.noExtensions, "no-extensions", false, "disable official and configured extensions")
	flags.BoolVar(&opts.noResources, "no-resources", false, "disable skills and prompt templates")
	flags.BoolVar(&opts.safe, "safe", false, "skip project configuration, extensions, and resources")
	flags.BoolVar(&opts.trustWorkspace, "trust-workspace", false, "persist trust in this workspace")
	flags.BoolVar(&opts.init, "init", false, "create the XDG config directory and a starter config")
	flags.BoolVar(&opts.showVersion, "version", false, "print version")
	return flags
}

func selectRunMode(opts options, interactive bool) (fullscreen, oneShot bool) {
	fullscreen = !opts.rpcMode && opts.mode != "rpc" && !opts.printMode && !opts.jsonOutput && !opts.noTUI && interactive
	oneShot = opts.prompt != "" && !fullscreen
	return fullscreen, oneShot
}

func run(args []string) error {
	if len(args) > 0 && (args[0] == "help" || args[0] == "--help" || args[0] == "-h") {
		fmt.Println(notchUsage)
		fmt.Println("\nOptions:")
		flags := newRootFlagSet(&options{})
		flags.SetOutput(os.Stdout)
		flags.PrintDefaults()
		return nil
	}
	if len(args) > 0 && args[0] == "version" {
		return runVersion(args[1:])
	}
	if len(args) > 0 && args[0] == "upgrade" {
		return runUpgrade(args[1:])
	}
	if len(args) > 0 && (args[0] == "login" || args[0] == "logout" || args[0] == "auth") {
		return runAuth(args)
	}
	if len(args) > 0 && args[0] == "mcp" {
		return runMCP(args[1:])
	}
	if len(args) > 0 && args[0] == "models" {
		return runListModels(args[1:])
	}
	if len(args) > 0 && (args[0] == "extension" || args[0] == "extensions") {
		return runExtensions(args[1:])
	}
	var opts options
	flags := newRootFlagSet(&opts)
	flags.SetOutput(os.Stderr)
	if err := flags.Parse(normalizeResumeArgs(args)); err != nil {
		return err
	}
	if opts.showVersion {
		fmt.Println("notch", currentBuildInfo().Version)
		return nil
	}
	if opts.mode != "" && opts.mode != "rpc" {
		return fmt.Errorf("unsupported mode %q (available: rpc)", opts.mode)
	}
	rpcMode := opts.rpcMode || opts.mode == "rpc"
	if rpcMode && (opts.printMode || flags.NArg() != 0 || opts.jsonOutput) {
		return errors.New("RPC mode cannot be combined with --print, --json, or prompt arguments")
	}
	if opts.safe && opts.trustWorkspace {
		return errors.New("--safe and --trust-workspace cannot be combined")
	}
	if opts.maxTurns < 0 {
		return errors.New("--max-turns must be non-negative")
	}
	if opts.maxCostUSD < 0 || math.IsNaN(opts.maxCostUSD) || math.IsInf(opts.maxCostUSD, 0) {
		return errors.New("--max-cost-usd must be a finite non-negative number")
	}
	if opts.idleTimeout < 0 {
		return errors.New("--idle-timeout must be non-negative")
	}
	includeUser, includeProject, sourceErr := parseSettingSources(opts.settingSources)
	if sourceErr != nil {
		return sourceErr
	}
	if opts.safe && opts.settingSources != "user,project" {
		return errors.New("--safe and --setting-sources cannot be combined")
	}
	if opts.noTools && (opts.toolAllow != "" || opts.toolExclude != "") {
		return errors.New("--no-tools cannot be combined with --tools or --exclude-tools")
	}
	if opts.continueSession && opts.resumeSpecified {
		return errors.New("--continue and --resume cannot be used together")
	}
	if opts.noSession && (opts.continueSession || opts.resumeSpecified) {
		return errors.New("--no-session cannot be combined with --continue or --resume")
	}
	if flags.NArg() != 0 {
		opts.prompt = strings.Join(flags.Args(), " ")
	}

	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("get working directory: %w", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("get home directory: %w", err)
	}
	workspaceRoot := cwd
	workspaceTrustKey := cwd
	workspaceTrusted := false
	gitBranch := ""
	var cfg config.Config
	switch {
	case opts.init:
		// Initialization must never inspect, prompt for, trust, or load project
		// inputs. cwd is retained only for the project paths printed below.
		cfg, err = config.LoadGlobal(home)
	case opts.safe:
		// Safe mode is also an emergency bypass for malformed or hostile Git
		// metadata, so it must not perform workspace discovery.
		cfg, err = config.LoadWorkspace(home, cwd, false)
	case !includeProject:
		// Explicit user-only/none isolation must not inspect or prompt for project inputs.
		cfg, err = config.LoadWorkspaceSources(home, cwd, includeUser, false)
	default:
		workspaceInfo, resolveErr := workspace.Resolve(cwd)
		if resolveErr != nil {
			return resolveErr
		}
		workspaceRoot = workspaceInfo.Root
		workspaceTrustKey = workspaceInfo.TrustKey
		gitBranch = workspaceInfo.Branch
		workspaceTrusted, err = resolveWorkspaceTrust(home, workspaceRoot, workspaceTrustKey, opts, os.Stdin, os.Stderr, terminalsInteractive(os.Stdin, os.Stdout))
		if err == nil {
			cfg, err = config.LoadWorkspaceSources(home, workspaceRoot, includeUser, workspaceTrusted && includeProject)
		}
	}
	if err != nil {
		return err
	}
	var activeRouting *config.RoutingSnapshot
	if opts.routingSnapshot != "" {
		if opts.profile != "" {
			return errors.New("--routing-snapshot cannot be combined with --profile")
		}
		snapshot, decodeErr := decodeRoutingSnapshot(opts.routingSnapshot)
		if decodeErr != nil {
			return decodeErr
		}
		if applyErr := config.ApplyRoutingSnapshot(&cfg, snapshot); applyErr != nil {
			return fmt.Errorf("apply inherited routing: %w", applyErr)
		}
		activeRouting = &snapshot
	} else if selectedProfile := selectedProfileName(opts.profile); selectedProfile != "" {
		snapshot, profileErr := config.ResolveProfile(&cfg, selectedProfile)
		if profileErr != nil {
			return profileErr
		}
		activeRouting = &snapshot
	}
	if opts.provider != "" {
		changed := normalizeProvider(opts.provider) != normalizeProvider(cfg.Provider)
		if changed {
			cfg.BaseURL = ""
			cfg.CredentialRef = ""
			if opts.modelName == "" {
				cfg.Model = defaultModelFor(opts.provider)
			}
		}
		cfg.Provider = opts.provider
	}
	if opts.modelName != "" {
		cfg.Model = opts.modelName
	}
	if opts.thinking != "" {
		cfg.ThinkingLevel = strings.ToLower(strings.TrimSpace(opts.thinking))
		if !validThinkingLevel(cfg.ThinkingLevel) {
			return fmt.Errorf("invalid thinking level %q (expected off, minimal, low, medium, high, or xhigh)", opts.thinking)
		}
	}
	if activeRouting != nil {
		if err := activeRouting.ValidateProvider(cfg.Provider); err != nil {
			return err
		}
		if strings.TrimSpace(cfg.Model) == "" {
			return fmt.Errorf("profile %q resolved an empty model", activeRouting.Profile)
		}
		activeRouting.Provider = normalizeProvider(cfg.Provider)
		activeRouting.Model = cfg.Model
		activeRouting.ThinkingLevel = cfg.ThinkingLevel
		activeRouting.CredentialRef = cfg.CredentialRef
	}
	cfg.CacheRetention = strings.ToLower(strings.TrimSpace(cfg.CacheRetention))
	if cfg.CacheRetention != "none" && cfg.CacheRetention != "short" && cfg.CacheRetention != "long" {
		return fmt.Errorf("invalid cache_retention %q (expected none, short, or long)", cfg.CacheRetention)
	}
	if opts.showEffectiveSettings {
		return writeEffectiveSettings(os.Stdout, cfg, activeRouting, includeUser, workspaceTrusted && includeProject)
	}
	if opts.init {
		return initialize(home, workspaceRoot, cfg)
	}
	if opts.mcpConfig != "" {
		cfg.MCPConfig = opts.mcpConfig
		cfg.ProjectMCPConfig = ""
	}
	if opts.systemPrompt != "" && opts.systemPromptFile != "" {
		return errors.New("--system-prompt and --system-prompt-file cannot be combined")
	}
	if opts.systemPromptFile != "" {
		data, readErr := os.ReadFile(opts.systemPromptFile)
		if readErr != nil {
			return fmt.Errorf("read system prompt file: %w", readErr)
		}
		cfg.SystemPrompt = string(data)
	} else if opts.systemPrompt != "" {
		cfg.SystemPrompt = opts.systemPrompt
	}
	workspaceInstructions, err := loadWorkspaceInstructions(workspaceRoot, workspaceTrusted, includeProject)
	if err != nil {
		return err
	}
	if opts.noExtensions {
		cfg.ExtensionDirs = nil
	}
	var packageDirs []string
	if !opts.noExtensions && includeUser {
		packageDirs, err = func() ([]string, error) {
			dataRoot, rootErr := config.DataDir(home)
			if rootErr != nil {
				return nil, rootErr
			}
			return extpkg.DiscoveryDirs(dataRoot)
		}()
		if err != nil {
			return fmt.Errorf("load installed extension packages: %w", err)
		}
	}
	cfg.ExtensionDirs = append(cfg.ExtensionDirs, packageDirs...)
	if err := cfg.EnsureGlobalDirs(); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	interactiveTerminal := terminalsInteractive(os.Stdin, os.Stdout)
	type startupNotice struct{ message, level string }
	var startupNotices []startupNotice
	if activeRouting != nil {
		startupNotices = append(startupNotices, startupNotice{"Active profile: " + activeRouting.Profile + " (" + cfg.Provider + "/" + cfg.Model + ")", "info"})
	}
	if interactiveTerminal && !rpcMode && (cfg.AutoUpdate == nil || *cfg.AutoUpdate) {
		dataRoot, rootErr := config.DataDir(home)
		if rootErr != nil {
			startupNotices = append(startupNotices, startupNotice{rootErr.Error(), "warning"})
		} else {
			updateCtx, cancelUpdate := context.WithTimeout(ctx, 30*time.Second)
			result, checked, updateErr := upgrade.Automatic(updateCtx, upgrade.AutomaticOptions{
				Upgrade:   upgrade.Options{CurrentVersion: currentBuildInfo().Version},
				StatePath: filepath.Join(dataRoot, "auto-update.json"),
			})
			cancelUpdate()
			switch {
			case updateErr != nil && !errors.Is(updateErr, context.Canceled):
				startupNotices = append(startupNotices, startupNotice{"Automatic update failed: " + updateErr.Error(), "warning"})
			case checked && result.Updated:
				restarted, restartErr := restartSelf()
				if restartErr != nil {
					startupNotices = append(startupNotices, startupNotice{"Updated Notch, but could not restart automatically: " + restartErr.Error(), "warning"})
				} else if restarted {
					return nil
				}
			}
		}
	}
	terminal := ui.DefaultTerminal(cwd)
	themeCatalog, themeWarnings := tui.LoadThemeCatalog(cfg.ThemeDirs...)
	selectedTheme, selectedThemeName, ok := themeCatalog.Lookup(cfg.Theme)
	if !ok {
		for _, warning := range themeWarnings {
			terminal.Notify(warning.Error(), "warning")
		}
		return fmt.Errorf("unknown theme %q (available: %s)", cfg.Theme, strings.Join(themeCatalog.Names(), ", "))
	}
	cfg.Theme = selectedThemeName
	if opts.resumeSpecified && opts.resumeSession == "" {
		if !interactiveTerminal || rpcMode {
			return errors.New("--resume without a session ID requires an interactive terminal")
		}
		infos, listErr := session.List(cfg.SessionDir)
		if listErr != nil {
			return listErr
		}
		recent := make([]session.Info, 0, 5)
		for _, info := range infos {
			if info.MessageCount > 0 && filepath.Clean(info.Header.CWD) == filepath.Clean(cwd) {
				recent = append(recent, info)
				if len(recent) == 5 {
					break
				}
			}
		}
		if runtime.GOOS == "windows" {
			choices := make([]string, len(recent))
			for i, info := range recent {
				choices[i] = fmt.Sprintf("%s — %s", info.ModifiedAt.Local().Format("Jan 02 15:04"), info.Preview)
			}
			choice, selectErr := terminal.Select(ctx, "Resume session", choices)
			if selectErr != nil {
				return selectErr
			}
			for i, label := range choices {
				if label == choice {
					opts.resumeSession = recent[i].Path
					break
				}
			}
		} else {
			selected, selectErr := tui.SelectRecentSession(ctx, os.Stdin, os.Stdout, recent, selectedTheme)
			if errors.Is(selectErr, context.Canceled) {
				return nil
			}
			if selectErr != nil {
				return selectErr
			}
			opts.resumeSession = selected.Path
		}
	}
	useFullscreen, _ := selectRunMode(opts, interactiveTerminal)
	herdrReporter := herdr.NewFromEnvironment()
	defer herdrReporter.Close()
	sessionDir := cfg.SessionDir
	if opts.noSession {
		sessionDir = ""
	}
	var fullscreen *tui.App
	var rpcServer *notchrpc.Server
	var extensionHost extension.Host = terminal
	if rpcMode {
		rpcServer = notchrpc.New(os.Stdin, os.Stdout, cwd)
		extensionHost = rpcServer
	} else if useFullscreen {
		fullscreen = tui.NewApp(tui.AppConfig{
			CWD: cwd, Provider: normalizeProvider(cfg.Provider), Model: cfg.Model, SessionDir: sessionDir,
			Theme: selectedTheme, ThemeName: cfg.Theme, Themes: themeCatalog, ThinkingLevel: cfg.ThinkingLevel,
			InitialPrompt: opts.prompt, MouseCapture: cfg.MouseCapture,
			GitBranch: gitBranch, Profile: func() string {
				if activeRouting != nil {
					return activeRouting.Profile
				}
				return ""
			}(), Routing: activeRouting, In: os.Stdin, Out: os.Stdout,
		})
		extensionHost = fullscreen
		for _, warning := range themeWarnings {
			fullscreen.Notify(warning.Error(), "warning")
		}
	} else {
		for _, warning := range themeWarnings {
			terminal.Notify(warning.Error(), "warning")
		}
	}
	extensionHost = herdr.WrapHost(extensionHost, herdrReporter)
	for _, notice := range startupNotices {
		extensionHost.Notify(notice.message, notice.level)
	}
	var catalog *resources.Catalog
	if opts.noResources {
		catalog = &resources.Catalog{Skills: map[string]resources.Skill{}, Templates: map[string]resources.Template{}}
	} else {
		catalog, err = resources.LoadBundled(cfg.SkillDiscoveryDirs(), cfg.PromptDiscoveryDirs())
		if err != nil {
			extensionHost.Notify(err.Error(), "warning")
		}
	}
	registry := extension.NewRegistry()
	herdrReporter.Register(registry)
	if !opts.noTools {
		if !opts.noBuiltinTools {
			if err := tools.RegisterBuiltins(registry, cwd); err != nil {
				return err
			}
		}
		if !opts.noExtensions {
			routingValue, allowedProviders, encodeErr := routingChildArgs(activeRouting)
			if encodeErr != nil {
				return encodeErr
			}
			if err := officialext.RegisterWithRoleConfigAndResources(registry, extensionHost, opts.settingSources, cfg.Provider, cfg.Model, routingValue, allowedProviders, cfg, activeRouting, catalog); err != nil {
				return err
			}
		}
	}

	var plugins []*extension.Plugin
	var warnings []error
	if !opts.noExtensions {
		plugins, warnings = extension.DiscoverAndLoad(ctx, cfg.ExtensionDirs, registry, extensionHost)
	}
	defer func() {
		for i := len(plugins) - 1; i >= 0; i-- {
			_ = plugins[i].Close()
		}
	}()
	for _, warning := range warnings {
		extensionHost.Notify(warning.Error(), "warning")
	}

	luaManager := luaext.New(registry, extensionHost)
	if !opts.noExtensions {
		if err := luaManager.LoadDirs(cfg.ExtensionDirs...); err != nil {
			extensionHost.Notify(err.Error(), "warning")
		}
	}
	defer luaManager.Close()

	var mcpRuntime *mcpRuntime
	mcpPolicyReady := false
	var mcpConfigPaths []string
	for _, path := range cfg.MCPConfigPaths() {
		if _, statErr := os.Stat(path); statErr == nil {
			mcpConfigPaths = append(mcpConfigPaths, path)
		}
	}
	if len(mcpConfigPaths) > 0 && !opts.noTools {
		mcpCfg, loadErr := mcp.LoadConfigs(mcpConfigPaths...)
		if loadErr != nil {
			extensionHost.Notify(loadErr.Error(), "warning")
		} else {
			oauthStore := mcpoauth.NewStore(cfg.MCPAuthFile)
			authorizer := &mcpoauth.Authorizer{Store: oauthStore, Client: mcpoauth.NewClient()}
			mcpRuntime = newMCPRuntime(mcpCfg, registry, oauthStore, authorizer, func() {
				if mcpPolicyReady {
					reapplyToolPolicy(registry, opts)
				}
			})
			if fullscreen != nil {
				if err := registry.RegisterCommand(mcpRuntime.command(mcpNoticeWriter{host: extensionHost}, extensionHost.Input)); err != nil {
					return err
				}
			}
			if err = mcpRuntime.Connect(ctx); err != nil {
				extensionHost.Notify(err.Error(), "warning")
				if hint := mcpLoginHint(err, mcpCfg); fullscreen != nil && hint != "" {
					extensionHost.Notify(hint, "notice")
				}
			}
		}
	}
	if mcpRuntime != nil {
		defer mcpRuntime.Close()
	}

	skillToolAvailable := false
	if !opts.noTools {
		if !opts.noBuiltinTools {
			registered, registerErr := catalog.RegisterSkillTool(registry)
			if registerErr != nil {
				return registerErr
			}
			skillToolAvailable = registered
		}
		if _, exists := registry.Tool("skill"); exists {
			skillToolAvailable = true
		}
	}
	if err := applyToolPolicy(registry, opts); err != nil {
		return err
	}
	mcpPolicyReady = true
	if _, active := registry.Tool("skill"); !active {
		skillToolAvailable = false
	}
	terminal.SetRegistry(registry)

	systemPrompt := cfg.SystemPrompt
	if workspaceInstructions != "" {
		systemPrompt += "\n\n" + workspaceInstructions
	}
	if summary := catalog.SystemSummary(skillToolAvailable); summary != "" {
		systemPrompt += "\n\n" + summary
	}
	systemPrompt += "\n\n" + delegationProviderPolicy
	if cfg.ExploreModel != "" {
		systemPrompt += "\n\nThe configured default for explore_codebase is `" + cfg.ExploreModel + "`. Omit model to use it. If it is unavailable, call list_models for its provider and retry once with the closest listed model in the same family and capability tier; never guess an unlisted model ID."
	}
	if opts.delegationInstructionsFile != "" {
		data, readErr := os.ReadFile(opts.delegationInstructionsFile)
		if readErr != nil {
			return fmt.Errorf("read delegation instructions file: %w", readErr)
		}
		if extra := strings.TrimSpace(string(data)); extra != "" {
			systemPrompt += "\n\n" + extra
		}
	}

	modelsRegistry := modelRegistryFor(cfg)
	modelValidated := false
	var store *session.Session
	if !opts.noSession {
		if opts.resumeSpecified {
			var path string
			path, err = session.Resolve(cfg.SessionDir, opts.resumeSession)
			if err == nil {
				store, err = session.Load(path)
			}
		} else if opts.continueSession {
			store, err = session.LatestForCWD(cfg.SessionDir, cwd)
		} else {
			if activeRouting != nil {
				err = validateProfileModelCache(modelsRegistry, cfg)
				modelValidated = err == nil
			}
			if err == nil {
				store, err = session.NewWithRouting(cfg.SessionDir, cwd, cfg.Provider, cfg.Model, activeRouting)
			}
		}
		if err != nil {
			if store != nil {
				_ = store.Close()
			}
			return err
		}
		defer store.Close()
	}
	if activeRouting != nil && !modelValidated {
		if modelErr := validateProfileModelCache(modelsRegistry, cfg); modelErr != nil {
			return modelErr
		}
	}

	credentialStore := credentials.New(cfg.AuthFile)
	baseModelConfig := cfg
	prices := pricingServiceFor(cfg)
	provider, err := makeProvider(ctx, cfg, credentialStore)
	if err != nil {
		return err
	}
	go func() {
		refreshCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = prices.Refresh(refreshCtx, false)
		if lister, ok := provider.(model.ModelLister); ok {
			providerName := normalizeProvider(cfg.Provider)
			_, _ = modelsRegistry.List(refreshCtx, providerName, modelregistry.Scope(providerName, cfg.BaseURL), false, lister.ListModels)
		}
	}()

	// Extensions receive their host before the agent is configured. Publish the
	// initial session before session_start so durable extension state can be
	// restored during that lifecycle hook; /new's factory is added later.
	terminal.SetSession(store)
	if rpcServer != nil {
		rpcServer.SetSession(store)
	}
	if fullscreen != nil {
		fullscreen.SetSessionFactory(store, nil)
		defer fullscreen.CloseSession()
	}
	compactionEnabled := true
	reserveTokens, keepRecentTokens := 16384, 20000
	if cfg.Compaction != nil {
		if cfg.Compaction.Enabled != nil {
			compactionEnabled = *cfg.Compaction.Enabled
		}
		if cfg.Compaction.ReserveTokens > 0 {
			reserveTokens = cfg.Compaction.ReserveTokens
		}
		if cfg.Compaction.KeepRecentTokens > 0 {
			keepRecentTokens = cfg.Compaction.KeepRecentTokens
		}
	}
	if err := validateContextWindowCeiling(cfg.MaxContextWindow, reserveTokens, compactionEnabled); err != nil {
		return err
	}
	contextWindow := cfg.ContextWindow
	if contextWindow <= 0 {
		cachedModels, _ := modelsRegistry.Cached(normalizeProvider(cfg.Provider), modelregistry.Scope(normalizeProvider(cfg.Provider), cfg.BaseURL))
		for _, candidate := range cachedModels {
			if candidate.ID == cfg.Model && candidate.ContextWindow > 0 {
				contextWindow = candidate.ContextWindow
				break
			}
		}
	}
	if contextWindow <= 0 {
		contextWindow = contextWindowFor(cfg.Provider, cfg.Model)
	}
	contextWindow = capContextWindow(contextWindow, cfg.MaxContextWindow)
	var onThinkingChange func(string)
	if herdrReporter != nil {
		onThinkingChange = herdrReporter.SetThinking
	}
	runner, err := agent.New(agent.Config{
		Pricing:  prices,
		Provider: provider, ProviderName: normalizeProvider(cfg.Provider), Registry: registry, Session: store, Model: cfg.Model,
		ExploreModel: cfg.ExploreModel, SystemPrompt: systemPrompt, MaxTokens: cfg.MaxTokens, ThinkingLevel: cfg.ThinkingLevel, CacheRetention: cfg.CacheRetention,
		Compaction: agent.CompactionConfig{Enabled: compactionEnabled, ContextWindow: contextWindow, ReserveTokens: reserveTokens, KeepRecentTokens: keepRecentTokens},
		MaxTurns:   opts.maxTurns, MaxCostUSD: opts.maxCostUSD,
		SessionInfo: benchmarkSessionInfo(cfg, cwd, workspaceRoot, workspaceTrusted && includeProject, registry, catalog),
		IdleTimeout: opts.idleTimeout, OnThinkingChange: onThinkingChange,
	})
	if err != nil {
		return err
	}
	executable, executableErr := os.Executable()
	if executableErr != nil {
		executable = "notch"
	}
	lifecycleEvent := map[string]any{
		"cwd": cwd, "workspace_root": workspaceRoot, "provider": normalizeProvider(cfg.Provider), "model": cfg.Model,
		"explore_model": cfg.ExploreModel, "executable": executable,
		"thinking_level": cfg.ThinkingLevel, "effective_thinking_level": model.EffectiveThinkingLevel(cfg.Provider, cfg.ThinkingLevel), "mode": runMode(rpcMode, useFullscreen, opts),
		"resumed": opts.continueSession || opts.resumeSpecified,
	}
	if activeRouting != nil {
		lifecycleEvent["profile"] = activeRouting.Profile
		lifecycleEvent["routing_hash"] = activeRouting.DefinitionHash
	}
	if store != nil {
		lifecycleEvent["session_id"] = store.Header.ID
		lifecycleEvent["session_file"] = store.Path()
	}
	sessionID, _ := lifecycleEvent["session_id"].(string)
	herdrReporter.Start(herdr.Session{
		ID: sessionID, Provider: normalizeProvider(cfg.Provider), Model: cfg.Model,
		Thinking: cfg.ThinkingLevel, Mode: runMode(rpcMode, useFullscreen, opts),
	})
	shutdownLifecycle, err := beginSessionLifecycle(ctx, registry, lifecycleEvent)
	if err != nil {
		return err
	}
	defer func() {
		reason := "exit"
		if ctx.Err() != nil {
			reason = "canceled"
		}
		if shutdownErr := shutdownLifecycle(reason); shutdownErr != nil {
			terminal.Notify(shutdownErr.Error(), "warning")
		}
	}()
	if rpcServer != nil {
		sessionFile, sessionID := "", ""
		if store != nil {
			sessionFile, sessionID = store.Path(), store.Header.ID
		}
		rpcServer.Configure(runner, registry, catalog, notchrpc.StateConfig{
			Provider: normalizeProvider(cfg.Provider), Profile: func() string {
				if activeRouting != nil {
					return activeRouting.Profile
				}
				return ""
			}(), Model: cfg.Model, API: rpcAPIForProvider(cfg.Provider), BaseURL: cfg.BaseURL,
			ContextWindow: contextWindow, MaxTokens: cfg.MaxTokens, SessionFile: sessionFile, SessionID: sessionID,
			AutoCompactionEnabled: compactionEnabled,
		})
		return rpcServer.Run(ctx)
	}
	if fullscreen != nil {
		fullscreen.SetModelManager(
			func(listCtx context.Context, providerName string, force bool) ([]modelregistry.Entry, error) {
				if activeRouting != nil {
					if policyErr := activeRouting.ValidateProvider(providerName); policyErr != nil {
						return nil, policyErr
					}
				}
				priceErr := prices.Refresh(listCtx, force)
				entries, modelErr := discoverModels(listCtx, modelsRegistry, baseModelConfig, credentialStore, providerName, force)
				return entries, errors.Join(priceErr, modelErr)
			},
			func(switchCtx context.Context, providerName, modelName string, discoveredWindow int) (int, error) {
				if activeRouting != nil {
					if policyErr := activeRouting.ValidateProvider(providerName); policyErr != nil {
						return 0, policyErr
					}
				}
				candidate := configForProvider(baseModelConfig, providerName)
				candidate.Model = modelName
				nextProvider, makeErr := makeProvider(switchCtx, candidate, credentialStore)
				if makeErr != nil {
					return 0, makeErr
				}
				window := discoveredWindow
				if baseModelConfig.ContextWindow > 0 {
					window = baseModelConfig.ContextWindow
				}
				if window <= 0 {
					window = contextWindowFor(providerName, modelName)
				}
				window = capContextWindow(window, baseModelConfig.MaxContextWindow)
				if switchErr := runner.QueueProviderSwitch(normalizeProvider(providerName), nextProvider, modelName, window); switchErr != nil {
					return 0, switchErr
				}
				cfg.Provider, cfg.Model, cfg.CredentialRef = normalizeProvider(providerName), modelName, candidate.CredentialRef
				if activeRouting != nil {
					activeRouting.Provider, activeRouting.Model, activeRouting.CredentialRef = cfg.Provider, cfg.Model, cfg.CredentialRef
				}
				herdrReporter.SetModel(cfg.Provider, cfg.Model)
				return window, nil
			},
		)
		var sessionFactory func() (*session.Session, error)
		if !opts.noSession {
			sessionFactory = func() (*session.Session, error) {
				return session.NewWithRouting(cfg.SessionDir, cwd, cfg.Provider, cfg.Model, activeRouting)
			}
		}
		fullscreen.SetSessionFactory(store, sessionFactory)
		fullscreen.Configure(runner, registry, catalog)
		if err := fullscreen.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		return nil
	}

	emit := terminal.Render
	if opts.jsonOutput {
		encoder := json.NewEncoder(os.Stdout)
		emit = func(event agent.Event) { _ = encoder.Encode(event) }
	}
	if opts.printMode && opts.prompt == "" {
		data, readErr := io.ReadAll(os.Stdin)
		if readErr != nil {
			return fmt.Errorf("read prompt from stdin: %w", readErr)
		}
		opts.prompt = strings.TrimSpace(string(data))
		if opts.prompt == "" {
			return nil
		}
	}
	if opts.prompt != "" {
		prompt, expandErr := catalog.ExpandInput(opts.prompt)
		if expandErr != nil && strings.HasPrefix(strings.TrimSpace(opts.prompt), "/") {
			return expandErr
		}
		if expandErr != nil {
			prompt = opts.prompt
		}
		if err := runner.Prompt(ctx, prompt, emit); err != nil {
			return err
		}
		if !opts.jsonOutput {
			fmt.Println()
		}
		return nil
	}

	if !opts.jsonOutput {
		profileLabel := ""
		if activeRouting != nil {
			profileLabel = " · profile " + activeRouting.Profile
		}
		fmt.Fprintf(os.Stderr, "Notch %s · %s/%s%s · %d tools\n", currentBuildInfo().Version, cfg.Provider, cfg.Model, profileLabel, len(registry.Tools()))
		if store != nil {
			fmt.Fprintf(os.Stderr, "session: %s\n", store.Path())
		}
	}
	for {
		input, readErr := terminal.ReadPrompt("notch> ")
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
		if input == "" {
			continue
		}
		if handled, exit, commandErr := handleCommand(ctx, input, registry, catalog, terminal, runner); handled {
			if commandErr != nil {
				terminal.Notify(commandErr.Error(), "error")
			}
			if exit {
				return nil
			}
			continue
		}
		expanded, expandErr := catalog.ExpandInput(input)
		if expandErr != nil && strings.HasPrefix(input, "/") {
			terminal.Notify(expandErr.Error(), "error")
			continue
		}
		if expandErr != nil {
			expanded = input
		}
		if err := runner.Prompt(ctx, expanded, emit); err != nil {
			if errors.Is(err, context.Canceled) {
				return nil
			}
			terminal.Notify(err.Error(), "error")
		}
		if !opts.jsonOutput {
			fmt.Println()
		}
	}
}

func parseSettingSources(value string) (bool, bool, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" || value == "none" {
		return false, false, nil
	}
	var user, project bool
	for _, source := range strings.Split(value, ",") {
		switch strings.TrimSpace(source) {
		case "user":
			user = true
		case "project":
			project = true
		default:
			return false, false, fmt.Errorf("invalid --setting-sources %q (expected user, project, user,project, or none)", value)
		}
	}
	return user, project, nil
}

func loadWorkspaceInstructions(root string, trusted, includeProject bool) (string, error) {
	if !trusted || !includeProject {
		return "", nil
	}
	return workspace.Instructions(root)
}

func benchmarkSessionInfo(cfg config.Config, cwd, workspaceRoot string, trusted bool, registry *extension.Registry, catalog *resources.Catalog) agent.SessionInfo {
	tools := make([]string, 0, len(registry.Tools()))
	for _, tool := range registry.Tools() {
		tools = append(tools, tool.Definition.Name)
	}
	skills := make([]string, 0, len(catalog.Skills))
	for name := range catalog.Skills {
		skills = append(skills, name)
	}
	sort.Strings(skills)
	files := make([]string, 0, 2)
	if trusted {
		for _, name := range []string{"AGENTS.md", "AGENTS.local.md"} {
			path := filepath.Join(workspaceRoot, name)
			if data, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(data)) != "" {
				files = append(files, path)
			}
		}
	}
	return agent.SessionInfo{NotchVersion: currentBuildInfo().Version, Provider: normalizeProvider(cfg.Provider), Model: cfg.Model,
		ThinkingLevel: cfg.ThinkingLevel, EffectiveThinkingLevel: model.EffectiveThinkingLevel(cfg.Provider, cfg.ThinkingLevel), Tools: tools, CWD: cwd, WorkspaceTrusted: trusted,
		InstructionFiles: files, Skills: skills}
}

const sessionLifecycleTimeout = 10 * time.Second

func beginSessionLifecycle(parent context.Context, registry *extension.Registry, fields map[string]any) (func(string) error, error) {
	startCtx, cancelStart := context.WithTimeout(parent, sessionLifecycleTimeout)
	_, err := registry.RunHooks(startCtx, "session_start", cloneEvent(fields))
	cancelStart()
	if err != nil {
		return nil, err
	}
	return func(reason string) error {
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), sessionLifecycleTimeout)
		defer cancelShutdown()
		event := cloneEvent(fields)
		event["reason"] = reason
		_, shutdownErr := registry.RunHooksBestEffort(shutdownCtx, "session_shutdown", event)
		return shutdownErr
	}, nil
}

func cloneEvent(event map[string]any) map[string]any {
	cloned := make(map[string]any, len(event))
	for key, value := range event {
		cloned[key] = value
	}
	return cloned
}

func runMode(rpcMode, fullscreen bool, opts options) string {
	switch {
	case rpcMode:
		return "rpc"
	case fullscreen:
		return "tui"
	case opts.jsonOutput:
		return "json"
	case opts.printMode:
		return "print"
	default:
		return "line"
	}
}

func pricingServiceFor(cfg config.Config) *pricing.Service {
	disabled := cfg.DisablePricingRefresh != nil && *cfg.DisablePricingRefresh
	return pricing.NewService(filepath.Join(filepath.Dir(cfg.ModelCache), "pricing.json"), time.Duration(cfg.ModelRefreshHours)*time.Hour, disabled)
}

func modelRegistryFor(cfg config.Config) *modelregistry.Registry {
	ttl := time.Duration(cfg.ModelRefreshHours) * time.Hour
	return modelregistry.New(cfg.ModelCache, ttl)
}

func configForProvider(base config.Config, providerName string) config.Config {
	providerName = normalizeProvider(providerName)
	candidate := base
	if providerName != normalizeProvider(base.Provider) {
		candidate.BaseURL = ""
		candidate.CredentialRef = ""
	}
	candidate.Provider = providerName
	candidate.Model = defaultModelFor(providerName)
	return candidate
}

func discoverModels(ctx context.Context, registry *modelregistry.Registry, base config.Config, store *credentials.Store, providerName string, force bool) ([]modelregistry.Entry, error) {
	candidate := configForProvider(base, providerName)
	var instance model.Provider
	var providerErr error
	if candidate.Provider == "opencode-go" {
		instance = openrouter.NewOpenCodeGo(openrouter.OpenCodeGoConfig{BaseURL: candidate.BaseURL, UserAgent: "notch/" + version})
	} else {
		instance, providerErr = makeProvider(ctx, candidate, store)
	}
	if providerErr != nil && normalizeProvider(providerName) == "openrouter" {
		// OpenRouter's model catalog is public even when generation credentials
		// have not been configured yet.
		instance, providerErr = openrouter.New(openrouter.Config{BaseURL: candidate.BaseURL, AppName: "Notch"}), nil
	}
	var fetch modelregistry.Fetcher
	if providerErr == nil {
		if lister, ok := instance.(model.ModelLister); ok {
			fetch = lister.ListModels
		} else {
			providerErr = errors.New("provider does not support model listing")
		}
	}
	models, registryErr := registry.List(ctx, normalizeProvider(providerName), modelregistry.Scope(normalizeProvider(providerName), candidate.BaseURL), force, fetch)
	return models, errors.Join(providerErr, registryErr)
}

type buildInfo struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildDate string `json:"build_date"`
	GoVersion string `json:"go_version"`
	Platform  string `json:"platform"`
}

func currentBuildInfo() buildInfo {
	result := buildInfo{
		Version: version, Commit: commit, BuildDate: buildDate,
		GoVersion: runtime.Version(), Platform: runtime.GOOS + "/" + runtime.GOARCH,
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if (result.Version == "" || result.Version == "dev") && info.Main.Version != "" && info.Main.Version != "(devel)" {
			result.Version = info.Main.Version
		}
		modified, usedVCSCommit := false, false
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				if result.Commit == "" || result.Commit == "unknown" {
					result.Commit, usedVCSCommit = setting.Value, true
				}
			case "vcs.time":
				if result.BuildDate == "" || result.BuildDate == "unknown" {
					result.BuildDate = setting.Value
				}
			case "vcs.modified":
				modified = setting.Value == "true"
			}
		}
		if modified && usedVCSCommit && result.Commit != "" && result.Commit != "unknown" && !strings.HasSuffix(result.Commit, "-dirty") {
			result.Commit += "-dirty"
		}
	}
	if result.Version == "" {
		result.Version = "dev"
	}
	if result.Commit == "" {
		result.Commit = "unknown"
	}
	if result.BuildDate == "" {
		result.BuildDate = "unknown"
	}
	return result
}

func runVersion(args []string) error {
	flags := flag.NewFlagSet("notch version", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	jsonOutput := flags.Bool("json", false, "emit version details as JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: notch version [--json]")
	}
	info := currentBuildInfo()
	if *jsonOutput {
		return json.NewEncoder(os.Stdout).Encode(info)
	}
	fmt.Printf("notch %s\ncommit: %s\nbuilt: %s\ngo: %s\nplatform: %s\n", info.Version, info.Commit, info.BuildDate, info.GoVersion, info.Platform)
	return nil
}

func runUpgrade(args []string) error {
	flags := flag.NewFlagSet("notch upgrade", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	checkOnly := flags.Bool("check", false, "check for an update without installing it")
	force := flags.Bool("force", false, "reinstall or allow an explicit downgrade")
	target := flags.String("version", "", "install a specific release version")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: notch upgrade [--check] [--force] [--version VERSION]")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	info := currentBuildInfo()
	result, err := upgrade.Run(ctx, upgrade.Options{
		CurrentVersion: info.Version, TargetVersion: *target,
		CheckOnly: *checkOnly, Force: *force,
	})
	if err != nil {
		return err
	}
	if result.Updated {
		fmt.Printf("Upgraded notch from %s to %s.\n", result.CurrentVersion, result.TargetVersion)
	} else if result.Available {
		fmt.Printf("Update available: %s -> %s\n", result.CurrentVersion, result.TargetVersion)
	} else {
		fmt.Printf("notch %s is up to date.\n", result.CurrentVersion)
	}
	return nil
}

func terminalsInteractive(in, out *os.File) bool {
	return term.IsTerminal(int(in.Fd())) && term.IsTerminal(int(out.Fd()))
}

func resolveWorkspaceTrust(home, root, trustKey string, opts options, in io.Reader, diagnostic io.Writer, interactive bool) (bool, error) {
	if opts.safe {
		return false, nil
	}
	dataRoot, err := config.DataDir(home)
	if err != nil {
		return false, err
	}
	store := workspace.NewStore(dataRoot)
	if opts.trustWorkspace {
		if err := store.TrustRoot(trustKey); err != nil {
			return false, err
		}
		return true, nil
	}
	hasInputs, err := workspace.HasProjectInputs(root)
	if err != nil {
		return false, err
	}
	if !hasInputs {
		return false, nil
	}
	trusted, err := store.IsTrustedWorkspace(root, trustKey)
	if err != nil {
		// --safe must remain usable as an emergency bypass, but an unreadable or
		// insecure trust database must never silently downgrade a normal run.
		return false, err
	}
	if trusted {
		return true, nil
	}
	if !interactive {
		return false, nil
	}
	fmt.Fprintf(diagnostic, "Trust workspace %s and load its project config, resources, extensions, and AGENTS instructions? [y/N] ", root)
	reader := bufio.NewReader(in)
	answer, readErr := reader.ReadString('\n')
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return false, fmt.Errorf("read workspace trust response: %w", readErr)
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		if err := store.TrustRoot(trustKey); err != nil {
			return false, err
		}
		return true, nil
	default:
		return false, nil
	}
}

func runListModels(args []string) error {
	flags := flag.NewFlagSet("notch models", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	force := flags.Bool("refresh", false, "refresh model and pricing caches")
	jsonOutput := flags.Bool("json", false, "emit a stable JSON model catalog")
	all := flags.Bool("all", false, "list models from every supported provider")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 1 || (*all && flags.NArg() != 0) {
		return errors.New("usage: notch models [--refresh] [--json] [--all | provider]")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	cfg, err := config.LoadGlobal(home)
	if err != nil {
		return err
	}
	providers := []string{cfg.Provider}
	if flags.NArg() == 1 {
		providers[0] = flags.Arg(0)
	} else if *all {
		providers = modelregistry.Providers()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	registry := modelRegistryFor(cfg)
	if priceErr := pricingServiceFor(cfg).Refresh(ctx, *force); priceErr != nil {
		fmt.Fprintln(os.Stderr, "notch:", priceErr, "(using cached or bundled prices)")
	}
	store := credentials.New(cfg.AuthFile)
	var models []modelregistry.Entry
	var listErrors []error
	for _, providerName := range providers {
		entries, listErr := discoverModels(ctx, registry, cfg, store, providerName, *force)
		models = append(models, entries...)
		if listErr != nil {
			listErrors = append(listErrors, fmt.Errorf("%s: %w", normalizeProvider(providerName), listErr))
			if len(entries) != 0 {
				fmt.Fprintln(os.Stderr, "notch: model registry:", listErr, "(showing fallback data)")
			}
		}
	}
	if len(models) == 0 {
		if err := errors.Join(listErrors...); err != nil {
			return err
		}
		return errors.New("no models found")
	}
	return writeModelList(os.Stdout, models, *jsonOutput)
}

func writeModelList(w io.Writer, models []modelregistry.Entry, jsonOutput bool) error {
	if jsonOutput {
		return json.NewEncoder(w).Encode(struct {
			Version int                   `json:"version"`
			Models  []modelregistry.Entry `json:"models"`
		}{Version: 1, Models: models})
	}
	for _, entry := range models {
		contextText := "-"
		if entry.ContextWindow > 0 {
			contextText = fmt.Sprintf("%d", entry.ContextWindow)
		}
		reasoning := ""
		if entry.Reasoning {
			reasoning = "reasoning"
		}
		if _, err := fmt.Fprintf(w, "%-16s %-42s %-10s %-10s %s\n", entry.Provider, entry.ID, contextText, reasoning, entry.Name); err != nil {
			return err
		}
	}
	return nil
}

func makeProvider(ctx context.Context, cfg config.Config, store *credentials.Store) (model.Provider, error) {
	provider := normalizeProvider(cfg.Provider)
	credentialKey := provider
	if strings.TrimSpace(cfg.CredentialRef) != "" {
		credentialKey = strings.TrimSpace(cfg.CredentialRef)
	}
	switch provider {
	case "anthropic":
		if key := os.Getenv("ANTHROPIC_API_KEY"); key != "" && cfg.CredentialRef == "" {
			return anthropic.New(anthropic.Config{APIKey: key, BaseURL: cfg.BaseURL}), nil
		}
		if cfg.CredentialRef != "" {
			credential, err := resolveCredential(ctx, store, provider, credentialKey)
			if err != nil {
				return nil, err
			}
			return anthropic.New(anthropic.Config{APIKey: credential.Access, BaseURL: cfg.BaseURL}), nil
		}
		return nil, errors.New("ANTHROPIC_API_KEY is not set")
	case "claude-agent":
		return claudeagent.New(claudeagent.Config{BaseURL: cfg.BaseURL}), nil
	case "anthropic-claude-code":
		if token := os.Getenv("ANTHROPIC_OAUTH_TOKEN"); token != "" && cfg.CredentialRef == "" {
			return anthropic.New(anthropic.Config{OAuthToken: token, OAuthMode: true, BaseURL: cfg.BaseURL}), nil
		}
		authorizer := newAuthorizer(store, provider, credentialKey)
		if _, err := authorizer.Credential(ctx); err != nil {
			return nil, err
		}
		return anthropic.New(anthropic.Config{Authorize: authorizer.Token, OAuthMode: true, BaseURL: cfg.BaseURL}), nil
	case "openai-codex":
		authorizer := newAuthorizer(store, provider, credentialKey)
		credential, err := authorizer.Credential(ctx)
		if err != nil {
			return nil, err
		}
		return codex.New(codex.Config{Authorize: authorizer.Token, AccountID: credential.AccountID, BaseURL: cfg.BaseURL}), nil
	case "opencode-go":
		key := strings.TrimSpace(os.Getenv("OPENCODE_API_KEY"))
		if cfg.CredentialRef != "" {
			credential, err := resolveCredential(ctx, store, provider, credentialKey)
			if err != nil {
				return nil, err
			}
			key = strings.TrimSpace(credential.Access)
		}
		if key == "" {
			return nil, errors.New("opencode-go: set OPENCODE_API_KEY to an OpenCode Console API key for your Go subscription")
		}
		return openrouter.NewOpenCodeGo(openrouter.OpenCodeGoConfig{APIKey: key, BaseURL: cfg.BaseURL, UserAgent: "notch/" + version}), nil
	case "openrouter":
		key := os.Getenv("OPENROUTER_API_KEY")
		if cfg.CredentialRef != "" {
			credential, err := resolveCredential(ctx, store, provider, credentialKey)
			if err != nil {
				return nil, err
			}
			key = credential.Access
		} else if key == "" {
			credential, err := resolveCredential(ctx, store, provider, credentialKey)
			if err != nil {
				return nil, err
			}
			key = credential.Access
		}
		return openrouter.New(openrouter.Config{APIKey: key, BaseURL: cfg.BaseURL, AppName: "Notch"}), nil
	case "openai":
		key := os.Getenv("OPENAI_API_KEY")
		if cfg.CredentialRef != "" {
			credential, err := resolveCredential(ctx, store, provider, credentialKey)
			if err != nil {
				return nil, err
			}
			key = credential.Access
		}
		if key == "" && cfg.BaseURL == "" {
			return nil, errors.New("OPENAI_API_KEY is not set")
		}
		return openai.New(openai.Config{APIKey: key, BaseURL: cfg.BaseURL}), nil
	default:
		return nil, fmt.Errorf("unsupported provider %q (use openai-codex, claude-agent, anthropic-claude-code, opencode-go, openrouter, anthropic, or openai)", cfg.Provider)
	}
}

func reapplyToolPolicy(registry *extension.Registry, opts options) {
	if opts.noTools {
		registry.RestrictTools(nil)
		return
	}
	if opts.toolAllow != "" {
		allowed, err := parseToolNames(opts.toolAllow)
		if err == nil {
			registry.RestrictTools(allowed)
		}
	}
	if opts.toolExclude != "" {
		excluded, err := parseToolNames(opts.toolExclude)
		if err == nil {
			registry.RemoveTools(excluded)
		}
	}
}

func applyToolPolicy(registry *extension.Registry, opts options) error {
	if opts.noTools {
		registry.RestrictTools(nil)
		return nil
	}
	if opts.toolAllow != "" {
		allowed, err := parseToolNames(opts.toolAllow)
		if err != nil {
			return fmt.Errorf("--tools: %w", err)
		}
		if missing := registry.RestrictTools(allowed); len(missing) != 0 {
			return fmt.Errorf("--tools references unavailable tools: %s", strings.Join(missing, ", "))
		}
	}
	if opts.toolExclude != "" {
		excluded, err := parseToolNames(opts.toolExclude)
		if err != nil {
			return fmt.Errorf("--exclude-tools: %w", err)
		}
		if missing := registry.RemoveTools(excluded); len(missing) != 0 {
			return fmt.Errorf("--exclude-tools references unavailable tools: %s", strings.Join(missing, ", "))
		}
	}
	return nil
}

func parseToolNames(value string) ([]string, error) {
	parts := strings.Split(value, ",")
	names := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, part := range parts {
		name := strings.TrimSpace(part)
		if name == "" {
			return nil, errors.New("tool names cannot be empty")
		}
		if !seen[name] {
			seen[name], names = true, append(names, name)
		}
	}
	sort.Strings(names)
	return names, nil
}

func rpcAPIForProvider(provider string) string {
	switch normalizeProvider(provider) {
	case "anthropic", "anthropic-claude-code", "claude-agent":
		return "anthropic-messages"
	case "openrouter", "opencode-go":
		return "openai-completions"
	case "openai-codex":
		return "openai-codex-responses"
	default:
		return "openai-responses"
	}
}

func validThinkingLevel(level string) bool {
	switch level {
	case "off", "minimal", "low", "medium", "high", "xhigh":
		return true
	default:
		return false
	}
}

func validateContextWindowCeiling(ceiling, reserve int, compactionEnabled bool) error {
	if compactionEnabled && ceiling > 0 && ceiling <= reserve {
		return fmt.Errorf("max_context_window (%d) must be greater than compaction.reserveTokens (%d)", ceiling, reserve)
	}
	return nil
}

func capContextWindow(window, ceiling int) int {
	if ceiling > 0 && window > ceiling {
		return ceiling
	}
	return window
}

func normalizeProvider(provider string) string {
	switch strings.ToLower(provider) {
	case "codex", "chatgpt":
		return "openai-codex"
	case "claude":
		return "claude-agent"
	default:
		return strings.ToLower(provider)
	}
}

func defaultModelFor(provider string) string {
	switch normalizeProvider(provider) {
	case "openai-codex":
		return "gpt-5.6-terra"
	case "opencode-go":
		return config.OpenCodeGoDefaultModel
	case "openrouter":
		return "anthropic/claude-sonnet-4.5"
	case "claude-agent":
		return "sonnet"
	case "anthropic", "anthropic-claude-code":
		return "claude-sonnet-4-5"
	default:
		return "gpt-5"
	}
}

func contextWindowFor(provider, modelName string) int {
	provider, modelName = normalizeProvider(provider), strings.ToLower(modelName)
	switch provider {
	case "openai-codex":
		return 272000
	case "claude-agent":
		return 200000
	case "anthropic", "anthropic-claude-code":
		if strings.Contains(modelName, "claude-") {
			return 1000000
		}
		return 200000
	case "openrouter":
		return 128000
	default:
		return 128000
	}
}

// newAuthorizer returns the OAuth token source for provider. The authorizer
// re-reads and refreshes the stored credential for the life of the process, so
// a session outliving its access token recovers without a restart.
func newAuthorizer(store *credentials.Store, provider, storeKey string) *providerauth.Authorizer {
	legacyProvider := ""
	if provider == credentials.AnthropicClaudeCodeProvider && storeKey == provider {
		legacyProvider = credentials.LegacyAnthropicProvider
	}
	return providerauth.NewWithKey(store, storeKey, provider, legacyProvider, oauth.Refresh)
}

func resolveCredential(ctx context.Context, store *credentials.Store, provider, storeKey string) (credentials.Credential, error) {
	return newAuthorizer(store, provider, storeKey).Credential(ctx)
}

func runAuth(args []string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	// Authentication never reads project configuration, even for a workspace
	// that has previously been trusted.
	cfg, err := config.LoadGlobal(home)
	if err != nil {
		return err
	}
	store := credentials.New(cfg.AuthFile)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch args[0] {
	case "login":
		if len(args) != 2 {
			return errors.New("usage: notch login <openai-codex|anthropic-claude-code|openrouter>")
		}
		provider := normalizeProvider(args[1])
		credential, err := oauth.Login(ctx, provider, os.Stderr)
		if err != nil {
			return err
		}
		if err := store.Put(provider, credential); err != nil {
			return err
		}
		fmt.Printf("logged in to %s; credentials saved to %s\n", provider, store.Path())
		return nil
	case "logout":
		if len(args) != 2 {
			return errors.New("usage: notch logout <provider>")
		}
		provider := normalizeProvider(args[1])
		if err := store.Delete(provider); err != nil {
			return err
		}
		if provider == credentials.AnthropicClaudeCodeProvider {
			// Remove the retained legacy credential too, otherwise the next use
			// would migrate it back and effectively undo logout.
			if err := store.Delete(credentials.LegacyAnthropicProvider); err != nil {
				return err
			}
		}
		fmt.Println("removed", provider, "credential")
		return nil
	case "auth":
		if len(args) < 2 {
			return errors.New("usage: notch auth <status|import-pi>")
		}
		switch args[1] {
		case "import-pi":
			path := filepath.Join(home, ".pi", "agent", "auth.json")
			if len(args) > 2 {
				path = args[2]
			}
			if err := store.ImportPi(path); err != nil {
				return err
			}
			fmt.Printf("imported Pi credentials into %s\n", store.Path())
			return nil
		case "status":
			for _, provider := range []string{"openai-codex", "anthropic-claude-code", "openrouter"} {
				credential, ok, getErr := store.Get(provider)
				if provider == credentials.AnthropicClaudeCodeProvider {
					credential, ok, getErr = store.GetWithLegacyFallback(provider, credentials.LegacyAnthropicProvider)
				}
				if getErr != nil {
					return getErr
				}
				status := "not logged in"
				if ok && credential.Access != "" {
					status = "stored"
					if credential.Expires > 0 {
						status += ", expires " + time.UnixMilli(credential.Expires).Format(time.RFC3339)
					}
				}
				fmt.Printf("%s: %s\n", provider, status)
			}
			return nil
		default:
			return fmt.Errorf("unknown auth command %q", args[1])
		}
	}
	return fmt.Errorf("unknown auth command %q", args[0])
}

func handleCommand(ctx context.Context, input string, registry *extension.Registry, catalog *resources.Catalog, terminal *ui.Terminal, runner *agent.Agent) (handled, exit bool, err error) {
	name, args, _ := strings.Cut(strings.TrimPrefix(input, "/"), " ")
	switch name {
	case "exit", "quit":
		return true, true, nil
	case "help":
		fmt.Fprintln(os.Stderr, "/help  /tools  /skills  /new  /compact  /thinking  /exit")
		for _, command := range registry.Commands() {
			fmt.Fprintf(os.Stderr, "/%s — %s\n", command.Name, command.Description)
		}
		return true, false, nil
	case "tools":
		for _, tool := range registry.Tools() {
			fmt.Fprintf(os.Stderr, "%s\t%s\n", tool.Definition.Name, tool.Source)
		}
		return true, false, nil
	case "new":
		_, resetErr := runner.ResetConversation(nil)
		if resetErr == nil {
			fmt.Fprintln(os.Stderr, "new conversation")
		}
		return true, false, resetErr
	case "compact":
		compactErr := runner.Compact(ctx, strings.TrimSpace(args), false, terminal.Render)
		if compactErr == nil {
			fmt.Fprintln(os.Stderr, "context compacted")
		}
		if errors.Is(compactErr, agent.ErrNothingToCompact) {
			fmt.Fprintln(os.Stderr, "nothing to compact")
			compactErr = nil
		}
		return true, false, compactErr
	case "thinking":
		level := strings.TrimSpace(args)
		if level == "" {
			configured, effective := runner.ThinkingLevels()
			fmt.Fprintln(os.Stderr, model.ThinkingLevelLabel(effective, configured))
			return true, false, nil
		}
		thinkingErr := runner.SetThinkingLevel(level)
		if thinkingErr == nil {
			configured, effective := runner.ThinkingLevels()
			fmt.Fprintln(os.Stderr, "thinking level:", model.ThinkingLevelLabel(effective, configured))
		}
		return true, false, thinkingErr
	case "skills":
		names := make([]string, 0, len(catalog.Skills))
		for n := range catalog.Skills {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			fmt.Fprintf(os.Stderr, "/skill:%s\t%s\n", n, catalog.Skills[n].Description)
		}
		return true, false, nil
	}
	if command, ok := registry.Command(name); ok {
		result, commandErr := command.Execute(ctx, strings.TrimSpace(args))
		if result != "" {
			fmt.Fprintln(os.Stderr, result)
		}
		return true, false, commandErr
	}
	return false, false, nil
}

func initialize(home, cwd string, cfg config.Config) error {
	if err := cfg.EnsureDirs(); err != nil {
		return err
	}
	root, err := config.ConfigDir(home)
	if err != nil {
		return err
	}
	path := filepath.Join(root, "config.json")
	if _, err := os.Stat(path); err == nil {
		fmt.Println(path, "already exists")
		return nil
	}
	data, _ := json.MarshalIndent(map[string]any{
		"provider": cfg.Provider, "model": cfg.Model, "explore_model": cfg.ExploreModel, "max_tokens": cfg.MaxTokens,
		"theme": cfg.Theme, "thinking_level": cfg.ThinkingLevel, "auto_update": cfg.AutoUpdate, "compaction": cfg.Compaction,
	}, "", "  ")
	data = append(data, '\n')
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	fmt.Println("created", path)
	fmt.Println("project extensions:", filepath.Join(cwd, ".notch", "extensions"))
	fmt.Println("project themes:", filepath.Join(cwd, ".notch", "themes"))
	return nil
}

func routingChildArgs(snapshot *config.RoutingSnapshot) (string, []string, error) {
	if snapshot == nil {
		return "", nil, nil
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return "", nil, fmt.Errorf("encode routing snapshot: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(data), append([]string(nil), snapshot.AllowedProviders...), nil
}

func decodeRoutingSnapshot(value string) (config.RoutingSnapshot, error) {
	data, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil {
		return config.RoutingSnapshot{}, fmt.Errorf("decode --routing-snapshot: %w", err)
	}
	var snapshot config.RoutingSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return config.RoutingSnapshot{}, fmt.Errorf("parse --routing-snapshot: %w", err)
	}
	return snapshot, nil
}

func writeEffectiveSettings(w io.Writer, cfg config.Config, routing *config.RoutingSnapshot, user, project bool) error {
	profile := ""
	allowed := []string(nil)
	credentialRef := ""
	definitionHash := ""
	if routing != nil {
		profile, allowed, credentialRef, definitionHash = routing.Profile, routing.AllowedProviders, routing.CredentialRef, routing.DefinitionHash
	}
	out := struct {
		Version                int      `json:"version"`
		Profile                string   `json:"profile,omitempty"`
		Provider               string   `json:"provider"`
		Model                  string   `json:"model"`
		ThinkingLevel          string   `json:"thinking_level"`
		EffectiveThinkingLevel string   `json:"effective_thinking_level"`
		ExploreModel           string   `json:"explore_model,omitempty"`
		AllowedProviders       []string `json:"allowed_providers,omitempty"`
		CredentialRef          string   `json:"credential_ref,omitempty"`
		DefinitionHash         string   `json:"definition_hash,omitempty"`
		UserConfig             bool     `json:"user_config"`
		TrustedProjectConfig   bool     `json:"trusted_project_config"`
	}{1, profile, normalizeProvider(cfg.Provider), cfg.Model, cfg.ThinkingLevel, model.EffectiveThinkingLevel(cfg.Provider, cfg.ThinkingLevel), cfg.ExploreModel, allowed, credentialRef, definitionHash, user, project}
	return json.NewEncoder(w).Encode(out)
}

func validateProfileModelCache(registry *modelregistry.Registry, cfg config.Config) error {
	if registry == nil || strings.TrimSpace(cfg.Model) == "" {
		return nil
	}
	provider := normalizeProvider(cfg.Provider)
	entries, err := registry.Cached(provider, modelregistry.Scope(provider, cfg.BaseURL))
	if err != nil || len(entries) == 0 {
		return nil
	}
	for _, entry := range entries {
		if entry.ID == cfg.Model {
			return nil
		}
	}
	return fmt.Errorf("unknown model %q for provider %q in the local model registry; run 'notch models --refresh %s' and choose an available ID", cfg.Model, provider, provider)
}

func selectedProfileName(cliValue string) string {
	if value := strings.TrimSpace(cliValue); value != "" {
		return value
	}
	return strings.TrimSpace(os.Getenv("NOTCH_PROFILE"))
}
