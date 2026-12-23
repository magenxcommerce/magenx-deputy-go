package main

import (
	"os"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
)

func TestDockerConfigKey(t *testing.T) {
	for registry, want := range map[string]string{
		"docker.io":            "https://index.docker.io/v1/",
		"index.docker.io":      "https://index.docker.io/v1/",
		"ghcr.io":              "ghcr.io",
		"registry-1.docker.io": "registry-1.docker.io",
		"registry.example.com": "registry.example.com",
	} {
		if got := dockerConfigKey(registry); got != want {
			t.Errorf("dockerConfigKey(%q)=%q, want %q", registry, got, want)
		}
	}
}

// cosign finds the login deputy writes: the keychain it uses looks Docker Hub up as https://index.docker.io/v1/.
func TestWriteDockerConfigIsFoundByTheKeychain(t *testing.T) {
	for registry, repository := range map[string]string{
		"docker.io":       "docker.io/acme/magento-release",
		"index.docker.io": "acme/magento-release",
		"ghcr.io":         "ghcr.io/acme/magento-release",
	} {
		dir, err := writeDockerConfig(registry, "puller", "token1", Identity{})
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("DOCKER_CONFIG", dir)
		repo, err := name.NewRepository(repository)
		if err != nil {
			t.Fatal(err)
		}
		a, err := authn.DefaultKeychain.Resolve(repo)
		if err != nil {
			t.Fatal(err)
		}
		c, err := a.Authorization()
		if err != nil {
			t.Fatal(err)
		}
		if c.Username != "puller" || c.Password != "token1" {
			t.Errorf("login of %s written for %s: keychain found %q", repository, registry, c.Username)
		}
		os.RemoveAll(dir)
	}
}

func TestStackOCIConfig(t *testing.T) {
	codeLogin := OCIConfig{Username: "shop", LoginEnv: "CODE_REGISTRY_PASSWORD"}
	stackLogin := OCIConfig{Username: "platform", LoginEnv: "REGISTRY_PASSWORD"}
	tests := []struct {
		name, bundle, registry, username string
		want                             OCIConfig
		field                            string
	}{
		{"no stack login", "ghcr.io/acme/magento-stack", "ghcr.io", "", codeLogin, ""},
		{"bundle on the stack registry", "ghcr.io/acme/magento-stack", "ghcr.io", "platform", stackLogin, "stack.registry_username"},
		{"Docker Hub names", "docker.io/acme/magento-stack", "index.docker.io", "platform", stackLogin, "stack.registry_username"},
		{"Docker Hub short name", "acme/magento-stack", "docker.io", "platform", stackLogin, "stack.registry_username"},
		{"bundle on another registry", "ghcr.io/acme/magento-stack", "docker.io", "platform", codeLogin, ""},
	}
	for _, tt := range tests {
		cfg := Config{OCI: codeLogin}
		cfg.Stack.OCIRepository = tt.bundle
		cfg.Stack.Registry = tt.registry
		cfg.Stack.RegistryUsername = tt.username
		cfg.Stack.RegistryLoginEnv = "REGISTRY_PASSWORD"
		got, field := stackOCIConfig(cfg)
		if got != tt.want || field != tt.field {
			t.Errorf("%s: stackOCIConfig=%+v %q, want %+v %q", tt.name, got, field, tt.want, tt.field)
		}
	}
}

func TestStackOCIClientNamesTheStackLoginInErrors(t *testing.T) {
	cfg := Config{OCI: OCIConfig{Username: "shop", LoginEnv: "CODE_REGISTRY_PASSWORD"}}
	cfg.Stack.OCIRepository = "docker.io/acme/magento-stack"
	cfg.Stack.Registry = "docker.io"
	cfg.Stack.RegistryUsername = "platform"
	cfg.Stack.RegistryLoginEnv = "STACK_TOKEN"
	t.Setenv("STACK_TOKEN", "")
	_, err := stackOCIClient(cfg).options(t.Context())
	if err == nil || err.Error() != "stack.registry_username is set but STACK_TOKEN is empty" {
		t.Fatalf("err=%v", err)
	}
}

func TestWatcherClientPerTarget(t *testing.T) {
	cfg := Config{OCI: OCIConfig{Username: "shop", LoginEnv: "CODE_REGISTRY_PASSWORD"}}
	cfg.Stack.OCIRepository = "docker.io/acme/magento-stack"
	cfg.Stack.Registry = "docker.io"
	cfg.Stack.RegistryUsername = "platform"
	cfg.Stack.RegistryLoginEnv = "REGISTRY_PASSWORD"
	w := &watcher{cfg: cfg, oci: ociClient{cfg: cfg.OCI}}
	if c := w.client(&watchTarget{name: "stack"}); c.cfg.Username != "platform" || c.cfg.LoginEnv != "REGISTRY_PASSWORD" {
		t.Errorf("stack target login=%+v", c.cfg)
	}
	if c := w.client(&watchTarget{name: "code"}); c.cfg.Username != "shop" {
		t.Errorf("code target login=%+v", c.cfg)
	}
	cfg.Stack.RegistryUsername = ""
	w.cfg = cfg
	if c := w.client(&watchTarget{name: "stack"}); c.cfg.Username != "shop" {
		t.Errorf("stack target without stack login=%+v", c.cfg)
	}
}
