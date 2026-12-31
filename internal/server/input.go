package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ShunsakuIsaji/naya/internal/config"
	"github.com/ShunsakuIsaji/naya/internal/execute"
)

var integer = regexp.MustCompile(`^(0|-?[1-9][0-9]*)$`)

// rawPath returns the request path exactly as sent. EscapedPath alone would
// re-encode unusual paths and thereby turn %2F into a separator.
func rawPath(u *url.URL) string {
	if u.RawPath != "" {
		return u.RawPath
	}
	return u.EscapedPath()
}

// match finds the operation for a path. It also returns the raw segments of
// the path variables. Configuration checks guarantee at most one match.
func match(ops []*config.Operation, path string) (*config.Operation, map[string]string) {
	if !strings.HasPrefix(path, "/") {
		return nil, nil
	}
	segs := strings.Split(path[1:], "/")
next:
	for _, o := range ops {
		if len(o.Route) != len(segs) {
			continue
		}
		vars := map[string]string{}
		for i, s := range o.Route {
			if s.Var != "" {
				vars[s.Var] = segs[i]
			} else if s.Literal != segs[i] {
				continue next
			}
		}
		return o, vars
	}
	return nil, nil
}

func hasBody(r *http.Request) bool {
	return r.ContentLength != 0 || len(r.TransferEncoding) > 0
}

// decodeInput converts path variables and the query to typed values, checks
// them against the effective schema and returns their text for expansion.
func decodeInput(o *config.Operation, vars map[string]string, r *http.Request) (map[string]string, *execute.Error) {
	if hasBody(r) {
		return nil, invalid("", "body")
	}
	text := map[string]string{}
	for name, raw := range vars {
		v, err := url.PathUnescape(raw)
		if err != nil || !utf8.ValidString(v) {
			return nil, invalid(name, "encoding")
		}
		text[name] = v
	}
	for _, pair := range strings.Split(r.URL.RawQuery, "&") {
		if pair == "" {
			continue
		}
		k, v, _ := strings.Cut(pair, "=")
		name, err := url.QueryUnescape(k)
		if err != nil || !utf8.ValidString(name) {
			return nil, invalid("", "encoding")
		}
		// An unknown name is the caller's data and is not echoed.
		if _, inPath := vars[name]; inPath || o.Input.Property(name) == nil {
			return nil, invalid("", "additionalProperties")
		}
		if _, dup := text[name]; dup {
			return nil, invalid(name, "duplicate")
		}
		value, err := url.QueryUnescape(v)
		if err != nil || !utf8.ValidString(value) {
			return nil, invalid(name, "encoding")
		}
		text[name] = value
	}
	typed := map[string]any{}
	for name, s := range text {
		p := o.Input.Property(name)
		switch {
		case p.HasType("integer"):
			if _, err := strconv.ParseInt(s, 10, 64); err != nil || !integer.MatchString(s) {
				return nil, invalid(name, "type")
			}
			typed[name] = json.Number(s)
		case p.HasType("boolean"):
			if s != "true" && s != "false" {
				return nil, invalid(name, "type")
			}
			typed[name] = s == "true"
		default:
			typed[name] = s
		}
	}
	if bad := o.Input.Validate(typed); bad != nil {
		return nil, invalid(bad.Field, bad.Rule)
	}
	return text, nil
}
