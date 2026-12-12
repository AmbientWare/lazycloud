package agent

import "errors"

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
