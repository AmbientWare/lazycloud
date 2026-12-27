package conformance

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/gorillamux"

	"github.com/AmbientWare/lazycloud/internal/api"
)

const sdkExtension = "x-lazycloud-sdk"

type Operations struct {
	document *openapi3.T
	router   routers.Router

	mu     sync.Mutex
	called map[string]map[string]bool
}

func NewOperations() (*Operations, error) {
	document, err := api.GetSpec()
	if err != nil {
		return nil, fmt.Errorf("read the API's contract: %w", err)
	}
	router, err := gorillamux.NewRouter(document)
	if err != nil {
		return nil, fmt.Errorf("route the API's operations: %w", err)
	}
	return &Operations{document: document, router: router, called: map[string]map[string]bool{}}, nil
}

func (o *Operations) Observe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agent, _, _ := strings.Cut(r.UserAgent(), "/")
		if language, ok := strings.CutPrefix(agent, "lazycloud-"); ok {
			operation := o.of(r)
			w = answered{ResponseWriter: w, succeeded: func() { o.note(language, operation) }}
		}
		next.ServeHTTP(w, r)
	})
}

func (o *Operations) of(r *http.Request) string {
	route, _, err := o.router.FindRoute(r)
	if err != nil {
		return ""
	}
	return contractID(route.Operation)
}

// contractID is an operation's id as contracts/openapi.yaml writes it; the
// generated copy of the contract starts it with a capital.
func contractID(operation *openapi3.Operation) string {
	return strings.ToLower(operation.OperationID[:1]) + operation.OperationID[1:]
}

func (o *Operations) reads(id string) bool {
	for _, item := range o.document.Paths.Map() {
		if item.Get != nil && contractID(item.Get) == id {
			return true
		}
	}
	return false
}

type answered struct {
	http.ResponseWriter

	succeeded func()
}

func (a answered) WriteHeader(status int) {
	if status < http.StatusMultipleChoices {
		a.succeeded()
	}
	a.ResponseWriter.WriteHeader(status)
}

func (a answered) Unwrap() http.ResponseWriter { return a.ResponseWriter }

// Flush is what a handler that looks for an http.Flusher needs to stream.
func (a answered) Flush() { _ = http.NewResponseController(a.ResponseWriter).Flush() }

func (o *Operations) note(language, operation string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.called[language] == nil {
		o.called[language] = map[string]bool{}
	}
	o.called[language][operation] = true
}

func (o *Operations) Missing(language string) []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var missing []string
	for _, item := range o.document.Paths.Map() {
		for _, operation := range item.Operations() {
			if id := contractID(operation); operation.Extensions[sdkExtension] == true && !o.called[language][id] {
				missing = append(missing, id)
			}
		}
	}
	slices.Sort(missing)
	return missing
}
