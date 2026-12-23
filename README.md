# Magento release deployer (Go)

Deploys Magento release archives and docker stack release bundles from an OCI registry such as ghcr.io. The
release pipeline pushes a signed image and moves a tag (`production`, `staging`); deputy follows the tag
([Watch](#watch)) and deploys what it points to. Deputy takes no deploy requests and holds no deploy secrets:
the cosign signatures are the trust anchor. `magenx-deputy-go bootstrap` deploys both once, on a new server
([Bootstrap](#bootstrap)).

## Build

```bash
make build   # or: go build ./...
make test
```

## Install as systemd service

```bash
sudo make install
```

Installs:

- `/usr/local/sbin/magenx-deputy-go`
- `/etc/magenx-deputy-go/config.yaml` (from `config.example.yaml`, only if missing)
- `/lib/systemd/system/magenx-deputy-go.service`

The service runs as root and drops to `deploy.run_as` (the Magento site owner) for everything that touches
release files: tar, shared links, symlinks and commands. Releases and `bin/magento` output get the site
owner, and deputy refuses to start when deploy commands would run as root (`deploy.allow_root_commands`).
Root is needed to drive docker for [stack deploys](#docker-stack-deploys). Without stack deploys you can
also run it as the site user: `User=`/`Group=` the site owner and no `run_as`.

Set `deploy.run_as` in the config, adjust `ReadWritePaths=` in the unit (`systemctl edit magenx-deputy-go`)
to `<root_dir>/<brand>` and `stack.dir`, then:

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now magenx-deputy-go
journalctl -u magenx-deputy-go -f
```

Optional `/etc/magenx-deputy-go/env` (mode 0600) is loaded as `EnvironmentFile`, e.g. `REGISTRY_PASSWORD`,
`IS_LEADER=false` on non-leader nodes. None of it reaches the commands (see `command_env`).

### Users and privileges

| Step | Runs as |
|---|---|
| registry checks and downloads, digest checks, `cosign` on the code and bundle manifests, symlink switch, prune | deputy (root) |
| tar extraction, release files | `deploy.run_as` |
| `pre_switch_commands`, `leader_commands`, `rollback_commands` | `deploy.commands_run_as` (empty = `deploy.run_as`) |
| `docker`, `cosign`, stack tar extraction and stack commands | `stack.run_as` (empty = deputy) |

- Files and links deputy creates as root are handed to the `run_as` user.
- Archives are checked before extraction: absolute paths, `..`, symlinks or hard links leaving the release,
  devices, fifos and setuid/setgid/sticky bits are refused. tar runs with `--no-same-owner --no-same-permissions`.
- Shared links are only created inside the release: a release symlink that leads elsewhere is refused.
- Commands start with a clean environment: `HOME`, `USER`, `LOGNAME`, `PATH`, `RELEASE_DIR` and `command_env`.
  They run in the release dir.
- The unit limits root to `CAP_CHOWN CAP_DAC_OVERRIDE CAP_FOWNER CAP_SETUID CAP_SETGID CAP_KILL`, with
  `ProtectSystem=strict` and `ReadWritePaths=`. Access to the docker socket is still equal to root on the host.

Upgrading from 2.x: the webhook and the S3 source are gone. Remove `webhook_path`, `webhook_secret`, `hmac_key`,
`timestamp_window_seconds`, `allow_missing_artifact_digest`, `deploy.source`, `deploy.s3_*`, `stack.source`,
`stack.s3_prefix`, `stack.allow_unsigned_bundle` and `watch.enabled` from the config: unknown keys stop deputy
at start. `deploy.oci_repository` and `deploy.cosign_public_key` are required.

## Run

```bash
cp config.example.yaml config.yaml
./magenx-deputy-go -config config.yaml
```

Print build version:

```bash
./magenx-deputy-go version
```

## Releases in the registry

A release is an image in a registry: one manifest whose only layer is the archive itself, as `crane append`
pushes it, so the layer digest is the sha256 of the archive. The manifest annotation
`org.opencontainers.image.version` names the release; a moving tag points to the release that runs.

```bash
crane append -f release_v1.4.0.tar.gz -t ghcr.io/acme/magento-release:v1.4.0
crane mutate --annotation org.opencontainers.image.version=v1.4.0 ghcr.io/acme/magento-release:v1.4.0
cosign sign --key cosign.key ghcr.io/acme/magento-release@<manifest digest>
crane tag ghcr.io/acme/magento-release@<manifest digest> production   # the deploy: a tag, no copy
```

For every deploy deputy resolves the moving tag to its manifest and reads the version, resolves
`<repository>:<version>`, requires exactly one layer with the digest of the moving tag's layer, checks the
manifest signature (`deploy.cosign_public_key` for code, `stack.cosign_public_key` for the stack), then downloads
the layer and checks its sha256 again before extraction.

`cosign` runs as deputy itself with `deploy.cosign_binary` / `stack.cosign_binary` and their `cosign_args`. With
`oci.username` set it gets the registry login through a temporary `DOCKER_CONFIG` (mode 0700, removed after the
check), never on its command line. Registry login of deputy's own pulls is `oci` in the config, the password
in the environment variable `oci.password_env` (default `REGISTRY_PASSWORD`, so one read-only PAT serves
deputy and `stack.registry_username`). A registry on a loopback or private address is reached over http.

The stack bundle is the platform's, like the stack images: with `stack.registry_username` set and
`stack.oci_repository` on `stack.registry`, deputy pulls and checks the bundle with the stack registry login
(`stack.registry_username`, `stack.registry_password_env`), and `oci` is the login of the shop's code only. So the
platform and the shop can use different registries or tokens:

```yaml
oci:
  username: acme-shop                 # deploy.oci_repository: docker.io/acme/shop-release
  password_env: CODE_REGISTRY_PASSWORD
stack:
  oci_repository: ghcr.io/provider/magento-stack
  registry: ghcr.io
  registry_username: provider-bot
  registry_password_env: REGISTRY_PASSWORD
```

Without `stack.registry_username`, or with the bundle on another registry, the bundle uses `oci` as before.

Registries: any OCI registry with token or basic login, among them ghcr.io and Docker Hub. Name Docker Hub
repositories `docker.io/<namespace>/<repository>`, and `stack.registry: docker.io`; deputy pulls from its API host
(`registry-1.docker.io`) and writes the cosign login under `https://index.docker.io/v1/`, the key docker and cosign
look Docker Hub up by. Read-only tokens: ghcr.io takes a classic PAT with `read:packages` (it reads every package
the user can read); Docker Hub an organization access token limited to the repositories it may pull, or a
read-only personal access token.

## Watch

The service deploys what the moving tags point to: the release pipeline pushes the image and moves the tag
(`production`, `staging`), and that is the deploy. Deputy needs no inbound connection.

```yaml
watch:
  interval_seconds: 300       # plus up to 10% jitter, at least 30
  stack_tag: production       # in stack.oci_repository
  code_tag: production        # in deploy.oci_repository
  settle_seconds: 0           # servers that are not the leader wait this long for a new Magento release
  check_path: /check          # POST: check now (no auth, at most every 10s); "-" disables
  status_path: /status        # GET: deployed versions and the last error as JSON; "-" disables
```

1. at start and then every interval (or at once on `POST /check`): one `HEAD` request per tag for its manifest digest
2. an unchanged digest ends the check: no download, no signature check, no deploy
3. a new digest: resolve the release version (annotation `org.opencontainers.image.version`) and deploy it like
   [bootstrap](#bootstrap), the stack before the code, with the same signature checks
4. a deploy that fails is not tried again until the tag moves to another manifest (or deputy restarts), so a broken
   release is not rolled back on every check; `GET /status` shows `failed_version` and `error`
5. the registry answers `429`: the tag is checked again after twice the interval, doubling up to one hour

The registry is read with `oci.username` and `oci.password_env` (default `REGISTRY_PASSWORD`), the stack bundle
with the stack registry login when it is on `stack.registry` (see above): read-only tokens that may read only these
repositories.

With `check_path` and `status_path` set to `-` deputy opens no port at all. With
`/check`, the pipeline can ask the servers to look at once after it moved the tag, and poll `/status` until
`code.version` is the new tag (or `code.failed_version` is):

```json
{"deputy":"v2.3.0","stack":{"tag":"production","version":"v2.4.0","checked_at":"..."},"code":{"tag":"production","version":"v1.4.0","checked_at":"..."}}
```

Several servers: the leader (`IS_LEADER=true`) runs `pre_switch_commands` (setup:upgrade). Give the others a
`settle_seconds` longer than the leader's deploy, so the schema is upgraded before they switch.

The service and `bootstrap` share the deploy lock, an `flock` on the config file both read, so they never deploy at the
same time.

The watch never confirms image changes of `stack.confirm_services`: such a stack release fails with
`needs confirmation` and shows in `stack.failed_version`. Confirm it with bootstrap `-confirm`, see
[Docker stack deploys](#docker-stack-deploys).

## Bootstrap

`magenx-deputy-go bootstrap` deploys the release a moving tag points to once, without the service: on a new
server from cloud-init. The service does the same at its start, so bootstrap is only needed when the deploy has
to be finished before the next cloud-init step, or to confirm a stack release.

```bash
# the variables of the service's EnvironmentFile: REGISTRY_PASSWORD, IS_LEADER, ...
set -a; . /etc/magenx-deputy-go/env; set +a
magenx-deputy-go bootstrap -config /etc/magenx-deputy-go/config.yaml -tag production
systemctl enable --now magenx-deputy-go
```

1. waits for the deploy lock (an `flock` on the config file): bootstrap and a running service take turns
2. stack (`stack.enabled`): resolves `<stack.oci_repository>:<tag>`, reads the release version from the manifest
   annotation `org.opencontainers.image.version`, then deploys it with that version and the layer digest:
   `<repository>:<version>` must hold the same archive, the signature must verify
3. code: the same with `deploy.oci_repository`; skipped when `current` already is that version. Code runs
   after the stack, so `pre_switch_commands` (setup:upgrade) find the database running

Flags: `-tag` (default `production`), `-stack-tag`, `-code-tag`, `-skip-stack`, `-skip-code`, and `-confirm mariadb,...`
for image changes of `confirm_services` on a server that already runs a stack. Exit status 0 on success.

## Compose

`magenx-deputy-go compose` runs `docker compose` on the deployed stack the way the stack deploys run it: project
`stack.project_name`, the release `<stack.dir>/current` points to as project directory, `stack.compose_files` plus
the lock file, `stack.env_files` and `stack.profiles`. For people on the server and for the code deploy
commands, which then need no compose flags of their own:

```bash
magenx-deputy-go compose ps
magenx-deputy-go compose run --rm magento cache:flush
# arguments that start with - (compose's own global flags) after --
magenx-deputy-go compose -config /etc/magenx-deputy-go/config.yaml -- --profile adminer up -d adminer
```

The process is replaced by `docker compose` (`stack.docker_binary`): its terminal, signals and exit status. It takes
no deploy lock, so deploy commands can call it while their deploy holds the lock. Flags: `-config` (default
`/etc/magenx-deputy-go/config.yaml`). It fails without `stack.enabled` or before the first stack deploy.

## Code deploys

1. checks the version (one path element) and the layer digest
2. checks free disk space
3. checks the manifest signature, downloads the archive into a staging dir `<releases_dir>/.<version>.tmp-*`,
   verifies its sha256, extracts
4. renames staging to `<root_dir>/<brand>/<releases_dir_name>/<release_version>`; if that dir exists
   (redeploy of the same version, e.g. a rollback by moving the tag back) a new
   `<release_version>-<UTC timestamp>` dir is used, so the live release is never modified. The version is
   recorded in `.deputy-release` in the release dir: `GET /status` and bootstrap report and compare it, not
   the dir name
5. mounts configured shared links
6. leader: runs `pre_switch_commands` in the new release while the old one keeps serving
7. switches `<root_dir>/<brand>/<current_link_suffix>` symlink atomically
8. leader: runs `leader_commands`
9. runs the health check (`attempts`, `retry_interval_seconds`)
10. prunes releases beyond `keep_releases` (never the new or previous one) and leftover staging dirs

Commands run with `/bin/sh -c` as `deploy.commands_run_as` (default `deploy.run_as`) in the release dir; `{release_dir}` is replaced by the
shell-quoted release path and exported as `RELEASE_DIR`. A deploy runs to completion or until
`deployment_timeout_seconds`; its error shows in `GET /status` (`code.error`).

## Failure handling

| Failure in | Result |
|---|---|
| disk check, download, digest, extract, shared links | staging/new dir removed, `current` untouched |
| `pre_switch_commands` | new dir removed, `current` untouched |
| `leader_commands`, health check | `current` switched back to the previous release (removed on first deploy), `rollback_commands` run in the previous release; rollback errors are added to the error |

Deputy does not touch the database on rollback; take a database backup before major upgrades.
Run `setup:upgrade` in `pre_switch_commands` (with `deployment/blue_green/enabled`) so a failed upgrade
never switches traffic.

Each node deploys independently; only the leader runs commands. The health check goes to `default_domain`,
which behind a load balancer may answer from another node.

All steps, failures and rollbacks are logged (`journalctl -u magenx-deputy-go`).

## Docker stack deploys

With `stack.enabled`, deputy also deploys releases of a docker configuration repository such as
[magenxcommerce-docker](https://github.com/magenxcommerce/magenxcommerce-docker), the same way as Magento
releases: the release workflow pushes a signed bundle to `stack.oci_repository` and moves the stack tag
(`watch.stack_tag`). It replaces the manual `gh release download`, `verify_release.sh`, `pull`, `up -d`.

The bundle holds the repository at the release tag plus `docker-compose.release.yml`, which pins every image by
digest. Code and stack deploys share one lock: they never run at the same time; the stack goes first.

Setup on the server:

1. Copy `cosign/cosign.pub` of the docker repository to `stack.cosign_public_key`. Deputy never trusts a key
   from the bundle: who can push to the repository could replace it.
2. Registry login for the image pulls: log in once as the `stack.run_as` user, or set `stack.registry_username`
   and put the password in `/etc/magenx-deputy-go/env` (`REGISTRY_PASSWORD`, for ghcr.io a classic PAT with
   `read:packages` only, for Docker Hub a read-only access token). The same login pulls the stack bundle when it is
   on `stack.registry`.
3. List server-only files in `stack.shared_links`, e.g. `/opt/<brand>/docker/.env.secrets` where `docker.sh`
   created it; each release links to it. `stack.env_files` are passed to compose as `--env-file`.
4. Add `stack.dir` to `ReadWritePaths=` and enable `stack` in the config.

Deployment behavior:

1. skips when `current` already is the release
2. checks the manifest signature, downloads the bundle next to `<dir>/releases/.<tag>.tmp-*` and verifies its
   sha256
3. checks and extracts it into the staging dir
4. requires every image in `docker-compose.release.yml` pinned by digest and verifies each one with
   `cosign verify` (`verify-attestation --type spdxjson` with `require_sbom`)
5. moves it to `<dir>/releases/<tag>`, applies the files and secrets of its [stack manifest](#stack-manifest),
   links them and `shared_links`, checks `env_files`, then creates the manifest's dirs
6. refuses image changes of `confirm_services` that the deploy does not confirm (bootstrap `-confirm`)
7. `docker compose config`, picks the services (`services`, or all minus `exclude_services` and minus services
   of profiles not in `profiles`), `docker login` (optional), `pull`
8. runs `pre_up_commands` in the new release; `current` still points to the old one
9. switches `<dir>/current`, runs `up --detach --no-build --wait --wait-timeout <wait_timeout_seconds>`
10. checks `health_check_url`, runs `post_up_commands`, prunes releases beyond `keep_releases`

Compose runs with `--project-name <project_name> --project-directory <dir>/releases/<tag>`, so unchanged images
keep their containers and volumes stay. Failure before the switch removes the new release dir and leaves the
running stack alone. Failure after the switch points `current` back, runs `restore_commands`, `up` of the
previous release and `rollback_commands`. The first stack deploy has no previous release: `current` is removed
and the containers are left as they are.

`restore_commands` run in the previous release whenever a deploy fails after `pre_up_commands` started: on a
rollback before its `up`, and after a failure before the switch. They undo what `pre_up_commands` changed
outside the release. Example: secrets encrypted with SOPS in the docker repository (`scripts/secrets.sh`),
decrypted to tmpfs, where `.env.secrets` of every release leads:

```yaml
stack:
  pre_up_commands: ["bash scripts/secrets.sh decrypt"]   # new release's .env.secrets.enc to tmpfs before up
  restore_commands: ["bash scripts/secrets.sh decrypt"]  # previous release's back on failure
  command_env: ["SOPS_AGE_KEY_FILE=/root/.config/sops/age/keys.txt", "STACK_ENV=production"]
```

`STACK_ENV` is the server's environment (`staging` on staging servers): it picks `.env.secrets.<env>.enc`.
Staging servers also load the committed staging override: `env_files: [.env, .env.staging, .env.secrets]`.

Add the tmpfs folder (`/run/<brand>-secrets`) to `ReadWritePaths=`: `ProtectSystem=strict` makes `/run`
read-only for deputy.

Rolling back images does not roll back data: a MariaDB or OpenSearch major upgrade rewrites its volume.
List such services in `confirm_services`. The watch then stops at such a release (`needs confirmation` in
`stack.error` of `GET /status`). Take a backup, then confirm it, and restart the service, which clears the
failed state (the release is current then and is not deployed again):

```bash
magenx-deputy-go bootstrap -config /etc/magenx-deputy-go/config.yaml -skip-code -stack-tag production -confirm mariadb
systemctl restart magenx-deputy-go
```

### Stack manifest

A bundle can carry `deputy-stack.yaml` (`stack.manifest`): what the stack needs on the server besides the bundle.
Deputy applies it on every stack deploy, before the pull, so a new server needs nothing but deputy and its config.
Every step is idempotent and changes only what differs; no server file is ever overwritten or deleted.

```yaml
version: 1
# server files, kept in stack.shared_dir across releases and linked into every release at path
files:
  - path: .env.customer
    template: .env.customer.template   # copied when the server has none; never overwritten
  - path: custom
    template: custom.template          # a directory: each missing file is copied, so a release can add one
    acl: ["u:165532:rX"]               # setfacl -R, plus default entries for files added later
# an env file whose listed keys deputy generates once, when missing or empty, and never changes afterwards
secrets:
  file: .env.secrets                   # default
  template: .env.secrets.template      # start of a missing file, e.g. empty values the operator fills in
  generate:
    - name: MARIADB_PASSWORD
    - name: VARNISH_SECRET
      length: 40                       # 16 to 256, default 32
      charset: alnum                   # alnum (default) or hex
# directories outside the release, only below stack.manifest_roots; ${VAR} from stack.env_files
dirs:
  - path: ${MAGENTO_ROOT_PATH}/shared/var/tmp
    owner: "1${DHI_STACK_UID}"         # "user", "user:group", "uid" or "uid:gid"
    mode: "2770"
    acl: ["u:1${DHI_STACK_UID}:rwX"]
```

- **files**: the server copy is `stack.shared_dir/<path>`, or the source of a `stack.shared_links` entry with the
  same target (a server that already keeps `.env.secrets` elsewhere keeps it there). Without a template the
  server copy must exist. `owner` and `mode` apply to the server copy on every deploy; what deputy creates
  belongs to `owner`, else to `stack.run_as`. A server copy that is a symlink is linked as it is and not changed.
- **secrets**: an existing value is never changed, so a database keeps the password it was created with. Only
  the names of generated keys are logged. The file is written to a new file and renamed into place, mode `0600`,
  owned by `stack.run_as`. Deputy refuses to generate into a symlink: with SOPS (`.env.secrets` decrypted to tmpfs)
  a generated value would be lost on reboot, so leave `generate` out there.
- **dirs**: `path`, `owner` and `acl` may use `${VAR}` of `stack.env_files`, sourced with `/bin/sh` as
  `stack.run_as` (the output stays in memory). An undefined variable fails the deploy. Missing parents are
  created with the same owner and mode. Owner, mode and ACL are set on the directory itself only, never
  recursively, so a large `pub/media` costs nothing; drift is corrected on the next deploy.
- A path that resolves outside `stack.manifest_roots` fails the deploy: the server decides where a bundle may
  create directories. Setuid modes and write for others are refused.
- A failure removes the new release and leaves the running stack alone. Server files and secrets created before
  the failure stay: they are what the next deploy would create.
- The bundle is signed with the release key, like the compose files next to the manifest, which can already
  mount host paths. Protect that key accordingly.

### Docker hosts

On a docker host the release files belong to the container user (userns-remap: `run_as: "165532:165532"`),
who has no docker access, while `bin/magento` must run in a container. `commands_run_as: root` with
`allow_root_commands: true` runs the commands as root, the files stay owned by `run_as`:

```yaml
deploy:
  run_as: "165532:165532"
  commands_run_as: root
  allow_root_commands: true
  pre_switch_commands:
    - magenx-deputy-go compose run --rm --no-deps -T -w {release_dir} magento setup:upgrade --keep-generated
```

[`magenx-deputy-go compose`](#compose) adds the project, compose files, lock file and env files of the deployed
stack. The commands' clean `PATH` has `/usr/local/sbin`, where `make install` puts it.

Root commands run with the same rights as the stack commands (`stack.run_as` empty): the docker socket.
