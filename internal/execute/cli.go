package execute

import (
	"context"
	"io"
	"os"
	"time"

	"github.com/ShunsakuIsaji/naya/internal/config"
)

const (
	maxStderr = 64 << 10
	// closeGrace is how long to wait for EOF or reaping after the kill.
	closeGrace = 200 * time.Millisecond
)

func runCLI(ctx context.Context, c *config.CLI, max int, values map[string]string, res *Result) ([]byte, *Error) {
	args := make([]string, len(c.Args))
	for i, a := range c.Args {
		args[i] = a.Expand(values)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, fail(ExecutionFailed)
	}
	defer outR.Close()
	errR, errW, err := os.Pipe()
	if err != nil {
		outW.Close()
		return nil, fail(ExecutionFailed)
	}
	defer errR.Close()

	p, err := start(c, args, outW, errW)
	outW.Close()
	errW.Close()
	if err != nil {
		return nil, fail(ExecutionFailed)
	}

	stdout, stderr := capture(outR, max), capture(errR, maxStderr)
	exited := make(chan struct{})
	go func() {
		p.waitExit()
		close(exited)
	}()

	select {
	case <-exited:
		// Descendants may still be writing, so the output is complete only at
		// EOF. The deadline in ctx bounds the wait.
		select {
		case <-stdout.done:
		case <-stdout.over:
		case <-ctx.Done():
		}
	case <-stdout.over:
	case <-ctx.Done():
	}
	finished, complete, over := closed(exited), closed(stdout.done), closed(stdout.over)

	p.kill()
	reaped := make(chan struct{})
	go func() {
		p.reap()
		close(reaped)
	}()
	for _, s := range []*stream{stdout, stderr} {
		// A process that left the group or job may still hold the pipe.
		wait(s.done, closeGrace)
		s.r.Close()
		<-s.done
	}
	wait(reaped, closeGrace)

	var failure *Error
	switch {
	case over:
		failure = fail(OutputLimitExceeded)
	case !finished || !closed(reaped):
		failure = fail(ExecutionFailed)
	default:
		code := p.exitCode()
		if code >= 0 {
			res.ExitCode = &code
		}
		if code != 0 {
			failure = fail(ExecutionFailed)
			if res.ExitCode != nil {
				failure.Details = map[string]any{"exit_code": *res.ExitCode}
			}
		} else if !complete {
			failure = fail(ExecutionFailed)
		}
	}
	if failure != nil {
		res.Stderr = stderr.data
	}
	return stdout.data, failure
}

// stream reads a pipe in the background. It keeps the first bytes and
// discards the rest so that the writer never blocks.
type stream struct {
	r    *os.File
	data []byte        // readable once done is closed
	over chan struct{} // closed when there is more than the limit
	done chan struct{} // closed at EOF or when r is closed
}

func capture(r *os.File, limit int) *stream {
	s := &stream{r: r, over: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		s.data, _ = io.ReadAll(io.LimitReader(r, int64(limit)))
		if n, _ := io.CopyN(io.Discard, r, 1); n == 1 {
			close(s.over)
			io.Copy(io.Discard, r)
		}
	}()
	return s
}

func closed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func wait(c <-chan struct{}, d time.Duration) {
	select {
	case <-c:
	case <-time.After(d):
	}
}
