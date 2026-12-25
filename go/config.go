package lazycloud

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	defaultEndpoint   = "https://lazycloud.dev"
	defaultProfile    = "default"
	defaultRetryDelay = 500 * time.Millisecond

	configFileMode = 0o600
	maxConfigBytes = 1 << 20
)

type profile struct {
	Endpoint  string `yaml:"endpoint"`
	Workspace string `yaml:"workspace"`
	Token     string `yaml:"token"`
	TLS       bool   `yaml:"tls"`
}

type configFile struct {
	ActiveProfile string             `yaml:"active_profile"`
	Profiles      map[string]profile `yaml:"profiles"`
}

// platform is where API calls go and as whom. It is comparable: equal ones
// reach the same workspace the same way.
type platform struct {
	endpoint   string
	token      string
	workspace  string
	socket     string
	retryDelay time.Duration
}

type workspaceKey struct{}

// WithWorkspace makes calls given the returned context use the named
// workspace instead of LAZYCLOUD_WORKSPACE or the active profile's.
func WithWorkspace(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, workspaceKey{}, strings.TrimSpace(name))
}

// IsLocal reports whether this process runs outside a LazyCloud container.
func IsLocal() bool { return environment("CONTAINER_ID") == "" }

func environment(name string) string { return strings.TrimSpace(os.Getenv(name)) }

func connect(ctx context.Context) (platform, error) {
	selected, err := selectedProfile()
	if err != nil {
		return platform{}, err
	}
	workspace, _ := ctx.Value(workspaceKey{}).(string)
	c := platform{
		token:      cmp.Or(environment("LAZYCLOUD_TOKEN"), selected.Token),
		workspace:  cmp.Or(workspace, environment("LAZYCLOUD_WORKSPACE"), strings.TrimSpace(selected.Workspace)),
		retryDelay: defaultRetryDelay,
	}
	tls := selected.TLS
	if value := environment("LAZYCLOUD_TLS"); value != "" {
		if tls, err = strconv.ParseBool(strings.ToLower(value)); err != nil {
			return platform{}, &ConfigurationError{Message: "LAZYCLOUD_TLS must be true or false"}
		}
	}
	if value := environment("LAZYCLOUD_RETRY_DELAY_SECONDS"); value != "" {
		seconds, err := strconv.ParseFloat(value, 64)
		if err != nil || !(seconds >= 0 && seconds <= maxRetryDelay.Seconds()) {
			return platform{}, &ConfigurationError{Message: "LAZYCLOUD_RETRY_DELAY_SECONDS must be a number of seconds from 0 to 8"}
		}
		c.retryDelay = time.Duration(seconds * float64(time.Second))
	}
	endpoint := cmp.Or(environment("LAZYCLOUD_ENDPOINT"), strings.TrimSpace(selected.Endpoint), defaultEndpoint)
	c.endpoint = endpointURL(endpoint, tls)
	if c.token == "" {
		c.socket = environment("LAZYCLOUD_CONTAINER_API")
		if c.socket == "" {
			return platform{}, &ConfigurationError{Message: "no access token is configured; run `lazycloud login` or set LAZYCLOUD_TOKEN"}
		}
	}
	if c.workspace == "" {
		return platform{}, &ConfigurationError{Message: "no workspace is selected; use WithWorkspace, set LAZYCLOUD_WORKSPACE or run `lazycloud login`"}
	}
	return c, nil
}

func endpointURL(endpoint string, tls bool) string {
	if !strings.Contains(endpoint, "://") {
		scheme := "http"
		if tls {
			scheme = "https"
		}
		endpoint = scheme + "://" + endpoint
	}
	return strings.TrimRight(endpoint, "/")
}

func selectedProfile() (profile, error) {
	path, err := configPath()
	if err != nil {
		return profile{}, err
	}
	config, err := readConfig(path)
	if err != nil {
		return profile{}, err
	}
	name := cmp.Or(environment("LAZYCLOUD_PROFILE"), config.ActiveProfile, defaultProfile)
	selected, found := config.Profiles[name]
	if !found && name != defaultProfile {
		return profile{}, &ConfigurationError{Message: "profile not found: " + name}
	}
	return selected, nil
}

func configPath() (string, error) {
	if path := environment("LAZYCLOUD_CONFIG"); path != "" {
		return expandHome(path)
	}
	home, err := stateHome()
	return filepath.Join(home, "config.yaml"), err
}

func stateHome() (string, error) {
	return expandHome(cmp.Or(environment("LAZYCLOUD_HOME"), "~/.lazycloud"))
}

func expandHome(path string) (string, error) {
	rest, relative := strings.CutPrefix(path, "~")
	if !relative || (rest != "" && rest[0] != '/') {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find the home directory: %w", err)
	}
	return filepath.Join(home, rest), nil
}

// readConfig refuses a file another user could have put there, since it holds
// the token, and keeps it readable by its owner only.
func readConfig(path string) (configFile, error) {
	refused := func(problem string) (configFile, error) {
		return configFile{}, &ConfigurationError{Message: "profile config " + problem + ": " + path}
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // The path is the user's own setting.
	if errors.Is(err, os.ErrNotExist) {
		return configFile{}, nil
	}
	if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EMLINK) {
		return refused("is a symlink; refusing to read it")
	}
	if err != nil {
		return configFile{}, fmt.Errorf("open the profile config: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return configFile{}, fmt.Errorf("read the profile config: %w", err)
	}
	if !info.Mode().IsRegular() {
		return refused("is not a regular file")
	}
	if status, ok := info.Sys().(*syscall.Stat_t); !ok || int64(status.Uid) != int64(os.Getuid()) {
		return refused("is owned by another user")
	}
	if info.Mode().Perm() != configFileMode {
		if err := file.Chmod(configFileMode); err != nil {
			return configFile{}, fmt.Errorf("restrict the profile config to its owner: %w", err)
		}
	}
	data, err := readBounded(file, maxConfigBytes)
	if err != nil {
		return configFile{}, fmt.Errorf("read the profile config: %w", err)
	}
	var config configFile
	if yaml.Unmarshal(data, &config) != nil {
		// The parser's message can quote the file, and so the token.
		return refused("is not valid")
	}
	return config, nil
}
