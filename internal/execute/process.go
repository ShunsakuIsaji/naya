package execute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"math/big"
	"strconv"
	"unicode/utf8"

	"github.com/ShunsakuIsaji/naya/internal/config"
	"github.com/ShunsakuIsaji/naya/internal/schema"
)

// maxDepth is the number of nested arrays and objects allowed (SPEC §8). It
// equals the limit that encoding/json applies when decoding.
const maxDepth = 10000

var errValue = errors.New("value cannot be represented")

// process decodes, extracts, validates and serializes the raw output.
func process(ctx context.Context, c *config.Config, o *config.Operation, raw []byte) ([]byte, *Error) {
	tick := ticker(ctx)
	in, err := decode(o, raw, tick)
	if err != nil {
		return nil, fail(ExtractionFailed)
	}
	iter := o.Response.Extract.RunWithContext(ctx, in)
	first, ok := iter.Next()
	if !ok {
		return nil, fail(ExtractionFailed)
	}
	if _, bad := first.(error); bad {
		return nil, fail(ExtractionFailed)
	}
	if _, more := iter.Next(); more {
		return nil, fail(ExtractionFailed)
	}
	out, err := normalize(first, 0, tick)
	if err != nil {
		return nil, fail(ExtractionFailed)
	}
	if bad, err := o.Output.ValidateTick(out, tick); bad != nil || err != nil {
		return nil, fail(InvalidOutput)
	}
	body, err := Marshal(out)
	if err != nil {
		return nil, fail(Internal)
	}
	if leak, err := Leaks(c, out, body, tick); leak || err != nil {
		return nil, fail(InvalidOutput)
	}
	return body, nil
}

// ticker returns a function that reports, at a low cost per call, whether ctx
// has ended.
func ticker(ctx context.Context) func() error {
	n := 0
	return func() error {
		if n++; n%1024 == 0 {
			return ctx.Err()
		}
		return nil
	}
}

func decode(o *config.Operation, raw []byte, tick func() error) (any, error) {
	if len(raw) == 0 {
		if o.Response.EmptyAsNull {
			return nil, nil
		}
		return nil, io.ErrUnexpectedEOF
	}
	// encoding/json would silently replace invalid bytes.
	if !utf8.Valid(raw) {
		return nil, errValue
	}
	if !o.Response.JSON {
		return string(raw), nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errValue
	}
	return v, checkNumbers(v, tick)
}

// checkNumbers rejects numbers that are too costly to compute with.
func checkNumbers(v any, tick func() error) error {
	if err := tick(); err != nil {
		return err
	}
	switch v := v.(type) {
	case json.Number:
		if !schema.UsableNumber(v) {
			return errValue
		}
	case []any:
		for _, e := range v {
			if err := checkNumbers(e, tick); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, e := range v {
			if err := checkNumbers(e, tick); err != nil {
				return err
			}
		}
	}
	return nil
}

// normalize copies v, which is inside depth arrays and objects, using only the
// types schema.Validate expects. It must
// not modify v, which can share constants with the compiled expression.
func normalize(v any, depth int, tick func() error) (any, error) {
	if err := tick(); err != nil {
		return nil, err
	}
	var n json.Number
	switch v := v.(type) {
	case nil, bool:
		return v, nil
	case string:
		if !utf8.ValidString(v) {
			return nil, errValue
		}
		return v, nil
	case []any:
		if depth == maxDepth {
			return nil, errValue
		}
		out := make([]any, len(v))
		for i, e := range v {
			var err error
			if out[i], err = normalize(e, depth+1, tick); err != nil {
				return nil, err
			}
		}
		return out, nil
	case map[string]any:
		if depth == maxDepth {
			return nil, errValue
		}
		out := make(map[string]any, len(v))
		for k, e := range v {
			if !utf8.ValidString(k) {
				return nil, errValue
			}
			x, err := normalize(e, depth+1, tick)
			if err != nil {
				return nil, err
			}
			out[k] = x
		}
		return out, nil
	case json.Number:
		n = v
	case int:
		n = json.Number(strconv.Itoa(v))
	case *big.Int:
		n = json.Number(v.String())
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, errValue
		}
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		n = json.Number(b)
	default:
		return nil, errValue
	}
	if !schema.UsableNumber(n) {
		return nil, errValue
	}
	return n, nil
}

// Marshal encodes v without HTML escaping, which would hide secrets
// containing <, > or & from a comparison with the encoded text.
func Marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// Leaks reports whether a managed secret appears verbatim in any string, key
// or number of v, or in its encoded form. It stops when tick fails.
func Leaks(c *config.Config, v any, encoded []byte, tick func() error) (bool, error) {
	if c.ContainsSecret(string(encoded)) {
		return true, nil
	}
	return leaks(c, v, tick)
}

func leaks(c *config.Config, v any, tick func() error) (bool, error) {
	if err := tick(); err != nil {
		return false, err
	}
	switch v := v.(type) {
	case string:
		return c.ContainsSecret(v), nil
	case json.Number:
		return c.ContainsSecret(v.String()), nil
	case []any:
		for _, e := range v {
			if leak, err := leaks(c, e, tick); leak || err != nil {
				return leak, err
			}
		}
	case map[string]any:
		for k, e := range v {
			if c.ContainsSecret(k) {
				return true, nil
			}
			if leak, err := leaks(c, e, tick); leak || err != nil {
				return leak, err
			}
		}
	}
	return false, nil
}
