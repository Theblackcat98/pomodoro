package main

import (
	"log"
	"os"
	"path/filepath"

	tea "charm.land/bubbletea/v2"
	clog "charm.land/log/v2"
	"github.com/Theblackcat98/pomodoro/src/components"
	"github.com/Theblackcat98/pomodoro/src/services"
	"github.com/Theblackcat98/pomodoro/src/utils"
	"github.com/Theblackcat98/pomodoro/src/views"
)

func main() {
	setupLogging()

	// A corrupt state file is moved aside by the persistence layer; only real
	// I/O failures abort the launch.
	store, err := services.NewDefaultPersistence()
	if err != nil {
		log.Fatalf("persistence: %v", err)
	}

	// NewModel resolves persisted settings from the store and applies them to
	// the service; a nil setting here just means "defaults until loaded".
	timerSvc := services.NewTimerService(nil)

	p := tea.NewProgram(views.NewModel(timerSvc, store)) // alt-screen declared in View()
	if _, err := p.Run(); err != nil {
		log.Fatal(err)
	}
}

// setupLogging routes diagnostics to $XDG_STATE_HOME/pomodoro/pomodoro.log so
// they never disturb the alt-screen render. Best-effort: no log file, no
// problem.
func setupLogging() {
	dir, err := utils.StateDir()
	if err != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, "pomodoro.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	l := clog.New(f)
	l.SetLevel(clog.DebugLevel)
	l.SetReportTimestamp(false)
	views.SetLogger(l)
	components.SetLogger(l)
}
