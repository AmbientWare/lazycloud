package agent

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const (
	podNameMark  = " # lazycloud\n"
	maxHostsFile = 1 << 20
	unusedName   = '#'
)

var errHostsFileTooLarge = fmt.Errorf("the hosts file is not a regular file of at most %d bytes", maxHostsFile)

// Docker binds the file into the container, so it cannot be replaced, and
// a process may read it at any moment, in pieces.
func writePodNames(path string, pods []*hostproto.InternalPod) error {
	file, err := os.OpenFile(path, os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0) //nolint:gosec // The path is the container's hosts file as Docker reports it.
	if err != nil {
		return fmt.Errorf("open the hosts file: %w", err)
	}
	defer func() { _ = file.Close() }()
	wanted := map[string]struct{}{}
	for _, pod := range pods {
		if line, ok := podNameLine(pod.GetAddress(), pod.GetName()); ok {
			wanted[line] = struct{}{}
		}
	}
	for _, pass := range []string{"add", "use"} {
		current, err := readHostsFile(file)
		if err != nil {
			return err
		}
		missing := maps.Clone(wanted)
		for offset := 0; offset < len(current); {
			end := bytes.IndexByte(current[offset:], '\n')
			if end < 0 {
				break
			}
			line := string(current[offset : offset+end+1])
			start := offset
			offset += end + 1
			if !strings.HasSuffix(line, podNameMark) {
				continue
			}
			if _, used := wanted[line]; used {
				delete(missing, line)
				continue
			}
			if line[0] != unusedName {
				if err := setLineStart(file, start, line, unusedName); err != nil {
					return err
				}
				continue
			}
			for name := range missing {
				if name[1:] != line[1:] {
					continue
				}
				if err := setLineStart(file, start, line, name[0]); err != nil {
					return err
				}
				delete(missing, name)
				break
			}
		}
		if len(missing) == 0 {
			return nil
		}
		if pass == "use" {
			break
		}
		added := []byte{'\n'}
		for _, line := range slices.Sorted(maps.Keys(missing)) {
			added = append(added, unusedName)
			added = append(added, line[1:]...)
		}
		if len(current)+len(added) > maxHostsFile {
			return errHostsFileTooLarge
		}
		if err := appendHostsFile(path, added); err != nil {
			return err
		}
	}
	return errors.New("the names added to the hosts file did not stay")
}

func readHostsFile(file *os.File) ([]byte, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat the hosts file: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > maxHostsFile {
		return nil, errHostsFileTooLarge
	}
	current, err := io.ReadAll(io.NewSectionReader(file, 0, maxHostsFile))
	if err != nil {
		return nil, fmt.Errorf("read the hosts file: %w", err)
	}
	return current, nil
}

func appendHostsFile(path string, added []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0) //nolint:gosec // as in writePodNames
	if err != nil {
		return fmt.Errorf("open the hosts file: %w", err)
	}
	defer func() { _ = file.Close() }()
	if _, err := file.Write(added); err != nil {
		return fmt.Errorf("add pod names: %w", err)
	}
	return nil
}

func setLineStart(file *os.File, offset int, line string, first byte) error {
	still := make([]byte, len(line))
	if _, err := file.ReadAt(still, int64(offset)); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read a pod name: %w", err)
	}
	if string(still) != line {
		return nil
	}
	if _, err := file.WriteAt([]byte{first}, int64(offset)); err != nil {
		return fmt.Errorf("change a pod name: %w", err)
	}
	return nil
}

func podNameLine(address, name string) (string, bool) {
	if strings.ContainsAny(address+name, "#\n") || len(strings.Fields(address+" "+name)) != 2 {
		return "", false
	}
	return address + " " + name + podNameMark, true
}
