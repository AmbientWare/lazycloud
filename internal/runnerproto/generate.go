// Package runnerproto holds the generated local runner protocol messages from
// contracts/runner.yaml.
package runnerproto

//go:generate go tool oapi-codegen -config oapi-codegen.yaml ../../contracts/runner.yaml
//go:generate go tool oapi-codegen -config ../../go/internal/runnerproto/oapi-codegen.yaml ../../contracts/runner.yaml
