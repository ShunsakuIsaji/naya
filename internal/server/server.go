// Package server exposes the configured operations over HTTP (SPEC §5, §6,
// §9, §10.2, §11, §14).
package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"log"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ShunsakuIsaji/naya/internal/config"
	"github.com/ShunsakuIsaji/naya/internal/execute"
)

const (
	shutdownGrace = 10 * time.Second
	// killGrace lets canceled operations kill their processes and answer.
	killGrace     = 2 * time.Second
	headerTimeout = 5 * time.Second
	writeTimeout  = 10 * time.Second
	// bodyTimeout bounds the wait for a body, which is never used.
	bodyTimeout = time.Second
	// net/http allows 4 KiB on top of MaxHeaderBytes, for 32 KiB in total.
	maxHeaderBytes = 28 << 10
	// The whole captured stderr is searched for secrets, but only this much
	// is logged, so a secret cut off at the end cannot slip through.
	debugStderr = 4 << 10
)

type Server struct {
	cfg     *config.Config
	log     *slog.Logger
	debug   bool
	openapi []byte
	slots   chan struct{}
	hosts   map[string]bool // allowed Host values, nil if not on loopback
}

// New prepares a server for a configuration whose environment is resolved.
func New(cfg *config.Config, log *slog.Logger, debug bool) (*Server, error) {
	doc, err := OpenAPI(cfg)
	if err != nil {
		return nil, err
	}
	s := &Server{cfg: cfg, log: log, debug: debug, openapi: doc, slots: make(chan struct{}, cfg.MaxConcurrency)}
	if cfg.Loopback {
		// Checked from the start, so that using s as a plain handler does not
		// skip the check.
		_, port, _ := net.SplitHostPort(cfg.Listen)
		n, _ := strconv.Atoi(port)
		s.allowHosts(n)
	}
	return s, nil
}

func (s *Server) allowHosts(port int) {
	s.hosts = map[string]bool{}
	for _, h := range []string{"127.0.0.1", "localhost", "[::1]"} {
		s.hosts[h+":"+strconv.Itoa(port)] = true
		if port == 80 { // clients omit the default port
			s.hosts[h] = true
		}
	}
}

// Run listens and serves until ctx ends, then shuts down gracefully.
func (s *Server) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return err
	}
	addr := ln.Addr().(*net.TCPAddr)
	if s.cfg.Loopback {
		if !addr.IP.IsLoopback() {
			ln.Close()
			return errors.New("localhost does not resolve to a loopback address")
		}
		s.allowHosts(addr.Port) // differs from the configuration for port 0
	}

	base, kill := context.WithCancelCause(context.Background())
	defer kill(nil)
	srv := &http.Server{
		Handler:                      s,
		ReadHeaderTimeout:            headerTimeout,
		IdleTimeout:                  time.Minute,
		MaxHeaderBytes:               maxHeaderBytes,
		DisableGeneralOptionsHandler: true,
		BaseContext:                  func(net.Listener) context.Context { return base },
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, clientConnKey{}, c)
		},
		ErrorLog: log.New(fixedLog{s.log}, "", 0),
		ConnState: func(c net.Conn, state http.ConnState) {
			// The write deadline of one response must not affect the next.
			if state == http.StateIdle {
				c.SetWriteDeadline(time.Time{})
			}
		},
	}
	s.log.Info("listening", "address", s.cfg.ForLog(addr.String()), "ambient_operations", s.cfg.AmbientOperations(), "commands", s.cfg.CommandPaths())

	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(clientListener{ln.(*net.TCPListener)}) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}

	s.log.Info("shutting down")
	grace, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if srv.Shutdown(grace) != nil {
		s.log.Warn("stopping the remaining operations")
		kill(execute.ErrShutdown)
		last, cancel := context.WithTimeout(context.Background(), killGrace)
		defer cancel()
		srv.Shutdown(last)
		srv.Close()
	}
	s.log.Info("stopped")
	return nil
}

// fixedLog drops the text of net/http messages, which can quote requests.
type fixedLog struct{ log *slog.Logger }

func (l fixedLog) Write(p []byte) (int, error) {
	l.log.Warn("http server error")
	return len(p), nil
}

// record collects what is logged about a request.
type record struct {
	operation string
	result    execute.Result
	slot      bool // a concurrency slot is held
	// ending is the connection if it cannot be used for another request.
	ending *clientConn
}

// release gives the slot back once processing has ended, which can be after
// the request was answered, and reports a panic in it.
func (s *Server) release(id string, rec *record) {
	if !rec.slot {
		return
	}
	rec.slot = false
	p := rec.result.Processing
	if p == nil {
		<-s.slots
		return
	}
	finish := func() {
		<-p.Done
		if p.Panic != nil {
			s.log.Error("panic", "request_id", id, "stack", p.Panic)
		}
		<-s.slots
	}
	select {
	case <-p.Done:
		finish()
	default:
		go finish()
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	h := w.Header()
	if hasBody(r) {
		// The body is never read; do not wait for a slow sender either.
		h.Set("Connection", "close")
		http.NewResponseController(w).SetReadDeadline(start.Add(bodyTimeout))
	}
	if !supportedExpect(r) {
		// The same answer as net/http gives if it notices.
		h.Set("Connection", "close")
		w.WriteHeader(http.StatusExpectationFailed)
		return
	}
	id := requestID()
	h.Set("X-Request-Id", id)

	var rec record
	defer s.release(id, &rec)
	body, fault := s.guard(r, start, id, &rec)
	s.logRequest(id, start, &rec, fault)

	status := http.StatusOK
	if fault != nil {
		if fault.Code == execute.Canceled {
			// Returning normally would send an empty 200 to a client that
			// has only closed its sending side.
			panic(http.ErrAbortHandler)
		}
		kind := kindOf(fault.Code)
		status = kind.status
		e := object{"code": kind.code, "message": kind.message, "request_id": id}
		if fault.Details != nil {
			e["details"] = fault.Details
		}
		body, _ = execute.Marshal(object{"error": e})
		switch status {
		case http.StatusUnauthorized:
			h.Set("WWW-Authenticate", "Bearer")
		case http.StatusMethodNotAllowed:
			h.Set("Allow", http.MethodGet)
		}
	}
	if rec.ending != nil {
		h.Set("Connection", "close")
	}
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	rc := http.NewResponseController(w)
	rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	w.WriteHeader(status)
	// The slot is held while a slow client keeps the response in memory, but
	// released before the last byte: a client that has the whole response can
	// rely on the slot being free.
	if rec.slot {
		last := len(body) - 1
		if _, err := w.Write(body[:last]); err != nil {
			return
		}
		if err := rc.Flush(); err != nil {
			return
		}
		s.release(id, &rec)
		body = body[last:]
	}
	w.Write(body)
	if rec.ending != nil {
		// The slot no longer accounts for the memory of the response, and the
		// client can hold up what follows.
		rec.result, body = execute.Result{}, nil
		if rc.Flush() == nil {
			rec.ending.linger()
		}
	}
}

// supportedExpect reports whether 100-continue is all that the client expects.
// net/http looks only at the first Expect line, and only for that word in it.
func supportedExpect(r *http.Request) bool {
	for _, line := range r.Header["Expect"] {
		for v := range strings.SplitSeq(line, ",") {
			v = strings.Trim(v, " \t")
			if v != "" && !strings.EqualFold(v, "100-continue") {
				return false
			}
		}
	}
	return true
}

// guard turns a panic into an internal error. The panic value may contain
// anything, so only code locations are logged.
func (s *Server) guard(r *http.Request, start time.Time, id string, rec *record) (body []byte, fault *execute.Error) {
	defer func() {
		if recover() == nil {
			return
		}
		body, fault = nil, &execute.Error{Code: execute.Internal}
		s.log.Error("panic", "request_id", id, "stack", execute.PanicLocations())
	}()
	return s.handle(r, start, rec)
}

// handle follows the lifecycle of SPEC §6.
func (s *Server) handle(r *http.Request, start time.Time, rec *record) ([]byte, *execute.Error) {
	if !s.trustedOrigin(r) {
		return nil, &execute.Error{Code: forbidden}
	}
	if !s.authenticated(r) {
		return nil, &execute.Error{Code: unauthorized}
	}
	path := rawPath(r.URL)
	op, vars := match(s.cfg.Operations, path)
	if op == nil && path != config.OpenAPIPath {
		return nil, &execute.Error{Code: notFound}
	}
	if op != nil {
		rec.operation = op.ID
	}
	if r.Method != http.MethodGet {
		return nil, &execute.Error{Code: methodNotAllowed}
	}
	if op == nil {
		if hasBody(r) {
			return nil, invalid("", "body")
		}
		if r.URL.RawQuery != "" {
			return nil, invalid("", "additionalProperties")
		}
		return s.openapi, nil
	}
	values, fault := decodeInput(op, vars, r)
	if fault != nil {
		return nil, fault
	}
	select {
	case s.slots <- struct{}{}:
		rec.slot = true
	default:
		return nil, &execute.Error{Code: overloaded}
	}
	ctx, cancel := context.WithDeadline(r.Context(), start.Add(op.Timeout))
	defer cancel()
	if c, ok := ctx.Value(clientConnKey{}).(*clientConn); ok {
		c.watch(cancel)
		defer func() {
			if c.unwatch() {
				rec.ending = c
			}
		}()
	}
	rec.result, fault = execute.Run(ctx, s.cfg, op, values)
	return rec.result.Body, fault
}

// trustedOrigin rejects requests made by web pages, including those that
// reach a loopback address through DNS rebinding.
func (s *Server) trustedOrigin(r *http.Request) bool {
	if _, ok := r.Header["Origin"]; ok {
		return false
	}
	for _, v := range r.Header["Sec-Fetch-Site"] {
		if v != "none" {
			return false
		}
	}
	return s.hosts == nil || s.hosts[strings.ToLower(r.Host)]
}

func (s *Server) authenticated(r *http.Request) bool {
	if s.cfg.Token == nil {
		return true
	}
	h := r.Header["Authorization"]
	if len(h) != 1 {
		return false
	}
	scheme, token, _ := strings.Cut(h[0], " ")
	// Hashing makes the comparison independent of the token's length.
	got, want := sha256.Sum256([]byte(token)), sha256.Sum256([]byte(s.cfg.Token.Value))
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1 && strings.EqualFold(scheme, "Bearer")
}

func (s *Server) logRequest(id string, start time.Time, rec *record, fault *execute.Error) {
	res := rec.result
	attrs := []any{
		"request_id", id,
		"duration_ms", time.Since(start).Milliseconds(),
		"success", fault == nil,
		"output_bytes", res.OutputBytes,
	}
	if rec.operation != "" {
		attrs = append(attrs, "operation_id", rec.operation)
	}
	if fault != nil {
		attrs = append(attrs, "error_code", fault.Code)
	}
	if res.ExitCode != nil {
		attrs = append(attrs, "exit_code", *res.ExitCode)
	}
	if res.UpstreamStatus != 0 {
		attrs = append(attrs, "upstream_status", res.UpstreamStatus)
	}
	if s.debug && len(res.Stderr) > 0 {
		head := string(res.Stderr[:min(len(res.Stderr), debugStderr)])
		if s.cfg.LogShowsSecret(string(res.Stderr)) || s.cfg.LogShowsSecret(head) {
			attrs = append(attrs, "stderr_withheld", true)
		} else {
			attrs = append(attrs, "stderr", head)
		}
	}
	s.log.Info("request", attrs...)
}

func requestID() string {
	var b [16]byte
	rand.Read(b[:]) // never fails
	return hex.EncodeToString(b[:])
}
