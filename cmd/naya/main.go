// Command naya is a contract-first tool gateway. See SPEC.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/ShunsakuIsaji/naya/internal/config"
	"github.com/ShunsakuIsaji/naya/internal/server"
)

const usage = `Usage:
  naya validate -c naya.yaml [--check-env]
  naya openapi -c naya.yaml
  naya serve -c naya.yaml [--debug]
`

const (
	exitOK = iota
	exitConfig
	exitUsage
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	// net/http reports some client-side problems, quoting upstream data,
	// through the global logger.
	log.SetOutput(io.Discard)

	misuse := func(format string, args ...any) int {
		fmt.Fprintf(stderr, "naya: "+format+"\n\n%s", append(args, usage)...)
		return exitUsage
	}
	if len(args) == 0 {
		return misuse("missing command")
	}
	command := args[0]
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	file := fs.String("c", "", "")
	var checkEnv, debug bool
	switch command {
	case "validate":
		fs.BoolVar(&checkEnv, "check-env", false, "")
	case "openapi":
	case "serve":
		fs.BoolVar(&debug, "debug", false, "")
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, usage)
		return exitOK
	default:
		return misuse("unknown command %q", command)
	}
	if err := fs.Parse(args[1:]); errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(stdout, usage)
		return exitOK
	} else if err != nil {
		return misuse("%v", err)
	}
	if fs.NArg() > 0 {
		return misuse("unexpected argument %q", fs.Arg(0))
	}
	if *file == "" {
		return misuse("-c is required")
	}

	if command == "serve" {
		return serve(*file, debug, slog.New(slog.NewJSONHandler(stderr, nil)))
	}
	cfg, err := config.Load(*file)
	if err == nil && checkEnv {
		err = cfg.ResolveEnv(os.LookupEnv)
	}
	var doc []byte
	if err == nil {
		doc, err = server.OpenAPI(cfg)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitConfig
	}
	if command == "openapi" {
		if _, err := stdout.Write(doc); err != nil {
			fmt.Fprintln(stderr, err)
			return exitConfig
		}
		return exitOK
	}
	fmt.Fprintf(stdout, "%s: valid, %d operation(s)\n", *file, len(cfg.Operations))
	if ids := cfg.AmbientOperations(); len(ids) > 0 {
		fmt.Fprintln(stdout, "operations that depend on ambient credentials:")
		for _, id := range ids {
			fmt.Fprintln(stdout, "  - "+id)
		}
	}
	return exitOK
}

func serve(file string, debug bool, log *slog.Logger) int {
	// From here on signals stop the server; they never kill naya before it
	// has cleaned up its child processes.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	// Losing the reader of the log must not kill naya. Unlike Ignore, Notify
	// is not inherited by child processes.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)

	cfg, err := config.Load(file)
	if err == nil {
		err = cfg.ResolveEnv(os.LookupEnv)
	}
	var srv *server.Server
	if err == nil {
		srv, err = server.New(cfg, log, debug)
	}
	if err == nil {
		err = srv.Run(ctx)
	}
	if err == nil {
		return exitOK
	}
	var list config.Errors
	if !errors.As(err, &list) {
		list = config.Errors{err}
	}
	for _, e := range list {
		if cfg != nil {
			e = cfg.Withhold(e)
		}
		log.Error("startup failed", "error", e.Error())
	}
	return exitConfig
}
