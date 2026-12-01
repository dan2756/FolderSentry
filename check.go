package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/dan2756/sizewatch/internal/history"
	"github.com/dan2756/sizewatch/internal/trigger"
	"github.com/dan2756/sizewatch/internal/units"
	"github.com/dan2756/sizewatch/internal/walk"
)

// monitor takes samples, evaluates the triggers against the previous sample
// of each path and runs the hook. once runs a single round; watch runs one
// per interval.
type monitor struct {
	a        *app
	store    *history.Store
	measure  walk.Options
	triggers trigger.Config
	hook     string    // shell command; empty means just report
	hookOut  io.Writer // where the hook's stdout goes
	cooldown *trigger.Cooldown
	coolFile string                    // where cooldown state persists between runs
	prev     map[string]history.Sample // latest sample per path
}

// outcome is what one round found for one path.
type outcome struct {
	Sample   history.Sample
	Prev     *history.Sample // nil for the first sample of a path
	Warnings int64
	Reasons  []trigger.Reason // triggers that fired
	Cooldown bool             // triggered, but the path alerted too recently
	HookErr  error
	Err      error // the path could not be measured
}

// round measures each path once, runs the hook for those that trigger and
// appends the samples to the history. Hooks run before the history is
// written so that a full disk still gets its alert. If ctx ends mid-round,
// the paths measured so far are still recorded, along with their alerts.
func (m *monitor) round(ctx context.Context, paths []string) ([]outcome, error) {
	if err := m.reloadCooldown(); err != nil {
		m.a.errorf("warning: reading cooldown state: %v", err)
	}
	outs := make([]outcome, 0, len(paths))
	var fresh []history.Sample
	for _, p := range paths {
		// Keep the sub-second part. Rounding both samples down to a second
		// changes the gap by up to a second, which flips --rate when the
		// growth sits near the threshold.
		start := m.a.now().UTC()
		res, err := walk.Measure(ctx, p, m.measure)
		if ctx.Err() != nil {
			break
		}
		o := outcome{Sample: history.Sample{Time: start, Path: p}}
		if err != nil {
			o.Err = err
			outs = append(outs, o)
			continue
		}
		o.Sample.Bytes, o.Sample.Files, o.Warnings = res.Bytes, res.Files, res.Warnings
		key := history.StoredPath(p)
		if prev, ok := m.prev[key]; ok {
			o.Prev = &prev
		}
		fresh = append(fresh, o.Sample)
		o.Reasons = trigger.Evaluate(m.triggers, o.Prev, o.Sample)
		if len(o.Reasons) > 0 {
			m.alert(ctx, &o)
		}
		outs = append(outs, o)
	}
	if err := m.saveCooldown(); err != nil {
		m.a.errorf("warning: saving cooldown state: %v", err)
	}
	if err := m.store.Append(fresh...); err != nil {
		return outs, fmt.Errorf("saving history: %w", err)
	}
	// A sample that did not land in the history must not become the next
	// baseline. watch keeps this map across rounds; moving it forward after
	// a failed save (a full disk) would split one spike across two deltas.
	for _, s := range fresh {
		m.prev[history.StoredPath(s.Path)] = s
	}
	return outs, ctx.Err()
}

// reloadCooldown picks up alert times written since this monitor was
// created or last reloaded. A missing or unreadable-as-JSON file leaves
// the in-memory times alone.
func (m *monitor) reloadCooldown() error {
	disk, err := trigger.LoadCooldown(m.coolFile, m.cooldown.Period)
	if err != nil {
		return err
	}
	m.cooldown.Merge(disk)
	return nil
}

// saveCooldown persists the alert times recorded since the last save. It
// holds the history lock, since other runs sharing the history merge their
// alert times into the same file.
func (m *monitor) saveCooldown() error {
	if !m.cooldown.Unsaved() {
		return nil
	}
	unlock, err := m.store.Lock()
	if err != nil {
		return err
	}
	defer unlock()
	return m.cooldown.Save(m.coolFile, m.a.now())
}

// newMonitor sets up a monitor from the shared flags, loading the latest
// sample of each path and the cooldown state.
func (a *app) newMonitor(mf *measureFlags, tf *triggerFlags, hf *historyFlags) (*monitor, error) {
	store, err := hf.open()
	if err != nil {
		return nil, err
	}
	samples, err := store.Load()
	if err != nil {
		return nil, err
	}
	coolFile := cooldownFile(store.Path())
	cooldown, err := trigger.LoadCooldown(coolFile, time.Duration(tf.cooldown))
	if err != nil {
		return nil, err
	}
	return &monitor{
		a:        a,
		store:    store,
		measure:  mf.options(),
		triggers: tf.config(),
		hook:     tf.hook,
		hookOut:  a.stdout,
		cooldown: cooldown,
		coolFile: coolFile,
		prev:     history.Latest(samples),
	}, nil
}

// alert runs the hook for a triggered outcome unless the path is cooling
// down from an earlier alert.
func (m *monitor) alert(ctx context.Context, o *outcome) {
	if !m.cooldown.Allow(history.StoredPath(o.Sample.Path), m.a.now()) {
		o.Cooldown = true
		return
	}
	if m.hook != "" {
		ev := trigger.Event{Cur: o.Sample, Prev: o.Prev, Reasons: o.Reasons}
		o.HookErr = trigger.RunHook(ctx, m.hook, ev, m.hookOut, m.a.stderr)
	}
}

// fired reports whether the outcome alerted (as opposed to being held back).
func (o outcome) fired() bool { return len(o.Reasons) > 0 && !o.Cooldown }

// compactMinDrop is how many samples compaction must be able to drop
// before the history file is rewritten.
const compactMinDrop = 64

// compact bounds the history; failing to is worth a warning, not an exit.
func (m *monitor) compact(keep time.Duration) {
	if _, err := m.store.Compact(m.a.now(), keep, compactMinDrop); err != nil {
		m.a.errorf("warning: %v", err)
	}
}

// problems prints errors and warnings to stderr and returns false if a
// path could not be measured or a hook failed.
func (m *monitor) problems(outs []outcome) bool {
	ok := true
	for _, o := range outs {
		if o.Err != nil {
			m.a.errorf("%v", o.Err)
			ok = false
			continue
		}
		m.a.warnSkipped(o.Sample.Path, o.Warnings)
		if o.HookErr != nil {
			m.a.errorf("%s: %v", o.Sample.Path, o.HookErr)
			ok = false
		}
	}
	return ok
}

// table prints one line per measured path. A non-empty stamp starts each
// line. With quiet, only paths that alerted are listed.
func (m *monitor) table(outs []outcome, stamp string, quiet bool) error {
	tbl := newTable(m.a.stdout)
	for _, o := range outs {
		if o.Err != nil || quiet && !o.fired() {
			continue
		}
		cells := []string{o.Sample.Path, units.FormatSize(o.Sample.Bytes), describeChange(o), describeAlert(o)}
		if stamp != "" {
			cells = append([]string{stamp}, cells...)
		}
		tbl.row(cells...)
	}
	return tbl.flush()
}

type outcomeJSON struct {
	Time       time.Time        `json:"time"`
	Path       string           `json:"path"`
	Bytes      int64            `json:"bytes"`
	Files      int64            `json:"files"`
	PrevTime   *time.Time       `json:"prev_time"`
	PrevBytes  *int64           `json:"prev_bytes"`
	DeltaBytes int64            `json:"delta_bytes"`
	Warnings   int64            `json:"warnings"`
	Reasons    []trigger.Reason `json:"reasons"`
	Alert      string           `json:"alert,omitempty"` // "fired" or "cooldown"
	HookError  string           `json:"hook_error,omitempty"`
	Error      string           `json:"error,omitempty"`
}

func outcomesJSON(outs []outcome) []outcomeJSON {
	list := make([]outcomeJSON, 0, len(outs))
	for _, o := range outs {
		j := outcomeJSON{
			Time:     o.Sample.Time,
			Path:     o.Sample.Path,
			Bytes:    o.Sample.Bytes,
			Files:    o.Sample.Files,
			Warnings: o.Warnings,
			Reasons:  append([]trigger.Reason{}, o.Reasons...),
		}
		if o.Prev != nil {
			j.PrevTime, j.PrevBytes = &o.Prev.Time, &o.Prev.Bytes
			j.DeltaBytes = o.Sample.Bytes - o.Prev.Bytes
		}
		switch {
		case o.Cooldown:
			j.Alert = "cooldown"
		case o.fired():
			j.Alert = "fired"
		}
		if o.HookErr != nil {
			j.HookError = o.HookErr.Error()
		}
		if o.Err != nil {
			j.Error = o.Err.Error()
		}
		list = append(list, j)
	}
	return list
}

func describeChange(o outcome) string {
	if o.Prev == nil {
		return "first sample"
	}
	return units.FormatDelta(o.Sample.Bytes-o.Prev.Bytes) + " in " + formatSpan(o.Sample.Time.Sub(o.Prev.Time))
}

func describeAlert(o outcome) string {
	if len(o.Reasons) == 0 {
		return ""
	}
	parts := make([]string, len(o.Reasons))
	for i, r := range o.Reasons {
		parts[i] = string(r)
	}
	list := strings.Join(parts, ",")
	switch {
	case o.Cooldown:
		return list + " (cooldown)"
	case o.HookErr != nil:
		return "ALERT " + list + " (hook failed)"
	default:
		return "ALERT " + list
	}
}

// formatSpan renders a duration coarsely: 45s, 12m, 5h, 3d.
func formatSpan(d time.Duration) string {
	d = max(d, 0)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}
