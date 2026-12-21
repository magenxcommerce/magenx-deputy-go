package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/big"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"gopkg.in/yaml.v3"
)

// The stack manifest is a file of the stack bundle (stack.manifest, default deputy-stack.yaml). It says what the
// stack needs on the server besides the bundle itself, so a new server needs nothing but deputy:
//
//   - files: server files kept across releases in stack.shared_dir and linked into every release, created from a
//     template of the release when missing, never overwritten (e.g. .env.customer, custom/)
//   - secrets: an env file of the server whose listed keys deputy generates once, when missing or empty, and never
//     changes afterwards (e.g. database passwords in .env.secrets)
//   - dirs: directories outside the release with owner, mode and ACL (e.g. the Magento shared dir), only below
//     stack.manifest_roots, which the server's config sets, not the bundle
//
// Everything is idempotent: deputy applies the manifest on every stack deploy, before the pull, and changes only
// what differs. The bundle is signed with the release key, so the manifest is as trusted as the compose files
// next to it, which can already mount host paths; manifest_roots still keeps dirs to the paths the server allows.
// A bundle without the file deploys as before.

const (
	defaultStackManifest = "deputy-stack.yaml"
	defaultSecretLength  = 32
)

// StackManifest is deputy-stack.yaml of a stack bundle.
type StackManifest struct {
	Version int              `yaml:"version"`
	Files   []ManifestFile   `yaml:"files"`
	Secrets *ManifestSecrets `yaml:"secrets"`
	Dirs    []ManifestDir    `yaml:"dirs"`
}

// ManifestFile is a file or directory of the server, linked into every release at Path.
type ManifestFile struct {
	// Path relative to the release; the server copy is stack.shared_dir/Path, or the source of a
	// stack.shared_links entry with the same target.
	Path string `yaml:"path"`
	// Template, relative to the release: copied when the server copy is missing. A directory template copies
	// each file that is missing on the server, so a later release can add files. Without a template the
	// server copy must exist.
	Template string `yaml:"template"`
	// Owner ("user", "user:group", "uid", "uid:gid") and Mode (octal) of the server copy; empty keeps them.
	Owner string `yaml:"owner"`
	Mode  string `yaml:"mode"`
	// ACL entries (setfacl -m) for the server copy, e.g. "u:165532:rX". A directory gets them recursively,
	// and as default entries for files added later.
	ACL []string `yaml:"acl"`
}

// ManifestSecrets is the env file with the generated secrets of the server, mode 0600.
type ManifestSecrets struct {
	// File relative to the release, linked like a ManifestFile (default .env.secrets).
	File string `yaml:"file"`
	// Template, relative to the release: the start of a missing file, e.g. with empty values the operator
	// fills in. Keys listed in Generate that it leaves empty are generated.
	Template string           `yaml:"template"`
	Generate []ManifestSecret `yaml:"generate"`
}

// ManifestSecret is one key deputy generates when it is missing or empty.
type ManifestSecret struct {
	Name string `yaml:"name"`
	// Length of the value (default 32, 16 to 256).
	Length int `yaml:"length"`
	// Charset: alnum (default, A-Za-z0-9) or hex (0-9a-f).
	Charset string `yaml:"charset"`
}

// ManifestDir is a directory outside the release. Path, Owner and ACL may use ${VAR} of the stack's env files
// (stack.env_files, sourced with /bin/sh). Owner, mode and ACL are set on the directory itself, never
// recursively, so a large media directory costs nothing; its ACL is also set as default entries.
// Missing parent directories are created with the same owner and mode.
type ManifestDir struct {
	Path  string   `yaml:"path"`
	Owner string   `yaml:"owner"`
	Mode  string   `yaml:"mode"`
	ACL   []string `yaml:"acl"`
}

var (
	envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	aclPattern     = regexp.MustCompile(`^(u|user|g|group|m|mask|o|other):[A-Za-z0-9_.-]*:[rwxX-]{1,4}$`)
)

// loadManifest reads the manifest of a release; nil when stack.manifest is "-" or the bundle has none.
func (d *StackDeployer) loadManifest(releaseDir string) (*StackManifest, error) {
	if d.cfg.Manifest == "-" {
		return nil, nil
	}
	file := filepath.Join(releaseDir, d.cfg.Manifest)
	info, err := os.Lstat(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", d.cfg.Manifest)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var m StackManifest
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", d.cfg.Manifest, err)
	}
	if err := m.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", d.cfg.Manifest, err)
	}
	return &m, nil
}

func (m *StackManifest) validate() error {
	if m.Version != 1 {
		return fmt.Errorf("version must be 1, got %d", m.Version)
	}
	targets := map[string]bool{}
	checkTarget := func(field, p string) error {
		if err := checkReleasePath(field, p); err != nil {
			return err
		}
		clean := path.Clean(p)
		if clean == "." || clean == releaseFile {
			return fmt.Errorf("%s: %q cannot be linked", field, p)
		}
		if targets[clean] {
			return fmt.Errorf("%s: %q is listed twice", field, p)
		}
		targets[clean] = true
		return nil
	}
	for i, f := range m.Files {
		field := fmt.Sprintf("files[%d]", i)
		if err := checkTarget(field+".path", f.Path); err != nil {
			return err
		}
		if f.Template != "" {
			if err := checkReleasePath(field+".template", f.Template); err != nil {
				return err
			}
		}
		if err := checkOwnerModeACL(field, f.Owner, f.Mode, f.ACL, false); err != nil {
			return err
		}
	}
	if s := m.Secrets; s != nil {
		if s.File == "" {
			s.File = ".env.secrets"
		}
		if err := checkTarget("secrets.file", s.File); err != nil {
			return err
		}
		if s.Template != "" {
			if err := checkReleasePath("secrets.template", s.Template); err != nil {
				return err
			}
		}
		names := map[string]bool{}
		for i := range s.Generate {
			g := &s.Generate[i]
			if !envNamePattern.MatchString(g.Name) {
				return fmt.Errorf("secrets.generate[%d].name: invalid variable name %q", i, g.Name)
			}
			if names[g.Name] {
				return fmt.Errorf("secrets.generate: %s is listed twice", g.Name)
			}
			names[g.Name] = true
			if g.Length == 0 {
				g.Length = defaultSecretLength
			}
			if g.Length < 16 || g.Length > 256 {
				return fmt.Errorf("secrets.generate[%d].length must be 16 to 256", i)
			}
			if g.Charset == "" {
				g.Charset = "alnum"
			}
			if _, ok := secretCharsets[g.Charset]; !ok {
				return fmt.Errorf("secrets.generate[%d].charset must be alnum or hex", i)
			}
		}
	}
	for i, dir := range m.Dirs {
		field := fmt.Sprintf("dirs[%d]", i)
		if dir.Path == "" {
			return fmt.Errorf("%s.path is required", field)
		}
		// ${VAR} is resolved at deploy time: owner, mode and ACL are checked again then
		if err := checkOwnerModeACL(field, dir.Owner, dir.Mode, dir.ACL, true); err != nil {
			return err
		}
	}
	return nil
}

// checkReleasePath: a non-empty slash path inside the release.
func checkReleasePath(field, p string) error {
	if p == "" {
		return fmt.Errorf("%s is required", field)
	}
	if strings.HasPrefix(p, "/") || escapes(p) || strings.Contains(p, "\\") {
		return fmt.Errorf("%s: %q must be a path inside the release", field, p)
	}
	return nil
}

func checkOwnerModeACL(field, owner, mode string, acl []string, deferVars bool) error {
	if mode != "" {
		if _, err := parseMode(mode); err != nil {
			return fmt.Errorf("%s.mode: %w", field, err)
		}
	}
	if !deferVars || !strings.Contains(owner, "$") {
		if owner != "" {
			if _, _, err := parseOwner(owner); err != nil {
				return fmt.Errorf("%s.owner: %w", field, err)
			}
		}
	}
	for _, e := range acl {
		if deferVars && strings.Contains(e, "$") {
			continue
		}
		if !aclPattern.MatchString(e) {
			return fmt.Errorf("%s.acl: invalid entry %q, want e.g. u:165532:rX", field, e)
		}
	}
	return nil
}

// parseMode reads an octal mode such as 0640 or 2770. setuid and write for others are refused.
func parseMode(s string) (uint32, error) {
	n, err := strconv.ParseUint(s, 8, 32)
	if err != nil || n > 0o7777 {
		return 0, fmt.Errorf("invalid octal mode %q", s)
	}
	if n&0o4000 != 0 {
		return 0, fmt.Errorf("mode %q: setuid is not allowed", s)
	}
	if n&0o002 != 0 {
		return 0, fmt.Errorf("mode %q: write for others is not allowed", s)
	}
	return uint32(n), nil
}

// parseOwner resolves "user", "user:group", "uid" or "uid:gid". Without a group: the user's primary group,
// for a numeric uid without passwd entry the same number (e.g. 165532, a userns-remapped container user).
func parseOwner(spec string) (uid, gid uint32, err error) {
	userPart, groupPart, hasGroup := strings.Cut(spec, ":")
	u, err := lookupUser(userPart)
	if err != nil {
		return 0, 0, err
	}
	if uid, err = parseID(u.Uid); err != nil {
		return 0, 0, fmt.Errorf("uid %q: %w", u.Uid, err)
	}
	if gid, err = parseID(u.Gid); err != nil {
		return 0, 0, fmt.Errorf("gid %q: %w", u.Gid, err)
	}
	if hasGroup {
		g, err := lookupGroup(groupPart)
		if err != nil {
			return 0, 0, err
		}
		if gid, err = parseID(g.Gid); err != nil {
			return 0, 0, fmt.Errorf("gid %q: %w", g.Gid, err)
		}
	}
	return uid, gid, nil
}

// serverPath is where the server keeps a manifest file: the source of a stack.shared_links entry with the same
// target, else stack.shared_dir/target.
func (d *StackDeployer) serverPath(target string) string {
	clean := path.Clean(target)
	for _, l := range d.cfg.SharedLinks {
		if path.Clean(strings.TrimPrefix(l.Target, "/")) == clean {
			return l.Source
		}
	}
	return filepath.Join(d.cfg.SharedDir, filepath.FromSlash(clean))
}

// applyManifestFiles creates the missing server files and secrets, sets their owner, mode and ACL and returns
// the links into the release. A target that stack.shared_links also lists is linked by that entry.
func (d *StackDeployer) applyManifestFiles(ctx context.Context, m *StackManifest, releaseDir string) ([]SharedTarget, error) {
	if m == nil {
		return nil, nil
	}
	var links []SharedTarget
	link := func(target, source string) {
		for _, l := range d.cfg.SharedLinks {
			if path.Clean(strings.TrimPrefix(l.Target, "/")) == path.Clean(target) {
				return
			}
		}
		links = append(links, SharedTarget{Source: source, Target: target})
	}
	for _, f := range m.Files {
		server := d.serverPath(f.Path)
		if err := d.ensureServerFile(ctx, releaseDir, f, server); err != nil {
			return nil, fmt.Errorf("manifest file %s: %w", f.Path, err)
		}
		link(f.Path, server)
	}
	if s := m.Secrets; s != nil {
		server := d.serverPath(s.File)
		generated, err := d.ensureSecrets(releaseDir, s, server)
		if err != nil {
			return nil, fmt.Errorf("manifest secrets %s: %w", s.File, err)
		}
		if len(generated) > 0 {
			// names only, never values
			log.Printf("stack: generated %s in %s", strings.Join(generated, " "), server)
		}
		link(s.File, server)
	}
	return links, nil
}

// releaseSource resolves a template inside the release: no symlink on the way out of it, and not a link itself.
func releaseSource(releaseDir, rel string) (string, fs.FileInfo, error) {
	p, err := safeJoin(releaseDir, filepath.FromSlash(rel))
	if err != nil {
		return "", nil, err
	}
	if err := requireInside(releaseDir, filepath.Dir(p)); err != nil {
		return "", nil, err
	}
	info, err := os.Lstat(p)
	if err != nil {
		return "", nil, fmt.Errorf("template %s: %w", rel, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return "", nil, fmt.Errorf("template %s is a symlink", rel)
	}
	return p, info, nil
}

func (d *StackDeployer) ensureServerFile(ctx context.Context, releaseDir string, f ManifestFile, server string) error {
	info, err := os.Lstat(server)
	switch {
	case err == nil && info.Mode()&fs.ModeSymlink != 0:
		// the operator's choice, e.g. a file on tmpfs: linked as it is, never changed through the link
		log.Printf("stack: %s is a symlink, owner, mode and ACL left as they are", server)
		return nil
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return err
	}
	exists := err == nil

	var owner *[2]uint32
	if f.Owner != "" {
		uid, gid, err := parseOwner(f.Owner)
		if err != nil {
			return err
		}
		owner = &[2]uint32{uid, gid}
	}

	// what deputy creates belongs to the owner, else to stack.run_as, which runs compose
	createOwner := owner
	if createOwner == nil && d.run.ID.switchUser {
		createOwner = &[2]uint32{d.run.ID.UID, d.run.ID.GID}
	}

	if f.Template != "" {
		src, srcInfo, err := releaseSource(releaseDir, f.Template)
		if err != nil {
			return err
		}
		if err := d.run.ID.mkdirAll(filepath.Dir(server), 0o750); err != nil {
			return err
		}
		if srcInfo.IsDir() {
			if exists && !info.IsDir() {
				return fmt.Errorf("%s is a file, the template a directory", server)
			}
			if err := copyMissingTree(src, server, createOwner); err != nil {
				return err
			}
		} else if !exists {
			if !srcInfo.Mode().IsRegular() {
				return fmt.Errorf("template %s is not a regular file", f.Template)
			}
			if err := copyNewFile(src, server, 0o640, createOwner); err != nil {
				return err
			}
			log.Printf("stack: created %s from %s", server, f.Template)
		}
	} else if !exists {
		return fmt.Errorf("%s is missing and the manifest has no template for it", server)
	}

	info, err = os.Lstat(server)
	if err != nil {
		return err
	}
	if err := applyOwnerMode(server, owner, f.Mode); err != nil {
		return err
	}
	return d.setACL(ctx, server, f.ACL, info.IsDir(), info.IsDir())
}

// copyMissingTree copies each file and directory of src that dst does not have. Existing files are never
// changed. Symlinks and special files in the template are refused.
func copyMissingTree(src, dst string, owner *[2]uint32) error {
	return filepath.WalkDir(src, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		existing, statErr := os.Lstat(target)
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
		switch {
		case entry.Type()&fs.ModeSymlink != 0:
			return fmt.Errorf("template %s: symlinks are not copied", p)
		case entry.IsDir():
			if statErr == nil {
				if !existing.IsDir() {
					return fmt.Errorf("%s is not a directory", target)
				}
				return nil
			}
			if err := os.Mkdir(target, 0o750); err != nil {
				return err
			}
			return chownIf(target, owner)
		case entry.Type().IsRegular():
			if statErr == nil {
				return nil
			}
			if err := copyNewFile(p, target, 0o640, owner); err != nil {
				return err
			}
			log.Printf("stack: created %s", target)
			return nil
		default:
			return fmt.Errorf("template %s: not a regular file or directory", p)
		}
	})
}

// copyNewFile copies src to dst, which must not exist (O_EXCL: a link placed there is never followed).
func copyNewFile(src, dst string, mode os.FileMode, owner *[2]uint32) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		return err
	}
	return chownIf(dst, owner)
}

func chownIf(p string, owner *[2]uint32) error {
	if owner == nil {
		return nil
	}
	if err := os.Lchown(p, int(owner[0]), int(owner[1])); err != nil {
		return fmt.Errorf("chown %s: %w", p, err)
	}
	return nil
}

// applyOwnerMode sets owner and mode of p (not a symlink, checked by the callers); empty keeps them.
func applyOwnerMode(p string, owner *[2]uint32, mode string) error {
	if err := chownIf(p, owner); err != nil {
		return err
	}
	if mode == "" {
		return nil
	}
	m, err := parseMode(mode)
	if err != nil {
		return err
	}
	// syscall.Chmod takes the setgid and sticky bits as they are written in octal
	if err := syscall.Chmod(p, m); err != nil {
		return fmt.Errorf("chmod %s: %w", p, err)
	}
	return nil
}

// setACL runs setfacl -m as deputy itself. A directory gets the entries as default entries too, so files added
// later inherit them; recursive also sets them on everything below.
func (d *StackDeployer) setACL(ctx context.Context, p string, entries []string, dir, recursive bool) error {
	if len(entries) == 0 {
		return nil
	}
	spec := append([]string{}, entries...)
	if dir {
		for _, e := range entries {
			spec = append(spec, "d:"+e)
		}
	}
	args := []string{}
	if recursive {
		args = append(args, "-R")
	}
	args = append(args, "-m", strings.Join(spec, ","), "--", p)
	if err := d.sigRun.Run(ctx, "", nil, d.cfg.SetfaclBinary, args...); err != nil {
		return fmt.Errorf("setfacl %s: %w", p, err)
	}
	return nil
}

var secretCharsets = map[string]string{
	"alnum": "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789",
	"hex":   "0123456789abcdef",
}

func randomString(length int, charset string) (string, error) {
	chars := secretCharsets[charset]
	max := big.NewInt(int64(len(chars)))
	b := make([]byte, length)
	for i := range b {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		b[i] = chars[n.Int64()]
	}
	return string(b), nil
}

// envLinePattern matches NAME=VALUE lines of an env file, with an optional "export ".
var envLinePattern = regexp.MustCompile(`^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=(.*)$`)

// ensureSecrets creates the secrets file when missing (from the template, else empty), then generates each
// listed key that is missing or empty. An existing value is never changed: a running database keeps the
// password it was created with. The file is written as a new file and renamed into place, mode 0600.
func (d *StackDeployer) ensureSecrets(releaseDir string, s *ManifestSecrets, server string) ([]string, error) {
	info, err := os.Lstat(server)
	exists := err == nil
	switch {
	case err == nil && info.Mode()&fs.ModeSymlink != 0:
		if len(s.Generate) > 0 {
			// e.g. decrypted from SOPS to tmpfs: a value written there would be lost on reboot
			return nil, fmt.Errorf("%s is a symlink: deputy does not generate secrets through it", server)
		}
		return nil, nil
	case err == nil && !info.Mode().IsRegular():
		return nil, fmt.Errorf("%s is not a regular file", server)
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return nil, err
	}

	var content []byte
	if exists {
		if content, err = os.ReadFile(server); err != nil {
			return nil, err
		}
	} else if s.Template != "" {
		src, srcInfo, err := releaseSource(releaseDir, s.Template)
		if err != nil {
			return nil, err
		}
		if !srcInfo.Mode().IsRegular() {
			return nil, fmt.Errorf("template %s is not a regular file", s.Template)
		}
		if content, err = os.ReadFile(src); err != nil {
			return nil, err
		}
	}
	lines := []string{}
	if len(content) > 0 {
		sc := bufio.NewScanner(bytes.NewReader(content))
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			lines = append(lines, sc.Text())
		}
		if err := sc.Err(); err != nil {
			return nil, err
		}
	}
	// the last assignment wins, in compose and in sh
	last := map[string]int{}
	for i, line := range lines {
		if m := envLinePattern.FindStringSubmatch(line); m != nil {
			last[m[1]] = i
		}
	}

	var generated []string
	for _, g := range s.Generate {
		i, found := last[g.Name]
		if found && !emptyEnvValue(envLinePattern.FindStringSubmatch(lines[i])[2]) {
			continue
		}
		value, err := randomString(g.Length, g.Charset)
		if err != nil {
			return nil, err
		}
		line := g.Name + "=" + value
		if found {
			lines[i] = line
		} else {
			lines = append(lines, line)
		}
		generated = append(generated, g.Name)
	}

	if exists && len(generated) == 0 {
		// unchanged; keep it private all the same
		return nil, os.Chmod(server, 0o600)
	}
	if err := d.run.ID.mkdirAll(filepath.Dir(server), 0o750); err != nil {
		return nil, err
	}
	out := strings.Join(lines, "\n")
	if len(lines) > 0 {
		out += "\n"
	}
	tmp, err := os.CreateTemp(filepath.Dir(server), "."+filepath.Base(server)+".tmp-")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return nil, err
	}
	if _, err := tmp.WriteString(out); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	// compose reads it as stack.run_as
	if err := d.run.ID.own(tmp.Name()); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp.Name(), server); err != nil {
		return nil, err
	}
	if !exists {
		log.Printf("stack: created %s", server)
	}
	return generated, nil
}

// emptyEnvValue: no value, or empty double or single quotes, spaces aside.
func emptyEnvValue(v string) bool {
	v = strings.TrimSpace(v)
	return v == "" || v == `""` || v == "''"
}

// loadEnv sources stack.env_files with /bin/sh in the release, as stack.run_as, and returns the variables.
// The output holds secrets: it stays in memory, and an error never includes it or the shell's messages.
func (d *StackDeployer) loadEnv(ctx context.Context, releaseDir string) (map[string]string, error) {
	args := []string{"-c", `set -a; for f do . "./$f" || exit 1; done; exec env -0`, "sh"}
	args = append(args, d.cfg.EnvFiles...)
	cmd := d.run.command(ctx, releaseDir, nil, "/bin/sh", args...)
	cmd.Stderr = io.Discard
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("source env files %s with /bin/sh: %v", strings.Join(d.cfg.EnvFiles, " "), err)
	}
	env := map[string]string{}
	for _, kv := range bytes.Split(out, []byte{0}) {
		if k, v, ok := strings.Cut(string(kv), "="); ok && k != "" {
			env[k] = v
		}
	}
	return env, nil
}

// expandVars replaces ${VAR} and $VAR from env; an undefined variable is an error.
func expandVars(s string, env map[string]string) (string, error) {
	var missing []string
	out := os.Expand(s, func(k string) string {
		v, ok := env[k]
		if !ok {
			missing = append(missing, k)
		}
		return v
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("undefined variable %s in %q", strings.Join(missing, ", "), s)
	}
	return out, nil
}

// applyManifestDirs creates the dirs of the manifest and sets their owner, mode and ACL.
func (d *StackDeployer) applyManifestDirs(ctx context.Context, m *StackManifest, releaseDir string) error {
	if m == nil || len(m.Dirs) == 0 {
		return nil
	}
	env, err := d.loadEnv(ctx, releaseDir)
	if err != nil {
		return err
	}
	for i, dir := range m.Dirs {
		if err := d.ensureDir(ctx, dir, env); err != nil {
			return fmt.Errorf("manifest dirs[%d] %s: %w", i, dir.Path, err)
		}
	}
	return nil
}

func (d *StackDeployer) ensureDir(ctx context.Context, dir ManifestDir, env map[string]string) error {
	p, err := expandVars(dir.Path, env)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(p) {
		return fmt.Errorf("%q is not an absolute path", p)
	}
	p = filepath.Clean(p)
	if err := d.insideManifestRoots(p); err != nil {
		return err
	}
	ownerSpec, err := expandVars(dir.Owner, env)
	if err != nil {
		return err
	}
	var owner *[2]uint32
	if ownerSpec != "" {
		uid, gid, err := parseOwner(ownerSpec)
		if err != nil {
			return fmt.Errorf("owner %q: %w", ownerSpec, err)
		}
		owner = &[2]uint32{uid, gid}
	}
	acl := make([]string, 0, len(dir.ACL))
	for _, e := range dir.ACL {
		x, err := expandVars(e, env)
		if err != nil {
			return err
		}
		if !aclPattern.MatchString(x) {
			return fmt.Errorf("invalid ACL entry %q", x)
		}
		acl = append(acl, x)
	}

	// missing directories from the root down get the same owner and mode
	var missing []string
	for q := p; ; q = filepath.Dir(q) {
		if _, err := os.Lstat(q); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		missing = append(missing, q)
		if filepath.Dir(q) == q {
			break
		}
	}
	for i := len(missing) - 1; i >= 0; i-- {
		if err := os.Mkdir(missing[i], 0o700); err != nil {
			return err
		}
		if err := applyOwnerMode(missing[i], owner, dir.Mode); err != nil {
			return err
		}
	}
	if len(missing) > 0 {
		log.Printf("stack: created %s", p)
	}

	info, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", p)
	}
	if err := applyOwnerMode(p, owner, dir.Mode); err != nil {
		return err
	}
	return d.setACL(ctx, p, acl, true, false)
}

// insideManifestRoots: p, with symlinks resolved as far as it exists, is below one of stack.manifest_roots.
func (d *StackDeployer) insideManifestRoots(p string) error {
	for _, root := range d.cfg.ManifestRoots {
		if _, err := os.Stat(root); err != nil {
			continue
		}
		if p == filepath.Clean(root) {
			continue
		}
		if requireInside(root, p) == nil {
			return nil
		}
	}
	return fmt.Errorf("%s is not below stack.manifest_roots %v", p, d.cfg.ManifestRoots)
}
