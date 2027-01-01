package server

import "github.com/ShunsakuIsaji/naya/internal/execute"

const (
	invalidInput     = "INVALID_INPUT"
	unauthorized     = "UNAUTHORIZED"
	forbidden        = "FORBIDDEN"
	notFound         = "OPERATION_NOT_FOUND"
	methodNotAllowed = "METHOD_NOT_ALLOWED"
	overloaded       = "OVERLOADED"
)

type errorKind struct {
	code    string
	status  int
	message string
}

// errorKinds is the table of SPEC §9. It also feeds the OpenAPI document.
var errorKinds = []errorKind{
	{invalidInput, 400, "The input is invalid."},
	{unauthorized, 401, "Authentication failed."},
	{forbidden, 403, "The request origin is not allowed."},
	{notFound, 404, "No operation matches this path."},
	{methodNotAllowed, 405, "Only GET is supported."},
	{execute.Internal, 500, "An internal error occurred."},
	{execute.UpstreamUnreachable, 502, "The upstream could not be reached."},
	{execute.UpstreamError, 502, "The upstream returned an unsuccessful status."},
	{execute.ExecutionFailed, 502, "The command failed."},
	{execute.OutputLimitExceeded, 502, "The output exceeded the size limit."},
	{execute.ExtractionFailed, 502, "The output could not be decoded or extracted."},
	{execute.InvalidOutput, 502, "The output does not satisfy the contract."},
	{overloaded, 503, "Too many operations are running."},
	{execute.Timeout, 504, "The operation timed out."},
}

func kindOf(code string) errorKind {
	for _, k := range errorKinds {
		if k.code == code {
			return k
		}
	}
	return kindOf(execute.Internal)
}

func invalid(field, rule string) *execute.Error {
	d := map[string]any{"rule": rule}
	if field != "" {
		d["field"] = field
	}
	return &execute.Error{Code: invalidInput, Details: d}
}
