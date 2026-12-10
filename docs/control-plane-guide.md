# Control plane: how it works and how to use it

This guide walks through the control plane from the inside out:

1. How a request becomes a command
2. How catalog entries map to commands
3. Adding and allowing a new command (`uptime`)
4. Testing it by hand on your machine (no GitHub involved)
5. Installing and running on the host
6. Calling it from a GitHub Actions workflow
7. Troubleshooting

---

## 1. How a request becomes a command

The GitHub runner never runs terraform, packer, ansible or anything else. It can only ask
the control plane to run a **named action** from the catalog in the config directory
(`/etc/controlplane`). The server decides whether the caller may run it, and builds the exact
command itself.

```
GitHub runner                              control plane host
-------------                              ------------------
cpctl run host.uptime
  |  1. ask GitHub for an OIDC token
  |  2. POST /v1/actions/host.uptime/jobs  ->  3. verify token (signature, issuer,
  |     Authorization: Bearer <token>             audience, repository_owner)
  |                                            4. match the action's `allow` rules
  |                                            5. validate params against the schema
  |                                            6. (repo actions) fetch the ref, pin the commit
  |  <- 202 {"id": "..."}                      7. queue the job, return its id
  |                                            8. worker: take lock, build argv, run it
  |  9. GET /v1/jobs/{id}/logs?offset=N  <-       (no shell, clean environment,
  |     (poll until the job is done)              secrets scrubbed from the log)
  | 10. exit with the job's exit code
```

Key points:

- **Identity comes from GitHub, not from a secret.** Every workflow run can get a short-lived
  OIDC token signed by GitHub. It says which repository, branch, workflow and environment the
  job is running in. The server checks the signature against GitHub's public keys.
- **The catalog is the whole attack surface.** A caller can only pick an action name and fill
  in declared parameters. Everything else (binary, flags, directory, environment) is fixed on
  the server.
- **Jobs are asynchronous.** Submitting returns immediately with a job id. `cpctl` then
  streams the log by polling. Long terraform applies do not depend on one HTTP request
  staying open.
- **State** lives in `<data-dir>`: `controlplane.db` (SQLite: jobs and the audit log),
  `jobs/<id>/log` (job output), `jobs/<id>/tfplan` (saved plans). Nothing removes these; clean
  up old job directories yourself, but keep any a later `input_from` job still needs, or whose
  `results` a caller may still download.
- **Every job gets a fresh checkout.** At submit the server asks the remote which commit the
  ref points at. When the job starts, it fetches just that commit into `jobs/<id>/src` and
  deletes that directory when the job ends. No copy of a repo is kept between jobs, and on
  startup the server deletes checkouts left by jobs a crash interrupted.
  - This needs git 2.26 or newer on the host, and a remote that serves a commit by its hash,
    as GitHub does.
  - A commit that no ref reaches any more may not be served: after a force-push, or when a
    pull request's merge ref is rebuilt before an `input_from` job runs. That job then fails at
    checkout; submit it again from a fresh run.

## 2. How catalog entries map to commands

The config directory holds the server settings and the catalog:

```
/etc/controlplane/
├── server.yml            audience, owners, admins, limits; the only required file
├── env_profiles.yml      environment profiles, shared by all actions
├── host.yml              actions without a repo, IDs host.<action>
└── catalog.d/
    └── infra.yml         one repo and its actions, IDs infra.<action>
```

An action's ID is its file name (the namespace) and its key, joined by a dot. Both start with a
lower case letter or digit, followed by lower case letters, digits, `_` and `-`.

Every action is a list of `steps`. Each step is an argv list, run in order. The job stops at
the first step that exits non-zero. The server adds nothing: no flags, no var files, no
defaults. What you write is exactly what runs.

```yaml
# catalog.d/infra.yml
repo:                               # check out this repo at the pinned commit
  url: https://github.com/cloudyhomelab/infra.git
  github: cloudyhomelab/infra       # the repository whose workflows may call these actions

actions:
  plan:                             # ID infra.plan
    dir: terraform/network          # optional: run inside <checkout>/terraform/network
    allowed_refs: ["refs/heads/*"]
    params:
      region: { type: enum, values: [eu-west-1, us-east-1] }
    steps:
      - [/usr/local/bin/terraform, init, -input=false, -no-color]
      - [/usr/local/bin/terraform, plan, -input=false, -no-color,
         "-out={{ .job_dir }}/tfplan", "-var=region={{ .region }}"]
```

`repo.github` must belong to one of the `owners` in `server.yml`, and one repo has one file.
The loader does not check that `url` and `github` name the same repository: a file that
pairs one repo's `github` with another repo's `url` lets the first repo's workflows run the
second repo's code, so check both lines when reviewing a new repo file.

For `region=eu-west-1` that runs, with no shell:

```
/usr/local/bin/terraform init -input=false -no-color
/usr/local/bin/terraform plan -input=false -no-color -out=/var/lib/controlplane/jobs/<id>/tfplan -var=region=eu-west-1
```

The rules the server enforces:

- **The first element of every step must be a literal absolute path.** No `PATH` lookup, and
  no parameter can choose which program runs.
- **Each element becomes exactly one argv entry.** A value with spaces, `;`, `|` or `$(...)`
  stays one argument made of plain characters.
- **Templates can only use declared params** plus two server values:
  - `{{ .job_dir }}` is this job's own directory, e.g. for output files like a plan.
  - `{{ .input_dir }}` is the directory of the input job (only for actions with `input_from`,
    see below).
  A template that uses anything else is rejected at startup.
- **Working directory:** `<checkout>/<dir>` for actions in `catalog.d/`, otherwise (`host.yml`)
  the job's own empty directory.

What a caller may send is declared in `params`. Unknown params are rejected. Each has a type:

| Type | Accepts | Options |
|---|---|---|
| `enum` | one of a fixed list | `values` (required) |
| `string` | anything matching a pattern, anchored automatically | `pattern` (required) |
| `int` | a whole number | `min`, `max` |
| `bool` | `true`/`false` (also `1`/`0`) | |
| `directory` | a relative path like `terraform/vms`; no leading `/`, no `.` or `..` segments, no hidden directories, no leading `-` | |

All types take an optional `default`; without one the param is required. Use `directory`
for "a directory in the repo" rather than writing that pattern yourself:

```yaml
params:
  dir: { type: directory }
steps:
  - [/usr/local/bin/terraform, "-chdir={{ .dir }}", plan, -input=false]
```

### Writing steps safely

The server keeps callers from injecting argv elements or shell. Getting each tool's own
parsing right is up to you, the catalog owner:

- **Prefer `--flag=value` over `--flag value`** for caller values, so a value starting with `-`
  can't be read as another option.
- **Prefer `enum` or a built-in type** like `directory`. When you need `string`, make the
  `pattern` tight (e.g. `[0-9a-f]{7,40}`).
- **Watch tools that parse values themselves.** `ansible-playbook -e "k=v"` splits on spaces,
  so `-e "version={{ .v }}"` with `v = "1 become_user=root"` sets a second variable. Pass
  inline JSON instead, with a pattern that forbids quotes:
  `'--extra-vars={"app_version": "{{ .app_version }}"}'`.
- **Pass variables per value**: `"-var=region={{ .region }}"` for terraform and packer.

### Environment

The child environment is built from scratch: only `PATH` and `HOME=<data-dir>/home`.
Anything else comes from the action's `env_profile`:

```yaml
# env_profiles.yml
aws-prod:
  pass_through: [AWS_REGION]                            # copied from the server environment
  secrets: [AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY]   # copied, and scrubbed from logs
  set: { TF_IN_AUTOMATION: "1" }                        # fixed values
```

### Chaining two actions: terraform plan, then apply

An action with `input_from: <action>` reads the output of an earlier job of another action in
the same file:

```yaml
  apply:                            # ID infra.apply, next to plan in catalog.d/infra.yml
    input_from: plan
    allowed_refs: ["refs/heads/main"]
    require_ref_match: true
    steps:
      - [/usr/local/bin/terraform, init, -input=false, -no-color]
      - [/usr/local/bin/terraform, apply, -input=false, -no-color, "{{ .input_dir }}/tfplan"]
    allow:
      - { ref: refs/heads/main, environment: production }
```

The caller passes the plan job's id (`cpctl run -input-job <id> infra.apply`). The server:

1. Checks the job exists, belongs to the caller's repository, is an `infra.plan` job, and
   `succeeded`.
2. Runs the apply at **the plan's ref and commit**, so `init` sees the same code.
3. Sets `{{ .input_dir }}` to that plan job's directory, where it wrote `tfplan`.
4. Runs in **the plan's `dir`**. The apply action may not set its own.
5. Uses **the plan job's params**. The apply action declares none, a call that sends params is
   refused, and templates like `{{ .region }}` get the values the plan ran with.

`env_profile`, `lock`, `timeout` and every other setting come from the apply action itself.

`allowed_refs` still applies to the inherited ref, so a plan made from a pull request can't
be applied here. `require_ref_match: true` also makes the token's own ref match it, so a PR
workflow can't apply a main plan. Terraform itself refuses a plan that is stale, for example
when the state changed since the plan or the plan was already applied.

### Results: files a caller downloads

`results` lists files the job writes in `{{ .job_dir }}` that its caller may download:

```yaml
  plan:
    steps:
      - ...
      - [/bin/sh, -c, '/usr/local/bin/terraform show -no-color "$1/tfplan" > "$1/plan.txt"',
         sh, "{{ .job_dir }}"]
    results: [plan.txt]
```

- Each name is a plain file name: no `/`, not hidden (so no `.` or `..`), listed once. `log`
  and `src` are taken by the server.
- Only listed names can be downloaded; nothing else in the job directory leaves the server.
- `GET /v1/jobs/{id}/results/{name}` (`cpctl result JOB_ID NAME [-o PATH]`) is authorized like
  the job's log: callers of the job's repository, and admins.
  - 404 if the job's action does not list the name, or the job did not write it as a regular
    file. A symlink is never followed.
  - 409 while the job is queued or running.
  - Otherwise the file's bytes as written, also for a failed job. An empty file is a result.
- A result stays downloadable as long as its job directory exists.

## 3. Adding and allowing a new command: `uptime`

Say you want workflows in `cloudyhomelab/infra` to be able to see how long the host has been up.

### Step 1: find the absolute path of the binary

On the host where the control plane runs:

```sh
command -v uptime      # /usr/bin/uptime on Arch and Debian
```

The path must be absolute. The server refuses to start if the first element of a step is relative.

### Step 2: add the action to the catalog

`uptime` needs no code from a repo, so it goes in `host.yml`:

```yaml
# /etc/controlplane/host.yml
actions:
  uptime:
    description: Show how long the control plane host has been up
    timeout: 1m
    steps:
      - [/usr/bin/uptime, --pretty]
    allow:
      - repository: cloudyhomelab/infra
```

What each line does:

- `uptime` in `host.yml` gives the ID `host.uptime`, the name the runner uses.
- `steps` has one step: the exact argv. No shell.
- `host.yml` actions have no repo, so nothing is checked out and the step runs in an empty
  job directory. Callers cannot pass a `ref` to this action, and `dir`, `allowed_refs`,
  `require_ref_match` and `input_from` are rejected.
- `timeout` makes the job get SIGINT, then SIGKILL after `cancel_grace` in `server.yml` (60s
  by default).
- `allow` lists who may call it. In `host.yml` at least one rule is required, since no repo
  limits the callers; a missing or empty `allow`, or an empty rule, is rejected at startup.

### Step 3: decide who is allowed

Each rule is a set of token claims that must **all** match. If **any** rule matches, the
call is allowed. Values can be one string or a list, and `*` matches anything (including `/`).

```yaml
allow:
  # any workflow in cloudyhomelab/infra
  - repository: cloudyhomelab/infra

  # only from main, in a job that uses the `production` environment
  - repository: cloudyhomelab/infra
    ref: refs/heads/main
    environment: production

  # several repos, only on push or manual runs
  - repository: [cloudyhomelab/app, cloudyhomelab/web-*]
    event_name: [push, workflow_dispatch]

  # only when called from one specific reusable workflow
  - job_workflow_ref: "cloudyhomelab/infra/.github/workflows/ops.yml@refs/heads/main"
```

Claims you can match on: `repository`, `repository_owner`, `ref`, `ref_type`, `event_name`,
`environment`, `workflow_ref`, `job_workflow_ref`, `actor`, `sub`.

In a `catalog.d/` file, rules never name `repository`: the loader adds `repo.github` to every
rule, so the file's actions only ever accept that repository's workflows. Write `allow` only to
add conditions; an action without `allow` accepts any workflow of the repo. An empty `allow`,
or one whose rules are all commented out, is rejected rather than read as "anyone".

Tip: `environment` is the strongest gate. It is only in the token when the job declares
`environment: production`, and GitHub's environment protection rules (required reviewers,
branch restrictions) apply before the job gets a token.

Separately, `owners` in `server.yml` rejects every token from a repository whose owner (org or personal
account) it does not list, before any rule is checked.

#### Requiring specific approvers

`environment: production` in a rule forces the caller's job to run in that environment, but
the environment's reviewers are set in the calling repository, which the catalog owner may not
control. To decide in the catalog who must have approved, list them:

```yaml
  apply:                            # in catalog.d/homelab.yml: homelab.apply
    approvers: [binarycodes]
    allow:
      - { ref: refs/heads/main, environment: production }
```

Approval still happens in GitHub: the job waits at the environment gate and a reviewer clicks
approve. When the job then calls the control plane, the server:

1. Requires an `environment` claim in the token (the job ran in an environment).
2. Reads the run's approval history from the GitHub API,
   `GET /repos/<repository>/actions/runs/<run_id>/approvals`, using the token's `repository`
   and `run_id` claims.
3. Accepts only if one of the `approvers` (case-insensitive) **approved** that same
   environment in that run.

If the environment has no reviewers, there is no approval record, so the job is refused. If
someone not in the list approved, the error names who did.

For public repositories the API works without a token, but anonymous calls are limited to 60
per hour per IP. For private repositories, or to avoid that limit, give the server a token that
can read Actions on the repo and name its variable under the repo's owner. A fine-grained token
covers one owner, so each owner names its own:

```yaml
# server.yml
owners:
  cloudyhomelab:
    github_token_env: CONTROLPLANE_GITHUB_TOKEN_CLOUDYHOMELAB   # value goes in /etc/controlplane/env
```

`github_api_url` in `server.yml` defaults to `https://api.github.com`; change it for GitHub Enterprise.

### Step 4 (optional): add parameters

A variant that takes a validated argument:

```yaml
  disk:                             # in host.yml: host.disk
    description: Show free space on one mount point
    params:
      mount: { type: enum, values: [/, /tmp], default: / }
    steps:
      - [/usr/bin/df, -h, "{{ .mount }}"]
    allow:
      - repository: cloudyhomelab/infra
        environment: production
```

The caller sends `mount=/tmp`. Anything outside the enum gets HTTP 422. Prefer `enum`. If
you must use `string`, give it a tight `pattern`, and don't let it start with `-` unless the
program handles that safely.

### Step 5: validate the config

```sh
controlplane -config /etc/controlplane -check
# /etc/controlplane/server.yml: OK
# /etc/controlplane/host.yml: OK, actions: 2
# /etc/controlplane/catalog.d/infra.yml: OK, actions: 2
# /etc/controlplane: OK, actions: 4
```

Every mistake (unknown field, relative path, template using an undeclared param, missing
`allow` in `host.yml`, a stray file in `catalog.d/`) is reported with the file, and the action
name when it is about an action. The systemd unit runs this check before every start.

### Step 6: make sure the binary exists where the server runs

Install it on the control plane host with the system package manager. `uptime` comes from
`procps`, which is almost always there already.

### Step 7: reload

The config directory is read at startup. Restart the service (`systemctl restart controlplane`).
Jobs running at that moment get SIGINT and are marked cancelled.

## 4. Testing by hand on your machine (no GitHub)

For local testing the server has `-insecure-dev-auth`. It accepts an **unsigned** token that
is just base64url JSON claims, so you can pretend to be any repository or environment. It
only starts on a loopback address.

### Step 1: build

```sh
cd /path/to/controlplane
go build -o bin/controlplane ./cmd/controlplane
go build -o bin/cpctl ./cmd/cpctl
```

### Step 2: start the server with the example config

`examples/etc/controlplane/` has `host.uptime` and `host.disk` from section 3, allowed for
`cloudyhomelab/homelab`. Its repo actions only contact GitHub when a job is submitted, and
the warning about an empty GitHub token variable is expected here.

```sh
./bin/controlplane -config examples/etc/controlplane -data-dir ./data \
  -listen 127.0.0.1:8080 -insecure-dev-auth
```

Leave it running and use a second terminal.

### Step 3: make a token

```sh
export CONTROLPLANE_URL=http://127.0.0.1:8080
export CONTROLPLANE_TOKEN=$(./bin/cpctl dev-token repository=cloudyhomelab/homelab ref=refs/heads/main)
```

`dev-token` takes any `claim=value` pairs and fills in `repository_owner` from `repository`.

### Step 4: run it with cpctl

```sh
./bin/cpctl actions                 # what this identity is allowed to call
./bin/cpctl run host.uptime         # submit, stream the log, exit with the job's code
echo $?                             # 0
```

Expected output:

```
job d6afe8f282e99935d4919e51: host.uptime
[controlplane] action host.uptime
[controlplane] $ /usr/bin/uptime --pretty
up 3 days, 4 hours, 12 minutes
[controlplane] job succeeded
job d6afe8f282e99935d4919e51 succeeded
```

### Step 5: check that the rules actually block things

```sh
# host.disk needs environment=production: expect HTTP 403
./bin/cpctl run -p mount=/ host.disk

# with the environment claim it works
CONTROLPLANE_TOKEN=$(./bin/cpctl dev-token repository=cloudyhomelab/homelab environment=production) \
  ./bin/cpctl run -p mount=/tmp host.disk

# value outside the enum: expect HTTP 422
CONTROLPLANE_TOKEN=$(./bin/cpctl dev-token repository=cloudyhomelab/homelab environment=production) \
  ./bin/cpctl run -p mount=/etc host.disk

# another org: expect HTTP 401
CONTROLPLANE_TOKEN=$(./bin/cpctl dev-token repository=evil/x) ./bin/cpctl actions
```

### Step 6: the same thing with plain curl

This is exactly what `cpctl` does under the hood:

```sh
TOKEN=$(./bin/cpctl dev-token repository=cloudyhomelab/homelab)
H="Authorization: Bearer $TOKEN"

curl -s http://127.0.0.1:8080/healthz
curl -s -H "$H" http://127.0.0.1:8080/v1/actions

# submit; returns {"id": "...", "status": "queued", ...}
curl -s -X POST -H "$H" -H 'Content-Type: application/json' \
  -d '{}' http://127.0.0.1:8080/v1/actions/host.uptime/jobs

# with params:  -d '{"params": {"mount": "/tmp"}}'
# repo actions: -d '{"ref": "refs/heads/main", "params": {...}}'
# apply:        -d '{"input_job_id": "<id of a succeeded plan job>"}'

JOB=<id from above>
curl -s -H "$H" http://127.0.0.1:8080/v1/jobs/$JOB
curl -s -i -H "$H" "http://127.0.0.1:8080/v1/jobs/$JOB/logs?offset=0"
#   X-Next-Offset: pass this as ?offset= on the next call
#   X-Job-Status:  once this is done and the body is empty, you have the whole log
# a file the action lists in results, once the job is done (cpctl result $JOB NAME -o FILE)
curl -s -o plan.txt -H "$H" http://127.0.0.1:8080/v1/jobs/$JOB/results/plan.txt
curl -s -X POST -H "$H" http://127.0.0.1:8080/v1/jobs/$JOB/cancel
```

### Step 7: look at what was recorded

```sh
sqlite3 data/controlplane.db 'select id, action, status, exit_code from jobs order by created_at desc limit 5'
sqlite3 data/controlplane.db 'select ts, repository, action, decision, reason from audit order by id desc limit 10'
cat data/jobs/<id>/log
```

### Testing a repo-based action locally

For actions in `catalog.d/`, point the repo at a local git directory. The server fetches it
like a remote. Start from a copy of the example config:

```sh
cp -r examples/etc/controlplane config
```

```yaml
# config/catalog.d/infra.yml
repo:
  url: /home/you/src/infra          # local path works; ssh URL in production
  github: cloudyhomelab/infra
actions:
  check:                            # ID infra.check
    dir: ansible
    allowed_refs: ["refs/heads/*"]
    steps:
      - [/usr/bin/ansible-playbook, -i, inventories/dev, --check, --diff, site.yml]
```

Start the server with `-config config` instead of `-config examples/etc/controlplane`, and
call it with a token of the repo named in `github`:

```sh
CONTROLPLANE_TOKEN=$(./bin/cpctl dev-token repository=cloudyhomelab/infra ref=refs/heads/main) \
  ./bin/cpctl run infra.check
```

Commit your changes first. The server runs committed code at the resolved commit, not your
working tree.

## 5. Installing and running on the host

The control plane runs directly on the host under systemd, not in a container. It exists for
the jobs that can't run on a (containerised) GitHub runner: packer qemu builds need `/dev/kvm`,
docker builds need the host's docker daemon, and so on. Putting the server in a container
would bring those same limits back.

### Step 1: install the package

Each release carries deb, rpm and Arch packages for amd64 and arm64. They install
`controlplane` and `cpctl` to `/usr/bin`, the systemd unit, and a sysusers.d entry that creates
the `controlplane` system user. They neither enable nor start the service.

```sh
sudo apt install ./controlplane_X.Y.Z_amd64.deb          # Debian, Ubuntu
sudo dnf install ./controlplane-X.Y.Z-1.x86_64.rpm       # Fedora, RHEL
sudo pacman -U controlplane-X.Y.Z-1-x86_64.pkg.tar.zst   # Arch
```

Without a package, build from the repo root and do steps 2 and 5 by hand:

```sh
CGO_ENABLED=0 go build -trimpath -ldflags=-s -o controlplane ./cmd/controlplane
sudo install -m 755 controlplane /usr/bin/controlplane
```

Install the tools your catalog's `steps` call (terraform, packer, ansible, docker, git, ssh,
...) with the host's package manager, and make sure the absolute paths in `steps` match
`command -v` on this host.

### Step 2: create the service user

The package has done this. By hand:

```sh
sudo useradd --system --home-dir /var/lib/controlplane --create-home controlplane
```

Give it access to whatever the commands need, for example:

```sh
sudo usermod -aG kvm controlplane      # packer qemu builds
sudo usermod -aG docker controlplane   # docker builds (effectively root on the host)
```

### Step 3: prepare the config directory

Start from your own config, or from the example with two harmless host commands
(`server.yml` and `host.yml`, packaged in `/usr/share/doc/controlplane/examples/`, in the repo
as `examples/host-only/`) and replace their `your-*` values:

```sh
sudo mkdir -p /etc/controlplane/keys /etc/controlplane/catalog.d
sudo cp /usr/share/doc/controlplane/examples/server.yml /usr/share/doc/controlplane/examples/host.yml /etc/controlplane/
sudoedit /etc/controlplane/server.yml /etc/controlplane/host.yml
```

Each repo whose code the server runs gets its own file in `catalog.d/` (section 2);
`examples/etc/controlplane/` in the repo shows a full directory.

Deploy key, for repo-based actions. Create a read-only deploy key for each repo on GitHub
(repo Settings > Deploy keys, leave "Allow write access" off):

```sh
sudo ssh-keygen -t ed25519 -N '' -C controlplane -f /etc/controlplane/keys/infra
sudo chown controlplane: /etc/controlplane/keys/infra
sudo cat /etc/controlplane/keys/infra.pub      # paste into GitHub as a deploy key
ssh-keyscan github.com | sudo tee /etc/controlplane/known_hosts
```

Credentials for commands go in an env file that only root can read (systemd reads it before
dropping to the service user):

```sh
sudo install -m 600 /dev/null /etc/controlplane/env
sudoedit /etc/controlplane/env
#   AWS_ACCESS_KEY_ID=...
#   AWS_SECRET_ACCESS_KEY=...
#   CONTROLPLANE_GITHUB_TOKEN_CLOUDYHOMELAB=...   # named by an owner's github_token_env
```

A variable only reaches a command if an `env_profile` used by that action lists it. The server
reads the GitHub token variables itself, for approvals; no command sees them unless a profile
lists them.

### Step 4: validate the config

```sh
sudo -u controlplane /usr/bin/controlplane -config /etc/controlplane -check
```

The unit also runs this before every start.

### Step 5: install and start the unit

The package has installed the unit; without it, copy it first:
`sudo cp packaging/controlplane.service /etc/systemd/system/ && sudo systemctl daemon-reload`.

```sh
sudo systemctl enable --now controlplane
journalctl -u controlplane -f
```

- It listens on 127.0.0.1:8080 only. Put a TLS reverse proxy in front (next step). The server
  speaks plain HTTP, so listen elsewhere only on a trusted network, with a drop-in
  (`systemctl edit controlplane`) that survives upgrades:

  ```ini
  [Service]
  Environment=CONTROLPLANE_LISTEN=192.0.2.10:8080
  ```
- It reads the config directory from `CONTROLPLANE_CONFIG` (default `/etc/controlplane`).
  Point it elsewhere with `Environment=CONTROLPLANE_CONFIG=...` in the same drop-in; paths
  under `/home` are hidden by `ProtectHome=yes`.
- `TimeoutStopSec=90` gives terraform time to release state locks when the service stops.
- `ProtectSystem=strict` makes the filesystem read-only except `/var/lib/controlplane`. If a
  command writes somewhere else (a packer output directory, say), add it to `ReadWritePaths=`
  with `systemctl edit controlplane`.

### Step 6: expose it over HTTPS

GitHub-hosted runners call the server from the internet, so it needs a public HTTPS name.
Example with Caddy (automatic TLS):

```
controlplane.cloudyhome.net {
    reverse_proxy 127.0.0.1:8080
}
```

If you'd rather not expose it, use self-hosted runners on the same network and point
`CONTROLPLANE_URL` at the internal address. Only `/healthz` is unauthenticated.

### Step 7: set the audience

In `server.yml`:

```yaml
oidc_audience: controlplane_cloudyhome   # any string; must match the workflow
owners:
  cloudyhomelab: {}                      # orgs and personal accounts whose repos may call
```

Workflows must ask GitHub for a token with this exact audience (the `audience` input below).
This stops a token minted for another service from being replayed here.

### Step 8: test it on the host before wiring up GitHub

Section 4 works on the host too: run a second instance with `-insecure-dev-auth` next to the
service. It runs your real config as the service user, so deploy keys, `/dev/kvm`, docker
access and the env file are all exercised. Leave the systemd unit as it is.

The package installs `cpctl` next to the server. Without it:

```sh
CGO_ENABLED=0 go build -trimpath -ldflags=-s -o cpctl ./cmd/cpctl
sudo install -m 755 cpctl /usr/bin/cpctl
```

Start the dev instance in the foreground on its own port and data directory, so it shares no
state with the service (Ctrl-C stops it):

```sh
sudo systemd-run --pty --uid=controlplane -p EnvironmentFile=-/etc/controlplane/env \
  /usr/bin/controlplane -config /etc/controlplane \
  -data-dir /var/lib/controlplane/dev -listen 127.0.0.1:8081 -insecure-dev-auth
```

In another shell on the host, make tokens and run actions as in section 4:

```sh
export CONTROLPLANE_URL=http://127.0.0.1:8081
export CONTROLPLANE_TOKEN=$(cpctl dev-token repository=cloudyhomelab/infra ref=refs/heads/main environment=production)
cpctl actions
cpctl run host.uptime
```

The dev instance only listens on loopback. To drive it from your laptop, tunnel the port and
set `CONTROLPLANE_URL=http://127.0.0.1:8081` locally:

```sh
ssh -L 8081:127.0.0.1:8081 controlplane-host
```

What this does not test:

- **OIDC verification** (signature, issuer, audience). Only a GitHub Actions run can mint a
  real token, so the first workflow run in section 6 covers that.
- **Actions with `approvers`**. The server reads the approvals of the token's `run_id` from
  the GitHub API, and a dev token has no real run behind it, so these are refused. Test the rest
  of such an action with a copy of the config directory that leaves `approvers` out.

Stop the dev instance when you're done. Unverified tokens are accepted for as long as it runs,
even on loopback.

## 6. Calling it from a GitHub Actions workflow

### How the composite action works

`action/action.yml` in this repo:

1. Downloads the `cpctl` of the release the `uses:` ref names (a release tag, or the commit
   SHA a release tag points at), and checks it against the release's `SHA256SUMS` and its
   `cpctl version`. Any other ref, such as a branch or `./action`, fails the step.
2. Runs `cpctl run <action>` with your inputs. `cpctl`:
   - asks the runner for an OIDC token (`ACTIONS_ID_TOKEN_REQUEST_URL`, needs
     `permissions: id-token: write`) with your `audience`,
   - submits the job with an `Idempotency-Key` of run id, attempt, job and action, so a
     retried step does not start a second job,
   - streams the log into the step output,
   - writes `job_id` and `status` to the step outputs,
   - exits with the job's exit code, so a failed job fails the step,
   - on workflow cancel (SIGINT), cancels the job on the server.
3. When the job succeeded and `results` is set, runs `cpctl result` for each name into a fresh
   directory under `$RUNNER_TEMP`, and appends `step-summary` to `$GITHUB_STEP_SUMMARY` in a
   code block. A failed job downloads nothing.

Inputs: `server`, `audience`, `action`, `params` (one `key=value` per line), `ref`,
`input-job`, `results` (one name per line), `step-summary` (one of `results`). Outputs:
`job_id`, `status`, `results-dir`.

For a line-by-line walkthrough of the `uses:` step, see `github-action-uses.md` in this folder.

### Step 1: let other repos use the action

If `cloudyhomelab/control-plane` is private: in its GitHub settings, go to Actions > General >
Access and choose "Accessible from repositories in the 'cloudyhomelab' organization".

### Step 2: add a workflow to the calling repo

`cloudyhomelab/infra/.github/workflows/uptime.yml`:

```yaml
name: uptime
on:
  workflow_dispatch:

permissions:
  id-token: write     # required: lets the job request an OIDC token
  contents: read

jobs:
  uptime:
    runs-on: ubuntu-latest
    steps:
      - uses: cloudyhomelab/control-plane/action@v0.1.0
        with:
          server: https://controlplane.cloudyhome.net
          audience: controlplane_cloudyhome
          action: host.uptime
```

With params and an environment gate (for `host.disk`):

```yaml
jobs:
  disk:
    runs-on: ubuntu-latest
    environment: production        # puts environment=production in the token
    steps:
      - uses: cloudyhomelab/control-plane/action@v0.1.0
        with:
          server: https://controlplane.cloudyhome.net
          audience: controlplane_cloudyhome
          action: host.disk
          params: |
            mount=/tmp
```

### Step 3: run it

Actions tab > uptime > Run workflow. The step log shows the command output. If the caller
isn't allowed, the step fails with `HTTP 403 forbidden: caller may not invoke host.uptime`.

### Terraform plan then apply

`examples/workflows/homelab.yml` shows the full pattern: a `plan` job on every push and PR,
and an `apply` job on main that runs in the `production` environment and passes the plan's
`job_id` as `input-job` to `homelab.apply`. How the server checks and runs the apply is described under
"Chaining two actions" in section 2. The plan job downloads its `plan.txt` result into the step
summary, where reviewers read it before approving.

## 7. Troubleshooting

| Symptom | Cause |
|---|---|
| `no OIDC token available` | Workflow is missing `permissions: id-token: write`. |
| `401 invalid token` | Audience mismatch between workflow and `oidc_audience` in `server.yml`, repo whose owner is not in `owners`, or an expired token. The server log says which. |
| `403 forbidden` | No `allow` rule matched. Compare with `select * from audit order by id desc limit 5`, which records repository and subject. A common miss: `environment` is only in the token if the job declares `environment:`. |
| `403 approval_required` | Action has `approvers`, but the calling job does not declare an `environment:`. |
| `403 not_approved` | No one in `approvers` approved the job's environment in that run. The message says who did approve, if anyone. |
| `502 approval_lookup_failed` | The server could not read the run's approvals from GitHub: network, rate limit, or a private repo whose owner has no `github_token_env`. |
| `403 ref_mismatch` | Action has `require_ref_match` and the token's `ref` differs from the job's ref. |
| `422 invalid_params` | Value outside the enum or pattern, missing required param, or unknown param. |
| `422 ref_not_allowed` / `ref_unresolved` | Ref not in `allowed_refs`, or the server can't fetch it (deploy key, known_hosts, branch name). |
| `422 input_required` | Action has `input_from` but no `input_job_id` was passed. |
| `404` on a result | The action does not list that name in `results`, or the job did not write it. |
| `409 not_done` | A result was asked for before the job finished. |
| `409 input_*` | Input job did not succeed, belongs to another action, or ran a different ref. |
| Job `failed`, exit code N | A step failed. The log shows which command and its output. |
| Job `timed_out` | Raise the action's `timeout`. |
| Job `failed: interrupted by server restart` | The server restarted while the job was queued or running. Jobs are never re-run automatically. |
| Server won't start | Run `controlplane -config /etc/controlplane -check`. It names the file, the action and the problem. |
