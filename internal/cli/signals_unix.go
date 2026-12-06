//go:build unix

package cli

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

func shutdownSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}
}

// watchHangup cancels the returned context on SIGHUP so interactive sessions
// can flush state and exit without clearing their OSC 7577 record.
func watchHangup(parent context.Context) (context.Context, func()) {
	return signal.NotifyContext(parent, syscall.SIGHUP)
}

// watchContinue runs onContinue whenever the process resumes after SIGTSTP/SIGSTOP.
func watchContinue(ctx context.Context, onContinue func()) func() {
	if onContinue == nil {
		return func() {}
	}
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGCONT)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-ch:
				onContinue()
			case <-done:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
	}
}
