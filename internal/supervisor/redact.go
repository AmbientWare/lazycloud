package supervisor

import (
	"bytes"
	"os"
	"slices"
	"strings"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

// Redacted replaces a secret value in task output.
const Redacted = "********"

const minRedactBytes = 4

type redactor struct {
	values   []string
	replacer *strings.Replacer
}

func newRedactor(names []string) *redactor {
	var values []string
	for _, name := range names {
		if v := os.Getenv(name); len(v) >= minRedactBytes {
			values = append(values, v)
		}
	}
	if len(values) == 0 {
		return nil
	}
	slices.SortFunc(values, func(a, b string) int { return len(b) - len(a) })
	values = slices.Compact(values)
	pairs := make([]string, 0, 2*len(values))
	for _, v := range values {
		pairs = append(pairs, v, Redacted)
	}
	return &redactor{values: values, replacer: strings.NewReplacer(pairs...)}
}

func (r *redactor) all(text string) string {
	if r == nil {
		return text
	}
	return r.replacer.Replace(text)
}

func (r *redactor) redactFailure(f *hostproto.TaskFailure) {
	if f == nil {
		return
	}
	if e := f.GetError(); e != nil {
		e.Message, e.Traceback = r.all(e.GetMessage()), r.all(e.GetTraceback())
	}
	if r.pickleHoldsSecret(f.GetException()) {
		f.Exception = nil
	}
}

// pickleHoldsSecret reports whether pickled holds a value. Pickles store
// strings as UTF-8, so a value in an exception's text appears verbatim.
func (r *redactor) pickleHoldsSecret(pickled []byte) bool {
	if r == nil {
		return false
	}
	for _, v := range r.values {
		if bytes.Contains(pickled, []byte(v)) {
			return true
		}
	}
	return false
}

func (r *redactor) stream(pending *string, text string, flush bool) string {
	if r == nil {
		return text
	}
	text = r.replacer.Replace(*pending + text)
	hold := 0
	if !flush {
		hold = r.partialTail(text)
	}
	*pending = text[len(text)-hold:]
	return text[:len(text)-hold]
}

func (r *redactor) partialTail(text string) int {
	longest := 0
	for _, v := range r.values {
		for n := min(len(v)-1, len(text)); n > longest; n-- {
			if strings.HasSuffix(text, v[:n]) {
				longest = n
				break
			}
		}
	}
	return longest
}
