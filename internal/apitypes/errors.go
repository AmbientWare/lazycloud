package apitypes

import (
	"errors"
	"fmt"
)

// Error is also the error an owner returns to refuse a request: the API
// answers with its code and message.
func (e *Error) Error() string { return e.Message }

// ErrInvalidCursor refuses a page cursor that no listing returned.
var ErrInvalidCursor = Invalid("the cursor is not from a previous page")

// CodeOf is the code of the first *Error in err's chain, or Internal when
// it has none.
func CodeOf(err error) ErrorCode {
	if e, ok := errors.AsType[*Error](err); ok {
		return e.Code
	}
	return Internal
}

// Invalid refuses a request the caller must change before retrying.
func Invalid(format string, args ...any) error {
	return &Error{Code: InvalidRequest, Message: fmt.Sprintf(format, args...)}
}

func Missing(notFound error, format string, args ...any) error {
	return fmt.Errorf("%w: %w", &Error{Code: NotFound, Message: fmt.Sprintf(format, args...) + " not found"}, notFound)
}
