package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dan2756/sizewatch/internal/history"
	"github.com/dan2756/sizewatch/internal/trigger"
)

// cli runs sizewatch in-process with a fixed clock.
type cli struct {
	t       *testing.T
	now     time.Time
	history string
}

func newCLI(t *testing.T) *cli {
	t.Helper()
	return &cli{
		t:       t,
		now:     time.Date(2026, 8, 17, 22, 0, 0, 0, time.UTC),
		history: filepath.Join(t.TempDir(), "state", "history.jsonl"),
	}
}

func (c *cli) run(args ...string) (stdout, stderr string, code int) {
	c.t.Helper()
	var out, errb bytes.Buffer
	a := &app{stdout: &out, stderr: &errb, now: func() time.Time { return c.now }}
	if len(args) > 0 && args[0] != "du" {
		args = append(args, "--history", c.history)
	}
	code = a.run(context.Background(), args)
	return out.String(), errb.String(), code
}

func (c *cli) runJSON(v any, args ...string) {
	c.t.Helper()
	out, errOut, code := c.run(append(args, "--json")...)
	if code != 0 {
		c.t.Fatalf("sizewatch %v: exit %d\nstdout: %s\nstderr: %s", args, code, out, errOut)
	}
	if err := json.Unmarshal([]byte(out), v); err != nil {
		c.t.Fatalf("sizewatch %v: bad JSON %q: %v", args, out, err)
	}
}

func write(t *testing.T, path string, n int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte{'x'}, n), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWaitAfterRound(t *testing.T) {
	interval := 5 * time.Minute
	tests := []struct {
		elapsed time.Duration
		want    time.Duration
	}{
		{0, interval},
		{time.Second, interval - time.Second},
		{interval, 0},
		{interval + 4*time.Minute + 50*time.Second, 0},
		{-time.Second, interval},
	}
	for _, tt := range tests {
		if got := waitAfterRound(interval, tt.elapsed); got != tt.want {
			t.Errorf("waitAfterRound(%v, %v) = %v, want %v", interval, tt.elapsed, got, tt.want)
		}
	}
}

func TestOnceSpikeRunsHook(t *testing.T) {
	c := newCLI(t)
	dir := filepath.Join(t.TempDir(), "downloads")
	write(t, filepath.Join(dir, "a"), 1000)
	hookOut := filepath.Join(t.TempDir(), "hook.txt")
	hook := `printf '%s|%s|%s' "$SIZEWATCH_REASON" "$SIZEWATCH_PATH" "$SIZEWATCH_PREV_BYTES" > ` + hookOut

	var first []outcomeJSON
	c.runJSON(&first, "once", dir, "--apparent", "--spike", "500KB", "--hook", hook)
	if len(first) != 1 || first[0].PrevBytes != nil || len(first[0].Reasons) != 0 || first[0].Path != dir {
		t.Fatalf("first once = %+v", first)
	}
	if _, err := os.Stat(hookOut); err == nil {
		t.Fatal("hook ran on the first sample")
	}

	write(t, filepath.Join(dir, "b"), 600_000)
	c.now = c.now.Add(5 * time.Minute)
	var second []outcomeJSON
	c.runJSON(&second, "once", dir, "--apparent", "--spike", "500KB", "--hook", hook)
	o := second[0]
	if o.PrevBytes == nil || *o.PrevBytes != first[0].Bytes || o.DeltaBytes < 600_000 {
		t.Errorf("second once = %+v", o)
	}
	if len(o.Reasons) != 1 || o.Reasons[0] != "spike" || o.Alert != "fired" {
		t.Errorf("reasons = %v, alert = %q; want [spike] fired", o.Reasons, o.Alert)
	}
	got, err := os.ReadFile(hookOut)
	if err != nil {
		t.Fatalf("hook did not run: %v", err)
	}
	if want := "spike|" + dir + "|" + jsonInt(first[0].Bytes); string(got) != want {
		t.Errorf("hook saw %q, want %q", got, want)
	}

	// Five minutes later it is still cooling down (default 30m), even
	// though this is a separate run.
	if err := os.Remove(hookOut); err != nil {
		t.Fatal(err)
	}
	c.now = c.now.Add(5 * time.Minute)
	write(t, filepath.Join(dir, "c"), 700_000)
	out, _, code := c.run("once", dir, "--apparent", "--spike", "500KB", "--hook", hook)
	if code != 0 || !strings.Contains(out, "spike (cooldown)") || !strings.Contains(out, "in 5m") {
		t.Errorf("once during cooldown (exit %d):\n%s", code, out)
	}
	if _, err := os.Stat(hookOut); err == nil {
		t.Error("hook ran during cooldown")
	}

	// Once the cooldown is over, it alerts again.
	c.now = c.now.Add(30 * time.Minute)
	write(t, filepath.Join(dir, "d"), 700_000)
	out, _, code = c.run("once", dir, "--apparent", "--spike", "500KB", "--hook", hook)
	if code != 0 || !strings.Contains(out, "ALERT spike") {
		t.Errorf("once after cooldown (exit %d):\n%s", code, out)
	}
	if _, err := os.Stat(hookOut); err != nil {
		t.Error("hook did not run after the cooldown")
	}
}

func TestOnceCooldownZero(t *testing.T) {
	c := newCLI(t)
	dir := t.TempDir()
	for i := range 3 {
		write(t, filepath.Join(dir, "f"+string(rune('0'+i))), 2000)
		var outs []outcomeJSON
		c.runJSON(&outs, "once", dir, "--apparent", "--max", "1KB", "--cooldown", "0")
		if outs[0].Alert != "fired" {
			t.Errorf("run %d: alert = %q, want fired", i, outs[0].Alert)
		}
		c.now = c.now.Add(time.Minute)
	}
}

func jsonInt(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestReport(t *testing.T) {
	c := newCLI(t)
	dir := t.TempDir()
	start := c.now
	for i := range 4 {
		write(t, filepath.Join(dir, "f"+string(rune('0'+i))), 10_000)
		c.run("once", dir, "--apparent", "--quiet")
		c.now = c.now.Add(30 * time.Minute)
	}

	var rep []reportJSON
	c.runJSON(&rep, "report")
	if len(rep) != 1 || rep[0].Path != dir || len(rep[0].Samples) != 4 {
		t.Fatalf("report = %+v", rep)
	}
	r := rep[0]
	if !r.Time.Equal(start.Add(90 * time.Minute)) {
		t.Errorf("latest time = %v", r.Time)
	}
	if ch, ok := r.Change["1h"].(float64); !ok || ch < 20_000 {
		t.Errorf("1h change = %v, want about 20000", r.Change["1h"])
	}
	if r.Change["24h"] != nil || r.Change["7d"] != nil {
		t.Errorf("24h/7d change = %v/%v, want null", r.Change["24h"], r.Change["7d"])
	}

	out, _, code := c.run("report", dir)
	if code != 0 || !strings.Contains(out, "TREND") || !strings.Contains(out, "▁") || !strings.Contains(out, "█") {
		t.Errorf("report table (exit %d):\n%s", code, out)
	}

	_, errOut, code := c.run("report", filepath.Join(dir, "elsewhere"))
	if code != exitError || !strings.Contains(errOut, "no history") {
		t.Errorf("report of unknown path: exit %d, stderr %q", code, errOut)
	}
}

func TestDuJSON(t *testing.T) {
	c := newCLI(t)
	dir := t.TempDir()
	write(t, filepath.Join(dir, "a"), 1234)
	write(t, filepath.Join(dir, "sub", "b"), 766)
	var res []duJSON
	c.runJSON(&res, "du", dir, "--apparent")
	if len(res) != 1 || res[0].Files != 2 || res[0].Dirs != 2 || res[0].Bytes < 2000 {
		t.Errorf("du = %+v", res)
	}
}

func TestExitCodes(t *testing.T) {
	c := newCLI(t)
	t.Setenv("SIZEWATCH_HISTORY", c.history)
	missing := filepath.Join(t.TempDir(), "missing")
	tests := []struct {
		args []string
		code int
	}{
		{nil, exitUsage},
		{[]string{"--version"}, exitOK},
		{[]string{"help"}, exitOK},
		{[]string{"frobnicate"}, exitUsage},
		{[]string{"du"}, exitUsage},
		{[]string{"du", "-h"}, exitOK},
		{[]string{"du", missing}, exitError},
		{[]string{"once", t.TempDir(), "--spike", "lots"}, exitUsage},
		{[]string{"once", t.TempDir(), "--spike", "0"}, exitUsage},
		{[]string{"once", t.TempDir(), "--max", "0B"}, exitUsage},
		{[]string{"once", t.TempDir(), "--spike-pct", "nan"}, exitUsage},
		{[]string{"once", missing}, exitError},
		{[]string{"watch", t.TempDir(), "--interval", "0"}, exitUsage},
	}
	for _, tt := range tests {
		var out, errb bytes.Buffer
		a := &app{stdout: &out, stderr: &errb, now: func() time.Time { return c.now }}
		if got := a.run(context.Background(), tt.args); got != tt.code {
			t.Errorf("sizewatch %q: exit %d, want %d (stderr %q)", tt.args, got, tt.code, errb.String())
		}
	}
}

func TestOnceCompactsHistory(t *testing.T) {
	c := newCLI(t)
	dir := t.TempDir()
	old := history.Open(c.history)
	var samples []history.Sample
	for h := 40 * 24; h > 0; h-- {
		samples = append(samples, history.Sample{Time: c.now.Add(-time.Duration(h) * time.Hour), Path: dir, Bytes: int64(h)})
	}
	if err := old.Append(samples...); err != nil {
		t.Fatal(err)
	}

	if _, errOut, code := c.run("once", dir, "--quiet", "--keep", "30d"); code != 0 {
		t.Fatalf("once: exit %d: %s", code, errOut)
	}
	got, err := old.Load()
	if err != nil {
		t.Fatal(err)
	}
	if want := 30*24 + 1; len(got) != want {
		t.Errorf("history has %d samples after once --keep 30d, want %d", len(got), want)
	}
	if oldest := c.now.Sub(got[0].Time); oldest > 30*24*time.Hour {
		t.Errorf("oldest sample is %v old", oldest)
	}
}

// TestOnceConcurrentCooldown checks that runs sharing a history don't lose
// each other's alert times when they save the cooldown at the same time.
func TestOnceConcurrentCooldown(t *testing.T) {
	for trial := range 5 {
		c := newCLI(t)
		const runs = 8
		var dirs []string
		for i := range runs {
			dirs = append(dirs, filepath.Join(t.TempDir(), fmt.Sprintf("p%d", i)))
			write(t, filepath.Join(dirs[i], "f"), 100)
		}
		var wg sync.WaitGroup
		for _, dir := range dirs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, errOut, code := c.run("once", dir, "--max", "1B", "--quiet"); code != 0 {
					t.Errorf("once %s: exit %d: %s", dir, code, errOut)
				}
			}()
		}
		wg.Wait()

		data, err := os.ReadFile(cooldownFile(c.history))
		if err != nil {
			t.Fatal(err)
		}
		var saved map[string]time.Time
		if err := json.Unmarshal(data, &saved); err != nil {
			t.Fatal(err)
		}
		if len(saved) != runs {
			t.Fatalf("trial %d: cooldown file holds %d of %d paths:\n%s", trial, len(saved), runs, data)
		}
	}
}

// cancelOnWrite cancels a context when written to. As a hook's stdout it
// stands in for a SIGTERM arriving while the hook runs. (It doesn't embed
// the buffer, whose ReadFrom would let io.Copy bypass Write.)
type cancelOnWrite struct {
	buf    bytes.Buffer
	cancel context.CancelFunc
}

func (w *cancelOnWrite) Write(p []byte) (int, error) {
	w.cancel()
	return w.buf.Write(p)
}

// TestStopMidRoundKeepsDonePaths checks that a round cut short after a
// path alerted still records that path's sample and alert time.
func TestStopMidRoundKeepsDonePaths(t *testing.T) {
	c := newCLI(t)
	a, b := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	write(t, filepath.Join(a, "f"), 100)
	write(t, filepath.Join(b, "f"), 100)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &cancelOnWrite{cancel: cancel}
	var errb bytes.Buffer
	app := &app{stdout: out, stderr: &errb, now: func() time.Time { return c.now }}
	app.run(ctx, []string{"once", a, b, "--max", "1B", "--hook", "echo hook ran", "--history", c.history})
	if ctx.Err() == nil {
		t.Fatalf("the hook did not run:\n%s%s", out.buf.String(), errb.String())
	}

	samples, err := history.Open(c.history).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 1 || samples[0].Path != a {
		t.Fatalf("history after the stopped round = %+v, want a's sample", samples)
	}
	c.now = c.now.Add(time.Minute)
	stdout, _, code := c.run("once", a, "--max", "1B", "--hook", "echo hook ran")
	if code != 0 || !strings.Contains(stdout, "max (cooldown)") || strings.Contains(stdout, "hook ran") {
		t.Errorf("once after the stopped round (exit %d):\n%s", code, stdout)
	}
}

// TestWatchStopPrintsFinishedPaths checks that Ctrl-C mid-round still shows
// the paths already measured. They are saved either way; hiding the lines
// made a stopped watch look like the round had not happened.
func TestWatchStopPrintsFinishedPaths(t *testing.T) {
	c := newCLI(t)
	keep := filepath.Join(t.TempDir(), "keep-me")
	drop := filepath.Join(t.TempDir(), "drop-me")
	write(t, filepath.Join(keep, "f"), 100)
	write(t, filepath.Join(drop, "f"), 100)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &cancelOnWrite{cancel: cancel}
	var errb bytes.Buffer
	app := &app{stdout: out, stderr: &errb, now: func() time.Time { return c.now }}

	done := make(chan int, 1)
	go func() {
		done <- app.run(ctx, []string{
			"watch", keep, drop, "--interval", "1h", "--quiet", "--max", "1B",
			"--hook", "echo hook ran", "--history", c.history,
		})
	}()
	var code int
	select {
	case code = <-done:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("watch did not stop after the hook ran")
	}
	if code != exitOK {
		t.Fatalf("watch exit %d, want 0\nstderr:\n%s\nstdout:\n%s", code, errb.String(), out.buf.String())
	}
	got := out.buf.String()
	if !strings.Contains(got, keep) || !strings.Contains(got, "ALERT max") {
		t.Fatalf("stopped watch hid the finished path:\n%s\nstderr:\n%s", got, errb.String())
	}
	if strings.Contains(got, drop) {
		t.Fatalf("printed a path that was not measured before the stop:\n%s", got)
	}

	samples, err := history.Open(c.history).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 1 || samples[0].Path != keep {
		t.Fatalf("history after the stopped watch = %+v, want %s", samples, keep)
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("no space left on device") }

// TestBaselineSurvivesHistoryWriteFailure checks that a sample whose write
// failed stays out of the baseline. watch keeps that baseline in memory, so
// advancing it anyway would hide a spike that straddles the failure.
func TestBaselineSurvivesHistoryWriteFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file mode")
	}
	c := newCLI(t)
	dir := t.TempDir()
	write(t, filepath.Join(dir, "a"), 1000)

	var stderr bytes.Buffer
	now := c.now
	a := &app{stdout: io.Discard, stderr: &stderr, now: func() time.Time { return now }}
	m, err := a.newMonitor(
		&measureFlags{apparent: true},
		&triggerFlags{spike: 500_000},
		&historyFlags{file: c.history},
	)
	if err != nil {
		t.Fatal(err)
	}

	first, err := m.round(context.Background(), []string{dir})
	if err != nil || len(first) != 1 || first[0].Sample.Bytes != 1000 {
		t.Fatalf("first round: %+v, %v", first, err)
	}

	// 400 KB is under the 500 KB spike, and the write is refused.
	write(t, filepath.Join(dir, "b"), 400_000)
	if err := os.Chmod(c.history, 0o444); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if _, err := m.round(context.Background(), []string{dir}); err == nil {
		t.Fatal("second round saved history that was mode 0444")
	}
	if err := os.Chmod(c.history, 0o644); err != nil {
		t.Fatal(err)
	}

	// Another 200 KB crosses 500 KB from the last saved sample, but not
	// from the sample the failed round measured.
	write(t, filepath.Join(dir, "c"), 200_000)
	now = now.Add(time.Minute)
	third, err := m.round(context.Background(), []string{dir})
	if err != nil {
		t.Fatalf("third round: %v\nstderr: %s", err, stderr.String())
	}
	if len(third) != 1 || third[0].Prev == nil || third[0].Prev.Bytes != 1000 || !third[0].fired() {
		t.Fatalf("third round = %+v, want a spike against the 1000-byte sample", third)
	}

	got, err := history.Open(c.history).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Bytes != 1000 || got[1].Bytes != third[0].Sample.Bytes {
		t.Fatalf("history = %+v, want the first sample and the third", got)
	}
}

// TestRunningWatchHonorsSharedCooldown checks that a watch, which keeps one
// monitor for the whole process, notices an alert another run saved to the
// shared cooldown file. The copy read at startup would otherwise let the
// hook run again inside the period.
func TestRunningWatchHonorsSharedCooldown(t *testing.T) {
	c := newCLI(t)
	dir := t.TempDir()
	write(t, filepath.Join(dir, "a"), 1000)

	var stderr bytes.Buffer
	now := c.now
	a := &app{stdout: io.Discard, stderr: &stderr, now: func() time.Time { return now }}
	m, err := a.newMonitor(
		&measureFlags{apparent: true},
		&triggerFlags{spike: 500_000, cooldown: durationValue(30 * time.Minute)},
		&historyFlags{file: c.history},
	)
	if err != nil {
		t.Fatal(err)
	}

	first, err := m.round(context.Background(), []string{dir})
	if err != nil || len(first) != 1 || first[0].fired() {
		t.Fatalf("first round = %+v, %v", first, err)
	}

	write(t, filepath.Join(dir, "b"), 600_000)
	now = now.Add(time.Minute)
	second, err := m.round(context.Background(), []string{dir})
	if err != nil || len(second) != 1 || !second[0].fired() {
		t.Fatalf("second round = %+v, %v\n%s", second, err, stderr.String())
	}

	// Another run alerts later. 30m after our own alert is long enough for
	// it to be recorded, and still inside the period when we sample again.
	file := cooldownFile(c.history)
	other, err := trigger.LoadCooldown(file, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !other.Allow(dir, now.Add(30*time.Minute)) {
		t.Fatal("other run was held back by our alert")
	}
	if err := other.Save(file, now.Add(30*time.Minute)); err != nil {
		t.Fatal(err)
	}

	write(t, filepath.Join(dir, "c"), 600_000)
	now = now.Add(39 * time.Minute) // 9m after the other run, 39m after ours
	third, err := m.round(context.Background(), []string{dir})
	if err != nil {
		t.Fatalf("third round: %v\n%s", err, stderr.String())
	}
	if len(third) != 1 || !third[0].Cooldown || third[0].fired() {
		t.Fatalf("third round = %+v, want the spike held by the other run's cooldown", third)
	}

	write(t, filepath.Join(dir, "d"), 600_000)
	now = now.Add(30 * time.Minute)
	fourth, err := m.round(context.Background(), []string{dir})
	if err != nil {
		t.Fatal(err)
	}
	if len(fourth) != 1 || !fourth[0].fired() {
		t.Fatalf("fourth round = %+v, want an alert once that cooldown has passed", fourth)
	}
}

// TestRateUsesExactSampleGap checks that --rate divides by the real time
// between samples. Rounding both timestamps down to a second turns a 60.8s
// gap into 60s (a growth under the rate looks over it) and a 59.2s gap into
// 60s (a growth over the rate looks under it).
func TestRateUsesExactSampleGap(t *testing.T) {
	c := newCLI(t)
	dir := t.TempDir()
	write(t, filepath.Join(dir, "a"), 1000)
	c.now = time.Date(2026, 8, 17, 22, 0, 0, int(100*time.Millisecond), time.UTC)
	if _, errOut, code := c.run("once", dir, "--apparent", "--quiet", "--rate", "1KB/s"); code != 0 {
		t.Fatalf("first once: exit %d: %s", code, errOut)
	}

	// 60400 bytes in 60.8s is 993 B/s, under 1KB/s. As 60s it would be 1007 B/s.
	write(t, filepath.Join(dir, "b"), 60400)
	c.now = c.now.Add(60*time.Second + 800*time.Millisecond)
	var under []outcomeJSON
	c.runJSON(&under, "once", dir, "--apparent", "--rate", "1KB/s")
	if under[0].Alert != "" || len(under[0].Reasons) != 0 {
		t.Fatalf("60.8s gap of 60400 bytes is under 1KB/s, got %+v", under[0])
	}

	c = newCLI(t)
	dir = t.TempDir()
	write(t, filepath.Join(dir, "a"), 1000)
	c.now = time.Date(2026, 8, 17, 22, 0, 0, int(900*time.Millisecond), time.UTC)
	if _, errOut, code := c.run("once", dir, "--apparent", "--quiet", "--rate", "1KB/s"); code != 0 {
		t.Fatalf("first once: exit %d: %s", code, errOut)
	}

	// 59600 bytes in 59.2s is 1007 B/s, over 1KB/s. As 60s it would be 993 B/s.
	write(t, filepath.Join(dir, "b"), 59600)
	c.now = c.now.Add(59*time.Second + 200*time.Millisecond)
	var over []outcomeJSON
	c.runJSON(&over, "once", dir, "--apparent", "--rate", "1KB/s")
	if over[0].Alert != "fired" || len(over[0].Reasons) != 1 || over[0].Reasons[0] != trigger.Rate {
		t.Fatalf("59.2s gap of 59600 bytes is over 1KB/s, got %+v", over[0])
	}
}

func TestEmptyPath(t *testing.T) {
	c := newCLI(t)
	out, errOut, code := c.run("du", "")
	if code != exitError || out != "" || !strings.Contains(errOut, "empty path") {
		t.Errorf("du of an empty path: exit %d, stdout %q, stderr %q", code, out, errOut)
	}

	out, errOut, code = c.run("once", "")
	if code != exitError || out != "" || !strings.Contains(errOut, "empty path") {
		t.Errorf("once of an empty path: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if _, err := os.Stat(c.history); err == nil {
		t.Error("once of an empty path wrote a history file")
	}

	out, errOut, code = c.run("report", "")
	if code != exitError || out != "" || !strings.Contains(errOut, "empty path") {
		t.Errorf("report of an empty path: exit %d, stdout %q, stderr %q", code, out, errOut)
	}

	dir := t.TempDir()
	write(t, filepath.Join(dir, "f"), 10)
	out, errOut, code = c.run("du", "--apparent", dir, "")
	if code != exitError || !strings.Contains(out, dir) || !strings.Contains(errOut, "empty path") {
		t.Errorf("du of a real path and an empty one: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
}

func TestDuWriteError(t *testing.T) {
	var errb bytes.Buffer
	a := &app{stdout: failWriter{}, stderr: &errb, now: time.Now}
	if code := a.run(context.Background(), []string{"du", t.TempDir()}); code != exitError || !strings.Contains(errb.String(), "no space") {
		t.Errorf("du to a failing stdout: exit %d, stderr %q", code, errb.String())
	}
}

// TestNonUTF8Path checks that a path the history can't store verbatim
// still finds its own samples and cooldown.
func TestNonUTF8Path(t *testing.T) {
	c := newCLI(t)
	dir := filepath.Join(t.TempDir(), "caf\xe9")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Skipf("file system rejects non-UTF-8 names: %v", err)
	}
	c.run("once", dir, "--apparent", "--quiet")

	write(t, filepath.Join(dir, "a"), 200_000)
	c.now = c.now.Add(5 * time.Minute)
	var outs []outcomeJSON
	c.runJSON(&outs, "once", dir, "--apparent", "--spike", "100KB")
	if len(outs) != 1 || outs[0].PrevBytes == nil || outs[0].Alert != "fired" {
		t.Fatalf("second once = %+v, want a spike against the first sample", outs)
	}

	write(t, filepath.Join(dir, "b"), 200_000)
	c.now = c.now.Add(5 * time.Minute)
	c.runJSON(&outs, "once", dir, "--apparent", "--spike", "100KB")
	if outs[0].Alert != "cooldown" {
		t.Errorf("third once: alert = %q, want cooldown", outs[0].Alert)
	}

	if out, errOut, code := c.run("report", dir); code != 0 || !strings.Contains(out, "TREND") {
		t.Errorf("report (exit %d): %s%s", code, out, errOut)
	}
}
