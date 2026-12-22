package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func composeTestStack(t *testing.T) (StackConfig, string) {
	t.Helper()
	cfg := StackConfig{Enabled: true, Dir: t.TempDir(), EnvFiles: []string{".env", ".env.customer", ".env.secrets"}, Profiles: []string{"adminer"}}
	cfg.applyDefaults("shop")
	release := filepath.Join(cfg.Dir, "releases", "v1.2.0")
	if err := os.MkdirAll(release, 0o750); err != nil {
		t.Fatal(err)
	}
	return cfg, release
}

func TestComposeCommandUsesCurrentRelease(t *testing.T) {
	cfg, release := composeTestStack(t)
	// relative link, as the deploys write it
	if err := os.Symlink(filepath.Join("releases", "v1.2.0"), filepath.Join(cfg.Dir, "current")); err != nil {
		t.Fatal(err)
	}
	got, err := composeCommand(cfg, []string{"run", "--rm", "-w", "/opt/shop/magento/releases/x", "magento", "cache:flush"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"compose", "--project-name", "shop", "--project-directory", release,
		"-f", filepath.Join(release, "docker-compose.yml"), "-f", filepath.Join(release, "docker-compose.release.yml"),
		"--env-file", filepath.Join(release, ".env"), "--env-file", filepath.Join(release, ".env.customer"),
		"--env-file", filepath.Join(release, ".env.secrets"), "--profile", "adminer",
		"run", "--rm", "-w", "/opt/shop/magento/releases/x", "magento", "cache:flush"}
	if !slices.Equal(got, want) {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestComposeCommandRefuses(t *testing.T) {
	cfg, _ := composeTestStack(t)
	if _, err := composeCommand(cfg, []string{"ps"}); err == nil || !strings.Contains(err.Error(), "no stack deployed") {
		t.Fatalf("no current link: %v", err)
	}
	if err := os.Symlink(filepath.Join("releases", "gone"), filepath.Join(cfg.Dir, "current")); err != nil {
		t.Fatal(err)
	}
	if _, err := composeCommand(cfg, []string{"ps"}); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("dangling current link: %v", err)
	}
	cfg.Enabled = false
	if _, err := composeCommand(cfg, []string{"ps"}); err == nil || !strings.Contains(err.Error(), "stack.enabled") {
		t.Fatalf("stack disabled: %v", err)
	}
}

func TestRunComposeExecsDocker(t *testing.T) {
	dir := t.TempDir()
	stackDir := filepath.Join(dir, "stack")
	release := filepath.Join(stackDir, "releases", "v1.2.0")
	if err := os.MkdirAll(release, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(release, filepath.Join(stackDir, "current")); err != nil {
		t.Fatal(err)
	}
	docker := filepath.Join(dir, "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	example, err := os.ReadFile("config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	config := strings.Replace(string(example), "stack:\n  enabled: false\n", "stack:\n  enabled: true\n  docker_binary: "+docker+"\n", 1)
	config = strings.Replace(config, "  dir: /opt/mystore/stack\n", "  dir: "+stackDir+"\n", 1)
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotBin string
	var gotArgv []string
	saved := execCompose
	t.Cleanup(func() { execCompose = saved })
	execCompose = func(bin string, argv []string, env []string) error {
		gotBin, gotArgv = bin, argv
		return os.ErrPermission
	}

	if code := runCompose([]string{"-config", configPath, "--", "ps", "--all"}); code != 1 {
		t.Fatalf("exit %d after a failed exec, want 1", code)
	}
	if gotBin != docker || len(gotArgv) < 3 || gotArgv[0] != docker || gotArgv[1] != "compose" {
		t.Fatalf("exec %s %q", gotBin, gotArgv)
	}
	if tail := gotArgv[len(gotArgv)-2:]; !slices.Equal(tail, []string{"ps", "--all"}) {
		t.Fatalf("arguments %q, want ps --all last", gotArgv)
	}
	if !slices.Contains(gotArgv, release) || !slices.Contains(gotArgv, "mystore") {
		t.Fatalf("argv %q: want the project directory %s and project mystore", gotArgv, release)
	}
	if code := runCompose([]string{"-config", configPath}); code != 2 {
		t.Fatalf("no command: exit %d, want 2", code)
	}
}
