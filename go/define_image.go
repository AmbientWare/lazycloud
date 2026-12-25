package lazycloud

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/AmbientWare/lazycloud-go/internal/api"
	"github.com/AmbientWare/lazycloud-go/internal/manifest"
)

const googleCredentials = "GOOGLE_APPLICATION_CREDENTIALS" //nolint:gosec // G101: the name of an environment variable.

// describe is the manifest's form of an image; a nil one is the zero Image.
func (i *Image) describe() (manifest.Image, error) {
	if i == nil {
		i = &Image{}
	}
	if i.ID != "" {
		if !reflect.DeepEqual(*i, Image{ID: i.ID}) {
			return manifest.Image{}, errors.New("an image with an ID is already built; set nothing else with it")
		}
		return manifest.Image{ImageId: &i.ID}, nil
	}
	definition, err := i.definition()
	if err != nil {
		return manifest.Image{}, err
	}
	context, err := i.context()
	if err != nil {
		return manifest.Image{}, err
	}
	encoded, err := json.Marshal(definition)
	if err != nil {
		return manifest.Image{}, fmt.Errorf("encode the definition: %w", err)
	}
	return manifest.Image{
		Definition:     new(json.RawMessage(encoded)),
		Context:        context,
		FollowsMachine: unlessZero(i.Architecture == ""),
	}, nil
}

// definition is the public API's form of an image, without the archive of its
// context.
func (i *Image) definition() (api.ImageDefinition, error) {
	definition := api.ImageDefinition{BaseImage: unlessZero(i.Base)}
	if i.Architecture != "" {
		architecture := api.ImageDefinitionArchitecture(i.Architecture)
		if !architecture.Valid() {
			return definition, fmt.Errorf("architecture %q is not AMD64 or ARM64", i.Architecture)
		}
		definition.Architecture = &architecture
	}
	if i.GPU != "" {
		if i.GPU == AnyGPU || !api.GPUType(i.GPU).Valid() {
			return definition, fmt.Errorf("a build runs on one GPU model, not %q", i.GPU)
		}
		definition.GPU = new(string(i.GPU))
	}
	if i.Dockerfile != "" {
		if i.Base != "" {
			return definition, errors.New("a Dockerfile names its own base image; set Dockerfile or Base, not both")
		}
		dockerfile, err := os.ReadFile(i.Dockerfile)
		if err != nil {
			return definition, fmt.Errorf("read the Dockerfile: %w", err)
		}
		definition.Dockerfile = new(string(dockerfile))
	}
	credentials, err := registryCredentials(i.Credentials)
	if err != nil {
		return definition, err
	}
	if len(credentials) > 0 {
		definition.BaseImageCredentials = &credentials
	}
	commands := i.Commands
	if i.Docker {
		commands = slices.Concat(dockerInstallCommands(), commands)
	}
	if len(commands) > 0 {
		steps := make([]api.ImageStep, len(commands))
		for n, command := range commands {
			steps[n] = api.ImageStep{Kind: api.Shell, Command: &command}
		}
		definition.Steps = &steps
	}
	if len(i.Env) > 0 {
		definition.Env = &i.Env
	}
	if secrets := unique(i.Secrets); len(secrets) > 0 {
		definition.Secrets = &secrets
	}
	return definition, nil
}

// context is the local files the build reads, or nil when it reads none.
func (i *Image) context() (*manifest.ImageContext, error) {
	directory := i.ContextDir
	if directory == "" {
		if i.Dockerfile == "" && len(i.Include) == 0 {
			return nil, nil
		}
		directory = filepath.Dir(i.Dockerfile)
	}
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return nil, fmt.Errorf("find the build context: %w", err)
	}
	info, err := os.Stat(absolute)
	if err != nil {
		return nil, fmt.Errorf("read the build context: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("the build context %s is not a directory", absolute)
	}
	context := &manifest.ImageContext{Directory: absolute}
	var include []string
	for _, pattern := range i.Include {
		pattern = path.Clean(filepath.ToSlash(pattern))
		if path.IsAbs(pattern) || pattern == ".." || strings.HasPrefix(pattern, "../") {
			return nil, fmt.Errorf("include %q is outside the build context %s", pattern, absolute)
		}
		if pattern == "." {
			pattern = "*"
		}
		include = append(include, pattern)
	}
	if include != nil {
		context.Include = &include
	}
	return context, nil
}

func registryCredentials(named map[string]string) (map[string]string, error) {
	resolved := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(named)) {
		value := cmp.Or(named[name], os.Getenv(name))
		if value == "" {
			return nil, fmt.Errorf("missing registry credential environment variable: %s", name)
		}
		if name == googleCredentials {
			var err error
			if value, err = serviceAccount(value); err != nil {
				return nil, err
			}
		}
		resolved[name] = value
	}
	return resolved, nil
}

// serviceAccount is Google's key file as JSON, given its content or its path.
func serviceAccount(value string) (string, error) {
	content := []byte(value)
	if !strings.HasPrefix(strings.TrimSpace(value), "{") {
		var err error
		if content, err = os.ReadFile(value); err != nil { //nolint:gosec // G304: the user names their own key file.
			return "", fmt.Errorf("read %s: %w", googleCredentials, err)
		}
	}
	var key struct {
		Type        string `json:"type"`
		ClientEmail string `json:"client_email"`
		PrivateKey  string `json:"private_key"`
	}
	if json.Unmarshal(content, &key) != nil || key.Type != "service_account" || key.ClientEmail == "" || key.PrivateKey == "" {
		return "", fmt.Errorf("%s is not service-account JSON", googleCredentials)
	}
	return string(content), nil
}

func dockerInstallCommands() []string {
	const distribution = `set -eu; . /etc/os-release; ` +
		`case "$ID" in debian|ubuntu) ;; ` +
		`*) echo "Docker installation supports only Debian and Ubuntu base images; got $ID" ` +
		`>&2; exit 64 ;; esac; `
	return []string{
		`apt-get update && DEBIAN_FRONTEND=noninteractive ` +
			`apt-get install -y ca-certificates curl gnupg`,
		distribution +
			`install -m 0755 -d /etc/apt/keyrings; ` +
			`curl -fsSL "https://download.docker.com/linux/$ID/gpg" ` +
			`| gpg --dearmor --yes -o /etc/apt/keyrings/docker.gpg; ` +
			`chmod a+r /etc/apt/keyrings/docker.gpg`,
		distribution +
			`test -n "${VERSION_CODENAME:-}" || ` +
			`(echo "Docker installation requires VERSION_CODENAME in /etc/os-release" ` +
			`>&2; exit 64); ` +
			`printf 'deb [arch=%s signed-by=/etc/apt/keyrings/docker.gpg] %s %s stable\n' ` +
			`"$(dpkg --print-architecture)" "https://download.docker.com/linux/$ID" ` +
			`"$VERSION_CODENAME" > /etc/apt/sources.list.d/docker.list`,
		`apt-get update && apt-get install -y docker-ce docker-ce-cli containerd.io ` +
			`docker-buildx-plugin docker-compose-plugin iptables`,
		`test -x /usr/local/bin/docker-compose || ` +
			`ln -sf /usr/libexec/docker/cli-plugins/docker-compose ` +
			`/usr/local/bin/docker-compose`,
		// A sandboxed container has only the legacy tables.
		`update-alternatives --set iptables /usr/sbin/iptables-legacy && ` +
			`update-alternatives --set ip6tables /usr/sbin/ip6tables-legacy`,
		`docker --version && docker compose version`,
		`apt-get clean && rm -rf /var/lib/apt/lists/*`,
	}
}
