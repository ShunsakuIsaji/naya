package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ResolveEnv reads secrets and variables and pins executables to absolute
// paths. Error messages name variables but never show their values.
func (c *Config) ResolveEnv(lookup func(string) (string, bool)) error {
	var errs Errors
	c.secrets = nil
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("%s: %s", c.file, fmt.Sprintf(format, args...)))
	}
	secret := func(where string, s *Secret, min int, header bool) {
		v, _ := lookup(s.Env)
		if len(strings.TrimSpace(v)) >= minSecretLen {
			c.addSecret(v) // even if refused below, so that no error shows it
		}
		switch {
		case v == "":
			fail("%s: environment variable %s is not set", where, s.Env)
		case strings.TrimSpace(v) == "":
			fail("%s: the value of %s is blank", where, s.Env)
		case len(strings.TrimSpace(v)) < min:
			fail("%s: the value of %s is too short (at least %d bytes without surrounding spaces)", where, s.Env, min)
		case header && (controlChars.MatchString(v) || strings.TrimSpace(v) != v):
			fail("%s: the value of %s cannot be sent as an HTTP header (control characters or surrounding spaces)", where, s.Env)
		}
		s.Value = v
	}
	if c.Token != nil {
		secret("server.auth", c.Token, minTokenLen, true)
	}
	for _, o := range c.Operations {
		if o.HTTP != nil && o.HTTP.Credential != nil {
			secret(o.ID, o.HTTP.Credential, minSecretLen, true)
		}
		if o.CLI == nil {
			continue
		}
		cli := o.CLI
		path, problem := resolveCommand(cli)
		if problem != "" {
			fail("%s: command %q %s", o.ID, cli.Command, problem)
		}
		cli.Path = path

		env, err := baseEnv(cli.Ambient, lookup)
		if err != nil {
			fail("%s: the environment of the command could not be determined", o.ID)
		}
		for i, e := range cli.Env {
			same := func(other EnvVar) bool { return sameEnvName(other.Name, e.Name) }
			if slices.ContainsFunc(cli.Env[:i], same) {
				fail("%s: cli.env: %s is set twice, as names are not case-sensitive", o.ID, e.Name)
			}
			if slices.ContainsFunc(reservedEnv, func(name string) bool { return sameEnvName(name, e.Name) }) {
				fail("%s: cli.env: %s is controlled by naya and cannot be set", o.ID, e.Name)
			}
			v := e.Value
			if e.Secret != nil {
				secret(o.ID, e.Secret, minSecretLen, false)
				v = e.Secret.Value
			} else if e.FromEnv != "" {
				var ok bool
				if v, ok = lookup(e.FromEnv); !ok {
					fail("%s: environment variable %s is not set", o.ID, e.FromEnv)
				}
			}
			if at := slices.IndexFunc(env, same); at >= 0 {
				env[at].Value = v
			} else {
				env = append(env, EnvVar{Name: e.Name, Value: v})
			}
		}
		// Never nil: os/exec would then inherit the whole environment.
		cli.Environ = []string{}
		for _, e := range env {
			cli.Environ = append(cli.Environ, e.Name+"="+e.Value)
		}
	}
	if len(errs) == 0 {
		return nil
	}
	// The configuration may repeat a secret, for example in a path. This is
	// checked last because an error can precede the secret it shows.
	for i, err := range errs {
		errs[i] = c.Withhold(err)
	}
	return errs
}

// present returns the named variables that exist in naya's environment.
func present(lookup func(string) (string, bool), names ...string) []EnvVar {
	var env []EnvVar
	for _, k := range names {
		if v, ok := lookup(k); ok {
			env = append(env, EnvVar{Name: k, Value: v})
		}
	}
	return env
}

// Withhold replaces a startup error whose text shows a managed secret.
func (c *Config) Withhold(err error) error {
	if c.showsSecret(err.Error()) {
		return errors.New("an error message is withheld because it contains the value of a secret_env variable")
	}
	return err
}

// ForLog returns text for the startup log, or a note if it shows a secret.
func (c *Config) ForLog(text string) string {
	if c.LogShowsSecret(text) {
		return "(withheld: contains a secret)"
	}
	return text
}

// addSecret registers a value for ContainsSecret. Tools and HTTP often strip
// surrounding space, so the trimmed value counts as the secret too.
func (c *Config) addSecret(v string) {
	c.secrets = append(c.secrets, v)
	if t := strings.TrimSpace(v); t != v && len(t) >= minSecretLen {
		c.secrets = append(c.secrets, t)
	}
}

// showsSecret is ContainsSecret for a message that may quote values with %q.
func (c *Config) showsSecret(msg string) bool {
	for _, x := range c.secrets {
		q := strconv.Quote(x)
		if strings.Contains(msg, q[1:len(q)-1]) {
			return true
		}
	}
	return c.LogShowsSecret(msg)
}

// LogShowsSecret is ContainsSecret for text that is to be logged. Escaping it
// for the log can produce a secret that contains a backslash.
func (c *Config) LogShowsSecret(text string) bool {
	var line bytes.Buffer
	slog.NewJSONHandler(&line, nil).Handle(context.Background(), slog.NewRecord(time.Time{}, 0, text, 0))
	return c.ContainsSecret(text) || c.ContainsSecret(line.String())
}

// ContainsSecret reports whether s contains a managed secret verbatim.
func (c *Config) ContainsSecret(s string) bool {
	for _, x := range c.secrets {
		if strings.Contains(s, x) {
			return true
		}
	}
	return false
}
