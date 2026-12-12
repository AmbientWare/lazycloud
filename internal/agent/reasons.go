package agent

import (
	"errors"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// reason is what a customer reads of why their container, disk or volume
// failed on its host: what happened to it, in plain words. It names nothing
// of the host, no path, process, device or error, which the host log keeps.
// Every failure the agent reports to the server for a customer is one.
type reason string

// reasonOf is what the customer reads of err: the words it carries for them
// when it carries any, otherwise.
func reasonOf(err error, otherwise reason) reason {
	var told interface{ Reason() string }
	if errors.As(err, &told) {
		return reason(told.Reason())
	}
	return otherwise
}

// toldError is a failure whose words for the customer are decided where it
// happens; the error it wraps is the host log's.
type toldError struct {
	reason reason
	err    error
}

// tell gives err the words the customer reads of it.
func tell(why reason, err error) error {
	return &toldError{reason: why, err: err}
}

func (e *toldError) Error() string {
	if e.err == nil {
		return string(e.reason)
	}
	return string(e.reason) + ": " + e.err.Error()
}

func (e *toldError) Unwrap() error { return e.err }

func (e *toldError) Reason() string { return string(e.reason) }

// failing tells err as otherwise unless it already carries words for the
// customer.
func failing(err error, otherwise reason) error {
	if err == nil {
		return nil
	}
	return tell(reasonOf(err, otherwise), err)
}

// refusalOf tells err, a server call's own error, in the server's words when
// the server refused the call for something the customer can change, such
// as a limit or a request. Status reads a wrapped error's whole text, so err
// is not wrapped.
func refusalOf(err error) error {
	if s := status.Convert(err); slices.Contains([]codes.Code{codes.InvalidArgument, codes.FailedPrecondition, codes.Aborted}, s.Code()) {
		return tell(reason(s.Message()), err)
	}
	return err
}
