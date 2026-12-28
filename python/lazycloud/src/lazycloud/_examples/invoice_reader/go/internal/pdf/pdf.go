// Package pdf reads the text layer of a PDF with poppler's pdftotext.
package pdf

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxPages     = 20
	maxTextChars = 60_000
)

// UnreadableError refuses a file for a reason a retry cannot fix.
type UnreadableError struct{ Reason string }

func (e *UnreadableError) Error() string { return e.Reason }

func unreadable(format string, args ...any) error {
	return &UnreadableError{Reason: fmt.Sprintf(format, args...)}
}

// Text is the text of every page, or an UnreadableError.
func Text(ctx context.Context, content []byte) (string, error) {
	// One page past the limit is enough to tell that there are too many.
	command := exec.CommandContext(ctx, "pdftotext", "-layout", "-enc", "UTF-8", "-l", strconv.Itoa(maxPages+1), "-", "-")
	command.Stdin = bytes.NewReader(content)
	output, err := command.Output()
	// It exits with 1 for a file it cannot open and 3 for one that forbids copying
	// its text. Anything else, such as being killed, may pass on a retry.
	if exited, ok := errors.AsType[*exec.ExitError](err); ok && (exited.ExitCode() == 1 || exited.ExitCode() == 3) {
		if strings.Contains(string(exited.Stderr), "Incorrect password") {
			return "", unreadable("the PDF is password-protected")
		}
		return "", unreadable("the file is not a readable PDF")
	}
	if err != nil {
		return "", fmt.Errorf("run pdftotext: %w", err)
	}
	// Every page ends in a form feed.
	if bytes.Count(output, []byte("\f")) > maxPages {
		return "", unreadable("the PDF has more than %d pages", maxPages)
	}
	text := strings.TrimSpace(strings.ReplaceAll(string(output), "\f", "\n"))
	if text == "" {
		return "", unreadable("the PDF has no text layer; scanned or photographed invoices are not read")
	}
	if utf8.RuneCountInString(text) > maxTextChars {
		return "", unreadable("the PDF has more than %d characters of text", maxTextChars)
	}
	return text, nil
}
