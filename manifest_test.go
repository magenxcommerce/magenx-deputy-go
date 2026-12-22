package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
)

const fakeSetfacl = `#!/bin/sh
echo "setfacl $*" >> "$FAKE_DIR/log"
exit 0
`

// manifestEnv is a stack env whose deployer can run the manifest: fake setfacl, a manifest root.
func manifestEnv(t *testing.T) (*stackEnv, string) {
	t.Helper()
	e := newStackEnv(t)
	setfacl := filepath.Join(e.fake, "setfacl")
	writeFile(t, setfacl, fakeSetfacl, 0o755)
	e.deployer.cfg.SetfaclBinary = setfacl
	root := filepath.Join(filepath.Dir(e.dir), "home")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	e.deployer.cfg.ManifestRoots = []string{root}
	return e, root
}

func stackFiles(manifest string, extra map[string]string) map[string]string {
	files := map[string]string{"docker-compose.yml": "services: {}\n", ".env": "BRAND=shop\n", "deputy-stack.yaml": manifest}
	for k, v := range extra {
		files[k] = v
	}
	return files
}

func envValue(t *testing.T, file, name string) string {
	t.Helper()
	re := regexp.MustCompile(`(?m)^` + name + `=(.*)$`)
	matches := re.FindAllStringSubmatch(readFile(t, file), -1)
	if len(matches) != 1 {
		t.Fatalf("%s: %d lines for %s\n%s", file, len(matches), name, readFile(t, file))
	}
	return matches[0][1]
}

const filesManifest = `version: 1
files:
  - path: .env.customer
    template: .env.customer.template
  - path: custom
    template: custom.template
    mode: "0750"
    acl: ["u:165532:rX"]
secrets:
  file: .env.secrets
  generate:
    - name: CRYPT_KEY
    - name: MARIADB_PASSWORD
      length: 40
      charset: hex
`

func TestStackManifestFilesAndSecrets(t *testing.T) {
	e, _ := manifestEnv(t)
	e.deployer.cfg.EnvFiles = []string{".env", ".env.customer", ".env.secrets"}
	secrets := filepath.Join(e.shared, ".env.secrets") // the shared link source of newStackEnv
	writeFile(t, secrets, "SECRET=1\nCRYPT_KEY=\"\"\n", 0o644)

	d1 := e.addRelease("v1.0.0", nil, stackFiles(filesManifest, map[string]string{
		".env.customer.template":  "# DOMAIN=\n",
		"custom.template/php.ini": "; php\n",
	}))
	if err := e.deploy("v1.0.0", d1); err != nil {
		t.Fatal(err)
	}
	release := filepath.Join(e.dir, "releases", "v1.0.0")
	shared := e.deployer.cfg.SharedDir
	if got := readFile(t, filepath.Join(release, ".env.customer")); got != "# DOMAIN=\n" {
		t.Fatalf(".env.customer through the link=%q", got)
	}
	if target, _ := os.Readlink(filepath.Join(release, "custom")); target != filepath.Join(shared, "custom") {
		t.Fatalf("custom links to %q", target)
	}
	if got := readFile(t, filepath.Join(release, "custom", "php.ini")); got != "; php\n" {
		t.Fatalf("custom/php.ini=%q", got)
	}
	if info, _ := os.Stat(filepath.Join(shared, "custom")); info.Mode().Perm() != 0o750 {
		t.Fatalf("custom mode=%v", info.Mode())
	}
	if !strings.Contains(e.log(), "setfacl -R -m u:165532:rX,d:u:165532:rX -- "+filepath.Join(shared, "custom")) {
		t.Fatalf("setfacl not run on custom\n%s", e.log())
	}

	// existing values kept, the empty one filled in place, the missing one appended; 0600
	if got := envValue(t, secrets, "SECRET"); got != "1" {
		t.Fatalf("SECRET=%q", got)
	}
	crypt := envValue(t, secrets, "CRYPT_KEY")
	if !regexp.MustCompile(`^[A-Za-z0-9]{32}$`).MatchString(crypt) {
		t.Fatalf("CRYPT_KEY=%q", crypt)
	}
	password := envValue(t, secrets, "MARIADB_PASSWORD")
	if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(password) {
		t.Fatalf("MARIADB_PASSWORD=%q", password)
	}
	if info, _ := os.Stat(secrets); info.Mode().Perm() != 0o600 {
		t.Fatalf("secrets mode=%v", info.Mode())
	}

	// next release: the server files stay, a new template file is added, the secrets do not change
	writeFile(t, filepath.Join(shared, ".env.customer"), "DOMAIN=shop.example\n", 0o640)
	d2 := e.addRelease("v2.0.0", nil, stackFiles(filesManifest, map[string]string{
		".env.customer.template":    "# DOMAIN= changed\n",
		"custom.template/php.ini":   "; php changed\n",
		"custom.template/extra.vcl": "# vcl\n",
	}))
	if err := e.deploy("v2.0.0", d2); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(shared, ".env.customer")); got != "DOMAIN=shop.example\n" {
		t.Fatalf(".env.customer overwritten: %q", got)
	}
	if got := readFile(t, filepath.Join(shared, "custom", "php.ini")); got != "; php\n" {
		t.Fatalf("custom/php.ini overwritten: %q", got)
	}
	if got := readFile(t, filepath.Join(shared, "custom", "extra.vcl")); got != "# vcl\n" {
		t.Fatalf("custom/extra.vcl=%q", got)
	}
	if envValue(t, secrets, "CRYPT_KEY") != crypt || envValue(t, secrets, "MARIADB_PASSWORD") != password {
		t.Fatal("secrets changed on the second deploy")
	}
}

func TestStackManifestSecretsFromTemplate(t *testing.T) {
	e, _ := manifestEnv(t)
	// no shared link: the secrets file lives in shared_dir
	e.deployer.cfg.SharedLinks = nil
	manifest := `version: 1
secrets:
  template: .env.secrets.template
  generate:
    - name: VARNISH_SECRET
`
	d := e.addRelease("v1.0.0", nil, stackFiles(manifest, map[string]string{
		".env.secrets.template": "## generated\nTUNNEL_TOKEN=\"\"\nVARNISH_SECRET=''\n",
	}))
	if err := e.deploy("v1.0.0", d); err != nil {
		t.Fatal(err)
	}
	secrets := filepath.Join(e.deployer.cfg.SharedDir, ".env.secrets")
	got := readFile(t, secrets)
	if !strings.HasPrefix(got, "## generated\nTUNNEL_TOKEN=\"\"\nVARNISH_SECRET=") {
		t.Fatalf("secrets=%q", got)
	}
	if len(envValue(t, secrets, "VARNISH_SECRET")) != 32 {
		t.Fatalf("VARNISH_SECRET not generated: %q", got)
	}
	release := filepath.Join(e.dir, "releases", "v1.0.0")
	if readFile(t, filepath.Join(release, ".env.secrets")) != got {
		t.Fatal(".env.secrets not linked into the release")
	}
}

func TestStackManifestRefusesSecretsThroughSymlink(t *testing.T) {
	e, _ := manifestEnv(t)
	tmpfs := filepath.Join(e.fake, "decrypted.env")
	writeFile(t, tmpfs, "SECRET=1\n", 0o600)
	secrets := filepath.Join(e.shared, ".env.secrets")
	_ = os.Remove(secrets)
	if err := os.Symlink(tmpfs, secrets); err != nil {
		t.Fatal(err)
	}
	d := e.addRelease("v1.0.0", nil, stackFiles("version: 1\nsecrets:\n  generate:\n    - name: VARNISH_SECRET\n", nil))
	err := e.deploy("v1.0.0", d)
	if err == nil || !strings.Contains(err.Error(), "does not generate secrets through it") {
		t.Fatalf("err=%v", err)
	}
	if readFile(t, tmpfs) != "SECRET=1\n" {
		t.Fatal("secrets written through the symlink")
	}
	if e.current() != "" || e.releaseCount() != 0 {
		t.Fatalf("failed deploy left current=%q releases=%d", e.current(), e.releaseCount())
	}
}

func TestStackManifestDirs(t *testing.T) {
	e, root := manifestEnv(t)
	// only root may give a folder to another user: as any other user the test owns the folders itself
	owner := `"1${DHI_STACK_UID}"`
	wantUID, wantGID := uint32(165532), uint32(165532)
	if os.Geteuid() != 0 {
		wantUID, wantGID = uint32(os.Geteuid()), uint32(os.Getegid())
		owner = fmt.Sprintf(`"%d:%d"`, wantUID, wantGID)
	}
	manifest := `version: 1
dirs:
  - path: ${MAGENTO_ROOT_PATH}/shared/var/tmp
    owner: ` + owner + `
    mode: "2770"
    acl: ["u:1${DHI_STACK_UID}:rwX"]
`
	env := "BRAND=shop\nMAGENTO_ROOT_PATH=\"" + root + "/${BRAND}\"\nDHI_STACK_UID=65532\n"
	d := e.addRelease("v1.0.0", nil, map[string]string{"docker-compose.yml": "services: {}\n", ".env": env, "deputy-stack.yaml": manifest})
	if err := e.deploy("v1.0.0", d); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"shop", "shop/shared", "shop/shared/var", "shop/shared/var/tmp"} {
		info, err := os.Stat(filepath.Join(root, p))
		if err != nil {
			t.Fatal(err)
		}
		st := info.Sys().(*syscall.Stat_t)
		if st.Uid != wantUID || st.Gid != wantGID {
			t.Fatalf("%s owner=%d:%d", p, st.Uid, st.Gid)
		}
		if info.Mode()&os.ModeSetgid == 0 || info.Mode().Perm() != 0o770 {
			t.Fatalf("%s mode=%v", p, info.Mode())
		}
	}
	tmp := filepath.Join(root, "shop", "shared", "var", "tmp")
	if !strings.Contains(e.log(), "setfacl -m u:165532:rwX,d:u:165532:rwX -- "+tmp+"\n") {
		t.Fatalf("setfacl not run (or recursive) on the dir\n%s", e.log())
	}

	// drift is corrected on the next deploy, never recursively
	if err := os.Chmod(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	d2 := e.addRelease("v2.0.0", nil, map[string]string{"docker-compose.yml": "services: {}\n", ".env": env, "deputy-stack.yaml": manifest})
	if err := e.deploy("v2.0.0", d2); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(tmp); info.Mode().Perm() != 0o770 {
		t.Fatalf("mode not restored: %v", info.Mode())
	}
}

func TestStackManifestDirsRefused(t *testing.T) {
	for name, tc := range map[string]struct{ path, want string }{
		"outside roots":      {"/etc/deputy-test", "not below stack.manifest_roots"},
		"escape with ..":     {"${ROOT}/../outside", "not below stack.manifest_roots"},
		"undefined variable": {"${NOPE}/x", "undefined variable NOPE"},
		"relative":           {"var/tmp", "not an absolute path"},
	} {
		t.Run(name, func(t *testing.T) {
			e, root := manifestEnv(t)
			manifest := "version: 1\ndirs:\n  - path: " + tc.path + "\n"
			d := e.addRelease("v1.0.0", nil, map[string]string{
				"docker-compose.yml": "services: {}\n", ".env": "ROOT=" + root + "\n", "deputy-stack.yaml": manifest,
			})
			err := e.deploy("v1.0.0", d)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v, want %q", err, tc.want)
			}
			if _, err := os.Stat("/etc/deputy-test"); err == nil {
				t.Fatal("created outside the roots")
			}
			if e.current() != "" || e.releaseCount() != 0 {
				t.Fatalf("failed deploy left current=%q releases=%d", e.current(), e.releaseCount())
			}
		})
	}
}

func TestStackManifestInvalid(t *testing.T) {
	for name, tc := range map[string]struct{ manifest, want string }{
		"version":         {"version: 2\n", "version must be 1"},
		"unknown key":     {"version: 1\nhooks: []\n", "field hooks not found"},
		"absolute file":   {"version: 1\nfiles:\n  - path: /etc/passwd\n", "must be a path inside the release"},
		"escaping file":   {"version: 1\nfiles:\n  - path: ../x\n", "must be a path inside the release"},
		"release file":    {"version: 1\nfiles:\n  - path: .deputy-release\n", "cannot be linked"},
		"twice":           {"version: 1\nfiles:\n  - path: a\n  - path: a\n", "listed twice"},
		"setuid":          {"version: 1\nfiles:\n  - path: a\n    mode: \"4755\"\n", "setuid"},
		"world writable":  {"version: 1\nfiles:\n  - path: a\n    mode: \"0777\"\n", "write for others"},
		"bad acl":         {"version: 1\nfiles:\n  - path: a\n    acl: [\"u:1:rw,o::rwx\"]\n", "invalid entry"},
		"secret name":     {"version: 1\nsecrets:\n  generate:\n    - name: 1X\n", "invalid variable name"},
		"secret length":   {"version: 1\nsecrets:\n  generate:\n    - name: X\n      length: 8\n", "16 to 256"},
		"missing no tmpl": {"version: 1\nfiles:\n  - path: .env.local\n", "no template"},
	} {
		t.Run(name, func(t *testing.T) {
			e, _ := manifestEnv(t)
			d := e.addRelease("v1.0.0", nil, stackFiles(tc.manifest, nil))
			err := e.deploy("v1.0.0", d)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v, want %q", err, tc.want)
			}
			if e.releaseCount() != 0 || strings.Contains(e.log(), " pull ") {
				t.Fatalf("failed manifest: releases=%d\n%s", e.releaseCount(), e.log())
			}
		})
	}
}

func TestStackManifestDisabled(t *testing.T) {
	e, _ := manifestEnv(t)
	e.deployer.cfg.Manifest = "-"
	d := e.addRelease("v1.0.0", nil, stackFiles("version: 2\n", nil))
	if err := e.deploy("v1.0.0", d); err != nil {
		t.Fatalf("manifest read although disabled: %v", err)
	}
}

func TestEmptyEnvValue(t *testing.T) {
	for v, want := range map[string]bool{"": true, " ": true, `""`: true, "''": true, "x": false, "#x": false, `"a"`: false} {
		if got := emptyEnvValue(v); got != want {
			t.Errorf("emptyEnvValue(%q)=%v", v, got)
		}
	}
}
