package spawn

import (
	"errors"
	"fmt"
)

// Code is a stable, machine-readable failure code (PRD-11 P11-R10). The model acts on the
// code, so the strings never change.
type Code string

const (
	CodeClaudeMissing      Code = "claude_missing"
	CodeUnsupportedVersion Code = "claude_unsupported_version"
	CodeSpawnTimeout       Code = "spawn_timeout"
	CodeAliasTaken         Code = "alias_taken"
	CodeModelRejected      Code = "model_rejected"
	CodeAgentUnknown       Code = "agent_unknown"
	CodeNotTrusted         Code = "not_trusted"
	CodeResourceExhausted  Code = "resource_exhausted"
	CodeRegistryFull       Code = "registry_full" // the registry holds MaxEntities sessions (PRD-07 P07-R10)

	// Codes added beyond P11-R10 for failures that list does not cover.
	CodeBadRequest     Code = "bad_request"     // invalid alias, empty prompt, missing cwd
	CodeSpawnFailed    Code = "spawn_failed"    // `claude --bg` failed for an unclassified reason
	CodeUnknownSession Code = "unknown_session" // Wake/Stop for an id the registry does not hold
	CodeResumeFailed   Code = "resume_failed"   // the session could not be woken (pid stuck, copy made)
	CodeClosed         Code = "closed"          // the Spawner was closed
)

// Error is the only error type this package returns for its own failures.
type Error struct {
	Code Code
	Msg  string
	Err  error // underlying cause, may be nil
}

func (e *Error) Error() string {
	if e.Msg == "" {
		return string(e.Code)
	}
	return string(e.Code) + ": " + e.Msg
}

func (e *Error) Unwrap() error { return e.Err }

// Is makes errors.Is(err, ErrAliasTaken) match on the code alone.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Code == e.Code
}

// Sentinels for errors.Is.
var (
	ErrClaudeMissing      = &Error{Code: CodeClaudeMissing}
	ErrUnsupportedVersion = &Error{Code: CodeUnsupportedVersion}
	ErrSpawnTimeout       = &Error{Code: CodeSpawnTimeout}
	ErrAliasTaken         = &Error{Code: CodeAliasTaken}
	ErrModelRejected      = &Error{Code: CodeModelRejected}
	ErrAgentUnknown       = &Error{Code: CodeAgentUnknown}
	ErrNotTrusted         = &Error{Code: CodeNotTrusted}
	ErrResourceExhausted  = &Error{Code: CodeResourceExhausted}
)

func newErr(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, args...)}
}

func wrapErr(code Code, cause error, format string, args ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, args...), Err: cause}
}

// CodeOf returns the code of err, or "" if err is not (or does not wrap) an *Error.
func CodeOf(err error) Code {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}
