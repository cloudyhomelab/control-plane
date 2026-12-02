package config

import (
	"strings"
	"testing"
)

func TestHostExampleCatalog(t *testing.T) {
	cfg, err := Load("../../examples/host-catalog.yml")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"host.uptime", "host.uname"} {
		if _, ok := cfg.Actions[name]; !ok {
			t.Errorf("missing action %s", name)
		}
	}
}

func TestExampleCatalog(t *testing.T) {
	cfg, err := Load("../../examples/catalog.yml")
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

	apply := cfg.Actions["homelab.apply"]
	if apply.Repo != plan.Repo || apply.Lock != plan.Lock || apply.EnvProfile != plan.EnvProfile || !apply.RequireRefMatch {
		t.Errorf("apply did not inherit from plan: %+v", apply)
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
}

func TestRenderKeepsValuesAsOneArgument(t *testing.T) {
	cfg, err := Parse([]byte(base + `
  host.echo:
    params: { who: { type: enum, values: ["a b; rm -rf /"] } }
    steps: [[/bin/echo, "hello {{ .who }}", "{{ .job_dir }}"]]
    allow: [{repository: r}]
`))
	if err != nil {
		t.Fatal(err)
	}
	steps, _ := cfg.Actions["host.echo"].RenderSteps(map[string]string{JobDirKey: "/j", "who": "a b; rm -rf /"})
	if len(steps[0]) != 3 || steps[0][1] != "hello a b; rm -rf /" {
		t.Errorf("argv = %q", steps[0])
	}
}

const base = `
server: { oidc_audience: aud, owners: { cloudyhomelab: {} } }
repos: { infra: { url: /tmp/x } }
actions:
`

func TestRejects(t *testing.T) {
	cases := map[string]string{
		"unknown field": `
  a: { steps: [[/bin/true]], allow: [{repository: r}], tool: terraform }`,
		"no steps": `
  a: { allow: [{repository: r}] }`,
		"empty step": `
  a: { steps: [[]], allow: [{repository: r}] }`,
		"relative binary": `
  a: { steps: [[terraform, plan]], allow: [{repository: r}] }`,
		"templated binary": `
  a: { params: { x: { type: enum, values: [ls] } }, steps: [["/bin/{{ .x }}"]], allow: [{repository: r}] }`,
		"undeclared template param": `
  a: { steps: [[/bin/echo, "{{ .nope }}"]], allow: [{repository: r}] }`,
		"input_dir without input_from": `
  a: { steps: [[/bin/cat, "{{ .input_dir }}/x"]], allow: [{repository: r}] }`,
		"reserved param": `
  a: { params: { job_dir: { type: enum, values: [x] } }, steps: [[/bin/true]], allow: [{repository: r}] }`,
		"escaping dir": `
  a: { repo: infra, dir: ../etc, allowed_refs: [x], steps: [[/bin/true]], allow: [{repository: r}] }`,
		"repo without refs": `
  a: { repo: infra, steps: [[/bin/true]], allow: [{repository: r}] }`,
		"refs without repo": `
  a: { allowed_refs: [x], steps: [[/bin/true]], allow: [{repository: r}] }`,
		"no allow rules": `
  a: { steps: [[/bin/true]] }`,
		"unknown input action": `
  a: { input_from: nope, steps: [[/bin/true]], allow: [{repository: r}] }`,
		"input action sets repo": `
  a: { repo: infra, allowed_refs: [x], steps: [[/bin/true]], allow: [{repository: r}] }
  b: { input_from: a, repo: infra, allowed_refs: [x], steps: [[/bin/true]], allow: [{repository: r}] }`,
		"input action declares params": `
  a: { repo: infra, allowed_refs: [x], steps: [[/bin/true]], allow: [{repository: r}] }
  b: { input_from: a, allowed_refs: [x], params: { x: { type: bool } }, steps: [[/bin/true]], allow: [{repository: r}] }`,
		"bad approver login": `
  a: { steps: [[/bin/true]], approvers: ["not a login"], allow: [{repository: r}] }`,
		"input chain": `
  a: { repo: infra, allowed_refs: [x], steps: [[/bin/true]], allow: [{repository: r}] }
  b: { input_from: a, allowed_refs: [x], steps: [[/bin/true]], allow: [{repository: r}] }
  c: { input_from: b, allowed_refs: [x], steps: [[/bin/true]], allow: [{repository: r}] }`,
		"inherited repo still needs refs": `
  a: { repo: infra, allowed_refs: [x], steps: [[/bin/true]], allow: [{repository: r}] }
  b: { input_from: a, steps: [[/bin/true]], allow: [{repository: r}] }`,
	}
	for name, actions := range cases {
		if _, err := Parse([]byte(base + actions)); err == nil {
			t.Errorf("%s: expected error", name)
		} else if testing.Verbose() {
			t.Logf("%s: %v", name, strings.TrimSpace(err.Error()))
		}
	}
}

func TestOwners(t *testing.T) {
	cfg, err := Parse([]byte(`
server:
  oidc_audience: aud
  owners:
    cloudyhomelab: { github_token_env: TOKEN_A }
    some-user:
actions: {}
`))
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
		"no owners":         `server: { oidc_audience: aud }`,
		"empty owners":      `server: { oidc_audience: aud, owners: {} }`,
		"bad owner login":   `server: { oidc_audience: aud, owners: { "not a login": {} } }`,
		"old allowed_org":   `server: { oidc_audience: aud, allowed_org: cloudyhomelab, owners: { cloudyhomelab: {} } }`,
		"old token env":     `server: { oidc_audience: aud, github_token_env: T, owners: { cloudyhomelab: {} } }`,
		"unknown owner key": `server: { oidc_audience: aud, owners: { cloudyhomelab: { token: T } } }`,
		"same login twice":  `server: { oidc_audience: aud, owners: { cloudyhomelab: {}, CloudyHomelab: {} } }`,
	}
	for name, content := range cases {
		if _, err := Parse([]byte(content)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}
