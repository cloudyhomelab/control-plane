package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// The config directory layout. Everything that is not repo-specific sits at the top level;
// CatalogDir holds one file per repo.
const (
	ServerFile      = "server.yml"
	EnvProfilesFile = "env_profiles.yml"
	HostFile        = "host.yml"
	CatalogDir      = "catalog.d"
	// HostNamespace prefixes the IDs of host.yml's actions, so no repo file may take it.
	HostNamespace = "host"
)

// Namespaces and action names exclude ".", which joins them into an action ID.
var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

type namespaceFile struct {
	Repo    *Repo              `yaml:"repo"`
	Actions map[string]*Action `yaml:"actions"`
}

// Load reads the config directory.
func Load(dir string) (*Config, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory; the config is a directory holding %s and %s/", dir, ServerFile, CatalogDir)
	}
	fsys := os.DirFS(dir)
	return LoadFS(fsys)
}

// LoadFS reads a config directory from fsys.
func LoadFS(fsys fs.FS) (*Config, error) {
	cfg := &Config{Repos: map[string]*Repo{}, EnvProfiles: map[string]EnvProfile{}, Actions: map[string]*Action{}}
	if found, err := cfg.decodeFile(fsys, ServerFile, &cfg.Server); err != nil {
		return nil, err
	} else if !found {
		return nil, fmt.Errorf("%s is required", ServerFile)
	}
	if err := cfg.validateServer(); err != nil {
		return nil, fmt.Errorf("%s: %w", ServerFile, err)
	}
	if _, err := cfg.decodeFile(fsys, EnvProfilesFile, &cfg.EnvProfiles); err != nil {
		return nil, err
	}

	var host namespaceFile
	if found, err := cfg.decodeFile(fsys, HostFile, &host); err != nil {
		return nil, err
	} else if found {
		if host.Repo != nil {
			return nil, fmt.Errorf("%s: host actions have no repo; repo files go in %s/", HostFile, CatalogDir)
		}
		if err := cfg.addNamespace(HostFile, HostNamespace, &host); err != nil {
			return nil, err
		}
	}

	files, err := catalogFiles(fsys)
	if err != nil {
		return nil, err
	}
	githubFiles := map[string]string{}
	for _, file := range files {
		namespace := file.namespace
		var repoFile namespaceFile
		if _, err := cfg.decodeFile(fsys, file.path, &repoFile); err != nil {
			return nil, err
		}
		if repoFile.Repo == nil {
			return nil, fmt.Errorf("%s: repo is required; actions without a repo go in %s", file.path, HostFile)
		}
		if err := cfg.validateRepo(repoFile.Repo); err != nil {
			return nil, fmt.Errorf("%s: repo: %w", file.path, err)
		}
		// GitHub names are case-insensitive, and one repo in two files would split its actions.
		folded := strings.ToLower(repoFile.Repo.GitHub)
		if other, ok := githubFiles[folded]; ok {
			return nil, fmt.Errorf("%s: repo %s is already in %s", file.path, repoFile.Repo.GitHub, other)
		}
		githubFiles[folded] = file.path
		cfg.Repos[namespace] = repoFile.Repo
		if err := cfg.addNamespace(file.path, namespace, &repoFile); err != nil {
			return nil, err
		}
	}

	// Inherit from input actions before validating, so inherited settings are checked too.
	for _, name := range cfg.actionNames() {
		action := cfg.Actions[name]
		if action.InputFrom != "" && action.Repo != "" {
			if err := cfg.inherit(action); err != nil {
				return nil, fmt.Errorf("%s: actions.%s: %w", action.File, action.ShortName(), err)
			}
		}
	}
	for _, name := range cfg.actionNames() {
		action := cfg.Actions[name]
		if err := cfg.validateAction(action); err != nil {
			return nil, fmt.Errorf("%s: actions.%s: %w", action.File, action.ShortName(), err)
		}
	}
	return cfg, nil
}

type catalogFile struct{ path, namespace string }

// catalogFiles lists the repo files in CatalogDir. Anything else there fails the load, so a
// misnamed file is not silently left out.
func catalogFiles(fsys fs.FS) ([]catalogFile, error) {
	entries, err := fs.ReadDir(fsys, CatalogDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var files []catalogFile
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		file := path.Join(CatalogDir, name)
		namespace, isYAML := strings.CutSuffix(name, ".yml")
		switch {
		case entry.IsDir() || !isYAML:
			return nil, fmt.Errorf("%s: only <repo>.yml files belong in %s/", file, CatalogDir)
		case !namePattern.MatchString(namespace):
			return nil, fmt.Errorf("%s: file name must match %s", file, namePattern)
		case namespace == HostNamespace:
			return nil, fmt.Errorf("%s: %q is reserved for %s", file, HostNamespace, HostFile)
		}
		files = append(files, catalogFile{path: file, namespace: namespace})
	}
	return files, nil
}

func (cfg *Config) addNamespace(file, namespace string, namespaceFile *namespaceFile) error {
	for short, action := range namespaceFile.Actions {
		if !namePattern.MatchString(short) {
			return fmt.Errorf("%s: actions.%s: name must match %s", file, short, namePattern)
		}
		if action == nil {
			return fmt.Errorf("%s: actions.%s: steps is required", file, short)
		}
		action.Name, action.File = namespace+"."+short, file
		if namespaceFile.Repo != nil {
			action.Repo = namespace
			if err := bindRepo(action, namespaceFile.Repo.GitHub); err != nil {
				return fmt.Errorf("%s: actions.%s: %w", file, short, err)
			}
			if action.InputFrom != "" {
				action.InputFrom = namespace + "." + action.InputFrom
			}
		}
		cfg.Actions[action.Name] = action
	}
	return nil
}

// ShortName is the action's name within its file.
func (action *Action) ShortName() string {
	_, short, _ := strings.Cut(action.Name, ".")
	return short
}

// decodeFile decodes one single-document YAML file, rejecting unknown keys, and records it in
// cfg.Files. A missing file is not an error; found reports whether it existed.
func (cfg *Config) decodeFile(fsys fs.FS, name string, out any) (found bool, err error) {
	content, err := fs.ReadFile(fsys, name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	cfg.Files = append(cfg.Files, name)
	if err := checkNullAllow(content); err != nil {
		return true, fmt.Errorf("%s: %w", name, err)
	}
	reader := bytes.NewReader(content)
	decoder := yaml.NewDecoder(reader)
	decoder.KnownFields(true)
	if err := decoder.Decode(out); err != nil && !errors.Is(err, io.EOF) {
		return true, fmt.Errorf("%s: %w", name, err)
	}
	var next yaml.Node
	if err := decoder.Decode(&next); !errors.Is(err, io.EOF) {
		return true, fmt.Errorf("%s: only one YAML document is read; remove the --- separators", name)
	}
	return true, nil
}

// checkNullAllow rejects an allow key without a value. YAML decodes it like a missing key, which
// in a repo file means any workflow of the repo, so commenting out the last rule would widen
// access instead of failing.
func checkNullAllow(content []byte) error {
	var root yaml.Node
	if err := yaml.Unmarshal(content, &root); err != nil || len(root.Content) == 0 {
		// Decoding reports syntax errors with the file name.
		return nil
	}
	actions := mappingValue(root.Content[0], "actions")
	if actions == nil || actions.Kind != yaml.MappingNode {
		return nil
	}
	for index := 0; index+1 < len(actions.Content); index += 2 {
		allow := mappingValue(actions.Content[index+1], "allow")
		if allow != nil && allow.Tag == "!!null" {
			return fmt.Errorf("actions.%s: allow has no rules; add one, or in a %s/ file leave allow out to accept any workflow of the repo", actions.Content[index].Value, CatalogDir)
		}
	}
	return nil
}

func mappingValue(mapping *yaml.Node, key string) *yaml.Node {
	if mapping.Kind != yaml.MappingNode {
		return nil
	}
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		if mapping.Content[index].Value == key {
			return mapping.Content[index+1]
		}
	}
	return nil
}
