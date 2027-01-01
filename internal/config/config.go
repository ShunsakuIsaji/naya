// Package config loads naya.yaml into a fully checked form (SPEC §3, §13).
package config

import (
	"encoding/json"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/itchyny/gojq"
	"go.yaml.in/yaml/v3"

	"github.com/ShunsakuIsaji/naya/internal/schema"
)

const (
	OpenAPIPath = "/openapi.json"

	maxTimeout      = 5 * time.Minute
	defaultMaxBytes = 1 << 20
	maxMaxBytes     = 16 << 20
	minSecretLen    = 8
	minTokenLen     = 16
)

var (
	operationID  = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	inputName    = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	envName      = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	headerName   = regexp.MustCompile(`^[A-Za-z0-9!#$%&'*+.^_|~-]+$`)
	routeLiteral = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)
	urlLiteral   = regexp.MustCompile(`^([A-Za-z0-9._~!$&'()*+,;=:@-]|%[0-9A-Fa-f]{2})+$`)
	routeVar     = regexp.MustCompile(`^\{([a-zA-Z_][a-zA-Z0-9_]*)\}$`)
	placeholder  = regexp.MustCompile(`\{\{([a-zA-Z_][a-zA-Z0-9_]*)\}\}`)
	controlChars = regexp.MustCompile(`[\x00-\x1f\x7f-\x9f]`)
	absolutePath = regexp.MustCompile(`^(/|\\\\|[A-Za-z]:[/\\])`)
)

// Secret is a value read through secret_env.
type Secret struct {
	Env   string
	Value string // set by ResolveEnv
}

type Config struct {
	Listen         string
	Loopback       bool
	Token          *Secret // nil for auth: none
	MaxConcurrency int
	Operations     []*Operation

	file    string
	secrets []string // texts that must not be disclosed, set by ResolveEnv
}

type Operation struct {
	ID          string
	Description string
	Route       []Segment
	Timeout     time.Duration
	Input       *schema.Schema // effective schema
	Output      *schema.Schema
	HTTP        *HTTP // exactly one of HTTP and CLI is set
	CLI         *CLI
	Response    Response
}

// RoutePath returns the route in OpenAPI notation.
func (o *Operation) RoutePath() string {
	var b strings.Builder
	for _, s := range o.Route {
		b.WriteByte('/')
		if s.Var != "" {
			b.WriteString("{" + s.Var + "}")
		} else {
			b.WriteString(s.Literal)
		}
	}
	return b.String()
}

// Segment is one path segment: either a literal or a variable.
type Segment struct{ Literal, Var string }

// Template is text with placeholders, expanded exactly once.
type Template []Segment

// Expand substitutes already validated and formatted values.
func (t Template) Expand(values map[string]string) string {
	var b strings.Builder
	for _, p := range t {
		if p.Var != "" {
			b.WriteString(values[p.Var])
		} else {
			b.WriteString(p.Literal)
		}
	}
	return b.String()
}

type HTTP struct {
	BaseURL string
	Path    []Segment // literals are already URL-encoded
	Query   []QueryParam
	Headers map[string]string
	// CredentialHeader is empty for credentials: none.
	CredentialHeader string
	CredentialPrefix string
	Credential       *Secret
}

type QueryParam struct {
	Name  string
	Value Template
}

type CLI struct {
	Command string
	Script  Script
	Path    string // absolute path, set by ResolveEnv
	Args    []Template
	Ambient bool
	Env     []EnvVar
	Environ []string // complete child environment, set by ResolveEnv
}

// EnvVar has exactly one source.
type EnvVar struct {
	Name    string
	Value   string
	FromEnv string
	Secret  *Secret
}

type Response struct {
	JSON        bool
	MaxBytes    int
	Extract     *gojq.Code
	EmptyAsNull bool
}

// Load reads the file and checks everything that does not depend on the
// environment.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(filepath.Base(path), data)
}

// Parse is Load for in-memory data.
func Parse(name string, data []byte) (*Config, error) {
	d := &decoder{file: name}
	root := d.parse(data)
	if root == nil {
		return nil, d.errs
	}
	c := d.config(root)
	if len(d.errs) > 0 {
		return nil, d.errs
	}
	c.file = name
	return c, nil
}

func (d *decoder) config(n *yaml.Node) *Config {
	c := &Config{Listen: "127.0.0.1:8080", MaxConcurrency: 8}
	f := d.fields(n, "", "version", "server", "operations")
	if !d.require(n, "", f, "version", "server", "operations") {
		return c
	}
	if v, ok := d.str(f["version"], "version"); ok && v != "1" {
		d.errorf(f["version"], "version", `unsupported version %q (supported: "1")`, v)
		return c
	}
	d.server(f["server"], c)

	ops := f["operations"]
	if ops.Kind != yaml.SequenceNode || len(ops.Content) == 0 {
		d.errorf(ops, "operations", "must be a non-empty list")
		return c
	}
	ids := map[string]bool{}
	routes := map[string][]Segment{OpenAPIPath: {{Literal: OpenAPIPath[1:]}}}
	for i, e := range ops.Content {
		path := "operations[" + strconv.Itoa(i) + "]"
		o := d.operation(e, path)
		if o.ID != "" && ids[o.ID] {
			d.errorf(e, path, "duplicate operation id %q", o.ID)
		}
		ids[o.ID] = true
		if o.Route != nil {
			for other, segs := range routes {
				if overlap(segs, o.Route) {
					d.errorf(e, path+".route", "%s conflicts with %s", o.RoutePath(), other)
				}
			}
			routes[o.RoutePath()] = o.Route
		}
		c.Operations = append(c.Operations, o)
	}
	return c
}

// overlap reports whether some request path could match both routes.
func overlap(a, b []Segment) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Var == "" && b[i].Var == "" && a[i].Literal != b[i].Literal {
			return false
		}
	}
	return true
}

func (d *decoder) server(n *yaml.Node, c *Config) {
	const path = "server"
	f := d.fields(n, path, "listen", "auth", "max_concurrency")
	if v := f["listen"]; v != nil {
		c.Listen, _ = d.str(v, "server.listen")
	}
	host, port, err := net.SplitHostPort(c.Listen)
	if _, perr := strconv.ParseUint(port, 10, 16); err != nil || perr != nil {
		d.errorf(n, "server.listen", "must be host:port")
	}
	ip := net.ParseIP(host)
	if host != "" && host != "localhost" && ip == nil {
		d.errorf(n, "server.listen", "host must be an IP address or localhost")
	}
	c.Loopback = host == "localhost" || ip != nil && ip.IsLoopback()
	if v := f["max_concurrency"]; v != nil {
		c.MaxConcurrency, _ = d.integer(v, "server.max_concurrency", 1, math.MaxInt32)
	}
	if !d.require(n, path, f, "auth") {
		return
	}
	auth := f["auth"]
	if auth.Kind == yaml.ScalarNode {
		if auth.Value != "none" {
			d.errorf(auth, "server.auth", "must be none or {bearer: {secret_env: NAME}}")
		} else if !c.Loopback {
			d.errorf(auth, "server.auth", "none is allowed only when listening on a loopback address")
		}
		return
	}
	af := d.fields(auth, "server.auth", "bearer")
	if d.require(auth, "server.auth", af, "bearer") {
		c.Token = d.secret(af["bearer"], "server.auth.bearer")
	}
}

func (d *decoder) secret(n *yaml.Node, path string) *Secret {
	f := d.fields(n, path, "secret_env")
	if !d.require(n, path, f, "secret_env") {
		return &Secret{}
	}
	name, _ := d.match(f["secret_env"], child(path, "secret_env"), envName)
	return &Secret{Env: name}
}

func (d *decoder) operation(n *yaml.Node, path string) *Operation {
	o := &Operation{}
	f := d.fields(n, path, "id", "description", "route", "read_only", "timeout", "input", "http", "cli", "response", "output")
	if !d.require(n, path, f, "id", "description", "route", "read_only", "timeout", "input", "response", "output") {
		return o
	}
	o.ID, _ = d.match(f["id"], path+".id", operationID)
	if o.Description, _ = d.str(f["description"], path+".description"); strings.TrimSpace(o.Description) == "" {
		d.errorf(f["description"], path+".description", "must not be empty")
	}
	if v, ok := d.boolean(f["read_only"], path+".read_only"); ok && !v {
		d.errorf(f["read_only"], path+".read_only", "only read-only operations are supported")
	}
	if s, ok := d.str(f["timeout"], path+".timeout"); ok {
		t, err := time.ParseDuration(s)
		if err != nil || t <= 0 || t > maxTimeout {
			d.errorf(f["timeout"], path+".timeout", "must be a duration such as 10s, at most %s", maxTimeout)
		}
		o.Timeout = t
	}
	o.Output = d.schema(f["output"], path+".output")
	in := path + ".input"
	if o.Input = d.schema(f["input"], in); o.Input == nil {
		return o
	}
	d.checkInput(f["input"], in, o.Input)

	used := map[string]bool{}
	o.Route = d.route(f["route"], path+".route", o.Input)
	switch {
	case f["http"] != nil && f["cli"] != nil, f["http"] == nil && f["cli"] == nil:
		d.errorf(n, path, "exactly one of http and cli is required")
	case f["http"] != nil:
		o.HTTP = d.http(f["http"], path+".http", o.Input, used)
	default:
		o.CLI = d.cli(f["cli"], path+".cli", o.Input, used)
	}
	for _, p := range o.Input.Properties {
		if !used[p.Name] {
			d.errorf(f["input"], child(in+".properties", p.Name), "is not used by any placeholder")
		}
	}
	d.checkValues(f["input"], in, o.Input)
	d.checkRanges(f["input"], in, o.Input)
	if o.Output != nil {
		d.checkRanges(f["output"], path+".output", o.Output)
	}
	o.Response = d.response(f["response"], path+".response", o.CLI != nil)
	return o
}

func (d *decoder) get(n *yaml.Node, path string) {
	if v, ok := d.str(n, path); ok && v != "GET" {
		d.errorf(n, path, "only GET is supported")
	}
}

func (d *decoder) route(n *yaml.Node, path string, input *schema.Schema) []Segment {
	f := d.fields(n, path, "method", "path")
	if !d.require(n, path, f, "method", "path") {
		return nil
	}
	d.get(f["method"], path+".method")
	src, ok := d.str(f["path"], path+".path")
	if !ok {
		return nil
	}
	if !strings.HasPrefix(src, "/") {
		d.errorf(f["path"], path+".path", "must start with /")
		return nil
	}
	var segs []Segment
	seen := map[string]bool{}
	for _, s := range strings.Split(src[1:], "/") {
		if m := routeVar.FindStringSubmatch(s); m != nil {
			if input.Property(m[1]) == nil {
				d.errorf(f["path"], path+".path", "{%s} is not an input", m[1])
			}
			if seen[m[1]] {
				d.errorf(f["path"], path+".path", "{%s} is used twice", m[1])
			}
			seen[m[1]] = true
			segs = append(segs, Segment{Var: m[1]})
			continue
		}
		if !routeLiteral.MatchString(s) || s == "." || s == ".." {
			d.errorf(f["path"], path+".path", "invalid segment %q", s)
			return nil
		}
		segs = append(segs, Segment{Literal: s})
	}
	return segs
}

// template parses text whose placeholders refer to inputs.
func (d *decoder) template(n *yaml.Node, path string, input *schema.Schema, used map[string]bool) Template {
	src, ok := d.str(n, path)
	if !ok {
		return nil
	}
	d.noNUL(n, path, src)
	var t Template
	lit := func(s string) {
		if strings.Contains(s, "{{") {
			d.errorf(n, path, `invalid placeholder; write {{name}}, or {literal: "..."} for literal braces`)
		}
		if s != "" {
			t = append(t, Segment{Literal: s})
		}
	}
	at := 0
	for _, m := range placeholder.FindAllStringSubmatchIndex(src, -1) {
		name := src[m[2]:m[3]]
		if m[0] > at && src[m[0]-1] == '{' {
			d.errorf(n, path, "ambiguous braces before {{%s}}", name)
		}
		lit(src[at:m[0]])
		at = m[1]
		if input.Property(name) == nil {
			d.errorf(n, path, "{{%s}} is not an input", name)
			continue
		}
		used[name] = true
		t = append(t, Segment{Var: name})
	}
	lit(src[at:])
	return t
}

func (d *decoder) noNUL(n *yaml.Node, path, s string) {
	if strings.ContainsRune(s, 0) {
		d.errorf(n, path, "must not contain NUL")
	}
}

// requireWhole insists on a pattern or enum for strings used where the
// receiving side may give characters a special meaning.
func (d *decoder) requireWhole(n *yaml.Node, path, name string, input *schema.Schema) {
	s := input.Property(name)
	if s != nil && s.HasType("string") && s.Enum == nil && (s.Pattern == nil || !anchored(s.Pattern)) {
		d.errorf(n, path, "input %q needs enum, or a pattern of the form ^...$ without a top-level |", name)
	}
}

func (d *decoder) http(n *yaml.Node, path string, input *schema.Schema, used map[string]bool) *HTTP {
	h := &HTTP{Headers: map[string]string{}}
	f := d.fields(n, path, "method", "base_url", "path", "query", "headers", "credentials", "allow_insecure_http")
	if !d.require(n, path, f, "method", "base_url", "path", "credentials") {
		return h
	}
	d.get(f["method"], path+".method")
	insecure := false
	if v := f["allow_insecure_http"]; v != nil {
		insecure, _ = d.boolean(v, path+".allow_insecure_http")
	}
	if base, ok := d.str(f["base_url"], path+".base_url"); ok {
		u, err := url.Parse(base)
		switch {
		case err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Scheme+"://"+u.Host != base || strings.ContainsAny(base, "{}") || !validPort(u):
			d.errorf(f["base_url"], path+".base_url", "must be only a scheme, host and optional port")
		case u.Scheme != "https" && u.Scheme != "http":
			d.errorf(f["base_url"], path+".base_url", "scheme must be https")
		case u.Scheme == "http" && !insecure:
			d.errorf(f["base_url"], path+".base_url", "http requires allow_insecure_http: true")
		}
		h.BaseURL = base
	}
	if src, ok := d.str(f["path"], path+".path"); ok {
		h.Path = d.urlPath(f["path"], path+".path", src, input, used)
	}
	if q := f["query"]; q != nil {
		p := path + ".query"
		if q.Kind != yaml.MappingNode {
			d.errorf(q, p, "must be a mapping")
			return h
		}
		for i := 0; i+1 < len(q.Content); i += 2 {
			name := q.Content[i].Value
			if strings.Contains(name, "{{") {
				d.errorf(q.Content[i], p, "query names must not contain placeholders")
			}
			h.Query = append(h.Query, QueryParam{name, d.template(q.Content[i+1], child(p, name), input, used)})
		}
	}
	if hs := f["headers"]; hs != nil {
		p := path + ".headers"
		if hs.Kind != yaml.MappingNode {
			d.errorf(hs, p, "must be a mapping")
			return h
		}
		for i := 0; i+1 < len(hs.Content); i += 2 {
			name := hs.Content[i].Value
			d.header(hs.Content[i], p, name)
			if strings.EqualFold(name, "Authorization") {
				d.errorf(hs.Content[i], p, "use credentials instead of an Authorization header")
			}
			for other := range h.Headers {
				if strings.EqualFold(other, name) {
					d.errorf(hs.Content[i], p, "duplicate header %q", name)
				}
			}
			v, ok := d.str(hs.Content[i+1], child(p, name))
			if ok && (strings.Contains(v, "{{") || controlChars.MatchString(v)) {
				d.errorf(hs.Content[i+1], child(p, name), "must be fixed text without placeholders or control characters")
			}
			h.Headers[name] = v
		}
	}
	d.httpCredentials(f["credentials"], path+".credentials", h)
	return h
}

func validPort(u *url.URL) bool {
	if u.Port() == "" {
		return !strings.HasSuffix(u.Host, ":")
	}
	p, err := strconv.ParseUint(u.Port(), 10, 16)
	return err == nil && p > 0
}

func (d *decoder) header(n *yaml.Node, path, name string) {
	if !headerName.MatchString(name) {
		d.errorf(n, path, "invalid header name %q", name)
	}
	for _, bad := range []string{"Host", "Content-Length", "Transfer-Encoding", "Connection", "Accept-Encoding", "Trailer"} {
		if strings.EqualFold(name, bad) {
			d.errorf(n, path, "header %q cannot be set", name)
		}
	}
}

func (d *decoder) urlPath(n *yaml.Node, path, src string, input *schema.Schema, used map[string]bool) []Segment {
	if !strings.HasPrefix(src, "/") {
		d.errorf(n, path, "must start with /")
		return nil
	}
	var segs []Segment
	parts := strings.Split(src[1:], "/")
	for i, s := range parts {
		if m := placeholder.FindStringSubmatch(s); m != nil && m[0] == s {
			name := m[1]
			p := input.Property(name)
			if p == nil {
				d.errorf(n, path, "{{%s}} is not an input", name)
				continue
			}
			used[name] = true
			d.requireWhole(n, path, name, input)
			if p.HasType("string") {
				p.Forbid(`^\.{0,2}$`)
				p.Forbid(`/`)
			}
			segs = append(segs, Segment{Var: name})
			continue
		}
		dec, err := url.PathUnescape(s)
		last := i == len(parts)-1
		if (s != "" || !last) && (!urlLiteral.MatchString(s) || err != nil || dec == "." || dec == "..") {
			d.errorf(n, path, "invalid segment %q; a placeholder must be a whole segment", s)
			return nil
		}
		segs = append(segs, Segment{Literal: s})
	}
	return segs
}

func (d *decoder) httpCredentials(n *yaml.Node, path string, h *HTTP) {
	if n.Kind == yaml.ScalarNode {
		if n.Value != "none" {
			d.errorf(n, path, "must be none, {bearer: ...} or {header: ...}")
		}
		return
	}
	f := d.fields(n, path, "bearer", "header")
	if f == nil {
		return
	}
	if len(f) != 1 {
		d.errorf(n, path, "exactly one of bearer and header is required")
		return
	}
	if b := f["bearer"]; b != nil {
		h.CredentialHeader, h.CredentialPrefix = "Authorization", "Bearer "
		h.Credential = d.secret(b, path+".bearer")
		return
	}
	p := path + ".header"
	hf := d.fields(f["header"], p, "name", "secret_env")
	if !d.require(f["header"], p, hf, "name", "secret_env") {
		return
	}
	h.CredentialHeader, _ = d.str(hf["name"], p+".name")
	d.header(hf["name"], p+".name", h.CredentialHeader)
	for other := range h.Headers {
		if strings.EqualFold(other, h.CredentialHeader) {
			d.errorf(hf["name"], p+".name", "header is also set in headers")
		}
	}
	env, _ := d.match(hf["secret_env"], p+".secret_env", envName)
	h.Credential = &Secret{Env: env}
}

func (d *decoder) cli(n *yaml.Node, path string, input *schema.Schema, used map[string]bool) *CLI {
	c := &CLI{}
	f := d.fields(n, path, "command", "args", "credentials", "env")
	if !d.require(n, path, f, "command", "args", "credentials") {
		return c
	}
	if s, ok := d.str(f["command"], path+".command"); ok {
		// Only what is wrong on every OS is refused here, so that the result
		// does not depend on the OS. ResolveEnv applies the rules of this one.
		if s == "" || strings.Contains(s, "{{") || strings.ContainsRune(s, 0) || strings.Contains(s, "/") && !absolutePath.MatchString(s) {
			d.errorf(f["command"], path+".command", "must be a command name or an absolute path, without placeholders")
		}
		c.Command, c.Script = s, scriptOf(s)
		if c.Script == Batch && strings.ContainsAny(s, batchSpecial) {
			d.errorf(f["command"], path+".command", "the path of a batch file must not contain any of %s", batchSpecial)
		}
		if c.Script == Batch && strings.ContainsAny(s, lineBreaks) {
			d.errorf(f["command"], path+".command", "the path of a batch file must not contain line breaks")
		}
	}
	switch s, _ := d.str(f["credentials"], path+".credentials"); s {
	case "ambient":
		c.Ambient = true
	case "explicit":
	default:
		d.errorf(f["credentials"], path+".credentials", "must be ambient or explicit")
	}
	d.args(f["args"], path+".args", c, input, used)
	d.scriptArgs(f["args"], path+".args", c, input)
	if e := f["env"]; e != nil {
		d.env(e, path+".env", c)
	}
	return c
}

func (d *decoder) args(n *yaml.Node, path string, c *CLI, input *schema.Schema, used map[string]bool) {
	if n.Kind != yaml.SequenceNode {
		d.errorf(n, path, "must be a list")
		return
	}
	for i, a := range n.Content {
		p := path + "[" + strconv.Itoa(i) + "]"
		if a.Kind == yaml.MappingNode {
			var s string
			f := d.fields(a, p, "literal")
			if d.require(a, p, f, "literal") {
				s, _ = d.str(f["literal"], p+".literal")
				d.noNUL(a, p, s)
			}
			c.Args = append(c.Args, Template{{Literal: s}})
			continue
		}
		t := d.template(a, p, input, used)
		leading := true
		for _, part := range t {
			if part.Var == "" {
				leading = false
				continue
			}
			d.requireWhole(a, p, part.Var, input)
			s := input.Property(part.Var)
			if s.HasType("string") {
				forbidFor(c.Script, s, leading)
			}
			if !leading {
				continue
			}
			// A later placeholder also leads if this one can expand to "".
			leading = s.HasType("string") && s.Validate("") == nil
			if s.HasType("string") {
				s.Forbid(`^-`)
			} else if zero := json.Number("0"); s.HasType("integer") && (s.Minimum == nil || strings.HasPrefix(s.Minimum.String(), "-")) {
				s.Minimum = &zero
			}
		}
		c.Args = append(c.Args, t)
	}
}

func (d *decoder) env(n *yaml.Node, path string, c *CLI) {
	if n.Kind != yaml.MappingNode {
		d.errorf(n, path, "must be a mapping")
		return
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		p := child(path, k.Value)
		if !envName.MatchString(k.Value) {
			d.errorf(k, path, "invalid variable name %q", k.Value)
		}
		if k.Value == "HOME" {
			d.errorf(k, path, "HOME is controlled by credentials")
		}
		e := EnvVar{Name: k.Value}
		f := d.fields(v, p, "value", "from_env", "secret_env")
		if f == nil {
			continue
		}
		if len(f) != 1 {
			d.errorf(v, p, "exactly one of value, from_env and secret_env is required")
			continue
		}
		switch {
		case f["value"] != nil:
			e.Value, _ = d.str(f["value"], p+".value")
			d.noNUL(v, p, e.Value)
			if strings.Contains(e.Value, "{{") {
				d.errorf(v, p, "placeholders are not allowed in env")
			}
		case f["from_env"] != nil:
			e.FromEnv, _ = d.match(f["from_env"], p+".from_env", envName)
		default:
			if c.Ambient {
				d.errorf(v, p, "secret_env cannot be combined with credentials: ambient")
			}
			e.Secret = d.secret(v, p)
		}
		c.Env = append(c.Env, e)
	}
}

func (d *decoder) response(n *yaml.Node, path string, cli bool) Response {
	r := Response{MaxBytes: defaultMaxBytes}
	f := d.fields(n, path, "format", "extract", "max_bytes", "on_empty_stdout")
	if !d.require(n, path, f, "format", "extract") {
		return r
	}
	switch s, _ := d.str(f["format"], path+".format"); s {
	case "json":
		r.JSON = true
	case "text":
	default:
		d.errorf(f["format"], path+".format", "must be json or text")
	}
	if v := f["max_bytes"]; v != nil {
		r.MaxBytes, _ = d.integer(v, path+".max_bytes", 1, maxMaxBytes)
	}
	if v := f["on_empty_stdout"]; v != nil {
		if v.Tag != "!!null" {
			d.errorf(v, path+".on_empty_stdout", "must be null")
		}
		if !cli {
			d.errorf(v, path+".on_empty_stdout", "applies only to cli operations")
		}
		r.EmptyAsNull = true
	}
	src, ok := d.str(f["extract"], path+".extract")
	if !ok {
		return r
	}
	q, err := gojq.Parse(src)
	if err == nil {
		// Without options gojq offers no environment, extra input or modules.
		r.Extract, err = gojq.Compile(q)
	}
	if err != nil {
		d.errorf(f["extract"], path+".extract", "%v", err)
	}
	return r
}

// AmbientOperations lists operations that rely on the user's own credentials.
func (c *Config) AmbientOperations() []string {
	ids := []string{}
	for _, o := range c.Operations {
		if o.CLI != nil && o.CLI.Ambient {
			ids = append(ids, o.ID)
		}
	}
	return ids
}

// CommandPaths maps the ID of each CLI operation to its resolved executable.
func (c *Config) CommandPaths() map[string]string {
	paths := map[string]string{}
	for _, o := range c.Operations {
		if o.CLI == nil {
			continue
		}
		paths[o.ID] = c.ForLog(o.CLI.Path)
	}
	return paths
}
