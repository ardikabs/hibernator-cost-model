/*
Copyright 2026 Ardika Saputro.
Licensed under the Apache License, Version 2.0.
*/

package main

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

const (
	spinnerInterval = 100 * time.Millisecond
	clearLineSeq    = "\r\033[K"
)

// isTerminal reports whether w is an interactive terminal suitable for ANSI
// spinner redraws. Disabled automatically in CI, pipes, tests, and TERM=dumb.
func isTerminal(w io.Writer) bool {
	if os.Getenv("CI") != "" || strings.EqualFold(os.Getenv("TERM"), "dumb") {
		return false
	}
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

// spinner renders a single-line animated progress indicator on stderr when
// enabled (interactive TTY), and synchronizes writes to stdout/stderr so log
// lines never interleave with or garble the active spinner line.
type spinner struct {
	mu       sync.Mutex
	w        io.Writer
	enabled  bool
	started  time.Time
	status   string
	total    int
	done     int
	active   map[string]struct{}
	frame    int
	drawn    bool
	stopped  bool
	stopCh   chan struct{}
	doneCh   chan struct{}
	interval time.Duration
}

func newSpinner(w io.Writer, enabled bool) *spinner {
	return newSpinnerWithInterval(w, enabled, spinnerInterval)
}

func newSpinnerWithInterval(w io.Writer, enabled bool, interval time.Duration) *spinner {
	s := &spinner{
		w:        w,
		enabled:  enabled,
		started:  time.Now(),
		active:   make(map[string]struct{}),
		interval: interval,
	}
	if !enabled {
		return s
	}
	s.stopCh = make(chan struct{})
	s.doneCh = make(chan struct{})
	go s.loop()
	return s
}

func (s *spinner) loop() {
	defer close(s.doneCh)
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			s.mu.Lock()
			if !s.stopped {
				s.frame = (s.frame + 1) % len(spinnerFrames)
				s.drawLocked()
			}
			s.mu.Unlock()
		}
	}
}

// SetStatus sets a free-form status message (e.g. discovering regions, fetching spot).
func (s *spinner) SetStatus(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = msg
	s.total = 0
	s.done = 0
	clear(s.active)
	if s.enabled && !s.stopped {
		s.drawLocked()
	}
}

// SetRegionTotal initializes per-region progress tracking.
func (s *spinner) SetRegionTotal(total int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = "Generating rate cards"
	s.total = total
	s.done = 0
	clear(s.active)
	if s.enabled && !s.stopped {
		s.drawLocked()
	}
}

// StartRegion marks region as actively being fetched/built.
func (s *spinner) StartRegion(region string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active[region] = struct{}{}
	if s.enabled && !s.stopped {
		s.drawLocked()
	}
}

// FinishRegion marks region complete (generated or skipped) and increments done.
func (s *spinner) FinishRegion(region string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.active, region)
	s.done++
	if s.enabled && !s.stopped {
		s.drawLocked()
	}
}

// Printf clears any drawn spinner line, writes a formatted line to out, and
// immediately redraws the spinner if active.
func (s *spinner) Printf(out io.Writer, format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.enabled && s.drawn {
		_, _ = io.WriteString(s.w, clearLineSeq)
		s.drawn = false
	}
	_, _ = fmt.Fprintf(out, format, args...)
	if s.enabled && !s.stopped {
		s.drawLocked()
	}
}

// Stop halts the background ticker and clears the spinner line. Safe to call multiple times.
func (s *spinner) Stop() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	stopCh := s.stopCh
	doneCh := s.doneCh
	s.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
		<-doneCh
	}

	s.mu.Lock()
	if s.enabled && s.drawn {
		_, _ = io.WriteString(s.w, clearLineSeq)
		s.drawn = false
	}
	s.mu.Unlock()
}

func (s *spinner) renderLocked() string {
	elapsed := time.Since(s.started).Truncate(time.Second)
	frame := spinnerFrames[s.frame]

	if s.total > 0 {
		if len(s.active) > 0 {
			names := make([]string, 0, len(s.active))
			for r := range s.active {
				names = append(names, r)
			}
			sort.Strings(names)
			return fmt.Sprintf("%s [%d/%d] %s (%s) %s", frame, s.done, s.total, s.status, strings.Join(names, ", "), elapsed)
		}
		return fmt.Sprintf("%s [%d/%d] %s %s", frame, s.done, s.total, s.status, elapsed)
	}
	if s.status != "" {
		return fmt.Sprintf("%s %s %s", frame, s.status, elapsed)
	}
	return fmt.Sprintf("%s %s", frame, elapsed)
}

func (s *spinner) drawLocked() {
	_, _ = fmt.Fprintf(s.w, "%s%s", clearLineSeq, s.renderLocked())
	s.drawn = true
}
