// Package config loads and validates the config directory: server settings, env profiles and
// the action catalog.
package config

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"text/template"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/cloudyhomelab/control-plane/internal/params"
	"github.com/cloudyhomelab/control-plane/internal/policy"
)

const GitHubIssuer = "https://token.actions.githubusercontent.com"

type Config struct {
	Server Server
	// Repos are keyed by namespace.
	Repos       map[string]*Repo
	EnvProfiles map[string]EnvProfile
	// Actions are keyed by ID, <namespace>.<action>.
	Actions map[string]*Action
	// Files are the files read, relative to the config directory.
	Files []string
}

type Server struct {
	OIDCIssuer   string `yaml:"oidc_issuer"`
	OIDCJWKSURL  string `yaml:"oidc_jwks_url"`
	OIDCAudience string `yaml:"oidc_audience"`
	// Owners are keyed by GitHub login, org or user.
	Owners            map[string]Owner `yaml:"owners"`
	MaxConcurrentJobs int              `yaml:"max_concurrent_jobs"`
	CancelGrace       Duration         `yaml:"cancel_grace"`
	Admins            []policy.Rule    `yaml:"admins"`
	// GitHubAPIURL is where workflow run approvals are read, for actions with approvers.
	GitHubAPIURL string `yaml:"github_api_url"`
}

type Owner struct {
	// GitHubTokenEnv names the server environment variable holding a GitHub token that can read
	// this owner's workflow run approvals. Optional for public repositories.
	GitHubTokenEnv string `yaml:"github_token_env"`
}

type Repo struct {
	URL string `yaml:"url"`
	// GitHub is the repository as owner/name, the form of the token's repository claim.
	GitHub         string `yaml:"github"`
	DeployKeyFile  string `yaml:"deploy_key_file"`
	KnownHostsFile string `yaml:"known_hosts_file"`
	DefaultRef     string `yaml:"default_ref"`
}

type EnvProfile struct {
	// PassThrough copies these variables from the server environment.
	PassThrough []string `yaml:"pass_through"`
	// Secrets are passed through like PassThrough, and their values are scrubbed from logs.
	Secrets []string          `yaml:"secrets"`
	Set     map[string]string `yaml:"set"`
}

type Action struct {
	Name string `yaml:"-"`
	// File is the catalog file that defines the action, relative to the config directory.
	File        string `yaml:"-"`
	Description string `yaml:"description"`
	// Repo is the namespace of the action's repo, empty for host actions.
	Repo        string          `yaml:"-"`
	Dir         string          `yaml:"dir"`
	EnvProfile  string          `yaml:"env_profile"`
	AllowedRefs policy.Patterns `yaml:"allowed_refs"`
	Lock        string          `yaml:"lock"`
	Timeout     Duration        `yaml:"timeout"`
	Params      params.Schema   `yaml:"params"`
	// Steps are argv lists run in order. Elements may be templates, each filling exactly one argv slot.
	Steps [][]string `yaml:"steps"`
	// InputFrom names the action whose job output this action reads, via {{ .input_dir }}.
	// The catalog names an action of the same file; after loading it holds that action's ID.
	InputFrom string `yaml:"input_from"`
	// RequireRefMatch forces the token's ref to equal the job's ref.
	RequireRefMatch bool          `yaml:"require_ref_match"`
	Allow           []policy.Rule `yaml:"allow"`
	// Approvers are GitHub logins. If set, the calling job must run in a GitHub environment,
	// and one of them must have approved that environment in the caller's workflow run.
	Approvers []string `yaml:"approvers"`
	// Results are files the job writes in its job dir that callers may download.
	Results []string `yaml:"results"`

	templates [][]*template.Template
}

// Template values the server provides alongside the action's params.
const (
	JobDirKey   = "job_dir"
	InputDirKey = "input_dir"
)

type Duration struct{ time.Duration }

func (duration *Duration) UnmarshalYAML(node *yaml.Node) error {
	parsed, err := time.ParseDuration(node.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", node.Line, err)
	}
	duration.Duration = parsed
	return nil
}

func (cfg *Config) validateServer() error {
	server := &cfg.Server
	if server.OIDCIssuer == "" {
		server.OIDCIssuer = GitHubIssuer
	}
	if server.OIDCJWKSURL == "" {
		server.OIDCJWKSURL = strings.TrimSuffix(server.OIDCIssuer, "/") + "/.well-known/jwks"
	}
	if server.OIDCAudience == "" {
		return fmt.Errorf("oidc_audience is required")
	}
	if len(server.Owners) == 0 {
		return fmt.Errorf("owners must name at least one owner")
	}
	seen := map[string]string{}
	for _, login := range server.OwnerLogins() {
		if !loginPattern.MatchString(login) {
			return fmt.Errorf("owners: %q is not a GitHub login", login)
		}
		// Token claims carry one spelling, so a second casing could only ever be dead config.
		folded := strings.ToLower(login)
		if other, ok := seen[folded]; ok {
			return fmt.Errorf("owners: %q and %q are the same GitHub login", other, login)
		}
		seen[folded] = login
	}
	if server.MaxConcurrentJobs <= 0 {
		server.MaxConcurrentJobs = 4
	}
	if server.CancelGrace.Duration == 0 {
		server.CancelGrace.Duration = 60 * time.Second
	}
	if server.GitHubAPIURL == "" {
		server.GitHubAPIURL = "https://api.github.com"
	}
	for index, rule := range server.Admins {
		if err := rule.Validate(); err != nil {
			return fmt.Errorf("admins[%d]: %w", index, err)
		}
	}
	return nil
}

var githubRepoPattern = regexp.MustCompile(`^([^/]+)/([A-Za-z0-9._-]+)$`)

func (cfg *Config) validateRepo(repo *Repo) error {
	if repo.URL == "" {
		return fmt.Errorf("url is required")
	}
	match := githubRepoPattern.FindStringSubmatch(repo.GitHub)
	if match == nil || strings.Trim(match[2], ".") == "" {
		return fmt.Errorf("github must be owner/name, got %q", repo.GitHub)
	}
	owner := match[1]
	if _, ok := cfg.Server.Owners[owner]; !ok {
		// Tokens carry the owner as server.yml spells it, so another casing would never match.
		for login := range cfg.Server.Owners {
			if strings.EqualFold(login, owner) {
				return fmt.Errorf("github: owner %q is spelled %q in server.yml owners", owner, login)
			}
		}
		return fmt.Errorf("github: owner %q is not in server.yml owners", owner)
	}
	if repo.DefaultRef == "" {
		repo.DefaultRef = "refs/heads/main"
	}
	return nil
}

// bindRepo ties an action's allow rules to its repo: no rule may name a repository, and every
// rule gets the repo's. No rules means any workflow of the repo.
func bindRepo(action *Action, github string) error {
	if action.Allow == nil {
		action.Allow = []policy.Rule{{}}
	} else if len(action.Allow) == 0 {
		return fmt.Errorf("allow is empty; leave it out to accept any workflow of the repo")
	} else if err := validateRules(action.Allow); err != nil {
		return err
	}
	for index, rule := range action.Allow {
		if _, ok := rule["repository"]; ok {
			return fmt.Errorf("allow[%d]: repository comes from the repo block", index)
		}
		rule["repository"] = policy.Patterns{github}
	}
	return nil
}

func (cfg *Config) actionNames() []string {
	names := make([]string, 0, len(cfg.Actions))
	for name := range cfg.Actions {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// inherit fills an action from the action it reads input from. Its job runs at the input job's
// commit with the input job's params, in the input action's dir: that is what was produced
// there, so none of these may differ.
func (cfg *Config) inherit(action *Action) error {
	input, ok := cfg.Actions[action.InputFrom]
	if !ok {
		named := strings.TrimPrefix(action.InputFrom, action.Repo+".")
		return fmt.Errorf("input_from: no action %q in this file", named)
	}
	if input.InputFrom != "" {
		return fmt.Errorf("input_from: %s itself reads input; chains are not supported", input.Name)
	}
	if action.Dir != "" || action.Params != nil {
		return fmt.Errorf("dir and params come from %s", input.Name)
	}
	action.Params, action.Dir = input.Params, input.Dir
	return nil
}

func (cfg *Config) validateAction(action *Action) error {
	if action.Repo == "" {
		// Without a repo the steps run in an empty job dir, so refs and inputs do not apply.
		if action.Dir != "" || len(action.AllowedRefs) > 0 || action.RequireRefMatch || action.InputFrom != "" {
			return fmt.Errorf("dir, allowed_refs, require_ref_match and input_from need a repo")
		}
	} else if len(action.AllowedRefs) == 0 {
		return fmt.Errorf("allowed_refs is required")
	}
	if action.EnvProfile != "" {
		if _, ok := cfg.EnvProfiles[action.EnvProfile]; !ok {
			return fmt.Errorf("unknown env_profile %q", action.EnvProfile)
		}
	}
	if err := checkRelPath("dir", action.Dir); err != nil {
		return err
	}
	if len(action.Steps) == 0 {
		return fmt.Errorf("steps is required")
	}
	for index, step := range action.Steps {
		// An absolute, literal binary means no PATH lookup and no parameter choosing what runs.
		if len(step) == 0 || !path.IsAbs(step[0]) || strings.Contains(step[0], "{{") {
			return fmt.Errorf("steps[%d]: first element must be a literal absolute path", index)
		}
	}
	if err := validateRules(action.Allow); err != nil {
		return err
	}
	for _, login := range action.Approvers {
		if !loginPattern.MatchString(login) {
			return fmt.Errorf("approvers: %q is not a GitHub login", login)
		}
	}
	if err := validateResults(action.Results); err != nil {
		return err
	}
	if action.Timeout.Duration == 0 {
		action.Timeout.Duration = time.Hour
	}
	if action.Params == nil {
		action.Params = params.Schema{}
	}
	for name, spec := range action.Params {
		if name == JobDirKey || name == InputDirKey {
			return fmt.Errorf("params.%s: name is reserved", name)
		}
		if err := spec.Compile(); err != nil {
			return fmt.Errorf("params.%s: %w", name, err)
		}
	}
	return action.compileTemplates()
}

func validateRules(rules []policy.Rule) error {
	if len(rules) == 0 {
		return fmt.Errorf("allow must have at least one rule")
	}
	for index, rule := range rules {
		if err := rule.Validate(); err != nil {
			return fmt.Errorf("allow[%d]: %w", index, err)
		}
	}
	return nil
}

// Server-owned entries of a job dir; a result of the same name would collide with them.
var reservedResults = map[string]bool{"log": true, "src": true}

func validateResults(names []string) error {
	seen := map[string]bool{}
	for _, name := range names {
		switch {
		case name == "" || strings.ContainsAny(name, "/\\\x00") || strings.HasPrefix(name, "."):
			return fmt.Errorf("results: %q must be a plain file name, not hidden", name)
		case reservedResults[name]:
			return fmt.Errorf("results: %q is reserved", name)
		case seen[name]:
			return fmt.Errorf("results: %q is listed twice", name)
		}
		seen[name] = true
	}
	return nil
}

// HasResult reports whether name is one of the action's declared results.
func (action *Action) HasResult(name string) bool {
	return slices.Contains(action.Results, name)
}

var loginPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?$`)

// OwnerLogins returns the allowed owners, sorted.
func (server *Server) OwnerLogins() []string {
	logins := make([]string, 0, len(server.Owners))
	for login := range server.Owners {
		logins = append(logins, login)
	}
	sort.Strings(logins)
	return logins
}

// IsApprover reports whether login may approve this action's jobs. GitHub logins are case-insensitive.
func (action *Action) IsApprover(login string) bool {
	for _, approver := range action.Approvers {
		if strings.EqualFold(approver, login) {
			return true
		}
	}
	return false
}

func checkRelPath(field, relPath string) error {
	if relPath == "" {
		return nil
	}
	if path.IsAbs(relPath) || path.Clean(relPath) != relPath || relPath == ".." || strings.HasPrefix(relPath, "../") {
		return fmt.Errorf("%s must be a clean relative path inside the repo", field)
	}
	return nil
}

// compileTemplates parses every step element and checks it only references declared params
// and the server-provided values.
func (action *Action) compileTemplates() error {
	probe := map[string]string{JobDirKey: ""}
	if action.InputFrom != "" {
		probe[InputDirKey] = ""
	}
	for name := range action.Params {
		probe[name] = ""
	}
	action.templates = make([][]*template.Template, len(action.Steps))
	for stepIndex, step := range action.Steps {
		for elementIndex, element := range step {
			label := fmt.Sprintf("steps[%d][%d]", stepIndex, elementIndex)
			parsed, err := template.New(label).Option("missingkey=error").Parse(element)
			if err != nil {
				return fmt.Errorf("%s: %w", label, err)
			}
			if err := parsed.Execute(&strings.Builder{}, probe); err != nil {
				return fmt.Errorf("%s: %w", label, err)
			}
			action.templates[stepIndex] = append(action.templates[stepIndex], parsed)
		}
	}
	return nil
}

// RenderSteps returns the argv of every step. values holds the validated params plus
// JobDirKey and, for actions with input_from, InputDirKey.
func (action *Action) RenderSteps(values map[string]string) ([][]string, error) {
	steps := make([][]string, len(action.templates))
	for stepIndex, step := range action.templates {
		for _, parsed := range step {
			var rendered strings.Builder
			if err := parsed.Execute(&rendered, values); err != nil {
				return nil, err
			}
			steps[stepIndex] = append(steps[stepIndex], rendered.String())
		}
	}
	return steps, nil
}
