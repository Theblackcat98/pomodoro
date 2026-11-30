package views

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	clog "charm.land/log/v2"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/progress"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/stopwatch"
	"charm.land/bubbles/v2/table"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"github.com/Theblackcat98/pomodoro/src/components"
	"github.com/Theblackcat98/pomodoro/src/models"
	"github.com/Theblackcat98/pomodoro/src/services"
	"github.com/Theblackcat98/pomodoro/src/utils"
)

// Tab identifies a main view.
type Tab int

const (
	TabTimer Tab = iota
	TabTasks
	TabStats
	TabSettings
	TabHelp
	TabStopwatch
)

// tabCount must match the Tab constants above.
const tabCount = 6

var tabNames = []string{"Timer", "Tasks", "Stats", "Settings", "Help", "Stopwatch"}

// addField identifies the focused field in the new-task form.
type addField int

const (
	addFieldTitle addField = iota
	addFieldDescription
)

// eventBuffer sizes the channel between the timer service goroutine and the
// bubbletea loop.
const eventBuffer = 32

// flashDuration is how long the completion banner stays on screen before the
// next session (possibly) auto-starts.
const flashDuration = 2500 * time.Millisecond

// toastDuration is how long transient status messages linger.
const toastDuration = 2200 * time.Millisecond

// maxMemorySessions caps the in-memory history used by the stats view.
const maxMemorySessions = 200

// logger receives diagnostics; nil (the default) disables logging. The app
// never logs to stdout — that would corrupt the alt-screen render.
var logger *clog.Logger

// SetLogger installs the diagnostics logger (typically a file, see cmd/main).
func SetLogger(l *clog.Logger) { logger = l }

func logError(context string, err error) {
	if err == nil {
		return
	}
	if logger != nil {
		logger.Error(context, "error", err)
	}
}

// Model is the root bubbletea model; it routes keys to the active view and
// bridges timer-service events into the update loop.
type Model struct {
	settings *models.Settings
	timer    services.TimerService
	store    services.PersistenceService
	events   chan tea.Msg
	notifier *components.Notifier

	tasks         []*models.Task
	currentTaskID string
	sessions      []models.TimerSession // newest first

	tab         Tab
	width       int
	height      int
	clock       time.Time
	initialized bool

	// pendingToast is shown on the first Init (e.g. corrupt-state notice).
	pendingToast string

	// Service/UI reconciliation: the ID of the session the UI has adopted
	// (seen a start event for) and the ID whose completion it has recorded.
	// The clock tick compares these against the service so a dropped observer
	// event can never desync the UI (or lose a completion to history).
	seenSessionID       string
	handledCompletionID string

	// Tasks view state
	taskList   *components.TaskList
	adding     bool
	editingID  string // non-empty while editing that task (add-bar reused)
	addTitle   textinput.Model
	addDesc    textarea.Model
	addEst     int
	addFocus   addField
	deleteArm  bool
	confirmMsg string

	// Transient UI state
	flash       string // completion banner; empty = hidden
	flashSeq    int
	toast       string // transient status message; empty = hidden
	toastSeq    int
	confirmQuit bool
	quitting    bool

	// Animation state
	progress    progress.Model // spring-animated session bar
	spinner     spinner.Model  // shown while a session auto-starts
	spinActive  bool
	checkAnimID string // task row check animation (○→◐→●), empty = off

	// Shared animation engine (anim.go): animRunning guards the single tick
	// chain; lastDigits drives the MM:SS digit-change flash.
	anim        animSet
	animRunning bool
	lastDigits  string

	// tabHits are the header tab column ranges captured during the last
	// render, used to route mouse clicks (mouse support is config-gated).
	tabHits []tabHit

	// pendingResume holds an in-flight session recovered from the state
	// file; `R` on the timer tab resumes it.
	pendingResume *models.TimerSession

	// statusPath is the tmux/Waybar status file; empty disables writing it.
	statusPath string

	// Settings hook editor state (row index or -1 = closed).
	editingHook int
	hookInput   textinput.Model

	// Phase-4 view state
	sessTable      table.Model    // recent sessions (Stats)
	helpViewport   viewport.Model // scrollable cheat sheet (Help)
	help           help.Model     // short help row (Help footer)
	settingsCursor int            // focused row (Settings)

	// Session-history sort/filter state (Stats).
	statsSortCol     int // -1 = no explicit sort (newest-first), else column 0..3
	statsSortAsc     bool
	statsFiltering   bool
	statsFilter      string // applied case-insensitive substring
	statsFilterInput textinput.Model

	// Stopwatch view state (issue #41): Bubbles engine + recorded laps.
	stopwatch stopwatchState
}

// tabHit is the rendered column range of one header tab.
type tabHit struct {
	tab    Tab
	startX int
	endX   int
}

// serviceEvents adapts services.TimerObserver callbacks (invoked on the
// service's ticker goroutine) into bubbletea messages via a channel.
type serviceEvents struct {
	ch chan tea.Msg
}

func newServiceEvents() *serviceEvents {
	return &serviceEvents{ch: make(chan tea.Msg, eventBuffer)}
}

func (s *serviceEvents) push(msg tea.Msg) {
	select {
	case s.ch <- msg:
	default: // drop rather than ever block the ticker goroutine
	}
}

func (s *serviceEvents) OnSessionStarted(session *models.TimerSession) {
	s.push(models.SessionStartedMsg{Session: session})
}
func (s *serviceEvents) OnTimerTick(remaining time.Duration) {
	s.push(models.TimerTickMsg{Remaining: remaining})
}
func (s *serviceEvents) OnSessionPaused(session *models.TimerSession) {
	s.push(models.SessionPausedMsg{Session: session})
}
func (s *serviceEvents) OnSessionResumed(session *models.TimerSession) {
	s.push(models.SessionResumedMsg{Session: session})
}
func (s *serviceEvents) OnSessionCompleted(session *models.TimerSession) {
	s.push(models.SessionCompletedMsg{Session: session})
}
func (s *serviceEvents) OnSessionAbandoned(session *models.TimerSession) {
	s.push(models.SessionAbandonedMsg{Session: session})
}

// waitForEvent re-arms the channel read; every Update returns it again.
func waitForEvent(ch chan tea.Msg) tea.Cmd {
	return func() tea.Msg { return <-ch }
}

type clockTickMsg time.Time
type flashExpireMsg struct{ seq int }
type toastExpireMsg struct{ seq int }

func clockTick() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return clockTickMsg(t) })
}

// NewModel builds the root model. It loads persisted tasks/sessions/settings
// and resolves settings fallbacks.
func NewModel(timer services.TimerService, store services.PersistenceService) Model {
	events := newServiceEvents()
	timer.RegisterObserver(events)

	m := Model{
		timer:        timer,
		store:        store,
		events:       events.ch,
		tab:          initialTab(),
		taskList:     components.NewTaskList(),
		addEst:       1,
		clock:        time.Now(),
		anim:         newAnimSet(),
		tabHits:      computeTabHits(),
		statsSortCol: -1, // default history order is newest-first
		progress:     progress.New(progress.WithDefaultBlend(), progress.WithWidth(40)),
		spinner:      spinner.New(spinner.WithSpinner(spinner.MiniDot)),
		sessTable: table.New(
			table.WithColumns([]table.Column{
				{Title: "WHEN", Width: 7},
				{Title: "TYPE", Width: 15},
				{Title: "LENGTH", Width: 9},
				{Title: "TASK", Width: 32},
			}),
			table.WithFocused(true),
			table.WithHeight(8),
		),
		help:         help.New(),
		helpViewport: viewport.New(viewport.WithHeight(10)),
		stopwatch:    newStopwatchState(),
	}

	titleInput := textinput.New()
	titleInput.Placeholder = "Task title…"
	titleInput.CharLimit = 120
	m.addTitle = titleInput

	m.addDesc = textarea.New()
	m.addDesc.Placeholder = "Description (optional)…"
	m.addDesc.SetHeight(2)
	m.addDesc.ShowLineNumbers = false

	m.notifier = components.NewNotifier(models.DefaultSettings().NotificationType)

	if store != nil {
		if data, err := store.GetAllData(); err == nil {
			m.tasks = data.Tasks
			m.sessions = data.Sessions
			if len(m.sessions) > maxMemorySessions {
				m.sessions = m.sessions[:maxMemorySessions]
			}
			m.settings = &data.Settings
			for _, t := range m.tasks {
				m.taskList.AddTask(t)
			}
		} else {
			logError("load state", err)
			m.pendingToast = "Could not load saved state — starting with defaults"
		}
		// A corrupt state file was moved aside by the persistence layer; tell
		// the user where the old data went instead of failing silently.
		if recovered, ok := store.(interface{ CorruptBackup() string }); ok {
			if backup := recovered.CorruptBackup(); backup != "" {
				m.pendingToast = "State file was unreadable — old data kept at " + backup
			}
		}
	}
	if m.settings == nil || m.settings.ID == "" {
		m.settings = models.DefaultSettings()
		if store != nil {
			logError("save default settings", store.SaveSettings(m.settings))
		}
	}
	// Build the palette from the persisted theme (legacy "default" → dark).
	// Later theme changes call buildStyles again for an immediate repaint.
	buildStyles(m.settings.Theme)
	// One-time welcome hint on the very first run (a toast, not a blocking
	// wizard — the best TUIs prefer zero-friction tips over modals).
	if !m.settings.SeenIntro {
		m.pendingToast = "space to start · tab to switch views · ? for help"
		m.settings.SeenIntro = true
		if store != nil {
			logError("save intro flag", store.SaveSettings(m.settings))
		}
	}
	m.timer.SetSettings(m.settings)
	m.notifier = components.NewNotifier(m.settings.NotificationType)
	m.recoverActiveSession()
	m.initStatusPath()
	m.editingHook = -1
	hookInput := textinput.New()
	hookInput.Placeholder = "shell command (POMODORO_STATE=focus_start|break_start|complete)"
	hookInput.CharLimit = 200
	m.hookInput = hookInput
	filterInput := textinput.New()
	filterInput.Placeholder = "Filter sessions…"
	filterInput.CharLimit = 120
	m.statsFilterInput = filterInput
	m.helpViewport.SetContent(helpContent())
	m.refreshSessionTable()

	return m
}

// recoverActiveSession resolves an in-flight session persisted by a previous
// run. If it ran out while the app was closed it is credited as completed;
// otherwise it becomes pendingResume (`R` on the timer tab picks it up).
func (m *Model) recoverActiveSession() {
	if m.store == nil {
		return
	}
	active, err := m.store.GetActiveSession()
	if err != nil || active == nil {
		return
	}
	if active.Status == models.Paused {
		// Paused sessions hold their remaining time indefinitely.
		m.pendingResume = active
		m.pendingToast = "Paused session recovered — press R to resume"
		return
	}

	// A running session kept ticking in wall-clock terms: subtract the time
	// the app was closed.
	away := time.Since(*active.PersistedAt)
	active.Remaining -= away
	if active.Remaining > 0 {
		m.pendingResume = active
		m.pendingToast = "Session in progress when the app quit — press R to resume"
		return
	}

	// It finished while the app was away: credit it like a natural timeout.
	now := time.Now()
	active.Remaining = 0
	active.Elapsed = active.Duration
	active.Status = models.Completed
	active.CompletedAt = &now
	active.PersistedAt = nil
	if err := m.store.SaveSession(active); err != nil {
		logError("credit finished-while-away session", err)
	}
	if err := m.store.PersistActiveSession(nil); err != nil {
		logError("clear active session", err)
	}
	m.sessions = append([]models.TimerSession{*active}, m.sessions...)
	m.refreshSessionTable()
	if active.Type == models.FocusSession {
		if task := m.currentTask(); task != nil {
			task.CompletedPomodoros++
			logError("update task pomodoros", m.store.SaveTask(task))
		}
	}
	m.pendingToast = "🍅 A session finished while the app was closed — credited"
}

// initStatusPath resolves the tmux/Waybar status file location.
func (m *Model) initStatusPath() {
	if dir, err := utils.StateDir(); err == nil {
		m.statusPath = filepath.Join(dir, "status.json")
	} else {
		logError("resolve status dir", err)
	}
}

// persistActive records (nil clears) the in-flight session so a quit or
// crash can resume it later. Errors are logged; resume is a best-effort
// feature and must never disturb the UI.
func (m *Model) persistActive(session *models.TimerSession) {
	if m.store == nil {
		return
	}
	logError("persist active session", m.store.PersistActiveSession(session))
}

// fireSessionHook runs the user's shell hook for a session transition:
// focus/break start (event == "start") or completion.
func (m *Model) fireSessionHook(session *models.TimerSession, event string) {
	switch {
	case event == "complete":
		components.HookEnv(m.settings.HookComplete, "complete")
	case session.Type == models.FocusSession:
		components.HookEnv(m.settings.HookFocusStart, "focus_start")
	default:
		components.HookEnv(m.settings.HookBreakStart, "break_start")
	}
}

// statusPayload is the tmux/Waybar-facing status file contents.
type statusPayload struct {
	State        string `json:"state"` // running | paused | ready
	Type         string `json:"type,omitempty"`
	RemainingSec int    `json:"remaining_sec,omitempty"`
	FocusToday   int    `json:"focus_today"`
	Task         string `json:"task,omitempty"`
	Updated      string `json:"updated"`
}

// writeStatusFile atomically publishes the current state for external bars
// (tmux status, Waybar). Cheap (one tiny file) and never fatal.
func (m *Model) writeStatusFile() {
	if m.statusPath == "" {
		return
	}
	p := statusPayload{
		State:      "ready",
		FocusToday: m.todayCount(),
		Updated:    time.Now().Format(time.RFC3339),
	}
	if s := m.timer.GetCurrentSession(); s != nil {
		switch s.Status {
		case models.Running:
			p.State = "running"
		case models.Paused:
			p.State = "paused"
		case models.Completed:
			p.State = "ready"
		}
		if s.Status == models.Running || s.Status == models.Paused {
			p.Type = string(s.Type)
			p.RemainingSec = int(s.Remaining.Seconds())
			if task := m.currentTask(); task != nil {
				p.Task = task.Title
			}
		}
	}
	raw, err := json.Marshal(p)
	if err != nil {
		logError("encode status file", err)
		return
	}
	tmp := m.statusPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		logError("write status file", err)
		return
	}
	if err := os.Rename(tmp, m.statusPath); err != nil {
		logError("publish status file", err)
	}
}

// showPendingToastMsg tells the first Update to surface toasts queued during
// construction (Init cannot mutate the program's model directly).
type showPendingToastMsg struct{}

// initialTab resolves the POMODORO_TAB env override (default: timer).
func initialTab() Tab {
	switch os.Getenv("POMODORO_TAB") {
	case "tasks":
		return TabTasks
	case "stats":
		return TabStats
	case "settings":
		return TabSettings
	case "help":
		return TabHelp
	case "stopwatch":
		return TabStopwatch
	}
	return TabTimer
}

// Init starts the event bridge, the wall clock, and the pending-toast relay.
func (m Model) Init() tea.Cmd {
	return tea.Batch(
		waitForEvent(m.events),
		clockTick(),
		func() tea.Msg { return showPendingToastMsg{} },
	)
}

// Update is the central message router.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		return m.handleKey(msg)

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.initialized = true
		m.taskList.SetSize(max(20, m.width-6), max(6, m.height-10))
		// The stats view puts chart and table side by side on wide terminals.
		if m.width >= 100 {
			m.sessTable.SetWidth(max(20, m.width-36))
		} else {
			m.sessTable.SetWidth(max(20, m.width-8))
		}
		m.sessTable.SetHeight(max(4, min(9, m.height-14)))
		m.helpViewport.SetWidth(max(20, m.width-8))
		m.helpViewport.SetHeight(max(6, m.height-8))
		if m.width < 80 || m.height < 20 {
			m.progress.SetWidth(24)
		} else {
			m.progress.SetWidth(40)
		}
		return m, nil

	case showPendingToastMsg:
		if m.pendingToast != "" {
			text := m.pendingToast
			m.pendingToast = ""
			return m, tea.Batch(m.setToast(text), waitForEvent(m.events))
		}

	case clockTickMsg:
		m.clock = time.Time(msg)
		cmds := []tea.Cmd{clockTick(), waitForEvent(m.events)}
		// Re-drive the progress bar and reconcile with the service so a
		// dropped observer event self-heals within one second.
		if cmd := m.updateProgress(); cmd != nil {
			cmds = append(cmds, cmd)
		}
		if cmd := m.reconcileService(); cmd != nil {
			cmds = append(cmds, cmd)
		}
		cmds = append(cmds, m.syncTimerAnim())
		// Keep the tmux/Waybar status file's remaining-seconds fresh.
		m.writeStatusFile()
		return m, tea.Batch(cmds...)

	case animTickMsg:
		// The single animation frame driver. Re-armed ONLY here while
		// something is still animating (mirrors the spinner-chain rule).
		paused := m.sessionPaused()
		m.anim.step(paused)
		if m.anim.active(paused) {
			return m, tea.Batch(animTickCmd(), waitForEvent(m.events))
		}
		m.animRunning = false
		return m, waitForEvent(m.events)

	case tea.MouseWheelMsg:
		if cmd := m.handleMouseWheel(msg); cmd != nil {
			return m, tea.Batch(cmd, waitForEvent(m.events))
		}

	case tea.MouseClickMsg:
		if cmd := m.handleMouseClick(msg); cmd != nil {
			return m, tea.Batch(cmd, waitForEvent(m.events))
		}

	case models.SessionStartedMsg:
		m.flash = ""
		m.spinActive = false
		m.seenSessionID = msg.Session.ID
		m.handledCompletionID = ""
		m.anim.ring.snap(0)
		m.lastDigits = ""
		m.persistActive(msg.Session)
		m.fireSessionHook(msg.Session, "start")
		m.writeStatusFile()
		return m, tea.Batch(m.progress.SetPercent(0), waitForEvent(m.events))

	case models.SessionPausedMsg, models.SessionResumedMsg:
		m.flash = ""
		if s := m.timer.GetCurrentSession(); s != nil {
			m.persistActive(s)
		}
		m.writeStatusFile()

	case models.SessionCompletedMsg:
		m.seenSessionID = msg.Session.ID
		if msg.Session.ID == m.handledCompletionID {
			return m, waitForEvent(m.events) // already recorded via self-heal
		}
		m.handledCompletionID = msg.Session.ID
		return m, tea.Batch(m.applySessionCompletion(msg.Session), waitForEvent(m.events))

	case models.SessionAbandonedMsg:
		m.seenSessionID = ""
		m.handledCompletionID = ""
		m.flash = ""
		m.spinActive = false
		m.lastDigits = ""
		m.persistActive(nil)
		m.writeStatusFile()
		// Sweep the ring back to empty.
		m.anim.ring.setTarget(0)
		return m, tea.Batch(m.progress.SetPercent(0), m.kickAnim(), waitForEvent(m.events))

	case models.TimerTickMsg:
		// The service already advanced the session; ease the bar toward the
		// new fraction.
		if cmd := m.updateProgress(); cmd != nil {
			return m, tea.Batch(cmd, m.syncTimerAnim(), waitForEvent(m.events))
		}
		return m, tea.Batch(m.syncTimerAnim(), waitForEvent(m.events))

	case progress.FrameMsg:
		var cmd tea.Cmd
		m.progress, cmd = m.progress.Update(msg)
		return m, tea.Batch(cmd, waitForEvent(m.events))

	case spinner.TickMsg:
		if m.spinActive {
			// spinner.Update already returns the next-tick command; spawning
			// another spinner.Tick here would multiply the tick chains.
			var cmd tea.Cmd
			m.spinner, cmd = m.spinner.Update(msg)
			return m, tea.Batch(cmd, waitForEvent(m.events))
		}

	case checkAnimMsg:
		return m.onCheckAnimTick(msg)

	case flashExpireMsg:
		return m.onFlashExpired(msg)

	case toastExpireMsg:
		if msg.seq == m.toastSeq {
			m.toast = ""
		}

	case stopwatch.StartStopMsg, stopwatch.ResetMsg, stopwatch.TickMsg:
		// The Bubbles stopwatch owns its elapsed/running state; feed its
		// messages back in so the tick chain stays armed. This runs even
		// off the stopwatch tab, so leaving the view never stalls it.
		var cmd tea.Cmd
		m.stopwatch.engine, cmd = m.stopwatch.engine.Update(msg)
		return m, tea.Batch(cmd, waitForEvent(m.events))
	}

	// Unhandled messages (e.g. the task list's async FilterMatchesMsg) go to
	// the task list — without this, live filtering never applies because the
	// matches computed in a cmd are dropped here.
	if cmd := m.taskList.Update(msg); cmd != nil {
		return m, tea.Batch(cmd, waitForEvent(m.events))
	}
	return m, waitForEvent(m.events)
}

// reconcileService compares the service's session against what the UI has
// already handled, adopting or completing it when an observer event was
// dropped (full event buffer). Runs once per clock tick.
func (m *Model) reconcileService() tea.Cmd {
	s := m.timer.GetCurrentSession()
	if s == nil {
		m.seenSessionID = ""
		return nil
	}
	if s.ID == m.seenSessionID {
		return nil
	}
	switch s.Status {
	case models.Running, models.Paused:
		// A start event was dropped: adopt the session now.
		m.seenSessionID = s.ID
		m.handledCompletionID = ""
		m.flash = ""
		m.spinActive = false
		fraction := 0.0
		if s.Duration > 0 {
			fraction = 1 - float64(s.Remaining)/float64(s.Duration)
		}
		return m.progress.SetPercent(fraction)
	case models.Completed:
		// A completion event was dropped: record it before it is lost.
		m.seenSessionID = s.ID
		if s.ID != m.handledCompletionID {
			m.handledCompletionID = s.ID
			return m.applySessionCompletion(s)
		}
	}
	return nil
}

// applySessionCompletion records the finished session, links pomodoros to the
// current task, and raises the completion banner.
func (m *Model) applySessionCompletion(session *models.TimerSession) tea.Cmd {
	var cmds []tea.Cmd
	if m.store != nil {
		if err := m.store.SaveSession(session); err != nil {
			cmds = append(cmds, m.errToast("save session", err))
		}
	}
	m.sessions = append([]models.TimerSession{*session}, m.sessions...)
	if len(m.sessions) > maxMemorySessions {
		m.sessions = m.sessions[:maxMemorySessions]
	}
	m.refreshSessionTable()

	if session.Type == models.FocusSession {
		if task := m.currentTask(); task != nil {
			task.CompletedPomodoros++
			if m.store != nil {
				if err := m.store.SaveTask(task); err != nil {
					cmds = append(cmds, m.errToast("update task pomodoros", err))
				}
			}
		}
		m.flash = "🍅 Focus complete — time for a break"
	} else {
		m.flash = "☕ Break over — back to focus"
	}
	m.notifier.PlaySessionCompleteSound()

	// External notification channels (bell/OSC, desktop) per the configured
	// mode; sound is handled by the Notifier above.
	components.NotifyExternal(m.settings.NotificationType, "Pomodoro", m.flash)
	m.fireSessionHook(session, "complete")
	m.persistActive(nil)
	m.writeStatusFile()

	// Completion motion: the ring sweeps full while its accent morphs from
	// the finished session's color to the next one's.
	m.anim.ring.setTarget(1)
	m.anim.startPulse(sessionAccentHex(session.Type, models.Running), sessionAccentHex(m.timer.SuggestNext(), ""))
	m.lastDigits = ""

	// Show the transition spinner only when a session will auto-start.
	autoStart := (session.Type == models.FocusSession && m.settings.AutoStartBreaks) ||
		(session.Type != models.FocusSession && m.settings.AutoStartFocus)
	m.spinActive = autoStart

	m.flashSeq++
	cmds = append(cmds, flashCmd(m.flashSeq), m.kickAnim())
	if autoStart {
		sp := m.spinner
		cmds = append(cmds, func() tea.Msg { return sp.Tick() })
	}
	return tea.Batch(cmds...)
}

// onFlashExpired hides the banner and applies auto-start settings.
func (m Model) onFlashExpired(msg flashExpireMsg) (tea.Model, tea.Cmd) {
	if msg.seq == m.flashSeq {
		m.flash = ""
		// Ready state: the ring eases back to empty (unless a new session
		// already started, in which case its own snap wins).
		if s := m.timer.GetCurrentSession(); s == nil || s.Status == models.Completed {
			m.anim.ring.setTarget(0)
		}
		if done := m.timer.GetCurrentSession(); done != nil && done.Status == models.Completed {
			autoStart := (done.Type == models.FocusSession && m.settings.AutoStartBreaks) ||
				(done.Type != models.FocusSession && m.settings.AutoStartFocus)
			if autoStart {
				// Auto-started sessions keep the current task's attribution.
				err := m.timer.StartSessionForTask(m.currentTaskID, m.timer.SuggestNext(), 0)
				if err != nil {
					return m, tea.Batch(m.errToast("auto-start next session", err), waitForEvent(m.events))
				}
			}
		}
	}
	return m, waitForEvent(m.events)
}

func flashCmd(seq int) tea.Cmd {
	return tea.Tick(flashDuration, func(time.Time) tea.Msg { return flashExpireMsg{seq} })
}

// checkAnimMsg drives the task-row completion animation (○→◐→●).
type checkAnimMsg struct{ frame int }

func checkAnimCmd(frame int) tea.Cmd {
	return tea.Tick(120*time.Millisecond, func(time.Time) tea.Msg { return checkAnimMsg{frame} })
}

// onCheckAnimTick advances the row animation one frame.
func (m Model) onCheckAnimTick(msg checkAnimMsg) (tea.Model, tea.Cmd) {
	switch msg.frame {
	case 1:
		m.taskList.SetCheckAnim(m.checkAnimID, 2)
		return m, tea.Batch(checkAnimCmd(2), waitForEvent(m.events))
	default:
		m.checkAnimID = ""
		m.taskList.SetCheckAnim("", 0)
	}
	return m, waitForEvent(m.events)
}

// updateProgress eases the bar toward the current session's elapsed fraction.
func (m *Model) updateProgress() tea.Cmd {
	s := m.timer.GetCurrentSession()
	if s == nil || s.Duration <= 0 || (s.Status != models.Running && s.Status != models.Paused) {
		return nil
	}
	fraction := 1 - float64(s.Remaining)/float64(s.Duration)
	return m.progress.SetPercent(fraction)
}

// kickAnim starts the shared animation loop if it is not already running.
// Handlers call it whenever they touch an animated value; the loop stops
// itself from the animTickMsg handler once everything has settled.
func (m *Model) kickAnim() tea.Cmd {
	if m.animRunning {
		return nil
	}
	m.animRunning = true
	return animTickCmd()
}

// sessionPaused reports whether the current session exists and is paused.
func (m *Model) sessionPaused() bool {
	s := m.timer.GetCurrentSession()
	return s != nil && s.Status == models.Paused
}

// syncTimerAnim mirrors the service's session into the animated ring and the
// MM:SS digit-flash state. Running sessions ease toward the new fraction;
// paused ones freeze; completed ones sweep full for the transition flash.
func (m *Model) syncTimerAnim() tea.Cmd {
	s := m.timer.GetCurrentSession()
	switch {
	case s == nil:
		m.anim.ring.setTarget(0)
	case s.Status == models.Completed:
		m.anim.ring.setTarget(1)
	case s.Status == models.Running:
		if s.Duration > 0 {
			m.anim.ring.setTarget(1 - float64(s.Remaining)/float64(s.Duration))
		}
		digits := utils.FormatDuration(s.Remaining)
		m.anim.flashDigits(digits, m.lastDigits)
		m.lastDigits = digits
	}
	return m.kickAnim()
}

// handleMouseWheel routes wheel scrolls to the active view's scroller. Mouse
// events only reach Update when the settings enable mouse mode (View field);
// every action has a keyboard equivalent.
func (m *Model) handleMouseWheel(msg tea.MouseWheelMsg) tea.Cmd {
	button := msg.Mouse().Button
	if button != tea.MouseWheelUp && button != tea.MouseWheelDown {
		return nil
	}
	keyMsg := tea.KeyPressMsg{Code: tea.KeyUp}
	if button == tea.MouseWheelDown {
		keyMsg = tea.KeyPressMsg{Code: tea.KeyDown}
	}
	switch m.tab {
	case TabTasks:
		return m.taskList.Update(keyMsg)
	case TabStats:
		var cmd tea.Cmd
		m.sessTable, cmd = m.sessTable.Update(keyMsg)
		return cmd
	case TabHelp:
		var cmd tea.Cmd
		m.helpViewport, cmd = m.helpViewport.Update(keyMsg)
		return cmd
	case TabStopwatch:
		if button == tea.MouseWheelDown {
			m.stopwatch.scroll(1)
		} else {
			m.stopwatch.scroll(-1)
		}
	}
	return nil
}

// handleMouseClick routes left clicks on the header tabs.
func (m *Model) handleMouseClick(msg tea.MouseClickMsg) tea.Cmd {
	ev := msg.Mouse()
	if ev.Button != tea.MouseLeft {
		return nil
	}
	for _, hit := range m.tabHits {
		if ev.X >= hit.startX && ev.X <= hit.endX && ev.Y == 0 {
			m.anim.tabSlide = tabSlideDir(m.tab, hit.tab)
			m.tab = hit.tab
			return m.kickAnim()
		}
	}
	return nil
}

// tabSlideDir returns the slide direction (+1 forward, -1 back) between tabs.
func tabSlideDir(from, to Tab) float64 {
	if to > from {
		return 1
	}
	if to < from {
		return -1
	}
	return 0
}

// setToast shows a transient message and schedules its expiry as a cmd (no
// goroutines — a rapid sequence simply supersedes earlier toasts).
func (m *Model) setToast(text string) tea.Cmd {
	m.toast = text
	m.toastSeq++
	m.anim.toastSlide = 1 // slide in from the right
	seq := m.toastSeq
	return tea.Batch(
		tea.Tick(toastDuration, func(time.Time) tea.Msg { return toastExpireMsg{seq} }),
		m.kickAnim(),
	)
}

// toastf formats and shows a toast; the returned cmd drives its expiry.
func (m *Model) toastf(format string, args ...interface{}) tea.Cmd {
	return m.setToast(fmt.Sprintf(format, args...))
}

// errToast reports a failed operation as a toast (and in the debug log).
// A nil error yields a nil cmd.
func (m *Model) errToast(what string, err error) tea.Cmd {
	if err == nil {
		return nil
	}
	logError(what, err)
	return m.toastf("%s failed: %v", what, err)
}

// --- session helpers ---

func (m Model) currentTask() *models.Task {
	if m.currentTaskID == "" {
		return nil
	}
	for _, t := range m.tasks {
		if t.ID == m.currentTaskID {
			return t
		}
	}
	return nil
}

func (m Model) todayCount() int {
	today := time.Now()
	n := 0
	for _, s := range m.sessions {
		if s.Type != models.FocusSession || s.CompletedAt == nil {
			continue
		}
		c := *s.CompletedAt
		if c.Year() == today.Year() && c.YearDay() == today.YearDay() {
			n++
		}
	}
	return n
}

// startFocus starts a focus session, optionally overriding the duration.
// The session is linked to the current task so stats can attribute it.
func (m *Model) startFocus(duration time.Duration) tea.Cmd {
	m.flash = ""
	err := m.timer.StartSessionForTask(m.currentTaskID, models.FocusSession, duration)
	return m.errToast("start focus", err)
}

// --- key handling ---

func (m Model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	if key == "ctrl+c" {
		return m.quitNow()
	}

	// New-task form captures all keys except esc/ctrl+c.
	if m.adding {
		return m.handleAddFormKey(msg)
	}

	// While the history filter is open it owns every key (enter applies,
	// esc cancels) — the same idiom as the settings hook editor.
	if m.tab == TabStats && m.statsFiltering {
		return m.handleStatsFilterKey(msg)
	}

	// While the settings hook editor is open it owns every key: typed keys go to
	// the input, enter saves, esc discards. Without this guard the app-level
	// switch below swallows esc (and q, tab, ?) before settings ever sees it,
	// so the editor could not be cancelled.
	if m.tab == TabSettings && m.editingHook >= 0 {
		return m.handleSettingsKey(msg, key)
	}

	switch key {
	case "esc":
		switch {
		case m.confirmQuit:
			m.confirmQuit = false
		case m.deleteArm:
			m.deleteArm = false
		case m.tab == TabHelp:
			m.tab = TabTimer
		case m.tab == TabStopwatch:
			m.tab = TabTimer
		case m.tab == TabTasks && m.taskList.IsFiltering():
			// The list's filter owns esc while it is active (cancels it).
			return m, tea.Batch(m.taskList.Update(msg), waitForEvent(m.events))
		}
		return m, waitForEvent(m.events)

	case "?":
		m.tab = TabHelp
		return m, waitForEvent(m.events)

	case "w":
		// Stopwatch view toggle. 's' is taken by the timer's Skip action, so
		// the stopwatch uses 'w' rather than shadowing it.
		target := TabStopwatch
		if m.tab == TabStopwatch {
			target = TabTimer
		}
		m.anim.tabSlide = tabSlideDir(m.tab, target)
		m.tab = target
		return m, tea.Batch(m.kickAnim(), waitForEvent(m.events))

	case "tab":
		next := (m.tab + 1) % tabCount
		m.anim.tabSlide = tabSlideDir(m.tab, next)
		m.tab = next
		return m, tea.Batch(m.kickAnim(), waitForEvent(m.events))
	case "shift+tab":
		prev := (m.tab + tabCount - 1) % tabCount
		m.anim.tabSlide = tabSlideDir(m.tab, prev)
		m.tab = prev
		return m, tea.Batch(m.kickAnim(), waitForEvent(m.events))

	case "q":
		if m.sessionRunning() {
			m.confirmQuit = true
			return m, waitForEvent(m.events)
		}
		return m.quitNow()
	}

	if m.confirmQuit {
		switch key {
		case "y", "Y":
			return m.quitNow()
		case "n", "N":
			m.confirmQuit = false
			return m, waitForEvent(m.events)
		}
		return m, waitForEvent(m.events)
	}

	if m.deleteArm {
		switch key {
		case "y", "Y":
			return m.confirmDeleteTask()
		default:
			m.deleteArm = false
			return m, waitForEvent(m.events)
		}
	}

	switch m.tab {
	case TabTimer:
		return m.handleTimerKey(key)
	case TabTasks:
		return m.handleTasksKey(msg, key)
	case TabStats:
		return m.handleStatsKey(msg, key)
	case TabSettings:
		return m.handleSettingsKey(msg, key)
	case TabHelp:
		return m.handleHelpKey(msg, key)
	case TabStopwatch:
		return m.handleStopwatchKey(msg, key)
	}

	return m, waitForEvent(m.events)
}

func (m Model) handleTimerKey(key string) (tea.Model, tea.Cmd) {
	session := m.timer.GetCurrentSession()
	active := session != nil && (session.Status == models.Running || session.Status == models.Paused)

	switch key {
	case "space", "enter":
		switch {
		case session == nil || session.Status == models.Completed:
			return m, tea.Batch(m.startFocus(0), waitForEvent(m.events))
		case session.Status == models.Running:
			return m, tea.Batch(m.errToast("pause", m.timer.PauseSession()), waitForEvent(m.events))
		case session.Status == models.Paused:
			return m, tea.Batch(m.errToast("resume", m.timer.ResumeSession()), waitForEvent(m.events))
		}

	case "r", "R":
		// Reset back to the ready state: abandon without credit.
		if active {
			if err := m.timer.StopSession(); err != nil {
				return m, tea.Batch(m.errToast("reset", err), waitForEvent(m.events))
			}
			// The abandon event tidies the rest; reset locally too so the
			// screen is immediate even if the event is still queued.
			m.flash = ""
			m.spinActive = false
			m.seenSessionID = ""
			m.handledCompletionID = ""
			m.anim.ring.setTarget(0)
			return m, tea.Batch(m.progress.SetPercent(0), m.kickAnim(), waitForEvent(m.events))
		}
		// Nothing running: R picks up a session recovered from a previous
		// run (resume after quit/crash).
		if m.pendingResume != nil {
			s := m.pendingResume
			m.pendingResume = nil
			err := m.timer.StartSessionFromSnapshot(s)
			if err != nil {
				return m, tea.Batch(m.errToast("resume session", err), waitForEvent(m.events))
			}
			return m, tea.Batch(m.toastf("Resumed — %s left", utils.FormatDuration(s.Remaining)), waitForEvent(m.events))
		}

	case "s":
		// Skip: complete the session now (credited, recorded) and let the
		// completion event drive the transition / auto-start.
		if active {
			if err := m.timer.SkipSession(); err != nil {
				return m, tea.Batch(m.errToast("skip", err), waitForEvent(m.events))
			}
			return m, waitForEvent(m.events)
		}

	case "1":
		return m, tea.Batch(m.startFocus(15*time.Minute), waitForEvent(m.events))
	case "2":
		return m, tea.Batch(m.startFocus(25*time.Minute), waitForEvent(m.events))
	case "3":
		return m, tea.Batch(m.startFocus(35*time.Minute), waitForEvent(m.events))
	}

	return m, waitForEvent(m.events)
}

// handleStopwatchKey drives the stopwatch view. Start/stop and reset go
// through the Bubbles engine's commands; lap and scroll operate on the laps
// slice. 's' is deliberately not used here (it is the timer's Skip key).
func (m Model) handleStopwatchKey(msg tea.KeyPressMsg, key string) (tea.Model, tea.Cmd) {
	switch key {
	case "space", "enter":
		return m, tea.Batch(m.stopwatch.engine.Toggle(), waitForEvent(m.events))
	case "r", "R":
		m.stopwatch.clear()
		return m, tea.Batch(m.stopwatch.engine.Reset(), waitForEvent(m.events))
	case "l":
		m.stopwatch.addLap()
		return m, waitForEvent(m.events)
	case "j", "down":
		m.stopwatch.scroll(1)
	case "k", "up":
		m.stopwatch.scroll(-1)
	}
	return m, waitForEvent(m.events)
}

// handleTasksKey handles the tasks tab keys; nav keys are forwarded to the
// bubbles list.
func (m Model) handleTasksKey(msg tea.KeyPressMsg, key string) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	// While the list's filter is active, all keys belong to the list (esc
	// still escapes the app-level states first, handled above).
	if m.taskList.IsFiltering() {
		cmds = append(cmds, m.taskList.Update(msg))
		return m, tea.Batch(append(cmds, waitForEvent(m.events))...)
	}

	switch key {
	case "a":
		m.adding = true
		m.editingID = ""
		m.addEst = 1
		m.addFocus = addFieldTitle
		m.addTitle.Reset()
		m.addDesc.Reset()
		return m, tea.Batch(m.addTitle.Focus(), waitForEvent(m.events))

	case "e":
		// Edit the selected task in the same slim form, pre-filled.
		if task := m.taskList.GetSelected(); task != nil {
			m.adding = true
			m.editingID = task.ID
			m.addEst = task.EstimatedPomodoros
			m.addFocus = addFieldTitle
			m.addTitle.SetValue(task.Title)
			m.addDesc.SetValue(task.Description)
			// Cursor at the end of the existing title.
			m.addTitle.SetCursor(len([]rune(task.Title)))
			return m, tea.Batch(m.addTitle.Focus(), waitForEvent(m.events))
		}
		return m, waitForEvent(m.events)

	case "A":
		// Archive toggle: hide/show completed tasks.
		hide := !m.taskList.DoneHidden()
		m.taskList.HideDone(hide)
		if hide {
			return m, tea.Batch(m.toastf("Done tasks hidden (A to show)"), waitForEvent(m.events))
		}
		return m, tea.Batch(m.toastf("Done tasks visible"), waitForEvent(m.events))

	case "x":
		if task := m.taskList.GetSelected(); task != nil {
			wasDone := task.Status == models.DoneStatus
			cmds = append(cmds, m.toggleTaskDone(task))
			if !wasDone {
				// Animate the check mark: ○ → ◐ → ●
				m.checkAnimID = task.ID
				m.taskList.SetCheckAnim(task.ID, 1)
				cmds = append(cmds, checkAnimCmd(1), waitForEvent(m.events))
				return m, tea.Batch(cmds...)
			}
			m.taskList.SetCheckAnim("", 0)
		}
		return m, tea.Batch(append(cmds, waitForEvent(m.events))...)

	case "d":
		if task := m.taskList.GetSelected(); task != nil {
			m.deleteArm = true
			m.confirmMsg = task.Title
		}
		return m, waitForEvent(m.events)

	case "enter":
		if task := m.taskList.GetSelected(); task != nil {
			m.currentTaskID = task.ID
			// Success toast first: a later error toast must show on top.
			success := m.toastf("Focusing on: %s", task.Title)
			// Working on it now: mark in progress (unless already done).
			var errCmd tea.Cmd
			if task.Status == models.ToDoStatus {
				task.Status = models.InProgressStatus
				m.taskList.UpdateTask(task)
				if m.store != nil {
					errCmd = m.errToast("update task", m.store.SaveTask(task))
				}
			}
			cmds = append(cmds, success, errCmd)
		}
		return m, tea.Batch(append(cmds, waitForEvent(m.events))...)
	}

	// Navigation and filtering go to the bubbles list.
	switch key {
	case "up", "down", "j", "k", "home", "end", "pgup", "pgdown", "g", "G", "/":
		cmds = append(cmds, m.taskList.Update(msg))
	}

	return m, tea.Batch(append(cmds, waitForEvent(m.events))...)
}

func (m *Model) toggleTaskDone(task *models.Task) tea.Cmd {
	if task.Status == models.DoneStatus {
		task.Status = models.ToDoStatus
		task.CompletedAt = nil
	} else {
		task.Status = models.DoneStatus
		now := time.Now()
		task.CompletedAt = &now
	}
	m.taskList.UpdateTask(task)
	if m.store != nil {
		return m.errToast("save task", m.store.SaveTask(task))
	}
	return nil
}

func (m *Model) confirmDeleteTask() (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	if task := m.taskList.GetSelected(); task != nil {
		id := task.ID
		m.taskList.RemoveTask(id)
		for i, t := range m.tasks {
			if t.ID == id {
				m.tasks = append(m.tasks[:i], m.tasks[i+1:]...)
				break
			}
		}
		// Success toast first: a later error toast must show on top.
		success := m.toastf("Deleted task")
		var errCmd tea.Cmd
		if m.store != nil {
			errCmd = m.errToast("delete task", m.store.DeleteTask(id))
		}
		if m.currentTaskID == id {
			m.currentTaskID = ""
		}
		cmds = append(cmds, success, errCmd)
	}
	m.deleteArm = false
	return m, tea.Batch(append(cmds, waitForEvent(m.events))...)
}

// handleAddFormKey routes keys while the new-task form is open. The same
// form edits an existing task when editingID is set.
func (m Model) handleAddFormKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd

	switch msg.String() {
	case "esc":
		m.adding = false
		m.editingID = ""
		m.addTitle.Blur()
		m.addDesc.Blur()
		return m, waitForEvent(m.events)

	case "enter":
		title := strings.TrimSpace(m.addTitle.Value())
		if title == "" {
			return m, tea.Batch(m.toastf("Give the task a title first"), waitForEvent(m.events))
		}
		var success tea.Cmd
		if m.editingID != "" {
			// Update the existing task in place.
			for _, t := range m.tasks {
				if t.ID == m.editingID {
					t.Title = title
					t.Description = m.addDesc.Value()
					t.EstimatedPomodoros = m.addEst
					m.taskList.UpdateTask(t)
					success = m.toastf("Saved: %s", t.Title)
					if m.store != nil {
						cmd = m.errToast("save task", m.store.SaveTask(t))
					}
					break
				}
			}
		} else {
			task := models.NewTask(title, m.addDesc.Value(), m.addEst)
			m.tasks = append(m.tasks, task)
			m.taskList.AddTask(task)
			// Success toast first: a later error toast must show on top.
			success = m.toastf("Added: %s", task.Title)
			if m.store != nil {
				cmd = m.errToast("save task", m.store.SaveTask(task))
			}
		}
		m.adding = false
		m.editingID = ""
		m.addTitle.Blur()
		m.addDesc.Blur()
		return m, tea.Batch(success, cmd, waitForEvent(m.events))

	case "tab":
		if m.addFocus == addFieldTitle {
			m.addFocus = addFieldDescription
			m.addTitle.Blur()
			cmd = m.addDesc.Focus()
		} else {
			m.addFocus = addFieldTitle
			m.addDesc.Blur()
			cmd = m.addTitle.Focus()
		}
		return m, tea.Batch(cmd, waitForEvent(m.events))

	case "+", "=":
		if m.addEst < 16 {
			m.addEst++
		}
		return m, waitForEvent(m.events)

	case "-", "_":
		if m.addEst > 1 {
			m.addEst--
		}
		return m, waitForEvent(m.events)
	}

	// Everything else feeds the focused input.
	if m.addFocus == addFieldTitle {
		var c tea.Cmd
		m.addTitle, c = m.addTitle.Update(msg)
		cmd = c
	} else {
		var c tea.Cmd
		m.addDesc, c = m.addDesc.Update(msg)
		cmd = c
	}
	return m, tea.Batch(cmd, waitForEvent(m.events))
}

// handleStatsKey scrolls the recent-sessions table, sorts/filters history,
// and exports data.
func (m Model) handleStatsKey(msg tea.KeyPressMsg, key string) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	switch key {
	case "up", "down", "j", "k", "pgup", "pgdown", "home", "end":
		var updated table.Model
		updated, cmd = m.sessTable.Update(msg)
		m.sessTable = updated
	case "1", "2", "3", "4":
		col := int(key[0] - '1')
		if m.statsSortCol == col {
			m.statsSortAsc = !m.statsSortAsc
		} else {
			m.statsSortCol = col
			m.statsSortAsc = true
		}
		m.refreshSessionTable()
	case "/":
		m.statsFiltering = true
		m.statsFilterInput.SetValue(m.statsFilter)
		cmd = m.statsFilterInput.Focus()
	case "e":
		cmd = m.exportData()
	}
	return m, tea.Batch(cmd, waitForEvent(m.events))
}

// exportData dumps the full store (tasks, settings, sessions) as JSON into
// the data dir so history is never locked inside the app.
func (m *Model) exportData() tea.Cmd {
	if m.store == nil {
		return nil
	}
	data, err := m.store.GetAllData()
	if err != nil {
		return m.errToast("load data for export", err)
	}
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return m.errToast("encode export", err)
	}
	dir, err := utils.DataDir()
	if err != nil {
		return m.errToast("resolve data dir", err)
	}
	path := filepath.Join(dir, fmt.Sprintf("export-%s.json", time.Now().Format("20060102-150405")))
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return m.errToast("write export", err)
	}
	if logger != nil {
		logger.Info("export written", "path", path)
	}
	return m.toastf("Exported to %s", path)
}

// handleHelpKey scrolls the cheat sheet.
func (m Model) handleHelpKey(msg tea.KeyPressMsg, key string) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	switch key {
	case "up", "down", "j", "k", "pgup", "pgdown":
		m.helpViewport, cmd = m.helpViewport.Update(msg)
	}
	return m, tea.Batch(cmd, waitForEvent(m.events))
}

// --- quit ---

func (m Model) sessionRunning() bool {
	s := m.timer.GetCurrentSession()
	return s != nil && s.Status == models.Running
}

func (m Model) quitNow() (tea.Model, tea.Cmd) {
	m.timer.Shutdown()
	// A session still in flight is parked for resume (or credited on next
	// launch if it runs out while the app is closed).
	if s := m.timer.GetCurrentSession(); s != nil && (s.Status == models.Running || s.Status == models.Paused) {
		m.persistActive(s)
	}
	m.writeStatusFile()
	if m.store != nil {
		logError("flush state on quit", m.store.Close())
	}
	m.quitting = true
	return m, tea.Quit
}
