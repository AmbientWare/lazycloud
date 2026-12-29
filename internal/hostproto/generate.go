// Package hostproto holds the generated host connection and container link
// bindings from contracts/host. It is the one package the agent, the
// traffic program, the supervisor and the image filesystem all import, so it also holds the small
// standard-library helpers more than one of them shares, and those control
// plane code shares with them.
package hostproto

//go:generate sh -c "cd ../.. && go tool buf generate --path contracts/host"
