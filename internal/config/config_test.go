package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/cloudyhomelab/control-plane/internal/policy"
)

const testServer = `oidc_audience: aud
owners: { cloudyhomelab: {} }
`

const testRepo = `repo: { url: /tmp/x, github: cloudyhomelab/infra }
actions:
`

func loadFiles(files map[string]string) (*Config, error) {
	fsys := fstest.MapFS{}
	for name, content := range files {
		fsys[name] = &fstest.MapFile{Data: []byte(content)}
	}
	return LoadFS(fsys)
}

// withServer adds the test server.yml unless files bring their own.
func withServer(files map[string]string) map[string]string {
	if _, ok := files[ServerFile]; !ok {
		files[ServerFile] = testServer
	}
	return files
}

func TestHostOnlyExample(t *testing.T) {
	cfg, err := Load("../../examples/host-only")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"host.uptime", "host.uname"} {
		if _, ok := cfg.Actions[name]; !ok {
			t.Errorf("missing action %s", name)
		}
	}
}

func TestReferenceExample(t *testing.T) {
	cfg, err := Load("../../examples/etc/controlplane")
	if err != nil {
		t.Fatal(err)
	}
	plan := cfg.Actions["homelab.plan"]
	values, err := plan.Params.Validate(map[string]string{"dir": "terraform/vms"})
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"", "../etc", "/etc", "a/../b", "a/", "-help", "a b", ".", "vms/.terraform"} {
		if _, err := plan.Params.Validate(map[string]string{"dir": dir}); err == nil {
			t.Errorf("dir %q should be rejected", dir)
		}
	}
	push := policy.Claims{"repository": "cloudyhomelab/homelab", "event_name": "push"}
	other := policy.Claims{"repository": "cloudyhomelab/homelab-packer", "event_name": "push"}
	if !policy.Allowed(plan.Allow, push) || policy.Allowed(plan.Allow, other) {
		t.Errorf("plan allow rules are not bound to its repo: %v", plan.Allow)
	}

	apply := cfg.Actions["homelab.apply"]
	if apply.Repo != "homelab" || apply.InputFrom != "homelab.plan" || len(apply.Params) != 1 {
		t.Errorf("apply did not take repo, input and params from plan: %+v", apply)
	}
	values[JobDirKey], values[InputDirKey] = "/j/2", "/j/1"
	steps, err := apply.RenderSteps(values)
	if err != nil || strings.Join(steps[1], " ") != "/usr/local/bin/terraform -chdir=terraform/vms apply -input=false -no-color /j/1/tfplan" {
		t.Errorf("apply steps = %q, %v", steps, err)
	}
	if !apply.IsApprover("BinaryCodes") || apply.IsApprover("someone") {
		t.Errorf("approvers = %v", apply.Approvers)
	}
	if cfg.Server.OIDCJWKSURL != GitHubIssuer+"/.well-known/jwks" {
		t.Errorf("jwks url = %s", cfg.Server.OIDCJWKSURL)
	}

	publish := cfg.Actions["homelab-packer.publish"]
	if publish == nil || publish.File != "catalog.d/homelab-packer.yml" || cfg.Repos["homelab-packer"].DefaultRef != "refs/heads/main" {
		t.Errorf("publish = %+v", publish)
	}
	// Guide section 4 relies on these rules for its 403 and success cases.
	disk := cfg.Actions["host.disk"]
	homelab := policy.Claims{"repository": "cloudyhomelab/homelab"}
	production := policy.Claims{"repository": "cloudyhomelab/homelab", "environment": "production"}
	if disk == nil || policy.Allowed(disk.Allow, homelab) || !policy.Allowed(disk.Allow, production) {
		t.Errorf("host.disk allow = %+v", disk)
	}
}

func TestLoadRejectsAFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "catalog.yml")
	if err := os.WriteFile(file, []byte(testServer), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(file); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Errorf("err = %v", err)
	}
}

func TestRenderKeepsValuesAsOneArgument(t *testing.T) {
	cfg, err := loadFiles(withServer(map[string]string{HostFile: `
actions:
  echo:
    params: { who: { type: enum, values: ["a b; rm -rf /"] } }
    steps: [[/bin/echo, "hello {{ .who }}", "{{ .job_dir }}"]]
    allow: [{repository: r}]
`}))
	if err != nil {
		t.Fatal(err)
	}
	steps, _ := cfg.Actions["host.echo"].RenderSteps(map[string]string{JobDirKey: "/j", "who": "a b; rm -rf /"})
	if len(steps[0]) != 3 || steps[0][1] != "hello a b; rm -rf /" {
		t.Errorf("argv = %q", steps[0])
	}
}

func TestLayout(t *testing.T) {
	cfg, err := loadFiles(withServer(map[string]string{
		EnvProfilesFile:            "fake: { set: { A: b } }\n",
		"catalog.d/infra.yml":      testRepo + "  plan: { env_profile: fake, allowed_refs: [x], steps: [[/bin/true]] }\n",
		"catalog.d/.infra.yml.swp": "not yaml: [",
	}))
	if err != nil {
		t.Fatal(err)
	}
	plan := cfg.Actions["infra.plan"]
	if plan == nil || plan.Repo != "infra" || plan.File != "catalog.d/infra.yml" {
		t.Fatalf("plan = %+v", plan)
	}
	if len(plan.Allow) != 1 || len(plan.Allow[0]) != 1 || !plan.Allow[0]["repository"].Match("cloudyhomelab/infra") {
		t.Errorf("an action without allow should accept its whole repo, got %v", plan.Allow)
	}

	if _, err := loadFiles(withServer(map[string]string{})); err != nil {
		t.Errorf("server.yml alone should load: %v", err)
	}
}

func TestInputFrom(t *testing.T) {
	cfg, err := loadFiles(withServer(map[string]string{
		EnvProfilesFile: "fake: { set: { A: b } }\n",
		"catalog.d/infra.yml": testRepo + `
  plan: { dir: tf, env_profile: fake, lock: net, allowed_refs: [x], params: { r: { type: bool } }, steps: [[/bin/true]] }
  apply: { input_from: plan, allowed_refs: [x], steps: [[/bin/true]] }
`,
	}))
	if err != nil {
		t.Fatal(err)
	}
	apply := cfg.Actions["infra.apply"]
	if apply.InputFrom != "infra.plan" || apply.Dir != "tf" || len(apply.Params) != 1 {
		t.Errorf("apply should take dir and params from plan: %+v", apply)
	}
	if apply.EnvProfile != "" || apply.Lock != "" {
		t.Errorf("env_profile and lock should not be copied: %+v", apply)
	}
}

func TestRejects(t *testing.T) {
	repo := func(actions string) map[string]string {
		return withServer(map[string]string{"catalog.d/infra.yml": testRepo + actions})
	}
	host := func(actions string) map[string]string {
		return withServer(map[string]string{HostFile: "actions:\n" + actions})
	}
	cases := map[string]map[string]string{
		// Actions.
		"unknown field":                host(`  a: { steps: [[/bin/true]], allow: [{repository: r}], tool: terraform }`),
		"no steps":                     host(`  a: { allow: [{repository: r}] }`),
		"null action":                  host(`  a:`),
		"empty step":                   host(`  a: { steps: [[]], allow: [{repository: r}] }`),
		"relative binary":              host(`  a: { steps: [[terraform, plan]], allow: [{repository: r}] }`),
		"templated binary":             host(`  a: { params: { x: { type: enum, values: [ls] } }, steps: [["/bin/{{ .x }}"]], allow: [{repository: r}] }`),
		"undeclared template param":    host(`  a: { steps: [[/bin/echo, "{{ .nope }}"]], allow: [{repository: r}] }`),
		"input_dir without input_from": host(`  a: { steps: [[/bin/cat, "{{ .input_dir }}/x"]], allow: [{repository: r}] }`),
		"reserved param":               host(`  a: { params: { job_dir: { type: enum, values: [x] } }, steps: [[/bin/true]], allow: [{repository: r}] }`),
		"bad approver login":           host(`  a: { steps: [[/bin/true]], approvers: ["not a login"], allow: [{repository: r}] }`),
		"result with a slash":          host(`  a: { steps: [[/bin/true]], results: [out/x], allow: [{repository: r}] }`),
		"result going up":              host(`  a: { steps: [[/bin/true]], results: [..], allow: [{repository: r}] }`),
		"hidden result":                host(`  a: { steps: [[/bin/true]], results: [.env], allow: [{repository: r}] }`),
		"empty result name":            host(`  a: { steps: [[/bin/true]], results: [""], allow: [{repository: r}] }`),
		"reserved result":              host(`  a: { steps: [[/bin/true]], results: [log], allow: [{repository: r}] }`),
		"result listed twice":          host(`  a: { steps: [[/bin/true]], results: [x.patch, x.patch], allow: [{repository: r}] }`),
		"unknown env profile":          host(`  a: { env_profile: nope, steps: [[/bin/true]], allow: [{repository: r}] }`),
		"dotted action name":           host(`  a.b: { steps: [[/bin/true]], allow: [{repository: r}] }`),
		"upper-case action name":       host(`  Plan: { steps: [[/bin/true]], allow: [{repository: r}] }`),
		"escaping dir":                 repo(`  a: { dir: ../etc, allowed_refs: [x], steps: [[/bin/true]] }`),
		"repo without refs":            repo(`  a: { steps: [[/bin/true]] }`),

		// Host actions.
		"host without allow":      host(`  a: { steps: [[/bin/true]] }`),
		"host with null allow":    host(`  a: { steps: [[/bin/true]], allow: ~ }`),
		"host with refs":          host(`  a: { allowed_refs: [x], steps: [[/bin/true]], allow: [{repository: r}] }`),
		"host with dir":           host(`  a: { dir: x, steps: [[/bin/true]], allow: [{repository: r}] }`),
		"host with ref match":     host(`  a: { require_ref_match: true, steps: [[/bin/true]], allow: [{repository: r}] }`),
		"host with input_from":    host("  a: { steps: [[/bin/true]], allow: [{repository: r}] }\n  b: { input_from: a, steps: [[/bin/true]], allow: [{repository: r}] }"),
		"repo block in host file": withServer(map[string]string{HostFile: "repo: { url: /tmp/x, github: cloudyhomelab/infra }\nactions: {}\n"}),

		// Repo binding.
		"action names repo":       repo(`  a: { repo: infra, allowed_refs: [x], steps: [[/bin/true]] }`),
		"rule names repository":   repo(`  a: { allowed_refs: [x], steps: [[/bin/true]], allow: [{repository: cloudyhomelab/other}] }`),
		"empty allow list":        repo(`  a: { allowed_refs: [x], steps: [[/bin/true]], allow: [] }`),
		"empty rule":              repo(`  a: { allowed_refs: [x], steps: [[/bin/true]], allow: [{}] }`),
		"allow without rules":     repo("  a:\n    allowed_refs: [x]\n    steps: [[/bin/true]]\n    allow:\n    # - ref: refs/heads/main\n"),
		"null allow":              repo(`  a: { allowed_refs: [x], steps: [[/bin/true]], allow: ~ }`),
		"unknown repo key":        withServer(map[string]string{"catalog.d/infra.yml": "repo: { url: /tmp/x, github: cloudyhomelab/infra, branch: main }\n"}),
		"unknown repo file key":   withServer(map[string]string{"catalog.d/infra.yml": testRepo + "  a: { allowed_refs: [x], steps: [[/bin/true]] }\nenv_profiles: {}\n"}),
		"unknown host file key":   withServer(map[string]string{HostFile: "actions: {}\nrepos: {}\n"}),
		"second yaml document":    withServer(map[string]string{"catalog.d/infra.yml": testRepo + "  a: { allowed_refs: [x], steps: [[/bin/true]] }\n---\nactions: {}\n"}),
		"github name of dots":     withServer(map[string]string{"catalog.d/infra.yml": "repo: { url: /tmp/x, github: cloudyhomelab/.. }\n"}),
		"github owner casing":     withServer(map[string]string{"catalog.d/infra.yml": "repo: { url: /tmp/x, github: CloudyHomelab/infra }\n"}),
		"repo file without repo":  withServer(map[string]string{"catalog.d/infra.yml": "actions: {}\n"}),
		"repo without url":        withServer(map[string]string{"catalog.d/infra.yml": "repo: { github: cloudyhomelab/infra }\n"}),
		"repo without github":     withServer(map[string]string{"catalog.d/infra.yml": "repo: { url: /tmp/x }\n"}),
		"github without name":     withServer(map[string]string{"catalog.d/infra.yml": "repo: { url: /tmp/x, github: cloudyhomelab }\n"}),
		"github of another owner": withServer(map[string]string{"catalog.d/infra.yml": "repo: { url: /tmp/x, github: evil/infra }\n"}),
		"same github twice": withServer(map[string]string{
			"catalog.d/infra.yml": testRepo,
			"catalog.d/other.yml": "repo: { url: /tmp/y, github: cloudyhomelab/Infra }\n",
		}),

		// Input actions.
		"unknown input action": repo(`  a: { input_from: nope, allowed_refs: [x], steps: [[/bin/true]] }`),
		"input action in another file": withServer(map[string]string{
			"catalog.d/infra.yml": testRepo + "  a: { input_from: other.plan, allowed_refs: [x], steps: [[/bin/true]] }\n",
			"catalog.d/other.yml": "repo: { url: /tmp/y, github: cloudyhomelab/other }\nactions:\n  plan: { allowed_refs: [x], steps: [[/bin/true]] }\n",
		}),
		"input action with empty params": repo("  a: { allowed_refs: [x], steps: [[/bin/true]] }\n  b: { input_from: a, allowed_refs: [x], params: {}, steps: [[/bin/true]] }"),
		"input action declares params":   repo("  a: { allowed_refs: [x], steps: [[/bin/true]] }\n  b: { input_from: a, allowed_refs: [x], params: { x: { type: bool } }, steps: [[/bin/true]] }"),
		"input action sets dir":          repo("  a: { dir: tf, allowed_refs: [x], steps: [[/bin/true]] }\n  b: { input_from: a, dir: tf, allowed_refs: [x], steps: [[/bin/true]] }"),
		"input chain":                    repo("  a: { allowed_refs: [x], steps: [[/bin/true]] }\n  b: { input_from: a, allowed_refs: [x], steps: [[/bin/true]] }\n  c: { input_from: b, allowed_refs: [x], steps: [[/bin/true]] }"),
		"input action still needs refs":  repo("  a: { allowed_refs: [x], steps: [[/bin/true]] }\n  b: { input_from: a, steps: [[/bin/true]] }"),

		// Layout.
		"no server.yml":           {HostFile: "actions: {}\n"},
		"unknown server key":      withServer(map[string]string{ServerFile: testServer + "repos: {}\n"}),
		"yaml extension":          withServer(map[string]string{"catalog.d/infra.yaml": testRepo}),
		"subdirectory":            withServer(map[string]string{"catalog.d/sub/infra.yml": testRepo}),
		"catalog.d is a file":     withServer(map[string]string{CatalogDir: testRepo}),
		"reserved namespace":      withServer(map[string]string{"catalog.d/host.yml": testRepo}),
		"bad namespace":           withServer(map[string]string{"catalog.d/Infra.yml": testRepo}),
		"env profiles under key":  withServer(map[string]string{EnvProfilesFile: "env_profiles: { fake: {} }\n"}),
		"unknown env profile key": withServer(map[string]string{EnvProfilesFile: "fake: { pass: [A] }\n"}),
	}
	for name, files := range cases {
		if _, err := loadFiles(files); err == nil {
			t.Errorf("%s: expected error", name)
		} else if testing.Verbose() {
			t.Logf("%s: %v", name, strings.TrimSpace(err.Error()))
		}
	}
}

func TestOwners(t *testing.T) {
	cfg, err := loadFiles(map[string]string{ServerFile: `
oidc_audience: aud
owners:
  cloudyhomelab: { github_token_env: TOKEN_A }
  some-user:
`})
	if err != nil {
		t.Fatal(err)
	}
	if logins := cfg.Server.OwnerLogins(); strings.Join(logins, ",") != "cloudyhomelab,some-user" {
		t.Errorf("owners = %v", logins)
	}
	if cfg.Server.Owners["cloudyhomelab"].GitHubTokenEnv != "TOKEN_A" {
		t.Errorf("token env = %+v", cfg.Server.Owners)
	}

	cases := map[string]string{
		"no owners":         `oidc_audience: aud`,
		"empty owners":      `{ oidc_audience: aud, owners: {} }`,
		"bad owner login":   `{ oidc_audience: aud, owners: { "not a login": {} } }`,
		"old allowed_org":   `{ oidc_audience: aud, allowed_org: cloudyhomelab, owners: { cloudyhomelab: {} } }`,
		"old token env":     `{ oidc_audience: aud, github_token_env: T, owners: { cloudyhomelab: {} } }`,
		"unknown owner key": `{ oidc_audience: aud, owners: { cloudyhomelab: { token: T } } }`,
		"same login twice":  `{ oidc_audience: aud, owners: { cloudyhomelab: {}, CloudyHomelab: {} } }`,
		"server key":        `server: { oidc_audience: aud, owners: { cloudyhomelab: {} } }`,
	}
	for name, content := range cases {
		if _, err := loadFiles(map[string]string{ServerFile: content}); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestResults(t *testing.T) {
	cfg, err := loadFiles(withServer(map[string]string{
		HostFile: "actions:\n  a: { steps: [[/bin/true]], results: [summary.md, fix..patch], allow: [{repository: r}] }\n",
	}))
	if err != nil {
		t.Fatal(err)
	}
	action := cfg.Actions["host.a"]
	if !action.HasResult("summary.md") || !action.HasResult("fix..patch") || action.HasResult("log") {
		t.Errorf("results = %v", action.Results)
	}
}
