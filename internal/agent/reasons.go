package agent

import (
	"errors"
	"fmt"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type reason string

const (
	networkNotSetUp  reason = "the machine could not set up the container's network"
	volumesNotServed reason = "the machine stopped serving the container's volumes"
)

func reasonf(sentence reason, names ...string) reason {
	args := make([]any, len(names))
	for i, name := range names {
		args[i] = name
	}
	return reason(fmt.Sprintf(string(sentence), args...))
}

func relayed(ownersWords string) reason { return reason(ownersWords) }

func reasonOf(err error, otherwise reason) reason {
	var told interface{ Reason() string }
	if errors.As(err, &told) {
		return relayed(told.Reason())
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
		return tell(relayed(s.Message()), err)
	}
	return err
}
