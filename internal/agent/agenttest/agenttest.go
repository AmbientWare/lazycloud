// Package agenttest gives tests agent release archives and, for the suites
// that run on a host, the machine they need: its check, its reset and their
// image fixtures.
package agenttest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"testing"
)

// Entry is one member of a release archive. Body is a symlink's target.
type Entry struct {
	Name, Body string
	Kind       byte
}

// Archive is a gzipped tar of entries.
func Archive(t testing.TB, entries ...Entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		header := &tar.Header{Name: e.Name, Mode: 0o755, Typeflag: e.Kind, Size: int64(len(e.Body))}
		if e.Kind != tar.TypeReg {
			header.Size = 0
		}
		if e.Kind == tar.TypeSymlink {
			header.Linkname = e.Body
		}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if e.Kind == tar.TypeReg {
			if _, err := tw.Write([]byte(e.Body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Release is an agent release of version whose agent prints the version for
// --version and appends any other arguments to $HOME/agent-args.
func Release(t testing.TB, version string) []byte {
	t.Helper()
	return Archive(t,
		Entry{Name: "./lazycloud-agent", Body: "#!/bin/sh\nif [ \"$1\" = --version ]; then echo " + version + "; exit 0; fi\nprintf '%s\\n' \"$@\" >>\"$HOME/agent-args\"\n", Kind: tar.TypeReg},
		Entry{Name: "./supervisor", Body: "#!/bin/sh\n", Kind: tar.TypeReg},
		Entry{Name: "./runtime/3.12/", Body: "", Kind: tar.TypeDir},
		Entry{Name: "./runtime/3.12/marker.py", Body: "", Kind: tar.TypeReg},
	)
}
