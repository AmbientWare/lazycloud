package api

import (
	"fmt"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
)

// operationAccess is who may call an operation, as the contract declares
// beside it.
type operationAccess struct {
	account             bool
	identity            bool
	refusedToContainers bool
	viewers             viewerAccess
}

type viewerAccess int

const (
	viewersRefused viewerAccess = iota
	viewersAppInPath
	viewersFiltered
)

const extensionPrefix = "x-lazycloud-"

func accessOf(operation *openapi3.Operation) (operationAccess, error) {
	var access operationAccess
	for name, value := range operation.Extensions {
		if !strings.HasPrefix(name, extensionPrefix) {
			continue
		}
		switch rule := fmt.Sprintf("%s: %v", strings.TrimPrefix(name, extensionPrefix), value); rule {
		case "scope: account":
			access.account = true
		case "workspace: identity":
			access.identity = true
		case "containers: refused":
			access.refusedToContainers = true
		case "viewers: app":
			access.viewers = viewersAppInPath
		case "viewers: filtered":
			access.viewers = viewersFiltered
		case "sdk: true", "opaque: true":
		default:
			return operationAccess{}, fmt.Errorf("operation %s declares an unknown rule %s%s", operation.OperationID, extensionPrefix, rule)
		}
	}
	return access, nil
}

func accessByOperation(document *openapi3.T) (map[*openapi3.Operation]operationAccess, error) {
	out := map[*openapi3.Operation]operationAccess{}
	for _, item := range document.Paths.Map() {
		for _, operation := range item.Operations() {
			access, err := accessOf(operation)
			if err != nil {
				return nil, err
			}
			out[operation] = access
		}
	}
	return out, nil
}
