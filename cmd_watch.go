package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dan2756/sizewatch/internal/units"
)

func (a *app) watch(ctx context.Context, args []string) error {
	fs := newFlagSet("watch", "PATH... [flags]",
		"Measure each path every interval, record the samples in the history and\n"+
			"run the hook when a trigger fires. Stops on Ctrl-C or SIGTERM.")
	var mf measureFlags
	mf.register(fs)
	var tf triggerFlags
	tf.register(fs)
	var hf historyFlags
	hf.register(fs)
	hf.registerKeep(fs)
	interval := durationValue(5 * time.Minute)
	fs.Var(&interval, "interval", "`DURATION` between samples, e.g. 30s, 5m, 1h")
	quiet := fs.Bool("quiet", false, "print only alerts and problems")
	paths, err := a.parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		return usagef("watch", "missing PATH")
	}
	if interval <= 0 {
		return usagef("watch", "--interval must be positive")
	}
	if paths, err = absPaths(paths); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	m, err := a.newMonitor(&mf, &tf, &hf)
	if err != nil {
		return err
	}
	if !*quiet {
		fmt.Fprintf(a.stderr, "sizewatch: watching %d %s every %s, history in %s\n",
			len(paths), plural(int64(len(paths)), "path", "paths"), units.FormatDuration(time.Duration(interval)), m.store.Path())
	}

	var compacted time.Time
	for {
		roundStart := a.now()
		outs, err := m.round(ctx, paths)
		// Stopping mid-round still measured some paths. Show that round
		// before leaving; once does the same. Ctrl-C itself is not a failure.
		stopped := ctx.Err() != nil
		if !stopped {
			if now := a.now(); now.Sub(compacted) >= time.Hour {
				m.compact(time.Duration(hf.keep))
				compacted = now
			}
		}
		m.problems(outs)
		if terr := m.table(outs, a.now().Format("2006-01-02 15:04:05"), *quiet); terr != nil {
			return terr
		}
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			// Most likely a full or read-only disk; keep watching.
			a.errorf("%v", err)
		}
		if stopped {
			return nil
		}
		delay := waitAfterRound(time.Duration(interval), a.now().Sub(roundStart))
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

// waitAfterRound is how long to pause after a round so the next one starts
// at least interval after this one did. A round that overran the interval
// is followed at once, and the one after that waits a full interval. A
// ticker instead keeps a catch-up tick, so the round after a slow one can
// be followed almost immediately by another.
func waitAfterRound(interval, elapsed time.Duration) time.Duration {
	if elapsed < 0 {
		elapsed = 0
	}
	if elapsed >= interval {
		return 0
	}
	return interval - elapsed
}

func plural(n int64, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
