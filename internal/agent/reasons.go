package agent

import (
	"errors"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type reason string

func reasonOf(err error, otherwise reason) reason {
	var told interface{ Reason() string }
	if errors.As(err, &told) {
		return reason(told.Reason())
	}
	return otherwise
}

type toldError struct {
	reason reason
	err    error
}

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

func failing(err error, otherwise reason) error {
	if err == nil {
		return nil
	}
	return tell(reasonOf(err, otherwise), err)
}

// err is not wrapped: status reads a wrapped error's whole text as its message.
func refusalOf(err error) error {
	if s := status.Convert(err); slices.Contains([]codes.Code{codes.InvalidArgument, codes.FailedPrecondition, codes.Aborted}, s.Code()) {
		return tell(reason(s.Message()), err)
	}
	return err
}
