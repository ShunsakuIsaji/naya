// Package execute runs one resolved operation and turns its output into a
// checked response (SPEC §7, §8).
package execute

import (
	"context"
	"errors"
	"runtime"
	"strconv"
	"time"

	"github.com/ShunsakuIsaji/naya/internal/config"
)

// Failure codes of SPEC §9 that arise after the input has been accepted.
const (
	Internal            = "INTERNAL_ERROR"
	UpstreamUnreachable = "UPSTREAM_UNREACHABLE"
	UpstreamError       = "UPSTREAM_ERROR"
	ExecutionFailed     = "EXECUTION_FAILED"
	OutputLimitExceeded = "OUTPUT_LIMIT_EXCEEDED"
	ExtractionFailed    = "EXTRACTION_FAILED"
	InvalidOutput       = "INVALID_OUTPUT"
	Timeout             = "EXECUTION_TIMEOUT"
	Canceled            = "CANCELED" // logged only
)

// ErrShutdown is the cancellation cause when naya itself is stopping.
var ErrShutdown = errors.New("shutting down")

// Error is a classified failure. It deliberately has no room for the
// underlying error, whose text may contain input or upstream data.
type Error struct {
	Code    string
	Details map[string]any
}

func fail(code string) *Error { return &Error{Code: code} }

// Result describes one execution. Everything but Body is also set on failure,
// for logging.
type Result struct {
	Body           []byte // the response, valid only without an Error
	OutputBytes    int    // size of the raw output that was read
	ExitCode       *int
	UpstreamStatus int
	Stderr         []byte // head of stderr, only if the process failed
	// Processing is nil if the executor failed.
	Processing *Processing
}

// Processing is the handling of the raw output, which can outlast Run.
type Processing struct {
	Done  chan struct{} // closed when it has ended
	Panic []string      // code locations if it panicked; readable once Done is closed
}

// Run executes o once with validated values and processes the output.
func Run(ctx context.Context, c *config.Config, o *config.Operation, values map[string]string) (Result, *Error) {
	var res Result
	body, err := run(ctx, c, o, values, &res)
	// Once the context ends, any other failure is just a consequence of it.
	if e := interrupted(ctx); e != nil {
		return res, e
	}
	if err != nil {
		return res, err
	}
	res.Body = body
	return res, nil
}

func run(ctx context.Context, c *config.Config, o *config.Operation, values map[string]string, res *Result) ([]byte, *Error) {
	if ctx.Err() != nil {
		return nil, fail(Internal) // replaced by Run
	}
	var raw []byte
	var err *Error
	if o.HTTP != nil {
		raw, err = runHTTP(ctx, o.HTTP, o.Response.MaxBytes, values, res)
	} else {
		raw, err = runCLI(ctx, o.CLI, o.Response.MaxBytes, values, res)
	}
	res.OutputBytes = len(raw)
	if err != nil {
		return nil, err
	}

	// Single steps of the extraction and of the standard library cannot be
	// interrupted, so they must not keep the caller past the deadline.
	type outcome struct {
		body []byte
		err  *Error
	}
	result := make(chan outcome, 1)
	p := &Processing{Done: make(chan struct{})}
	res.Processing = p
	go func() {
		defer close(p.Done)
		defer func() {
			if recover() != nil {
				p.Panic = PanicLocations()
				result <- outcome{err: fail(Internal)}
			}
		}()
		body, err := process(ctx, c, o, raw)
		result <- outcome{body: body, err: err}
	}()
	select {
	case r := <-result:
		<-p.Done // imminent; callers may rely on Done being closed
		return r.body, r.err
	case <-ctx.Done():
		return nil, fail(Internal) // replaced by Run
	}
}

// PanicLocations describes where a panic happened. It must be called by the
// deferred function that recovered. The panic value is not included because it
// may contain anything.
func PanicLocations() []string {
	var pcs [32]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs[:])])
	var at []string
	for {
		f, more := frames.Next()
		at = append(at, f.Function+":"+strconv.Itoa(f.Line))
		if !more {
			return at
		}
	}
}

// interrupted returns nil if ctx has not ended. The deadline is compared with
// the clock as well, because the standard library also applies it to sockets,
// where it can expire shortly before ctx itself does.
func interrupted(ctx context.Context) *Error {
	deadline, ok := ctx.Deadline()
	switch err := ctx.Err(); {
	case err == nil && ok && !time.Now().Before(deadline):
		return fail(Timeout)
	case err == nil:
		return nil
	case errors.Is(err, context.DeadlineExceeded):
		return fail(Timeout)
	case errors.Is(context.Cause(ctx), ErrShutdown):
		return fail(Internal)
	default:
		return fail(Canceled)
	}
}
